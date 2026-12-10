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
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/google/inverting-proxy/agent/sessions"
	"github.com/google/inverting-proxy/agent/utils"
)

type wsOwnerMessage struct {
	ID      string `json:"id,omitempty"`
	Message any    `json:"msg,omitempty"`
}

type wsOwnerResponse struct {
	statusCode int
	body       string
}

var wsOwnerHexIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

func wsOwnerEncodeJWT(headerJSON, payloadJSON, sigRaw string) string {
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(headerJSON)) + "." +
		enc.EncodeToString([]byte(payloadJSON)) + "." +
		enc.EncodeToString([]byte(sigRaw))
}

func wsOwnerSaveAgentGlobals(t *testing.T) {
	t.Helper()
	origProxy := *proxy
	origForwardUserID := *forwardUserID
	origInjectBanner := *injectBanner
	origBannerHeight := *bannerHeight
	origFavIconURL := *favIconURL
	origShimTimeout := *websocketShimTimeout
	origEnableWSInjection := *enableWebsocketsInjection
	origRewriteWSHost := *rewriteWebsocketHost
	origStripCreds := *stripCredentials
	origSessionLRU := sessionLRU
	origMetricHandler := metricHandler
	t.Cleanup(func() {
		*proxy = origProxy
		*forwardUserID = origForwardUserID
		*injectBanner = origInjectBanner
		*bannerHeight = origBannerHeight
		*favIconURL = origFavIconURL
		*websocketShimTimeout = origShimTimeout
		*enableWebsocketsInjection = origEnableWSInjection
		*rewriteWebsocketHost = origRewriteWSHost
		*stripCredentials = origStripCreds
		sessionLRU = origSessionLRU
		metricHandler = origMetricHandler
	})
}

func wsOwnerStartEchoBackend(t *testing.T) (*httptest.Server, *url.URL) {
	t.Helper()
	var (
		mu     sync.Mutex
		closed bool
		conns  []*websocket.Conn
		wg     sync.WaitGroup
	)
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if closed {
			mu.Unlock()
			return
		}
		wg.Add(1)
		mu.Unlock()
		defer wg.Done()

		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		mu.Lock()
		if closed {
			mu.Unlock()
			conn.Close()
			return
		}
		conns = append(conns, conn)
		mu.Unlock()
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
	t.Cleanup(func() {
		mu.Lock()
		closed = true
		active := make([]*websocket.Conn, len(conns))
		copy(active, conns)
		mu.Unlock()
		for _, c := range active {
			c.Close()
		}
		srv.Close()
		wg.Wait()
	})
	parsed, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("url.Parse(%q) failed: %v", srv.URL, err)
	}
	return srv, parsed
}

func wsOwnerForwardCall(t *testing.T, handler http.Handler, fullPath, body, user string, extraHeaders http.Header) wsOwnerResponse {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, fullPath, strings.NewReader(body))
	for k, vs := range extraHeaders {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}

	respCh := make(chan wsOwnerResponse, 1)
	errCh := make(chan error, 1)
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parsed, err := http.ReadResponse(bufio.NewReader(r.Body), req)
		if err != nil {
			errCh <- err
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer parsed.Body.Close()
		respBytes, err := io.ReadAll(parsed.Body)
		if err != nil {
			errCh <- err
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		respCh <- wsOwnerResponse{statusCode: parsed.StatusCode, body: string(respBytes)}
		w.WriteHeader(http.StatusOK)
	}))
	defer proxySrv.Close()

	prevProxy := *proxy
	*proxy = proxySrv.URL + "/"
	defer func() { *proxy = prevProxy }()

	fr := &utils.ForwardedRequest{
		BackendID: "test-backend",
		RequestID: "test-req",
		User:      user,
		StartTime: time.Now(),
		Contents:  req,
	}
	if err := forwardRequest(proxySrv.Client(), handler, fr); err != nil {
		t.Fatalf("forwardRequest(%q, user=%q) failed: %v", fullPath, user, err)
	}
	select {
	case err := <-errCh:
		t.Fatalf("reading forwarded response for %q failed: %v", fullPath, err)
	case got := <-respCh:
		return got
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for forwarded response for %q", fullPath)
	}
	return wsOwnerResponse{}
}

func wsOwnerMustMarshal(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal(%+v) failed: %v", v, err)
	}
	return string(b)
}

func TestForwardRequestWebsocketOwnershipFlagsAndMiddleware(t *testing.T) {
	const shimPathPrefix = "/_proxy-ws-shim"

	tests := []struct {
		name          string
		forwardUser   bool
		enableBanner  bool
		enableSession bool
	}{
		{name: "forward_user_id_false", forwardUser: false},
		{name: "forward_user_id_true", forwardUser: true},
		{name: "banner_and_session_middleware", forwardUser: false, enableBanner: true, enableSession: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			wsOwnerSaveAgentGlobals(t)
			*forwardUserID = tc.forwardUser
			*websocketShimTimeout = 30 * time.Second
			*enableWebsocketsInjection = false
			*rewriteWebsocketHost = false
			*stripCredentials = false
			metricHandler = nil
			if tc.enableBanner {
				*injectBanner = "<div>test-banner</div>"
			} else {
				*injectBanner = ""
			}
			if tc.enableSession {
				sessionLRU = sessions.NewCache("test-session", time.Hour, 100, true)
			} else {
				sessionLRU = nil
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			backend, backendURL := wsOwnerStartEchoBackend(t)
			handler, err := hostProxy(ctx, backendURL.Host, shimPathPrefix, false, false)
			if err != nil {
				t.Fatalf("hostProxy() failed: %v", err)
			}

			const (
				owner     = "owner@example.com"
				otherUser = "otherUser@example.com"
			)

			openResp := wsOwnerForwardCall(t, handler, shimPathPrefix+"/open", backend.URL, owner, nil)
			if openResp.statusCode != http.StatusOK {
				t.Fatalf("/open status = %d, want %d (body: %q)", openResp.statusCode, http.StatusOK, openResp.body)
			}
			var opened wsOwnerMessage
			if err := json.Unmarshal([]byte(openResp.body), &opened); err != nil {
				t.Fatalf("json.Unmarshal open response %q failed: %v", openResp.body, err)
			}
			if !wsOwnerHexIDPattern.MatchString(opened.ID) {
				t.Fatalf("opened session ID = %q, want 32 lowercase hex chars", opened.ID)
			}

			if dataResp := wsOwnerForwardCall(t, handler, shimPathPrefix+"/data", wsOwnerMustMarshal(t, []wsOwnerMessage{{ID: opened.ID, Message: "secret-payload"}}), owner, nil); dataResp.statusCode != http.StatusOK {
				t.Fatalf("owner /data status = %d, want %d (body: %q)", dataResp.statusCode, http.StatusOK, dataResp.body)
			}

			// Pre-seed a client-supplied inner X-Inverting-Proxy-User-ID header claiming owner.
			// Ownership must strictly enforce request.User from context, never inner headers.
			innerHeaders := http.Header{utils.HeaderUserID: []string{owner}}
			for _, ep := range []struct {
				path string
				body string
			}{
				{path: shimPathPrefix + "/poll", body: wsOwnerMustMarshal(t, wsOwnerMessage{ID: opened.ID})},
				{path: shimPathPrefix + "/data", body: wsOwnerMustMarshal(t, []wsOwnerMessage{{ID: opened.ID, Message: "unauthorized"}})},
				{path: shimPathPrefix + "/close", body: wsOwnerMustMarshal(t, wsOwnerMessage{ID: opened.ID})},
			} {
				resp := wsOwnerForwardCall(t, handler, ep.path, ep.body, otherUser, innerHeaders)
				if resp.statusCode != http.StatusForbidden {
					t.Errorf("otherUser %s status = %d, want %d (body: %q)", ep.path, resp.statusCode, http.StatusForbidden, resp.body)
				}
			}

			// Victim can still read back only the legitimate message and close the session.
			pollResp := wsOwnerForwardCall(t, handler, shimPathPrefix+"/poll", wsOwnerMustMarshal(t, wsOwnerMessage{ID: opened.ID}), owner, nil)
			if pollResp.statusCode != http.StatusOK {
				t.Fatalf("owner /poll status = %d, want %d (body: %q)", pollResp.statusCode, http.StatusOK, pollResp.body)
			}
			var got []string
			if err := json.Unmarshal([]byte(pollResp.body), &got); err != nil {
				t.Fatalf("json.Unmarshal poll response %q failed: %v", pollResp.body, err)
			}
			if len(got) != 1 || got[0] != "secret-payload" {
				t.Errorf("owner /poll messages = %q, want [\"secret-payload\"]", got)
			}

			closeResp := wsOwnerForwardCall(t, handler, shimPathPrefix+"/close", wsOwnerMustMarshal(t, wsOwnerMessage{ID: opened.ID}), owner, nil)
			if closeResp.statusCode != http.StatusOK {
				t.Errorf("owner /close status = %d, want %d (body: %q)", closeResp.statusCode, http.StatusOK, closeResp.body)
			}
		})
	}
}

func TestForwardRequestWebsocketOwnershipJWTRotation(t *testing.T) {
	wsOwnerSaveAgentGlobals(t)
	*forwardUserID = false
	*websocketShimTimeout = 30 * time.Second
	*injectBanner = ""
	sessionLRU = nil
	metricHandler = nil

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	backend, backendURL := wsOwnerStartEchoBackend(t)
	const shimPathPrefix = "/_proxy-ws-shim"
	handler, err := hostProxy(ctx, backendURL.Host, shimPathPrefix, false, false)
	if err != nil {
		t.Fatalf("hostProxy() failed: %v", err)
	}

	jwtOpen := wsOwnerEncodeJWT(`{"alg":"RS256","typ":"JWT","kid":"k1"}`, `{"sub":"accounts.example.com:42","groups":["a"]}`, "sig-open")
	jwtData := wsOwnerEncodeJWT(`{"alg":"RS256","typ":"JWT","kid":"k2"}`, `{"sub":"accounts.example.com:42","groups":["a","b"],"ip":"198.51.100.1"}`, "sig-data")
	jwtPoll := wsOwnerEncodeJWT(`{"alg":"RS256","typ":"JWT","kid":"k3"}`, `{"sub":"accounts.example.com:42"}`, "sig-poll")
	jwtClose := wsOwnerEncodeJWT(`{"alg":"RS256","typ":"JWT","kid":"k4"}`, `{"sub":"accounts.example.com:42"}`, "sig-close")
	jwtOther := wsOwnerEncodeJWT(`{"alg":"RS256","typ":"JWT","kid":"k1"}`, `{"sub":"accounts.example.com:99"}`, "sig-other")

	openResp := wsOwnerForwardCall(t, handler, shimPathPrefix+"/open", backend.URL, jwtOpen, nil)
	if openResp.statusCode != http.StatusOK {
		t.Fatalf("/open status = %d, want %d (body: %q)", openResp.statusCode, http.StatusOK, openResp.body)
	}
	var opened wsOwnerMessage
	if err := json.Unmarshal([]byte(openResp.body), &opened); err != nil {
		t.Fatalf("json.Unmarshal open response %q failed: %v", openResp.body, err)
	}

	if resp := wsOwnerForwardCall(t, handler, shimPathPrefix+"/poll", wsOwnerMustMarshal(t, wsOwnerMessage{ID: opened.ID}), jwtOther, nil); resp.statusCode != http.StatusForbidden {
		t.Errorf("other-sub /poll status = %d, want %d (body: %q)", resp.statusCode, http.StatusForbidden, resp.body)
	}
	if resp := wsOwnerForwardCall(t, handler, shimPathPrefix+"/data", wsOwnerMustMarshal(t, []wsOwnerMessage{{ID: opened.ID, Message: "jwt-ok"}}), jwtData, nil); resp.statusCode != http.StatusOK {
		t.Fatalf("rotated-jwt /data status = %d, want %d (body: %q)", resp.statusCode, http.StatusOK, resp.body)
	}
	pollResp := wsOwnerForwardCall(t, handler, shimPathPrefix+"/poll", wsOwnerMustMarshal(t, wsOwnerMessage{ID: opened.ID}), jwtPoll, nil)
	if pollResp.statusCode != http.StatusOK {
		t.Fatalf("rotated-jwt /poll status = %d, want %d (body: %q)", pollResp.statusCode, http.StatusOK, pollResp.body)
	}
	var got []string
	if err := json.Unmarshal([]byte(pollResp.body), &got); err != nil {
		t.Fatalf("json.Unmarshal poll response %q failed: %v", pollResp.body, err)
	}
	if len(got) != 1 || got[0] != "jwt-ok" {
		t.Errorf("rotated-jwt /poll messages = %q, want [\"jwt-ok\"]", got)
	}
	if resp := wsOwnerForwardCall(t, handler, shimPathPrefix+"/close", wsOwnerMustMarshal(t, wsOwnerMessage{ID: opened.ID}), jwtClose, nil); resp.statusCode != http.StatusOK {
		t.Errorf("rotated-jwt /close status = %d, want %d (body: %q)", resp.statusCode, http.StatusOK, resp.body)
	}
}

func TestForwardRequestWebsocketOwnershipEmptyUser(t *testing.T) {
	wsOwnerSaveAgentGlobals(t)
	*forwardUserID = false
	*websocketShimTimeout = 30 * time.Second
	*injectBanner = ""
	sessionLRU = nil
	metricHandler = nil

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	backend, backendURL := wsOwnerStartEchoBackend(t)
	const shimPathPrefix = "/_proxy-ws-shim"
	handler, err := hostProxy(ctx, backendURL.Host, shimPathPrefix, false, false)
	if err != nil {
		t.Fatalf("hostProxy() failed: %v", err)
	}

	openResp := wsOwnerForwardCall(t, handler, shimPathPrefix+"/open", backend.URL, "", nil)
	if openResp.statusCode != http.StatusOK {
		t.Fatalf("empty-user /open status = %d, want %d (body: %q)", openResp.statusCode, http.StatusOK, openResp.body)
	}
	var opened wsOwnerMessage
	if err := json.Unmarshal([]byte(openResp.body), &opened); err != nil {
		t.Fatalf("json.Unmarshal open response %q failed: %v", openResp.body, err)
	}

	// An authenticated caller cannot touch a session opened in empty-user mode.
	if resp := wsOwnerForwardCall(t, handler, shimPathPrefix+"/poll", wsOwnerMustMarshal(t, wsOwnerMessage{ID: opened.ID}), "alice@example.com", nil); resp.statusCode != http.StatusForbidden {
		t.Errorf("auth /poll on empty-user session status = %d, want %d (body: %q)", resp.statusCode, http.StatusForbidden, resp.body)
	}

	// Standalone empty user can send, poll, and close normally.
	if resp := wsOwnerForwardCall(t, handler, shimPathPrefix+"/data", wsOwnerMustMarshal(t, []wsOwnerMessage{{ID: opened.ID, Message: "standalone-msg"}}), "", nil); resp.statusCode != http.StatusOK {
		t.Fatalf("empty-user /data status = %d, want %d (body: %q)", resp.statusCode, http.StatusOK, resp.body)
	}
	pollResp := wsOwnerForwardCall(t, handler, shimPathPrefix+"/poll", wsOwnerMustMarshal(t, wsOwnerMessage{ID: opened.ID}), "", nil)
	if pollResp.statusCode != http.StatusOK {
		t.Fatalf("empty-user /poll status = %d, want %d (body: %q)", pollResp.statusCode, http.StatusOK, pollResp.body)
	}
	var got []string
	if err := json.Unmarshal([]byte(pollResp.body), &got); err != nil {
		t.Fatalf("json.Unmarshal poll response %q failed: %v", pollResp.body, err)
	}
	if len(got) != 1 || got[0] != "standalone-msg" {
		t.Errorf("empty-user /poll messages = %q, want [\"standalone-msg\"]", got)
	}
	if resp := wsOwnerForwardCall(t, handler, shimPathPrefix+"/close", wsOwnerMustMarshal(t, wsOwnerMessage{ID: opened.ID}), "", nil); resp.statusCode != http.StatusOK {
		t.Errorf("empty-user /close status = %d, want %d (body: %q)", resp.statusCode, http.StatusOK, resp.body)
	}
}
