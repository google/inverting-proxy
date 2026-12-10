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

package websockets

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/gorilla/websocket"

	"github.com/google/inverting-proxy/agent/metrics"
	"github.com/google/inverting-proxy/agent/utils"
)

func TestInjectWebsocketMessageHeaderPrecedence(t *testing.T) {
	tests := []struct {
		name            string
		payload         string
		injectionPath   []string
		injectionValues map[string]string
		wantHeaders     map[string]any
		wantErr         bool
	}{
		{
			name:          "overwrites_user_id_case_variants_and_unicode_escape",
			payload:       `{"resource":{"headers":{"x-inverting-proxy-user-id":"old1","X-Inverting-Proxy-User-ID":"old2","\u0058-Inverting-Proxy-User-Id":"old3","X-Custom":"keep"}}}`,
			injectionPath: []string{"resource", "headers"},
			injectionValues: map[string]string{
				http.CanonicalHeaderKey(utils.HeaderUserID): "alice@example.com",
			},
			wantHeaders: map[string]any{
				http.CanonicalHeaderKey(utils.HeaderUserID): "alice@example.com",
				"X-Custom": "keep",
			},
		},
		{
			name:            "strips_proxy_reserved_headers_when_injection_values_empty",
			payload:         `{"resource":{"headers":{"x-inverting-proxy-user-id":"client@example.com","X-Inverting-Proxy-Backend-ID":"backend-1","X-Custom":"keep"}}}`,
			injectionPath:   []string{"resource", "headers"},
			injectionValues: nil,
			wantHeaders: map[string]any{
				"X-Custom": "keep",
			},
		},
		{
			name:          "overwrites_authorization_and_cookie_when_present",
			payload:       `{"resource":{"headers":{"authorization":"Bearer old","Authorization":"Bearer old2","cookie":"a=1","X-Custom":"keep"}}}`,
			injectionPath: []string{"resource", "headers"},
			injectionValues: map[string]string{
				"Authorization": "Bearer proxy-token",
				"Cookie":        "session=trusted",
			},
			wantHeaders: map[string]any{
				"Authorization": "Bearer proxy-token",
				"Cookie":        "session=trusted",
				"X-Custom":      "keep",
			},
		},
		{
			name:          "preserves_inner_authorization_when_absent_from_injection_values",
			payload:       `{"resource":{"headers":{"Authorization":"Basic backend-creds"}}}`,
			injectionPath: []string{"resource", "headers"},
			injectionValues: map[string]string{
				http.CanonicalHeaderKey(utils.HeaderUserID): "alice@example.com",
			},
			wantHeaders: map[string]any{
				"Authorization": "Basic backend-creds",
				http.CanonicalHeaderKey(utils.HeaderUserID): "alice@example.com",
			},
		},
		{
			name:          "preserves_non_security_headers_across_ascii_case_variants",
			payload:       `{"resource":{"headers":{"content-type":"application/json","Content-Length":"42","Accept":"application/xml"}}}`,
			injectionPath: []string{"resource", "headers"},
			injectionValues: map[string]string{
				"Content-Type":   "text/plain;charset=UTF-8",
				"content-length": "999",
				"accept":         "*/*",
				"X-New-Header":   "added",
			},
			wantHeaders: map[string]any{
				"content-type":   "application/json",
				"Content-Length": "42",
				"Accept":         "application/xml",
				"X-New-Header":   "added",
			},
		},
		{
			name:          "does_not_fold_non_ascii_unicode_characters",
			payload:       `{"resource":{"headers":{"\u212a-Key":"kelvin","authori\u017fation":"long-s"}}}`,
			injectionPath: []string{"resource", "headers"},
			injectionValues: map[string]string{
				"K-Key":         "ascii-k",
				"Authorization": "Bearer real",
			},
			wantHeaders: map[string]any{
				"\u212a-Key":         "kelvin",
				"authori\u017fation": "long-s",
				"K-Key":              "ascii-k",
				"Authorization":      "Bearer real",
			},
		},
		{
			name:          "deduplicates_injection_values_preferring_canonical_key",
			payload:       `{"resource":{"headers":{}}}`,
			injectionPath: []string{"resource", "headers"},
			injectionValues: map[string]string{
				"x-inverting-proxy-user-id":                 "lower@example.com",
				http.CanonicalHeaderKey(utils.HeaderUserID): "canonical@example.com",
				"X-Inverting-Proxy-User-ID":                 "upper@example.com",
			},
			wantHeaders: map[string]any{
				http.CanonicalHeaderKey(utils.HeaderUserID): "canonical@example.com",
			},
		},
		{
			name:            "rejects_root_null_json_without_panicking",
			payload:         `null`,
			injectionPath:   nil,
			injectionValues: map[string]string{"X-Test": "v"},
			wantErr:         true,
		},
		{
			name:            "rejects_nested_null_headers_object",
			payload:         `{"resource":{"headers":null}}`,
			injectionPath:   []string{"resource", "headers"},
			injectionValues: map[string]string{"X-Test": "v"},
			wantErr:         true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			origBytes := []byte(tc.payload)
			origCopy := append([]byte(nil), origBytes...)
			in := &message{Type: websocket.TextMessage, Data: origBytes}

			got, err := injectWebsocketMessage(in, tc.injectionPath, tc.injectionValues)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("injectWebsocketMessage() error = nil, want non-nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("injectWebsocketMessage() returned unexpected error: %v", err)
			}
			if !bytes.Equal(in.Data, origCopy) {
				t.Errorf("input message Data was mutated: got %q, want %q", in.Data, origCopy)
			}

			var decoded map[string]any
			if err := json.Unmarshal(got.Data, &decoded); err != nil {
				t.Fatalf("json.Unmarshal(%q) failed: %v", got.Data, err)
			}
			resource, ok := decoded["resource"].(map[string]any)
			if !ok {
				t.Fatalf("decoded payload missing resource object: %q", got.Data)
			}
			gotHeaders, ok := resource["headers"].(map[string]any)
			if !ok {
				t.Fatalf("decoded payload missing resource.headers object: %q", got.Data)
			}
			if diff := cmp.Diff(tc.wantHeaders, gotHeaders); diff != "" {
				t.Errorf("resource.headers mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestInjectWebsocketMessageNoOpPreservesBytes(t *testing.T) {
	raw := []byte(`{"resource":{"headers":{"Content-Type":"application/json"}},"id":9007199254740993}`)
	in := &message{Type: websocket.TextMessage, Data: raw}
	got, err := injectWebsocketMessage(in, []string{"resource", "headers"}, nil)
	if err != nil {
		t.Fatalf("injectWebsocketMessage() failed: %v", err)
	}
	if !bytes.Equal(got.Data, raw) {
		t.Errorf("injectWebsocketMessage() changed bytes on no-op: got %q, want %q", got.Data, raw)
	}
}

func TestShimWebsocketInjectionEndToEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	received := make(chan []byte, 4)
	upgrader := websocket.Upgrader{}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			received <- data
		}
	}))
	t.Cleanup(backend.Close)

	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatalf("url.Parse(%q) failed: %v", backend.URL, err)
	}

	const testShimPath = "/websocket-shim"
	proxyHandler, err := Proxy(
		ctx,
		http.NotFoundHandler(),
		backendURL.Host,
		testShimPath,
		false,
		true,
		func(h http.Handler, m *metrics.MetricHandler) http.Handler { return h },
		nil,
		30*time.Second,
	)
	if err != nil {
		t.Fatalf("Proxy() failed: %v", err)
	}
	proxyServer := httptest.NewServer(proxyHandler)
	t.Cleanup(proxyServer.Close)

	openResp, err := proxyServer.Client().Post(proxyServer.URL+path.Join(testShimPath, "open"), "", strings.NewReader(backend.URL))
	if err != nil {
		t.Fatalf("POST /open failed: %v", err)
	}
	openBody, err := io.ReadAll(openResp.Body)
	openResp.Body.Close()
	if err != nil || openResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /open status=%d err=%v body=%q", openResp.StatusCode, err, openBody)
	}
	var opened sessionMessage
	if err := json.Unmarshal(openBody, &opened); err != nil {
		t.Fatalf("json.Unmarshal(/open) failed: %v", err)
	}

	postData := func(t *testing.T, payload string, userHeader string, includeUserHeader bool) map[string]any {
		t.Helper()
		bodyBytes, err := json.Marshal([]*sessionMessage{{ID: opened.ID, Message: payload}})
		if err != nil {
			t.Fatalf("json.Marshal() failed: %v", err)
		}
		req, err := http.NewRequest(http.MethodPost, proxyServer.URL+path.Join(testShimPath, "data"), bytes.NewReader(bodyBytes))
		if err != nil {
			t.Fatalf("http.NewRequest() failed: %v", err)
		}
		// Mirror browser WebSocketShim XHR outer transport headers.
		req.Header.Set("Content-Type", "text/plain;charset=UTF-8")
		if includeUserHeader {
			req.Header.Set(utils.HeaderUserID, userHeader)
		}
		resp, err := proxyServer.Client().Do(req)
		if err != nil {
			t.Fatalf("POST /data failed: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST /data status = %d, want %d", resp.StatusCode, http.StatusOK)
		}
		select {
		case raw := <-received:
			var decoded map[string]any
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("json.Unmarshal(%q) failed: %v", raw, err)
			}
			resource, ok := decoded["resource"].(map[string]any)
			if !ok {
				t.Fatalf("missing resource object in %q", raw)
			}
			headers, ok := resource["headers"].(map[string]any)
			if !ok {
				t.Fatalf("missing resource.headers object in %q", raw)
			}
			return headers
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for backend websocket frame")
			return nil
		}
	}

	t.Run("overwrites_user_id_while_preserving_inner_content_type_and_length", func(t *testing.T) {
		payload := `{"resource":{"headers":{"x-inverting-proxy-user-id":"other@example.com","Content-Type":"application/json","Content-Length":"42","X-Custom":"keep"}}}`
		gotHeaders := postData(t, payload, "alice@example.com", true)

		wantCanonical := http.CanonicalHeaderKey(utils.HeaderUserID)
		if got := gotHeaders[wantCanonical]; got != "alice@example.com" {
			t.Errorf("headers[%q] = %v, want %q", wantCanonical, got, "alice@example.com")
		}
		if _, exists := gotHeaders["x-inverting-proxy-user-id"]; exists {
			t.Errorf("lowercase user ID header unexpectedly survived: %v", gotHeaders)
		}
		if got := gotHeaders["Content-Type"]; got != "application/json" {
			t.Errorf("headers[Content-Type] = %v, want %q (outer XHR header must not clobber inner Content-Type)", got, "application/json")
		}
		if got := gotHeaders["Content-Length"]; got != "42" {
			t.Errorf("headers[Content-Length] = %v, want %q (outer batch length must not clobber inner Content-Length)", got, "42")
		}
		if got := gotHeaders["X-Custom"]; got != "keep" {
			t.Errorf("headers[X-Custom] = %v, want %q", got, "keep")
		}
	})

	t.Run("strips_user_id_when_absent_from_http_request", func(t *testing.T) {
		payload := `{"resource":{"headers":{"x-inverting-proxy-user-id":"other@example.com","X-Inverting-Proxy-User-ID":"other2@example.com","Content-Type":"application/json"}}}`
		gotHeaders := postData(t, payload, "", false)

		for k := range gotHeaders {
			if asciiLower(k) == asciiLower(utils.HeaderUserID) {
				t.Errorf("unexpected surviving user ID header key %q = %v", k, gotHeaders[k])
			}
		}
		if got := gotHeaders["Content-Type"]; got != "application/json" {
			t.Errorf("headers[Content-Type] = %v, want %q", got, "application/json")
		}
	})

	closeBytes, err := json.Marshal(&sessionMessage{ID: opened.ID})
	if err != nil {
		t.Fatalf("json.Marshal(close) failed: %v", err)
	}
	closeResp, err := proxyServer.Client().Post(proxyServer.URL+path.Join(testShimPath, "close"), "application/json", bytes.NewReader(closeBytes))
	if err != nil {
		t.Fatalf("POST /close failed: %v", err)
	}
	closeResp.Body.Close()
	if closeResp.StatusCode != http.StatusOK {
		t.Errorf("POST /close status = %d, want %d", closeResp.StatusCode, http.StatusOK)
	}
}
