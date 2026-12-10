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
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/inverting-proxy/agent/utils"
)

func saveAndRestoreAgentFlags(t *testing.T) {
	t.Helper()
	origProxy := *proxy
	origForwardUserID := *forwardUserID
	origStripCredentials := *stripCredentials
	origDebug := *debug
	t.Cleanup(func() {
		*proxy = origProxy
		*forwardUserID = origForwardUserID
		*stripCredentials = origStripCredentials
		*debug = origDebug
	})
}

func TestForwardRequestUserIDHeader(t *testing.T) {
	saveAndRestoreAgentFlags(t)

	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Errorf("draining forwarded response body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(proxyServer.Close)
	*proxy = proxyServer.URL + "/"
	*debug = false

	tests := []struct {
		name             string
		rawRequest       string
		requestUser      string
		forwardUserID    bool
		stripCredentials bool
		wantUserIDValues []string
		wantUserIDKey    bool
		wantAuthHeader   string
		wantCustomHeader string
		wantConnValues   []string
		wantUpgrade      string
		wantHopHeader    string
	}{
		{
			name: "forward_enabled_sets_user_id_when_absent",
			rawRequest: "GET /test HTTP/1.1\r\n" +
				"Host: example.com\r\n" +
				"X-Custom: keep-me\r\n" +
				"Authorization: Bearer tok\r\n" +
				"\r\n",
			requestUser:      "alice@example.com",
			forwardUserID:    true,
			wantUserIDValues: []string{"alice@example.com"},
			wantUserIDKey:    true,
			wantAuthHeader:   "Bearer tok",
			wantCustomHeader: "keep-me",
		},
		{
			name: "forward_enabled_overwrites_single_client_header",
			rawRequest: "GET /test HTTP/1.1\r\n" +
				"Host: example.com\r\n" +
				"X-Inverting-Proxy-User-ID: client@example.com\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n",
			requestUser:      "alice@example.com",
			forwardUserID:    true,
			wantUserIDValues: []string{"alice@example.com"},
			wantUserIDKey:    true,
			wantCustomHeader: "keep-me",
		},
		{
			name: "forward_enabled_overwrites_multiple_case_variant_headers",
			rawRequest: "GET /test HTTP/1.1\r\n" +
				"Host: example.com\r\n" +
				"x-inverting-proxy-user-id: client1@example.com\r\n" +
				"X-INVERTING-PROXY-USER-ID: client2@example.com\r\n" +
				"X-Inverting-Proxy-User-ID: spoof3@example.com\r\n" +
				"X-Inverting-Proxy-User-Id: spoof4@example.com\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n",
			requestUser:      "alice@example.com",
			forwardUserID:    true,
			wantUserIDValues: []string{"alice@example.com"},
			wantUserIDKey:    true,
			wantCustomHeader: "keep-me",
		},
		{
			name: "forward_enabled_with_empty_user_replaces_client_header",
			rawRequest: "GET /test HTTP/1.1\r\n" +
				"Host: example.com\r\n" +
				"X-Inverting-Proxy-User-ID: client@example.com\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n",
			requestUser:      "",
			forwardUserID:    true,
			wantUserIDValues: []string{""},
			wantUserIDKey:    true,
			wantCustomHeader: "keep-me",
		},
		{
			name: "forward_disabled_strips_client_header",
			rawRequest: "GET /test HTTP/1.1\r\n" +
				"Host: example.com\r\n" +
				"X-Inverting-Proxy-User-ID: client@example.com\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n",
			requestUser:      "alice@example.com",
			forwardUserID:    false,
			wantUserIDKey:    false,
			wantCustomHeader: "keep-me",
		},
		{
			name: "forward_disabled_strips_multiple_case_variant_headers",
			rawRequest: "GET /test HTTP/1.1\r\n" +
				"Host: example.com\r\n" +
				"x-inverting-proxy-user-id: client1@example.com\r\n" +
				"X-INVERTING-PROXY-USER-ID: client2@example.com\r\n" +
				"X-Inverting-Proxy-User-ID: spoof3@example.com\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n",
			requestUser:      "alice@example.com",
			forwardUserID:    false,
			wantUserIDKey:    false,
			wantCustomHeader: "keep-me",
		},
		{
			name: "forward_enabled_and_strip_credentials",
			rawRequest: "GET /test HTTP/1.1\r\n" +
				"Host: example.com\r\n" +
				"Authorization: Bearer secret\r\n" +
				"X-Inverting-Proxy-User-ID: client@example.com\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n",
			requestUser:      "alice@example.com",
			forwardUserID:    true,
			stripCredentials: true,
			wantUserIDValues: []string{"alice@example.com"},
			wantUserIDKey:    true,
			wantAuthHeader:   "",
			wantCustomHeader: "keep-me",
		},
		{
			name: "forward_disabled_and_strip_credentials",
			rawRequest: "GET /test HTTP/1.1\r\n" +
				"Host: example.com\r\n" +
				"Authorization: Bearer secret\r\n" +
				"X-Inverting-Proxy-User-ID: client@example.com\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n",
			requestUser:      "alice@example.com",
			forwardUserID:    false,
			stripCredentials: true,
			wantUserIDKey:    false,
			wantAuthHeader:   "",
			wantCustomHeader: "keep-me",
		},
		{
			name: "chunked_trailer_cleared_when_forward_enabled",
			rawRequest: "POST /test HTTP/1.1\r\n" +
				"Host: example.com\r\n" +
				"Transfer-Encoding: chunked\r\n" +
				"Trailer: X-Inverting-Proxy-User-ID, X-Safe-Trailer\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n" +
				"0\r\n" +
				"\r\n",
			requestUser:      "alice@example.com",
			forwardUserID:    true,
			wantUserIDValues: []string{"alice@example.com"},
			wantUserIDKey:    true,
			wantCustomHeader: "keep-me",
		},
		{
			name: "chunked_trailer_cleared_when_forward_disabled",
			rawRequest: "POST /test HTTP/1.1\r\n" +
				"Host: example.com\r\n" +
				"Transfer-Encoding: chunked\r\n" +
				"Trailer: x-inverting-proxy-user-id, X-Safe-Trailer\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n" +
				"0\r\n" +
				"\r\n",
			requestUser:      "alice@example.com",
			forwardUserID:    false,
			wantUserIDKey:    false,
			wantCustomHeader: "keep-me",
		},
		{
			name: "connection_strips_nominated_hop_by_hop_headers",
			rawRequest: "GET /test HTTP/1.1\r\n" +
				"Host: example.com\r\n" +
				"Connection: keep-alive, X-Inverting-Proxy-User-ID, X-Hop-Header\r\n" +
				"X-Hop-Header: drop-me\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n",
			requestUser:      "alice@example.com",
			forwardUserID:    true,
			wantUserIDValues: []string{"alice@example.com"},
			wantUserIDKey:    true,
			wantCustomHeader: "keep-me",
		},
		{
			name: "connection_self_reference_strips_user_id_token",
			rawRequest: "GET /test HTTP/1.1\r\n" +
				"Host: example.com\r\n" +
				"Connection: Connection, X-Inverting-Proxy-User-ID, X-Hop-Header\r\n" +
				"X-Hop-Header: drop-me\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n",
			requestUser:      "alice@example.com",
			forwardUserID:    true,
			wantUserIDValues: []string{"alice@example.com"},
			wantUserIDKey:    true,
			wantCustomHeader: "keep-me",
		},
		{
			name: "connection_upgrade_without_upgrade_header_is_cleared",
			rawRequest: "GET /test HTTP/1.1\r\n" +
				"Host: example.com\r\n" +
				"Connection: Upgrade, X-Inverting-Proxy-User-ID\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n",
			requestUser:      "alice@example.com",
			forwardUserID:    true,
			wantUserIDValues: []string{"alice@example.com"},
			wantUserIDKey:    true,
			wantCustomHeader: "keep-me",
		},
		{
			name: "connection_upgrade_with_empty_upgrade_header_is_cleared",
			rawRequest: "GET /test HTTP/1.1\r\n" +
				"Host: example.com\r\n" +
				"Connection: Upgrade, X-Inverting-Proxy-User-ID\r\n" +
				"Upgrade: \r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n",
			requestUser:      "alice@example.com",
			forwardUserID:    true,
			wantUserIDValues: []string{"alice@example.com"},
			wantUserIDKey:    true,
			wantCustomHeader: "keep-me",
		},
		{
			name: "connection_upgrade_with_websocket_preserves_upgrade_and_user_id",
			rawRequest: "GET /ws HTTP/1.1\r\n" +
				"Host: example.com\r\n" +
				"Connection:  Upgrade , X-Inverting-Proxy-User-ID , X-Hop-Header\r\n" +
				"Upgrade: websocket\r\n" +
				"X-Hop-Header: drop-me\r\n" +
				"X-Inverting-Proxy-User-ID: client@example.com\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n",
			requestUser:      "alice@example.com",
			forwardUserID:    true,
			wantUserIDValues: []string{"alice@example.com"},
			wantUserIDKey:    true,
			wantCustomHeader: "keep-me",
			wantConnValues:   []string{"Upgrade"},
			wantUpgrade:      "websocket",
		},
		{
			name: "upgrade_without_connection_upgrade_keeps_connection_absent",
			rawRequest: "GET /ws HTTP/1.1\r\n" +
				"Host: example.com\r\n" +
				"Upgrade: websocket\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n",
			requestUser:      "alice@example.com",
			forwardUserID:    true,
			wantUserIDValues: []string{"alice@example.com"},
			wantUserIDKey:    true,
			wantCustomHeader: "keep-me",
			wantUpgrade:      "websocket",
		},
	}

	canonicalUserIDKey := http.CanonicalHeaderKey(utils.HeaderUserID)

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			*forwardUserID = tc.forwardUserID
			*stripCredentials = tc.stripCredentials

			req, err := http.ReadRequest(bufio.NewReader(strings.NewReader(tc.rawRequest)))
			if err != nil {
				t.Fatalf("http.ReadRequest(%s) failed: %v", tc.name, err)
			}

			var capturedHeader http.Header
			var capturedTrailerNil bool
			var capturedTrailer http.Header
			backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				capturedHeader = r.Header.Clone()
				capturedTrailerNil = r.Trailer == nil
				capturedTrailer = r.Trailer.Clone()
				w.WriteHeader(http.StatusOK)
			})

			forwarded := &utils.ForwardedRequest{
				BackendID: "backend-1",
				RequestID: "req-1",
				User:      tc.requestUser,
				StartTime: time.Now(),
				Contents:  req,
			}
			if err := forwardRequest(proxyServer.Client(), backend, forwarded); err != nil {
				t.Fatalf("forwardRequest(%s) failed: %v", tc.name, err)
			}

			gotVals, gotKey := capturedHeader[canonicalUserIDKey]
			if gotKey != tc.wantUserIDKey {
				t.Errorf("forwardRequest(%s) header %q present = %v, want %v (values: %v)", tc.name, canonicalUserIDKey, gotKey, tc.wantUserIDKey, gotVals)
			}
			if diff := cmp.Diff(tc.wantUserIDValues, gotVals); diff != "" {
				t.Errorf("forwardRequest(%s) header %q mismatch (-want +got):\n%s", tc.name, canonicalUserIDKey, diff)
			}
			if got := capturedHeader.Get("Authorization"); got != tc.wantAuthHeader {
				t.Errorf("forwardRequest(%s) Authorization = %q, want %q", tc.name, got, tc.wantAuthHeader)
			}
			if got := capturedHeader.Get("X-Custom"); got != tc.wantCustomHeader {
				t.Errorf("forwardRequest(%s) X-Custom = %q, want %q", tc.name, got, tc.wantCustomHeader)
			}
			if got := capturedHeader.Get("X-Hop-Header"); got != tc.wantHopHeader {
				t.Errorf("forwardRequest(%s) X-Hop-Header = %q, want %q", tc.name, got, tc.wantHopHeader)
			}
			if diff := cmp.Diff(tc.wantConnValues, capturedHeader.Values("Connection")); diff != "" {
				t.Errorf("forwardRequest(%s) Connection header mismatch (-want +got):\n%s", tc.name, diff)
			}
			if got := capturedHeader.Get("Upgrade"); got != tc.wantUpgrade {
				t.Errorf("forwardRequest(%s) Upgrade = %q, want %q", tc.name, got, tc.wantUpgrade)
			}
			if _, ok := capturedHeader["Trailer"]; ok {
				t.Errorf("forwardRequest(%s) Trailer header = %v, want deleted", tc.name, capturedHeader["Trailer"])
			}
			if !capturedTrailerNil {
				t.Errorf("forwardRequest(%s) r.Trailer = %v, want nil", tc.name, capturedTrailer)
			}
		})
	}
}

func TestForwardRequestStripsLiteralTrailerHeader(t *testing.T) {
	saveAndRestoreAgentFlags(t)

	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Errorf("draining forwarded response body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(proxyServer.Close)
	*proxy = proxyServer.URL + "/"
	*debug = false
	*stripCredentials = false
	*forwardUserID = true

	req := &http.Request{
		Method:     http.MethodPost,
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header: http.Header{
			"Trailer": []string{"X-Inverting-Proxy-User-ID, X-Safe-Trailer"},
		},
		Trailer: http.Header{
			"X-Inverting-Proxy-User-Id": nil,
			"X-Safe-Trailer":            nil,
		},
	}
	var gotHeader http.Header
	var gotTrailer http.Header
	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Clone()
		gotTrailer = r.Trailer
		w.WriteHeader(http.StatusOK)
	})
	forwarded := &utils.ForwardedRequest{
		BackendID: "backend-1",
		RequestID: "req-lit-trailer",
		User:      "alice@example.com",
		StartTime: time.Now(),
		Contents:  req,
	}
	if err := forwardRequest(proxyServer.Client(), backend, forwarded); err != nil {
		t.Fatalf("forwardRequest(synthetic Trailer header) failed: %v", err)
	}
	if got := gotHeader.Values("Trailer"); len(got) != 0 {
		t.Errorf("forwardRequest(synthetic Trailer header) Trailer = %v, want deleted", got)
	}
	if gotTrailer != nil {
		t.Errorf("forwardRequest(synthetic Trailer header) r.Trailer = %v, want nil", gotTrailer)
	}
}

func TestProcessOneRequestUserIDHeaderEndToEnd(t *testing.T) {
	saveAndRestoreAgentFlags(t)
	*stripCredentials = false
	*debug = false

	tests := []struct {
		name             string
		rawWireRequest   string
		proxyUserHeader  string
		forwardUserID    bool
		wantUserIDValues []string
		wantUserIDKey    bool
		wantBody         string
		wantConnHeader   string
		wantUpgrade      string
	}{
		{
			name: "forward_enabled_replaces_client_headers_via_reverse_proxy",
			rawWireRequest: "GET /echo HTTP/1.1\r\n" +
				"Host: backend.local\r\n" +
				"x-inverting-proxy-user-id: client1@example.com\r\n" +
				"X-Inverting-Proxy-User-ID: client2@example.com\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n",
			proxyUserHeader:  "alice@example.com",
			forwardUserID:    true,
			wantUserIDValues: []string{"alice@example.com"},
			wantUserIDKey:    true,
		},
		{
			name: "forward_disabled_strips_client_headers_via_reverse_proxy",
			rawWireRequest: "GET /echo HTTP/1.1\r\n" +
				"Host: backend.local\r\n" +
				"X-Inverting-Proxy-User-ID: client@example.com\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n",
			proxyUserHeader: "alice@example.com",
			forwardUserID:   false,
			wantUserIDKey:   false,
		},
		{
			name: "connection_single_user_id_does_not_strip_forwarded_header",
			rawWireRequest: "GET /echo HTTP/1.1\r\n" +
				"Host: backend.local\r\n" +
				"Connection: X-Inverting-Proxy-User-ID\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n",
			proxyUserHeader:  "alice@example.com",
			forwardUserID:    true,
			wantUserIDValues: []string{"alice@example.com"},
			wantUserIDKey:    true,
		},
		{
			name: "connection_lowercase_user_id_does_not_strip_forwarded_header",
			rawWireRequest: "GET /echo HTTP/1.1\r\n" +
				"Host: backend.local\r\n" +
				"Connection: x-inverting-proxy-user-id\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n",
			proxyUserHeader:  "alice@example.com",
			forwardUserID:    true,
			wantUserIDValues: []string{"alice@example.com"},
			wantUserIDKey:    true,
		},
		{
			name: "connection_comma_joined_does_not_strip_forwarded_header",
			rawWireRequest: "GET /echo HTTP/1.1\r\n" +
				"Host: backend.local\r\n" +
				"Connection: keep-alive, X-Inverting-Proxy-User-ID, X-Hop-Header\r\n" +
				"X-Hop-Header: drop-me\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n",
			proxyUserHeader:  "alice@example.com",
			forwardUserID:    true,
			wantUserIDValues: []string{"alice@example.com"},
			wantUserIDKey:    true,
		},
		{
			name: "connection_multi_line_does_not_strip_forwarded_header",
			rawWireRequest: "GET /echo HTTP/1.1\r\n" +
				"Host: backend.local\r\n" +
				"Connection: keep-alive\r\n" +
				"Connection: X-Inverting-Proxy-User-ID\r\n" +
				"Connection: X-Hop-Header\r\n" +
				"X-Hop-Header: drop-me\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n",
			proxyUserHeader:  "alice@example.com",
			forwardUserID:    true,
			wantUserIDValues: []string{"alice@example.com"},
			wantUserIDKey:    true,
		},
		{
			name: "connection_upgrade_comma_joined_preserves_websocket_and_user_id",
			rawWireRequest: "GET /ws HTTP/1.1\r\n" +
				"Host: backend.local\r\n" +
				"Connection: Upgrade, X-Inverting-Proxy-User-ID\r\n" +
				"Upgrade: websocket\r\n" +
				"X-Inverting-Proxy-User-ID: client@example.com\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n",
			proxyUserHeader:  "alice@example.com",
			forwardUserID:    true,
			wantUserIDValues: []string{"alice@example.com"},
			wantUserIDKey:    true,
			wantConnHeader:   "Upgrade",
			wantUpgrade:      "websocket",
		},
		{
			name: "connection_upgrade_multi_line_preserves_websocket_and_user_id",
			rawWireRequest: "GET /ws HTTP/1.1\r\n" +
				"Host: backend.local\r\n" +
				"Connection: upgrade\r\n" +
				"Connection: x-inverting-proxy-user-id\r\n" +
				"Upgrade: websocket\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n",
			proxyUserHeader:  "alice@example.com",
			forwardUserID:    true,
			wantUserIDValues: []string{"alice@example.com"},
			wantUserIDKey:    true,
			wantConnHeader:   "Upgrade",
			wantUpgrade:      "websocket",
		},
		{
			name: "connection_upgrade_forward_disabled_strips_client-supplied_user_id",
			rawWireRequest: "GET /ws HTTP/1.1\r\n" +
				"Host: backend.local\r\n" +
				"Connection: Upgrade, X-Inverting-Proxy-User-ID\r\n" +
				"Upgrade: websocket\r\n" +
				"X-Inverting-Proxy-User-ID: client@example.com\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n",
			proxyUserHeader: "alice@example.com",
			forwardUserID:   false,
			wantUserIDKey:   false,
			wantConnHeader:  "Upgrade",
			wantUpgrade:     "websocket",
		},
		{
			name: "chunked_declared_trailer_cleared_over_tcp_forward_enabled",
			rawWireRequest: "POST /echo HTTP/1.1\r\n" +
				"Host: backend.local\r\n" +
				"Transfer-Encoding: chunked\r\n" +
				"Trailer: X-Inverting-Proxy-User-ID, X-Safe-Trailer\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n" +
				"5\r\n" +
				"hello\r\n" +
				"0\r\n" +
				"X-Inverting-Proxy-User-ID: trailer-client@example.com\r\n" +
				"X-Safe-Trailer: safe-value\r\n" +
				"\r\n",
			proxyUserHeader:  "alice@example.com",
			forwardUserID:    true,
			wantUserIDValues: []string{"alice@example.com"},
			wantUserIDKey:    true,
			wantBody:         "hello",
		},
		{
			name: "chunked_declared_trailer_cleared_over_tcp_forward_disabled",
			rawWireRequest: "POST /echo HTTP/1.1\r\n" +
				"Host: backend.local\r\n" +
				"Transfer-Encoding: chunked\r\n" +
				"Trailer: X-Inverting-Proxy-User-ID, X-Safe-Trailer\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n" +
				"5\r\n" +
				"hello\r\n" +
				"0\r\n" +
				"X-Inverting-Proxy-User-ID: trailer-client@example.com\r\n" +
				"X-Safe-Trailer: safe-value\r\n" +
				"\r\n",
			proxyUserHeader: "alice@example.com",
			forwardUserID:   false,
			wantUserIDKey:   false,
			wantBody:        "hello",
		},
		{
			name: "chunked_undeclared_trailer_cleared_over_tcp",
			rawWireRequest: "POST /echo HTTP/1.1\r\n" +
				"Host: backend.local\r\n" +
				"Transfer-Encoding: chunked\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n" +
				"5\r\n" +
				"hello\r\n" +
				"0\r\n" +
				"X-Inverting-Proxy-User-ID: undeclared-client@example.com\r\n" +
				"\r\n",
			proxyUserHeader:  "alice@example.com",
			forwardUserID:    true,
			wantUserIDValues: []string{"alice@example.com"},
			wantUserIDKey:    true,
			wantBody:         "hello",
		},
	}

	canonicalUserIDKey := http.CanonicalHeaderKey(utils.HeaderUserID)

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			*forwardUserID = tc.forwardUserID

			var backendMu sync.Mutex
			var gotHeader http.Header
			var gotTrailer http.Header
			var gotBody string
			backendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				bodyBytes, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("reading backend request body failed: %v", err)
				}
				backendMu.Lock()
				gotHeader = r.Header.Clone()
				gotTrailer = r.Trailer.Clone()
				gotBody = string(bodyBytes)
				backendMu.Unlock()
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("ok"))
			}))
			defer backendServer.Close()

			backendURL, err := url.Parse(backendServer.URL)
			if err != nil {
				t.Fatalf("url.Parse(%q) failed: %v", backendServer.URL, err)
			}
			reverseProxy := httputil.NewSingleHostReverseProxy(backendURL)

			var proxyMu sync.Mutex
			gotResponsePosted := false
			proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/" + utils.RequestPath:
					w.Header().Set(utils.HeaderUserID, tc.proxyUserHeader)
					w.Header().Set(utils.HeaderRequestStartTime, time.Now().Format(time.RFC3339Nano))
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(tc.rawWireRequest))
				case "/" + utils.ResponsePath:
					_, _ = io.Copy(io.Discard, r.Body)
					proxyMu.Lock()
					gotResponsePosted = true
					proxyMu.Unlock()
					w.WriteHeader(http.StatusOK)
				default:
					http.NotFound(w, r)
				}
			}))
			defer proxyServer.Close()

			*proxy = proxyServer.URL + "/"
			processOneRequest(proxyServer.Client(), reverseProxy, "backend-1", "req-e2e")

			proxyMu.Lock()
			posted := gotResponsePosted
			proxyMu.Unlock()
			if !posted {
				t.Fatalf("processOneRequest(%s) did not post forwarded response", tc.name)
			}

			backendMu.Lock()
			header := gotHeader
			trailer := gotTrailer
			body := gotBody
			backendMu.Unlock()

			gotVals, gotKey := header[canonicalUserIDKey]
			if gotKey != tc.wantUserIDKey {
				t.Errorf("processOneRequest(%s) backend header %q present = %v, want %v (values: %v)", tc.name, canonicalUserIDKey, gotKey, tc.wantUserIDKey, gotVals)
			}
			if diff := cmp.Diff(tc.wantUserIDValues, gotVals); diff != "" {
				t.Errorf("processOneRequest(%s) backend header %q mismatch (-want +got):\n%s", tc.name, canonicalUserIDKey, diff)
			}
			if got := header.Get("X-Custom"); got != "keep-me" {
				t.Errorf("processOneRequest(%s) backend X-Custom = %q, want %q", tc.name, got, "keep-me")
			}
			if got := header.Get("X-Hop-Header"); got != "" {
				t.Errorf("processOneRequest(%s) backend X-Hop-Header = %q, want empty", tc.name, got)
			}
			if got := header.Get("Connection"); got != tc.wantConnHeader {
				t.Errorf("processOneRequest(%s) backend Connection = %q, want %q", tc.name, got, tc.wantConnHeader)
			}
			if got := header.Get("Upgrade"); got != tc.wantUpgrade {
				t.Errorf("processOneRequest(%s) backend Upgrade = %q, want %q", tc.name, got, tc.wantUpgrade)
			}
			if body != tc.wantBody {
				t.Errorf("processOneRequest(%s) backend body = %q, want %q", tc.name, body, tc.wantBody)
			}
			if len(header.Values("Trailer")) != 0 {
				t.Errorf("processOneRequest(%s) backend Trailer header = %v, want empty", tc.name, header.Values("Trailer"))
			}
			if len(trailer) != 0 {
				t.Errorf("processOneRequest(%s) backend r.Trailer = %v, want empty", tc.name, trailer)
			}
		})
	}
}

func TestSanitizeClientHeadersPreservesTETrailers(t *testing.T) {
	raw := "GET /grpc HTTP/1.1\r\n" +
		"Host: example.com\r\n" +
		"Connection: TE, X-Inverting-Proxy-User-ID, X-Drop-Me\r\n" +
		"TE: trailers\r\n" +
		"X-Drop-Me: gone\r\n" +
		"X-Inverting-Proxy-User-ID: client@example.com\r\n" +
		"X-Custom: keep\r\n" +
		"\r\n"
	req, err := http.ReadRequest(bufio.NewReader(strings.NewReader(raw)))
	if err != nil {
		t.Fatalf("http.ReadRequest() failed: %v", err)
	}
	defer req.Body.Close()

	sanitizeClientHeaders(req)

	if got := req.Header.Get("TE"); got != "trailers" {
		t.Errorf("req.Header.Get(TE) = %q, want %q", got, "trailers")
	}
	if got := req.Header.Values(utils.HeaderUserID); len(got) != 0 {
		t.Errorf("req.Header.Values(%s) = %v, want empty", utils.HeaderUserID, got)
	}
	if got := req.Header.Get("X-Drop-Me"); got != "" {
		t.Errorf("req.Header.Get(X-Drop-Me) = %q, want empty", got)
	}
	if got := req.Header.Get("Connection"); got != "" {
		t.Errorf("req.Header.Get(Connection) = %q, want empty", got)
	}
	if got := req.Header.Get("X-Custom"); got != "keep" {
		t.Errorf("req.Header.Get(X-Custom) = %q, want %q", got, "keep")
	}
}
