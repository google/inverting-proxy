/*
Copyright 2026 Google Inc. All rights reserved.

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

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/inverting-proxy/agent/utils"
)

func TestServerStripsUserIDConnectionAndTrailers(t *testing.T) {
	p := newProxy()

	rawReq := "POST /api HTTP/1.1\r\n" +
		"Host: example.com\r\n" +
		"Transfer-Encoding: chunked\r\n" +
		"Connection: X-First,  X-Drop-Me\r\n" +
		"X-Drop-Me: gone\r\n" +
		"X-Inverting-Proxy-User-ID: client@example.com\r\n" +
		"Trailer: X-Inverting-Proxy-User-ID\r\n" +
		"X-Custom: keep-me\r\n" +
		"\r\n" +
		"5\r\nhello\r\n0\r\n" +
		"X-Inverting-Proxy-User-ID: trailer@example.com\r\n" +
		"\r\n"

	parsedClientReq, err := http.ReadRequest(bufio.NewReader(strings.NewReader(rawReq)))
	if err != nil {
		t.Fatalf("http.ReadRequest() failed: %v", err)
	}
	defer parsedClientReq.Body.Close()

	clientDone := make(chan struct{})
	clientRec := httptest.NewRecorder()
	go func() {
		defer close(clientDone)
		p.ServeHTTP(clientRec, parsedClientReq)
	}()

	reqID := <-p.requestIDs
	agentReadReq := httptest.NewRequest(http.MethodGet, "/"+utils.RequestPath, nil)
	agentReadReq.Header.Set(utils.HeaderBackendID, "test-backend")
	agentReadReq.Header.Set(utils.HeaderRequestID, reqID)
	agentReadRec := httptest.NewRecorder()
	p.ServeHTTP(agentReadRec, agentReadReq)

	if agentReadRec.Code != http.StatusOK {
		t.Fatalf("agent read status = %d, want %d (body: %q)", agentReadRec.Code, http.StatusOK, agentReadRec.Body.String())
	}

	wire := agentReadRec.Body.Bytes()
	forwarded, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(wire)))
	if err != nil {
		t.Fatalf("http.ReadRequest(forwarded) failed: %v\nwire:\n%s", err, string(wire))
	}
	defer forwarded.Body.Close()

	bodyBytes, err := io.ReadAll(forwarded.Body)
	if err != nil {
		t.Fatalf("io.ReadAll(forwarded.Body) failed: %v", err)
	}
	if string(bodyBytes) != "hello" {
		t.Errorf("forwarded body = %q, want %q", string(bodyBytes), "hello")
	}
	if got := forwarded.Header.Values(utils.HeaderUserID); len(got) != 0 {
		t.Errorf("forwarded %s = %v, want empty", utils.HeaderUserID, got)
	}
	if got := forwarded.Header.Get("X-Drop-Me"); got != "" {
		t.Errorf("forwarded X-Drop-Me = %q, want empty", got)
	}
	if got := forwarded.Header.Get("X-Custom"); got != "keep-me" {
		t.Errorf("forwarded X-Custom = %q, want %q", got, "keep-me")
	}
	if len(forwarded.Trailer) != 0 {
		t.Errorf("forwarded Trailer = %v, want empty", forwarded.Trailer)
	}

	// Send a minimal agent response so ServeHTTP finishes cleanly.
	var respBuf bytes.Buffer
	respBuf.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
	agentRespReq := httptest.NewRequest(http.MethodPost, "/"+utils.ResponsePath, &respBuf)
	agentRespReq.Header.Set(utils.HeaderBackendID, "test-backend")
	agentRespReq.Header.Set(utils.HeaderRequestID, reqID)
	p.ServeHTTP(httptest.NewRecorder(), agentRespReq)
	<-clientDone
}

func TestCopyWebsocketOpenHeaders(t *testing.T) {
	src := http.Header{
		"connection":                []string{"Upgrade, X-Drop-Me"},
		"upgrade":                   []string{"websocket"},
		"x-drop-me":                 []string{"gone"},
		"x-inverting-proxy-user-id": []string{"spoof@example.com"},
		"X-Custom":                  []string{"keep-me"},
		"Origin":                    []string{"https://evil.example"},
	}
	dst := make(http.Header)

	copyWebsocketOpenHeaders(dst, src)

	if got := dst.Values(utils.HeaderUserID); len(got) != 0 {
		t.Errorf("dst %s = %v, want empty", utils.HeaderUserID, got)
	}
	if got := dst.Get("X-Drop-Me"); got != "" {
		t.Errorf("dst X-Drop-Me = %q, want empty", got)
	}
	if got := dst.Get(utils.HeaderConnection); got != "" {
		t.Errorf("dst Connection = %q, want empty", got)
	}
	if got := dst.Get(utils.HeaderUpgrade); got != "" {
		t.Errorf("dst Upgrade = %q, want empty", got)
	}
	if got := dst.Get("X-Custom"); got != "keep-me" {
		t.Errorf("dst X-Custom = %q, want %q", got, "keep-me")
	}
	if got := dst.Get(utils.HeaderOrigin); got != "" {
		t.Errorf("dst Origin = %q, want empty", got)
	}
	// Ensure src headers remain intact for websocket.Accept.
	if got := src["upgrade"]; len(got) != 1 || got[0] != "websocket" {
		t.Errorf("src[\"upgrade\"] = %v, want [websocket]", got)
	}
}

// serveShimRequests stands in for the agent and captures each /data request.
// Leave /poll pending to exercise cancellation when the client disconnects.
func serveShimRequests(ctx context.Context, t *testing.T, p *proxy, data chan<- []byte) {
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-p.requestIDs:
			p.Lock()
			pending := p.requests[id]
			p.Unlock()
			if pending == nil {
				continue
			}
			var body string
			switch pending.req.URL.Path {
			case "/shim/open":
				body = `{"id":"session","v":1,"s":"chat"}`
			case "/shim/poll":
				continue
			case "/shim/data":
				b, err := io.ReadAll(pending.req.Body)
				if err != nil {
					t.Error(err)
					return
				}
				select {
				case data <- b:
				case <-ctx.Done():
					return
				}
			case "/shim/close":
			default:
				t.Errorf("unexpected request: %s", pending.req.URL.Path)
			}
			select {
			case pending.respChan <- &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}:
			case <-ctx.Done():
				return
			}
		}
	}
}

func TestWebsocketClientMessages(t *testing.T) {
	oldPath, oldSize, oldLimit := shimPath, bufSize, setReadLimit
	shimPath, bufSize, setReadLimit = "/shim", 4096, 16384
	defer func() { shimPath, bufSize, setReadLimit = oldPath, oldSize, oldLimit }()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	p := newProxy()
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		// Simulate a client that sends more than one Connection token.
		r.Header.Set("Connection", "keep-alive, Upgrade")
		p.ServeHTTP(w, r)
	}))
	defer server.Close()

	data := make(chan []byte)
	go serveShimRequests(ctx, t, p, data)

	conn, _, err := websocket.Dial(ctx, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	for _, tc := range []struct {
		kind    websocket.MessageType
		payload []byte
	}{
		{websocket.MessageText, []byte(strings.Repeat("x", 4095) + "€" + strings.Repeat("y", 6000))},
		{websocket.MessageBinary, bytes.Repeat([]byte{0, 255}, 8192)},
		{websocket.MessageText, nil},
		{websocket.MessageBinary, nil},
	} {
		// Split the text across WebSocket frames inside a UTF-8 sequence.
		if tc.kind == websocket.MessageText && len(tc.payload) > bufSize {
			w, err := conn.Writer(ctx, tc.kind)
			if err != nil {
				t.Fatal(err)
			}
			for _, part := range [][]byte{tc.payload[:bufSize], tc.payload[bufSize:]} {
				if _, err := w.Write(part); err != nil {
					t.Fatal(err)
				}
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
		} else if err := conn.Write(ctx, tc.kind, tc.payload); err != nil {
			t.Fatal(err)
		}
		select {
		case b := <-data:
			var msgs []sessionMessage
			if err := json.Unmarshal(b, &msgs); err != nil {
				t.Fatal(err)
			}
			if len(msgs) != 1 {
				t.Errorf("%v (%d bytes): got %d shim messages, want 1", tc.kind, len(tc.payload), len(msgs))
				continue
			}
			m := msgs[0]
			if m.ID != "session" || m.Version != 1 || m.Subprotocol != "chat" {
				t.Error("session metadata changed")
			}
			got, kind, err := parseServerMessage(m.Message)
			if err != nil || kind != tc.kind || !bytes.Equal(got, tc.payload) {
				t.Errorf("%v (%d bytes): got %v (%d bytes), err = %v", tc.kind, len(tc.payload), kind, len(got), err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	// A message over the read limit must not forward even its first chunk.
	if err := conn.Write(ctx, websocket.MessageBinary, make([]byte, setReadLimit+1)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-data:
		t.Error("forwarded a partial message after exceeding the read limit")
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestIsWebsocketUpgrade(t *testing.T) {
	for _, tc := range []struct {
		connection, upgrade []string
		want                bool
	}{
		{[]string{"Upgrade"}, []string{"websocket"}, true},
		{[]string{"keep-alive, Upgrade"}, []string{"WebSocket"}, true},
		{[]string{"keep-alive", "uPgRaDe"}, []string{"h2c", "websocket"}, true},
		{[]string{"Upgrade, keep-alive"}, []string{"h2c,\twebsocket"}, true},
		{[]string{"X-Upgrade"}, []string{"websocket"}, false},
		{[]string{"Upgrade"}, []string{"websocket-other"}, false},
		{nil, []string{"websocket"}, false},
		{[]string{"Upgrade"}, nil, false},
	} {
		h := http.Header{"Connection": tc.connection, "Upgrade": tc.upgrade}
		if got := isWebsocketUpgrade(h); got != tc.want {
			t.Errorf("isWebsocketUpgrade(%v) = %v, want %v", h, got, tc.want)
		}
	}
}
