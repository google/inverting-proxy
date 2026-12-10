/*
Copyright 2020 Google Inc. All rights reserved.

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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/gorilla/websocket"

	"github.com/google/inverting-proxy/agent/metrics"
)

func TestInjectWebsocketMessage(t *testing.T) {
	// Create the request bytes to use in the test cases
	simpleMsgStruct := &map[string]interface{}{
		"test": &map[string]interface{}{},
	}
	complexMsgStruct := &map[string]interface{}{
		"a": "y",
		"b": &map[string]interface{}{
			"aa": false,
			"ab": map[string]string{"q": "r"},
		},
		"c": "z",
	}
	simpleMsgBytes, err := json.Marshal(simpleMsgStruct)
	if err != nil {
		t.Fatalf("Failed to marshal message: %v", err)
	}
	complexMsgBytes, err := json.Marshal(&complexMsgStruct)
	if err != nil {
		t.Fatalf("Failed to marshal message: %v", err)
	}
	emptyMsg := &message{
		Type: websocket.TextMessage,
		Data: []byte("{}"),
	}
	invalidEmptyMsg := &message{
		Type: websocket.TextMessage,
		Data: []byte(""),
	}
	simpleMsg := &message{
		Type: websocket.TextMessage,
		Data: simpleMsgBytes,
	}
	complexMsg := &message{
		Type: websocket.TextMessage,
		Data: complexMsgBytes,
	}
	invalidFormatMsg := &message{
		Type: websocket.TextMessage,
		Data: []byte("invalid"),
	}

	testCases := []struct {
		description     string
		message         *message
		injectionPath   []string
		injectionValues map[string]string
		wantMessage     []byte
		wantError       error
	}{
		{
			description:     "Invalid empty websocket message returns error",
			message:         invalidEmptyMsg,
			injectionPath:   []string{},
			injectionValues: map[string]string{"test": "value"},
			wantError:       cmpopts.AnyError,
		},
		{
			description:     "Valid empty websocket message injects one value",
			message:         emptyMsg,
			injectionPath:   []string{},
			injectionValues: map[string]string{"test": "value"},
			wantMessage:     []byte("{\"test\":\"value\"}"),
		},
		{
			description:     "Valid simple websocket message injects one value",
			message:         simpleMsg,
			injectionPath:   []string{"test"},
			injectionValues: map[string]string{"test_key": "value"},
			wantMessage:     []byte("{\"test\":{\"test_key\":\"value\"}}"),
		},
		{
			description:     "Valid simple websocket message with no path component returns error",
			message:         simpleMsg,
			injectionPath:   []string{"does_not_exist"},
			injectionValues: map[string]string{"test": "value"},
			wantError:       cmpopts.AnyError,
		},
		{
			description:     "Valid complex websocket message injects one value",
			message:         complexMsg,
			injectionPath:   []string{"b", "ab"},
			injectionValues: map[string]string{"test": "value"},
			wantMessage:     []byte("{\"a\":\"y\",\"b\":{\"aa\":false,\"ab\":{\"q\":\"r\",\"test\":\"value\"}},\"c\":\"z\"}"),
		},
		{
			description:     "Valid complex websocket message with no path component object returns error",
			message:         complexMsg,
			injectionPath:   []string{"b", "does_not_exist"},
			injectionValues: map[string]string{"test": "value"},
			wantError:       cmpopts.AnyError,
		},
		{
			description:     "Nil message returns error",
			message:         nil,
			injectionPath:   []string{"b", "ab"},
			injectionValues: map[string]string{"test": "value"},
			wantError:       cmpopts.AnyError,
		},
		{
			description:     "Non JSON message injects returns error",
			message:         invalidFormatMsg,
			injectionPath:   []string{"b", "ab"},
			injectionValues: map[string]string{"test": "value"},
			wantError:       cmpopts.AnyError,
		},
		{
			description:   "Message with nil values returns no error",
			message:       simpleMsg,
			injectionPath: []string{"test"},
			wantMessage:   []byte("{\"test\":{}}"),
		},
		{
			description:     "Message with empty values injects no values and returns no errors",
			message:         simpleMsg,
			injectionPath:   []string{"test"},
			injectionValues: map[string]string{},
			wantMessage:     []byte("{\"test\":{}}"),
		},
		{
			description:   "Complex message with multiple values injects multiple values",
			message:       complexMsg,
			injectionPath: []string{"b", "ab"},
			injectionValues: map[string]string{
				"test1": "value1",
				"test2": "value2",
				"test3": "value3",
			},
			wantMessage: []byte("{\"a\":\"y\",\"b\":{\"aa\":false,\"ab\":{\"q\":\"r\",\"test1\":\"value1\",\"test2\":\"value2\",\"test3\":\"value3\"}},\"c\":\"z\"}"),
		},
		{
			description:   "Complex message with multiple values injects values without overwriting initial values",
			message:       complexMsg,
			injectionPath: []string{"b", "ab"},
			injectionValues: map[string]string{
				"q":     "value1",
				"test2": "value2",
				"test3": "value3",
			},
			wantMessage: []byte("{\"a\":\"y\",\"b\":{\"aa\":false,\"ab\":{\"q\":\"r\",\"test2\":\"value2\",\"test3\":\"value3\"}},\"c\":\"z\"}"),
		},
	}

	for _, testCase := range testCases {
		testCase := testCase
		t.Run(testCase.description, func(t *testing.T) {
			t.Parallel()
			injectedMsg, err := injectWebsocketMessage(testCase.message, testCase.injectionPath, testCase.injectionValues)
			if got, want := err, testCase.wantError; !cmp.Equal(got, want, cmpopts.EquateErrors()) {
				t.Errorf("injectWebsocketMessage(%+v, %+v, %+v): Unexpected error: got %v, want %v", testCase.message, testCase.injectionPath, testCase.injectionValues, got, want)
			}
			if err == nil { // if NO error
				if got, want := injectedMsg.Data, testCase.wantMessage; !cmp.Equal(got, want, cmpopts.EquateEmpty()) {
					t.Errorf("injectWebsocketMessage(%+v, %+v, %q): Unexpected message bytes: got %q, want %q", testCase.message, testCase.injectionPath, testCase.injectionValues, got, want)
				}
			}
		})
	}
}

func TestShimHandlers(t *testing.T) {
	testShimPath := "/websocket-shim"
	var wg sync.WaitGroup
	defer wg.Wait()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wg.Add(1)
		defer wg.Done()
		if !websocket.IsWebSocketUpgrade(r) {
			http.Error(w, "only websocket connections are supported", http.StatusBadRequest)
		}
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, http.Header{})
		if err != nil {
			t.Fatalf("Failure upgrading the websocket connection: %+v", err)
		}
		defer conn.Close()
		for {
			messageType, msg, err := conn.ReadMessage()
			var closeError *websocket.CloseError
			if errors.As(err, &closeError) && closeError.Code == websocket.CloseNormalClosure {
				return
			}
			if err != nil {
				t.Logf("Error returned from ReadMessage: %+v", err)
				return
			}
			if err := conn.WriteMessage(messageType, msg); err != nil {
				t.Logf("Error returned from WriteMessage: %+v", err)
				return
			}
		}
	})
	server := httptest.NewServer(h)
	defer server.Close()
	serverURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	openWrapper := func(h http.Handler, metricHandler *metrics.MetricHandler) http.Handler {
		return h
	}
	p, err := Proxy(context.Background(), h, serverURL.Host, testShimPath, false, false, openWrapper, nil, 60*time.Second)
	if err != nil {
		t.Fatalf("Failure creating the websocket shim proxy: %+v", err)
	}
	proxyServer := httptest.NewServer(p)
	defer proxyServer.Close()

	openConnection := func() (string, error) {
		openResp, err := proxyServer.Client().Post(proxyServer.URL+path.Join(testShimPath, "open"), "", strings.NewReader(server.URL))
		if err != nil {
			return "", fmt.Errorf("failure opening the shimmed websocket connection: %+v", err)
		}
		defer openResp.Body.Close()
		respBytes, err := io.ReadAll(openResp.Body)
		if err != nil {
			return "", fmt.Errorf("failure reading the open response: %+v", err)
		}
		var openedSession sessionMessage
		if err := json.Unmarshal(respBytes, &openedSession); err != nil {
			return "", fmt.Errorf("failure parsing the open response: %+v", err)
		}
		return openedSession.ID, nil
	}

	closeConnection := func(sessionID string) error {
		closeMessage := &sessionMessage{
			ID: sessionID,
		}
		closeBytes, err := json.Marshal(closeMessage)
		if err != nil {
			return fmt.Errorf("failure marshalling the close session message: %+v", err)
		}
		closeResp, err := proxyServer.Client().Post(proxyServer.URL+path.Join(testShimPath, "close"), "", bytes.NewReader(closeBytes))
		if err != nil {
			return fmt.Errorf("failure closing the shimmed websocket connection: %+v", err)
		}
		defer closeResp.Body.Close()
		if got, want := closeResp.StatusCode, http.StatusOK; got != want {
			return fmt.Errorf("unexpected close response status code: got %v, want %v", got, want)
		}
		return nil
	}

	sendMessage := func(sessionID, message string) error {
		dataMessages := []*sessionMessage{
			&sessionMessage{
				ID:      sessionID,
				Message: message,
			},
		}
		dataBytes, err := json.Marshal(dataMessages)
		if err != nil {
			return fmt.Errorf("failure marshalling the data session messages: %+v", err)
		}
		dataResp, err := proxyServer.Client().Post(proxyServer.URL+path.Join(testShimPath, "data"), "", bytes.NewReader(dataBytes))
		if err != nil {
			return fmt.Errorf("failure writing to the shimmed websocket connection: %+v", err)
		}
		defer dataResp.Body.Close()
		if got, want := dataResp.StatusCode, http.StatusOK; got != want {
			return fmt.Errorf("unexpected data response status code: got %v, want %v", got, want)
		}
		return nil
	}

	readMessage := func(sessionID string) (string, error) {
		pollMessage := &sessionMessage{
			ID: sessionID,
		}
		pollBytes, err := json.Marshal(pollMessage)
		if err != nil {
			return "", fmt.Errorf("failure marshalling the poll session messages: %+v", err)
		}
		pollResp, err := proxyServer.Client().Post(proxyServer.URL+path.Join(testShimPath, "poll"), "", bytes.NewReader(pollBytes))
		if err != nil {
			return "", fmt.Errorf("failure reading from the shimmed websocket connection: %+v", err)
		}
		defer pollResp.Body.Close()
		if got, want := pollResp.StatusCode, http.StatusOK; got != want {
			return "", fmt.Errorf("unexpected poll response status code: got %v, want %v", got, want)
		}
		respBytes, err := io.ReadAll(pollResp.Body)
		if err != nil {
			return "", fmt.Errorf("failure reading the poll response: %+v", err)
		}
		var readMessages []string
		if err := json.Unmarshal(respBytes, &readMessages); err != nil {
			return "", fmt.Errorf("failure parsing the poll response: %+v", err)
		}
		if got, want := len(readMessages), 1; got != want {
			return "", fmt.Errorf("unexpected number of websocket messages read; got %d, want %d", got, want)
		}
		return readMessages[0], nil
	}

	for i := 0; i < 100; i++ {
		sessionID, err := openConnection()
		if err != nil {
			t.Errorf("Failure opening the connection: %v", err)
		}
		for j := 0; j < 100; j++ {
			msg := fmt.Sprintf("connection #%d, message #%d", i, j)
			if err := sendMessage(sessionID, msg); err != nil {
				t.Errorf("Failure sending message %q: %v", msg, err)
			} else if readMsg, err := readMessage(sessionID); err != nil {
				t.Errorf("Failure reading back the message %q: %v", msg, err)
			} else if got, want := readMsg, msg; got != want {
				t.Errorf("Unexpected message read back; got %q, want %q", got, want)
			}
		}
		if err := closeConnection(sessionID); err != nil {
			t.Errorf("Failure closing the connection: %v", err)
		}
	}
}

func TestShimPolling(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Setup a fake backend that accepts websocket connections but sends no messages.
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Logf("Failed to upgrade websocket: %v", err)
			return
		}
		defer conn.Close()
		// Keep connection open until client closes it.
		for {
			if _, _, err := conn.NextReader(); err != nil {
				break
			}
		}
	}))
	defer backend.Close()

	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatalf("Failed to parse backend URL: %v", err)
	}

	shimPath := "/shim/"
	idleTimeout := 3 * time.Second
	shim := createShimChannel(
		ctx,
		backendURL.Host,
		shimPath,
		false,
		func(h http.Handler, m *metrics.MetricHandler) http.Handler { return h },
		false,
		nil,
		idleTimeout,
	)
	shimServer := httptest.NewServer(shim)
	defer shimServer.Close()

	// 1. Open a websocket connection via the shim.
	openURL := shimServer.URL + shimPath + "open"
	resp, err := http.Post(openURL, "text/plain", strings.NewReader(backendURL.String()))
	if err != nil {
		t.Fatalf("Failed to open shim connection: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Failed to open shim connection, status: %d", resp.StatusCode)
	}
	body, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("Failed to read open response body: %v", err)
	}
	resp.Body.Close()
	var openResp sessionMessage
	if err := json.Unmarshal(body, &openResp); err != nil {
		t.Fatalf("Failed to unmarshal open response: %v", err)
	}
	sessionID := openResp.ID
	if sessionID == "" {
		t.Fatal("No sessionID in open response")
	}

	// 2. Poll repeatedly without any messages being sent.
	pollURL := shimServer.URL + shimPath + "poll"
	pollReq := fmt.Sprintf(`{"id": %q}`, sessionID)
	timeout := time.Now().Add(idleTimeout + 1*time.Second)
	for time.Now().Before(timeout) {
		resp, err := http.Post(pollURL, "application/json", strings.NewReader(pollReq))
		if err != nil {
			t.Fatalf("Failed to poll shim connection: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusRequestTimeout {
			t.Fatalf("Unexpected status code during polling: %d", resp.StatusCode)
		}
		// Sleep for half of read timeout to simulate polling faster than idle timeout.
		time.Sleep(500 * time.Millisecond)
	}

	// 3. After idleTimeout + 1s, one more poll should succeed.
	resp, err = http.Post(pollURL, "application/json", strings.NewReader(pollReq))
	if err != nil {
		t.Fatalf("Failed to poll shim connection: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestTimeout {
		t.Errorf("Polling after idle timeout got status %d, want %d", resp.StatusCode, http.StatusRequestTimeout)
	}

	// 4. Close connection.
	closeURL := shimServer.URL + shimPath + "close"
	closeReq := fmt.Sprintf(`{"id": %q}`, sessionID)
	resp, err = http.Post(closeURL, "application/json", strings.NewReader(closeReq))
	if err != nil {
		t.Fatalf("Failed to close shim connection: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Close shim connection got status %d, want %d", resp.StatusCode, http.StatusOK)
	}
}

func startCloseTestWebsocketServer(t *testing.T, handler func(conn *websocket.Conn)) (string, func()) {
	t.Helper()
	var (
		mu     sync.Mutex
		closed bool
		wg     sync.WaitGroup
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if closed {
			mu.Unlock()
			http.Error(w, "server closing", http.StatusServiceUnavailable)
			return
		}
		wg.Add(1)
		mu.Unlock()
		defer wg.Done()

		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		defer conn.Close()
		handler(conn)
	}))
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	cleanup := func() {
		mu.Lock()
		closed = true
		mu.Unlock()
		server.Close()
		wg.Wait()
	}
	return wsURL, cleanup
}

func TestConnectionCloseNormalHandshakeAndErrCallback(t *testing.T) {
	receivedMsgs := make(chan string, 4)
	closeErrCh := make(chan error, 1)
	wsURL, cleanup := startCloseTestWebsocketServer(t, func(conn *websocket.Conn) {
		for {
			msgType, data, err := conn.ReadMessage()
			if err != nil {
				closeErrCh <- err
				return
			}
			if msgType == websocket.TextMessage {
				receivedMsgs <- string(data)
			}
		}
	})
	defer cleanup()

	var (
		cbMu   sync.Mutex
		cbErrs []error
	)
	cbDone := make(chan struct{})
	var cbOnce sync.Once
	conn, err := NewConnection(context.Background(), wsURL, http.Header{}, func(err error) {
		cbMu.Lock()
		cbErrs = append(cbErrs, err)
		cbMu.Unlock()
		cbOnce.Do(func() { close(cbDone) })
	})
	if err != nil {
		t.Fatalf("NewConnection failed: %v", err)
	}

	if err := conn.SendClientMessage("queued-before-close", false, nil); err != nil {
		t.Fatalf("SendClientMessage failed: %v", err)
	}
	conn.Close()

	select {
	case <-conn.done():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Connection done channel to close")
	}

	select {
	case got := <-receivedMsgs:
		if want := "queued-before-close"; got != want {
			t.Errorf("backend received message %q, want %q", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for backend to receive queued message before close")
	}

	select {
	case readErr := <-closeErrCh:
		var closeErr *websocket.CloseError
		if !errors.As(readErr, &closeErr) {
			t.Fatalf("backend ReadMessage error = %v (%T), want *websocket.CloseError", readErr, readErr)
		}
		if closeErr.Code != websocket.CloseNormalClosure {
			t.Errorf("backend received close code %d, want %d (CloseNormalClosure)", closeErr.Code, websocket.CloseNormalClosure)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for backend close frame")
	}

	select {
	case <-cbDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for errCallback on clean close")
	}

	// Ensure serverMessages is closed (reader goroutine finished) before inspecting callback log.
	if _, err := conn.ReadServerMessages(5 * time.Second); err == nil {
		t.Errorf("ReadServerMessages after Close() succeeded, want error")
	}

	cbMu.Lock()
	defer cbMu.Unlock()
	if len(cbErrs) != 1 || cbErrs[0] != nil {
		t.Errorf("errCallback invocations = %v, want single nil invocation", cbErrs)
	}
}

func TestConnectionCloseIsIdempotent(t *testing.T) {
	wsURL, cleanup := startCloseTestWebsocketServer(t, func(conn *websocket.Conn) {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	defer cleanup()

	var (
		cbMu   sync.Mutex
		cbErrs []error
	)
	cbDone := make(chan struct{})
	var cbOnce sync.Once
	conn, err := NewConnection(context.Background(), wsURL, http.Header{}, func(err error) {
		cbMu.Lock()
		cbErrs = append(cbErrs, err)
		cbMu.Unlock()
		cbOnce.Do(func() { close(cbDone) })
	})
	if err != nil {
		t.Fatalf("NewConnection failed: %v", err)
	}

	conn.Close()
	conn.Close()

	select {
	case <-conn.done():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Connection done channel to close")
	}
	select {
	case <-cbDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for errCallback on repeated Close")
	}

	cbMu.Lock()
	defer cbMu.Unlock()
	if len(cbErrs) != 1 || cbErrs[0] != nil {
		t.Errorf("errCallback invocations after repeated Close = %v, want single nil invocation", cbErrs)
	}
}

func TestConnectionCloseWithNilErrCallback(t *testing.T) {
	wsURL, cleanup := startCloseTestWebsocketServer(t, func(conn *websocket.Conn) {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	defer cleanup()

	conn, err := NewConnection(context.Background(), wsURL, http.Header{}, nil)
	if err != nil {
		t.Fatalf("NewConnection with nil errCallback failed: %v", err)
	}
	conn.Close()
	conn.Close()

	select {
	case <-conn.done():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Connection with nil errCallback to close")
	}
}

func TestConnectionSendAfterCloseDeterministic(t *testing.T) {
	wsURL, cleanup := startCloseTestWebsocketServer(t, func(conn *websocket.Conn) {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	defer cleanup()

	conn, err := NewConnection(context.Background(), wsURL, http.Header{}, nil)
	if err != nil {
		t.Fatalf("NewConnection failed: %v", err)
	}
	conn.Close()
	for i := 0; i < 50; i++ {
		if err := conn.SendClientMessage("after-close", false, nil); err == nil {
			t.Fatalf("SendClientMessage call #%d immediately after Close() returned nil, want error", i)
		}
	}

	// Also verify parent context cancellation causes deterministic SendClientMessage errors.
	ctx, cancel := context.WithCancel(context.Background())
	conn2, err := NewConnection(ctx, wsURL, http.Header{}, nil)
	if err != nil {
		t.Fatalf("NewConnection (cancelled ctx test) failed: %v", err)
	}
	cancel()
	select {
	case <-conn2.done():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for conn2 done channel after context cancel")
	}
	for i := 0; i < 50; i++ {
		if err := conn2.SendClientMessage("after-cancel", false, nil); err == nil {
			t.Fatalf("SendClientMessage call #%d after context cancel returned nil, want error", i)
		}
	}
}

func TestConnectionConcurrentSendAndClose(t *testing.T) {
	wsURL, cleanup := startCloseTestWebsocketServer(t, func(conn *websocket.Conn) {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	defer cleanup()

	const (
		rounds     = 10
		numSenders = 8
		numClosers = 4
		msgsPerGo  = 100
	)
	for round := 0; round < rounds; round++ {
		errHandler := &connectionErrorHandler{}
		conn, err := NewConnection(context.Background(), wsURL, http.Header{}, errHandler.ReportError)
		if err != nil {
			t.Fatalf("round %d: NewConnection failed: %v", round, err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		for s := 0; s < numSenders; s++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-start
				for m := 0; m < msgsPerGo; m++ {
					if err := conn.SendClientMessage(fmt.Sprintf("r%d-s%d-m%d", round, id, m), false, nil); err != nil {
						return
					}
				}
			}(s)
		}
		for c := 0; c < numClosers; c++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				conn.Close()
			}()
		}
		close(start)

		finished := make(chan struct{})
		go func() {
			wg.Wait()
			close(finished)
		}()
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			t.Fatalf("round %d: timed out waiting for concurrent senders and closers", round)
		}
		select {
		case <-conn.done():
		case <-time.After(5 * time.Second):
			t.Fatalf("round %d: timed out waiting for connection done channel", round)
		}
		if err := conn.SendClientMessage("post-race", false, nil); err == nil {
			t.Fatalf("round %d: SendClientMessage after Close() returned nil, want error", round)
		}
	}
}

func TestConnectionFullServerMessagesBufferClose(t *testing.T) {
	const totalServerMsgs = 25 // exceeds cap(serverMessages) == 10
	allSent := make(chan struct{})
	stopServer := make(chan struct{})
	wsURL, cleanup := startCloseTestWebsocketServer(t, func(conn *websocket.Conn) {
		for i := 0; i < totalServerMsgs; i++ {
			if err := conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf("msg-%d", i))); err != nil {
				close(allSent)
				return
			}
		}
		close(allSent)
		<-stopServer
	})
	defer func() {
		close(stopServer)
		cleanup()
	}()

	conn, err := NewConnection(context.Background(), wsURL, http.Header{}, nil)
	if err != nil {
		t.Fatalf("NewConnection failed: %v", err)
	}

	select {
	case <-allSent:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for backend to send burst of messages")
	}

	// Wait until the reader goroutine fills serverMessages (leaving it blocked on the 11th message).
	deadline := time.Now().Add(5 * time.Second)
	for len(conn.serverMessages) < cap(conn.serverMessages) {
		if time.Now().After(deadline) {
			t.Fatalf("serverMessages buffer did not fill: got len %d, cap %d", len(conn.serverMessages), cap(conn.serverMessages))
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Closing must unblock the reader goroutine and close serverMessages instead of deadlocking.
	conn.Close()

	select {
	case <-conn.done():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for conn.done() when serverMessages buffer is full")
	}

	drainDeadline := time.After(5 * time.Second)
	for {
		select {
		case _, ok := <-conn.serverMessages:
			if !ok {
				return
			}
		case <-drainDeadline:
			t.Fatal("timed out waiting for serverMessages channel to close after Close() with full buffer")
		}
	}
}

func TestConnectionCloseAfterBackendDisconnect(t *testing.T) {
	wsURL, cleanup := startCloseTestWebsocketServer(t, func(conn *websocket.Conn) {
		// Immediately close the backend websocket without reading.
	})
	defer cleanup()

	errCh := make(chan error, 4)
	conn, err := NewConnection(context.Background(), wsURL, http.Header{}, func(cbErr error) {
		errCh <- cbErr
	})
	if err != nil {
		t.Fatalf("NewConnection failed: %v", err)
	}

	select {
	case <-conn.done():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Connection done channel after backend disconnect")
	}

	select {
	case gotErr := <-errCh:
		if gotErr == nil {
			t.Errorf("errCallback got nil after unexpected backend disconnect, want non-nil error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for backend disconnect error callback")
	}

	// Closing repeatedly after the backend already disconnected must be safe and non-blocking.
	conn.Close()
	conn.Close()
	if err := conn.SendClientMessage("after-disconnect", false, nil); err == nil {
		t.Errorf("SendClientMessage after backend disconnect returned nil, want error")
	}
}

func TestConnectionSendInvalidBinarySliceElement(t *testing.T) {
	wsURL, cleanup := startCloseTestWebsocketServer(t, func(conn *websocket.Conn) {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	defer cleanup()

	conn, err := NewConnection(context.Background(), wsURL, http.Header{}, nil)
	if err != nil {
		t.Fatalf("NewConnection failed: %v", err)
	}
	defer conn.Close()

	for _, injectionEnabled := range []bool{false, true} {
		err := conn.SendClientMessage([]any{123}, injectionEnabled, map[string]string{"k": "v"})
		if err == nil {
			t.Errorf("SendClientMessage([123], injectionEnabled=%v) = nil, want error", injectionEnabled)
		} else if !strings.Contains(err.Error(), "unexpected websocket-shim message type") {
			t.Errorf("SendClientMessage([123], injectionEnabled=%v) error = %q, want substring %q", injectionEnabled, err.Error(), "unexpected websocket-shim message type")
		}
	}
}

func TestConnectionBlockedSendUnblocksOnClose(t *testing.T) {
	newPausedConn := func() (*Connection, context.CancelFunc) {
		ctx, cancel := context.WithCancel(context.Background())
		clientMsgs := make(chan *message, 1)
		// Pre-fill the buffer without a draining writer so SendClientMessage parks
		// on the blocking select until Close() or cancel() signals shutdown.
		clientMsgs <- &message{Type: websocket.TextMessage, Data: []byte("prefill")}
		return &Connection{
			done:           ctx.Done,
			cancel:         cancel,
			closeCh:        make(chan struct{}),
			clientMessages: clientMsgs,
			serverMessages: make(chan *message, 1),
		}, cancel
	}

	t.Run("unblocks on Close", func(t *testing.T) {
		conn, cancel := newPausedConn()
		defer cancel()

		errCh := make(chan error, 1)
		go func() {
			errCh <- conn.SendClientMessage("blocked", false, nil)
		}()

		time.Sleep(10 * time.Millisecond)
		conn.Close()
		conn.Close()

		select {
		case err := <-errCh:
			if err == nil {
				t.Errorf("blocked SendClientMessage returned nil after Close(), want error")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("SendClientMessage deadlocked after Close() on a full clientMessages buffer")
		}
	})

	t.Run("unblocks on context cancel", func(t *testing.T) {
		conn, cancel := newPausedConn()

		errCh := make(chan error, 1)
		go func() {
			errCh <- conn.SendClientMessage("blocked", false, nil)
		}()

		time.Sleep(10 * time.Millisecond)
		cancel()

		select {
		case err := <-errCh:
			if err == nil {
				t.Errorf("blocked SendClientMessage returned nil after cancel(), want error")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("SendClientMessage deadlocked after cancel() on a full clientMessages buffer")
		}
	})
}

func TestShimConcurrentDataAndClose(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		backendMu     sync.Mutex
		backendClosed bool
		backendWG     sync.WaitGroup
	)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendMu.Lock()
		if backendClosed {
			backendMu.Unlock()
			http.Error(w, "server closing", http.StatusServiceUnavailable)
			return
		}
		backendWG.Add(1)
		backendMu.Unlock()
		defer backendWG.Done()

		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			msgType, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if err := conn.WriteMessage(msgType, msg); err != nil {
				return
			}
		}
	}))
	defer func() {
		backendMu.Lock()
		backendClosed = true
		backendMu.Unlock()
		backend.Close()
		backendWG.Wait()
	}()

	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatalf("Failed to parse backend URL: %v", err)
	}
	shimPath := "/websocket-shim"
	p, err := Proxy(ctx, http.NotFoundHandler(), backendURL.Host, shimPath, false, false, func(h http.Handler, m *metrics.MetricHandler) http.Handler { return h }, nil, 60*time.Second)
	if err != nil {
		t.Fatalf("Proxy failed: %v", err)
	}
	proxyServer := httptest.NewServer(p)
	defer proxyServer.Close()

	client := proxyServer.Client()
	for round := 0; round < 5; round++ {
		openResp, err := client.Post(proxyServer.URL+path.Join(shimPath, "open"), "", strings.NewReader(backend.URL))
		if err != nil {
			t.Fatalf("round %d: /open failed: %v", round, err)
		}
		openBody, err := io.ReadAll(openResp.Body)
		openResp.Body.Close()
		if err != nil || openResp.StatusCode != http.StatusOK {
			t.Fatalf("round %d: /open status=%d err=%v body=%q", round, openResp.StatusCode, err, openBody)
		}
		var opened sessionMessage
		if err := json.Unmarshal(openBody, &opened); err != nil {
			t.Fatalf("round %d: unmarshal /open response: %v", round, err)
		}

		batch := make([]*sessionMessage, 100)
		for i := range batch {
			batch[i] = &sessionMessage{ID: opened.ID, Message: fmt.Sprintf("msg-%d", i)}
		}
		dataBytes, err := json.Marshal(batch)
		if err != nil {
			t.Fatalf("round %d: marshal /data batch: %v", round, err)
		}
		closeBytes, err := json.Marshal(&sessionMessage{ID: opened.ID})
		if err != nil {
			t.Fatalf("round %d: marshal /close body: %v", round, err)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan error, 10)
		for i := 0; i < 3; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				resp, err := client.Post(proxyServer.URL+path.Join(shimPath, "data"), "application/json", bytes.NewReader(dataBytes))
				if err != nil {
					errCh <- fmt.Errorf("/data failed: %v", err)
					return
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusBadRequest {
					errCh <- fmt.Errorf("/data unexpected status: %d", resp.StatusCode)
				}
			}()
		}
		for i := 0; i < 3; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				resp, err := client.Post(proxyServer.URL+path.Join(shimPath, "close"), "application/json", bytes.NewReader(closeBytes))
				if err != nil {
					errCh <- fmt.Errorf("/close failed: %v", err)
					return
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusBadRequest {
					errCh <- fmt.Errorf("/close unexpected status: %d", resp.StatusCode)
				}
			}()
		}
		close(start)
		wg.Wait()
		close(errCh)
		for gotErr := range errCh {
			t.Errorf("round %d: %v", round, gotErr)
		}

		// Subsequent /data must report unknown/closed session (400 Bad Request).
		afterResp, err := client.Post(proxyServer.URL+path.Join(shimPath, "data"), "application/json", bytes.NewReader(dataBytes))
		if err != nil {
			t.Fatalf("round %d: post-close /data failed: %v", round, err)
		}
		io.Copy(io.Discard, afterResp.Body)
		afterResp.Body.Close()
		if afterResp.StatusCode != http.StatusBadRequest {
			t.Errorf("round %d: post-close /data status = %d, want %d", round, afterResp.StatusCode, http.StatusBadRequest)
		}
	}
}
