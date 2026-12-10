/*
Copyright 2018 Google Inc. All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package websockets

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const closeFlushTimeout = time.Second

var websocketShimInjectedHeadersPath = []string{"resource", "headers"}

type message struct {
	Type int
	Data []byte
}

func (m *message) Serialize(version int) interface{} {
	if m.Type == websocket.TextMessage {
		return string(m.Data)
	}
	if version == 0 {
		return []string{
			string(m.Data),
		}
	}
	return []string{
		base64.StdEncoding.EncodeToString(m.Data),
	}
}

// Connection implements a websocket client connection.
//
// This wraps a websocket.Conn connection as defined by the gorilla/websocket library,
// and encapsulates it in an API that is a little more amenable to how the server side
// of our websocket shim is implemented.
type Connection struct {
	done             func() <-chan struct{}
	cancel           context.CancelFunc
	closeCh          chan struct{}
	closeOnce        sync.Once
	clientMessages   chan *message
	serverMessages   chan *message
	protocolVersion  int
	subprotocol      string
	owner            string
	mu               sync.Mutex
	lastActivityTime time.Time
}

// This map defines the set of headers that should be stripped from the WS request, as they
// are being verified by the websocket.Client.
var stripHeaderNames = map[string]bool{
	"Upgrade":                  true,
	"Connection":               true,
	"Sec-Websocket-Key":        true,
	"Sec-Websocket-Version":    true,
	"Sec-Websocket-Extensions": true,
}

// stripWSHeader strips request headers that are not allowed by the websocket.Client library,
// while preserving the rest.
func stripWSHeader(header http.Header) http.Header {
	result := http.Header{}
	for k, v := range header {
		if !stripHeaderNames[k] {
			result[k] = v
		}
	}
	return result
}

// updateActivity updates the last activity timestamp.
func (conn *Connection) updateActivity() {
	conn.mu.Lock()
	defer conn.mu.Unlock()
	conn.lastActivityTime = time.Now()
}

// lastActivity returns the last activity timestamp.
func (conn *Connection) lastActivity() time.Time {
	conn.mu.Lock()
	defer conn.mu.Unlock()
	return conn.lastActivityTime
}

// NewConnection creates and returns a new Connection.
func NewConnection(ctx context.Context, targetURL string, header http.Header, errCallback func(err error)) (*Connection, error) {
	ctx, cancel := context.WithCancel(ctx)
	serverConn, _, err := websocket.DefaultDialer.Dial(targetURL, stripWSHeader(header))
	if err != nil {
		cancel()
		return nil, err
	}

	// The underlying websocket library assumes that clients are written to read from the connection
	// in a tight loop. We prefer to instead have the ability to poll for the next message with a timeout.
	//
	// The most direct way to bridge those two approaches is to spawn a goroutine that reads in a
	// tight loop, and then sends the read messages in to an open channel.
	serverMessages := make(chan *message, 10)

	// Since we are using a channel to pull messages from the connection, we will also use one to
	// push messages. That way our handling of reads and writes are consistent.
	//
	// clientMessages is intentionally never closed so concurrent SendClientMessage callers cannot
	// panic with send-on-closed-channel when Close races with them. Shutdown is signalled through
	// closeCh (closed once by Close) and ctx.Done().
	clientMessages := make(chan *message, 10)
	closeCh := make(chan struct{})
	reportErr := func(err error) {
		if errCallback != nil {
			errCallback(err)
		}
	}

	go func() {
		defer close(serverMessages)
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			default:
				msgType, msgBytes, err := serverConn.ReadMessage()
				if err != nil {
					select {
					case <-closeCh:
					case <-ctx.Done():
					default:
						reportErr(fmt.Errorf("failed to read a websocket message from the server: %v", err))
					}
					// Errors from the server connection are terminal; once an error is returned
					// no subsequent calls will succeed.
					return
				}
				select {
				case <-ctx.Done():
					return
				case serverMessages <- &message{
					Type: msgType,
					Data: msgBytes,
				}:
				}
			}
		}
	}()
	go func() {
		defer cancel()
		writeClientMsg := func(clientMsg *message) bool {
			if clientMsg == nil {
				return true
			}
			if err := serverConn.WriteMessage(clientMsg.Type, clientMsg.Data); err != nil {
				select {
				case <-ctx.Done():
				default:
					reportErr(fmt.Errorf("failed to forward websocket data to the server: %v", err))
				}
				// Errors writing to the server connection are terminal; once an error is returned
				// no subsequent calls will succeed.
				return false
			}
			return true
		}
		for {
			if ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-closeCh:
				// Drain up to cap(clientMessages) already-buffered client messages before sending
				// the normal closure frame. Bounding iterations prevents concurrent senders from
				// starving connection shutdown.
			drain:
				for i := 0; i < cap(clientMessages); i++ {
					if ctx.Err() != nil {
						return
					}
					select {
					case clientMsg := <-clientMessages:
						if !writeClientMsg(clientMsg) {
							return
						}
					default:
						break drain
					}
				}
				// Best-effort close frame; ignore errors such as ErrCloseSent or a half-closed socket.
				_ = serverConn.WriteControl(
					websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
					time.Now().Add(closeFlushTimeout),
				)
				// The Connection object was explicitly closed. We record that by passing `nil` to
				// the error callback.
				reportErr(nil)
				return
			case clientMsg := <-clientMessages:
				if !writeClientMsg(clientMsg) {
					return
				}
			}
		}
	}()
	go func() {
		select {
		case <-ctx.Done():
		case <-closeCh:
			// Wait briefly for the writer goroutine to drain queued messages and emit the
			// CloseNormalClosure control frame. If a write stalls, cancel the context so closing
			// serverConn interrupts both reader and writer promptly.
			timer := time.NewTimer(closeFlushTimeout)
			defer timer.Stop()
			select {
			case <-ctx.Done():
			case <-timer.C:
				cancel()
			}
		}
		// closing the serverConn. This will cause serverConn.ReadMessage to stop.
		if err := serverConn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			reportErr(fmt.Errorf("failure closing a server websocket connection: %v", err))
		}
	}()
	return &Connection{
		done:             ctx.Done,
		cancel:           cancel,
		closeCh:          closeCh,
		clientMessages:   clientMessages,
		serverMessages:   serverMessages,
		subprotocol:      serverConn.Subprotocol(),
		lastActivityTime: time.Now(),
	}, nil
}

// Close closes the websocket client connection.
//
// Close is idempotent, non-blocking, and safe to call concurrently with itself
// and SendClientMessage.
func (conn *Connection) Close() {
	conn.closeOnce.Do(func() {
		close(conn.closeCh)
	})
}

// SendClientMessage sends the given message to the websocket server.
//
// The returned error value is non-nill if the connection has been closed.
func (conn *Connection) SendClientMessage(msg interface{}, injectionEnabled bool, injectedHeaders map[string]string) error {
	conn.updateActivity()
	var clientMessage *message
	if textMsg, ok := msg.(string); ok {
		clientMessage = &message{
			Type: websocket.TextMessage,
			Data: []byte(textMsg),
		}
	} else if blobMsg, ok := msg.([]interface{}); ok && len(blobMsg) == 1 {
		blobText, ok := blobMsg[0].(string)
		if !ok {
			log.Printf("unexpected websocket-shim message type: %T\n", blobMsg[0])
			return fmt.Errorf("unexpected websocket-shim message type: %T", blobMsg[0])
		}
		if conn.protocolVersion == 0 {
			clientMessage = &message{
				Type: websocket.BinaryMessage,
				Data: []byte(blobText),
			}
		} else {
			data, err := base64.StdEncoding.DecodeString(blobText)
			if err != nil {
				log.Printf("unexpected websocket-shim message format: %+v\n", msg)
				return fmt.Errorf("unexpected websocket-shim message format: %+v", msg)
			}
			clientMessage = &message{
				Type: websocket.BinaryMessage,
				Data: data,
			}
		}
	} else {
		log.Printf("unexpected websocket-shim message type: %+v\n", msg)
		return fmt.Errorf("unexpected websocket-shim message type: %+v", msg)
	}
	if injectionEnabled {
		injectedMsg, err := injectWebsocketMessage(clientMessage, websocketShimInjectedHeadersPath, injectedHeaders)
		if err != nil {
			log.Printf("Failed to inject websocket message: %v", err)
		} else {
			clientMessage = injectedMsg
		}
	}
	// Pre-check done and closeCh non-blockingly so a call made after Close() returns
	// an error deterministically even when clientMessages still has buffer capacity.
	select {
	case <-conn.done():
		return fmt.Errorf("attempt to send a client message on a closed websocket connection")
	case <-conn.closeCh:
		return fmt.Errorf("attempt to send a client message on a closed websocket connection")
	default:
	}
	select {
	case <-conn.done():
		return fmt.Errorf("attempt to send a client message on a closed websocket connection")
	case <-conn.closeCh:
		return fmt.Errorf("attempt to send a client message on a closed websocket connection")
	case conn.clientMessages <- clientMessage:
	}
	return nil
}

// ReadServerMessages reads the next messages from the websocket server.
//
// The returned error value is non-nill if the connection has been closed.
//
// The returned []string value is nil if the error is non-nil, or if the method
// times out while waiting for a server message.
func (conn *Connection) ReadServerMessages(readTimeout time.Duration) ([]interface{}, error) {
	conn.updateActivity()
	defer conn.updateActivity()
	var msgs []interface{}
	timer := time.NewTimer(readTimeout)
	defer timer.Stop()
	select {
	case serverMsg, ok := <-conn.serverMessages:
		if !ok {
			// The server messages channel has been closed.
			return nil, fmt.Errorf("attempt to read a server message from a closed websocket connection")
		}
		msgs = append(msgs, serverMsg.Serialize(conn.protocolVersion))
		for {
			select {
			case serverMsg, ok := <-conn.serverMessages:
				if ok {
					msgs = append(msgs, serverMsg.Serialize(conn.protocolVersion))
				} else {
					return msgs, nil
				}
			default:
				return msgs, nil
			}
		}
	case <-timer.C:
		return nil, nil
	}
}

// Subprotocol reports the websocket subprotocol (if any) that was accepted by the server.
func (conn *Connection) Subprotocol() string {
	return conn.subprotocol
}

// asciiLower converts ASCII uppercase bytes ('A'-'Z') to lowercase without Unicode case folding
// (for example, leaving U+212A Kelvin sign and U+017F long s unchanged).
func asciiLower(s string) string {
	hasUpper := false
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			hasUpper = true
			break
		}
	}
	if !hasUpper {
		return s
	}
	b := make([]byte, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b[i] = c
	}
	return string(b)
}

func isAlwaysStrippedInjectedHeader(lowerKey string) bool {
	return strings.HasPrefix(lowerKey, "x-inverting-proxy-")
}

func isOverwriteInjectedHeader(lowerKey string) bool {
	return isAlwaysStrippedInjectedHeader(lowerKey) || lowerKey == "authorization" || lowerKey == "cookie"
}

// injectWebsocketMessage injects HTTP headers into a JSON websocket message at injectionPath.
// Proxy-reserved headers (X-Inverting-Proxy-*) are always stripped from the message body even when
// absent from injectionValues, and proxy-asserted headers (X-Inverting-Proxy-*, Authorization,
// Cookie) overwrite any ASCII case-variants in the message body. Other headers (such as
// Content-Type or Content-Length) preserve existing inner-request values across ASCII case
// variants so outer /data transport headers do not clobber inner multiplexed request headers.
// Returns a pointer to a new message when modified, or msg unchanged when no changes are needed.
func injectWebsocketMessage(msg *message, injectionPath []string, injectionValues map[string]string) (*message, error) {
	if msg == nil {
		return nil, errors.New("unexpected nil message")
	}
	// Deserialize the websocket message into a JSON object.
	var origJSONComponent map[string]any
	if err := json.Unmarshal(msg.Data, &origJSONComponent); err != nil {
		return nil, fmt.Errorf("failed to unmarshal as json message: %v", err)
	}
	if origJSONComponent == nil {
		return nil, fmt.Errorf("failed to inject value due to unexpected message json format")
	}
	currJSONComponent := origJSONComponent
	for _, pathComponent := range injectionPath {
		next, ok := currJSONComponent[pathComponent].(map[string]any)
		if !ok || next == nil {
			return nil, fmt.Errorf("failed to inject value due to unexpected message json format")
		}
		currJSONComponent = next
	}

	modified := false
	// Always remove proxy-reserved headers from the message body, even when injectionValues is
	// empty or omits them.
	for existingKey := range currJSONComponent {
		if isAlwaysStrippedInjectedHeader(asciiLower(existingKey)) {
			delete(currJSONComponent, existingKey)
			modified = true
		}
	}

	if len(injectionValues) > 0 {
		// Sort and deduplicate injection keys case-insensitively (preferring canonical MIME keys)
		// so output is deterministic if a caller passes duplicate case variants.
		rawKeys := make([]string, 0, len(injectionValues))
		for k := range injectionValues {
			rawKeys = append(rawKeys, k)
		}
		sort.Strings(rawKeys)

		chosenByLower := make(map[string]string, len(rawKeys))
		orderedLower := make([]string, 0, len(rawKeys))
		for _, k := range rawKeys {
			lk := asciiLower(k)
			prev, exists := chosenByLower[lk]
			if !exists {
				chosenByLower[lk] = k
				orderedLower = append(orderedLower, lk)
				continue
			}
			if http.CanonicalHeaderKey(k) == k && http.CanonicalHeaderKey(prev) != prev {
				chosenByLower[lk] = k
			}
		}

		existingLower := make(map[string]bool, len(currJSONComponent))
		for existingKey := range currJSONComponent {
			existingLower[asciiLower(existingKey)] = true
		}

		for _, lk := range orderedLower {
			key := chosenByLower[lk]
			value := injectionValues[key]
			if isOverwriteInjectedHeader(lk) {
				for existingKey := range currJSONComponent {
					if asciiLower(existingKey) == lk {
						delete(currJSONComponent, existingKey)
					}
				}
				currJSONComponent[key] = value
				existingLower[lk] = true
				modified = true
				continue
			}
			if !existingLower[lk] {
				currJSONComponent[key] = value
				existingLower[lk] = true
				modified = true
			}
		}
	}

	if !modified {
		return msg, nil
	}

	// Reserialize the websocket message.
	newMsgBytes, err := json.Marshal(&origJSONComponent)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal json as bytes: %v", err)
	}

	return &message{Type: msg.Type, Data: newMsgBytes}, nil
}
