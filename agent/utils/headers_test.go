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

package utils

import (
	"bufio"
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestSanitizeClientHeaders(t *testing.T) {
	tests := []struct {
		name        string
		rawRequest  string
		wantBody    string
		wantConn    string
		wantUpgrade string
		wantTE      string
	}{
		{
			name: "strips_user_id_and_connection_headers_preserving_te",
			rawRequest: "POST /api HTTP/1.1\r\n" +
				"Host: example.com\r\n" +
				"Connection: TE, X-Inverting-Proxy-User-ID, X-Drop\r\n" +
				"TE: trailers\r\n" +
				"X-Drop: bye\r\n" +
				"X-Inverting-Proxy-User-ID: client@example.com\r\n" +
				"X-Custom: keep-me\r\n" +
				"Content-Length: 5\r\n" +
				"\r\n" +
				"hello",
			wantBody: "hello",
			wantTE:   "trailers",
		},
		{
			name: "preserves_websocket_upgrade",
			rawRequest: "GET /ws HTTP/1.1\r\n" +
				"Host: example.com\r\n" +
				"Connection: Upgrade, X-Inverting-Proxy-User-ID\r\n" +
				"Upgrade: websocket\r\n" +
				"X-Inverting-Proxy-User-ID: client@example.com\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n",
			wantConn:    "Upgrade",
			wantUpgrade: "websocket",
		},
		{
			name: "strips_connection_upgrade_without_upgrade_header_and_standalone_user_id",
			rawRequest: "GET /api HTTP/1.1\r\n" +
				"Host: example.com\r\n" +
				"Connection: Upgrade\r\n" +
				"X-Inverting-Proxy-User-ID: client@example.com\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n",
		},
		{
			name: "strips_chunked_trailers_before_write",
			rawRequest: "POST /upload HTTP/1.1\r\n" +
				"Host: example.com\r\n" +
				"Transfer-Encoding: chunked\r\n" +
				"Trailer: X-Inverting-Proxy-User-ID\r\n" +
				"X-Custom: keep-me\r\n" +
				"\r\n" +
				"5\r\nhello\r\n0\r\n" +
				"X-Inverting-Proxy-User-ID: trailer@example.com\r\n" +
				"\r\n",
			wantBody: "hello",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.ReadRequest(bufio.NewReader(strings.NewReader(tc.rawRequest)))
			if err != nil {
				t.Fatalf("http.ReadRequest() failed: %v", err)
			}
			defer req.Body.Close()

			SanitizeClientHeaders(req)

			var buf bytes.Buffer
			if err := req.Write(&buf); err != nil {
				t.Fatalf("req.Write() failed: %v", err)
			}
			reparsed, err := http.ReadRequest(bufio.NewReader(&buf))
			if err != nil {
				t.Fatalf("http.ReadRequest(serialized) failed: %v", err)
			}
			defer reparsed.Body.Close()

			bodyBytes, err := io.ReadAll(reparsed.Body)
			if err != nil {
				t.Fatalf("io.ReadAll(reparsed.Body) failed: %v", err)
			}
			if string(bodyBytes) != tc.wantBody {
				t.Errorf("reparsed body = %q, want %q", string(bodyBytes), tc.wantBody)
			}
			if got := reparsed.Header.Values(HeaderUserID); len(got) != 0 {
				t.Errorf("reparsed %s = %v, want empty", HeaderUserID, got)
			}
			if got := reparsed.Header.Get("X-Custom"); got != "keep-me" {
				t.Errorf("reparsed X-Custom = %q, want %q", got, "keep-me")
			}
			if got := reparsed.Header.Get("X-Drop"); got != "" {
				t.Errorf("reparsed X-Drop = %q, want empty", got)
			}
			if got := reparsed.Header.Get(HeaderConnection); got != tc.wantConn {
				t.Errorf("reparsed Connection = %q, want %q", got, tc.wantConn)
			}
			if got := reparsed.Header.Get(HeaderUpgrade); got != tc.wantUpgrade {
				t.Errorf("reparsed Upgrade = %q, want %q", got, tc.wantUpgrade)
			}
			if got := reparsed.Header.Get(HeaderTE); got != tc.wantTE {
				t.Errorf("reparsed TE = %q, want %q", got, tc.wantTE)
			}
			if len(reparsed.Trailer) != 0 {
				t.Errorf("reparsed Trailer = %v, want empty", reparsed.Trailer)
			}
		})
	}
}

func TestSanitizeClientHeadersCaseInsensitiveKeys(t *testing.T) {
	req := &http.Request{
		Method: http.MethodPost,
		Header: http.Header{
			"connection":                []string{"Upgrade, X-Drop-Me"},
			"CONNECTION":                []string{"X-Also-Drop"},
			"upgrade":                   []string{"websocket"},
			"x-drop-me":                 []string{"gone"},
			"X-ALSO-DROP":               []string{"gone-too"},
			"x-inverting-proxy-user-id": []string{"spoof@example.com"},
			"trailer":                   []string{HeaderUserID},
			"x-custom":                  []string{"keep"},
		},
		Trailer: http.Header{
			HeaderUserID: nil,
		},
	}

	SanitizeClientHeaders(req)

	for _, forbidden := range []string{"connection", "CONNECTION", "x-drop-me", "X-ALSO-DROP", "x-inverting-proxy-user-id", "trailer"} {
		if _, ok := req.Header[forbidden]; ok {
			t.Errorf("req.Header still contains forbidden key %q: %v", forbidden, req.Header)
		}
	}
	if got := req.Header.Get(HeaderConnection); got != HeaderUpgrade {
		t.Errorf("req.Header.Get(Connection) = %q, want %q", got, HeaderUpgrade)
	}
	if got := req.Header["upgrade"]; len(got) != 1 || got[0] != "websocket" {
		t.Errorf("req.Header[\"upgrade\"] = %v, want [websocket]", got)
	}
	if got := req.Header["x-custom"]; len(got) != 1 || got[0] != "keep" {
		t.Errorf("req.Header[\"x-custom\"] = %v, want [keep]", got)
	}
	if req.Trailer != nil {
		t.Errorf("req.Trailer = %v, want nil", req.Trailer)
	}
}
