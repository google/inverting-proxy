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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
