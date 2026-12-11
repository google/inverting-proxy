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
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/inverting-proxy/agent/utils"
)

func TestForwardRequestSetsUserIDContext(t *testing.T) {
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

	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(proxyServer.Close)
	*proxy = proxyServer.URL + "/"
	*debug = false
	*stripCredentials = false

	tests := []struct {
		name          string
		forwardFlag   bool
		forwardedUser string
		spoofHeader   string
		wantUser      string
	}{
		{
			name:          "forward_user_id_false_ignores_spoofed_header",
			forwardFlag:   false,
			forwardedUser: "alice@example.com",
			spoofHeader:   "bob@example.com",
			wantUser:      "alice@example.com",
		},
		{
			name:          "forward_user_id_true_ignores_spoofed_header",
			forwardFlag:   true,
			forwardedUser: "alice@example.com",
			spoofHeader:   "bob@example.com",
			wantUser:      "alice@example.com",
		},
		{
			name:          "empty_forwarded_user_propagated",
			forwardFlag:   false,
			forwardedUser: "",
			spoofHeader:   "alice@example.com",
			wantUser:      "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			*forwardUserID = tc.forwardFlag
			var gotUser string
			var gotOK bool
			backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotUser, gotOK = utils.UserIDFromContext(r.Context())
				w.WriteHeader(http.StatusOK)
			})
			req := httptest.NewRequest(http.MethodGet, "http://backend/", nil)
			if tc.spoofHeader != "" {
				req.Header.Set(utils.HeaderUserID, tc.spoofHeader)
			}
			fr := &utils.ForwardedRequest{
				BackendID: "backend-1",
				RequestID: "req-" + tc.name,
				User:      tc.forwardedUser,
				StartTime: time.Now(),
				Contents:  req,
			}
			if err := forwardRequest(proxyServer.Client(), backend, fr); err != nil {
				t.Fatalf("forwardRequest() failed: %v", err)
			}
			if !gotOK || gotUser != tc.wantUser {
				t.Errorf("UserIDFromContext() = (%q, %v), want (%q, true)", gotUser, gotOK, tc.wantUser)
			}
		})
	}
}
