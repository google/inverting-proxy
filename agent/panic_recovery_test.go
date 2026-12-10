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
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/inverting-proxy/agent/utils"
)

type panicRecoveryLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *panicRecoveryLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *panicRecoveryLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestProcessOneRequestPanicRecovery(t *testing.T) {
	newFakeProxy := func(t *testing.T, wantReqID string) (*httptest.Server, chan *http.Response, chan string) {
		t.Helper()
		respCh := make(chan *http.Response, 1)
		bodyCh := make(chan string, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/" + utils.RequestPath:
				if got := r.Header.Get(utils.HeaderRequestID); got != wantReqID {
					http.Error(w, "unexpected request ID", http.StatusBadRequest)
					return
				}
				w.Header().Set(utils.HeaderRequestStartTime, time.Now().UTC().Format(time.RFC3339Nano))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("GET /test HTTP/1.1\r\nHost: backend.example\r\n\r\n"))
			case "/" + utils.ResponsePath:
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				parsedResp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(raw)), nil)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				respBody, err := io.ReadAll(parsedResp.Body)
				parsedResp.Body.Close()
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				w.WriteHeader(http.StatusOK)
				select {
				case respCh <- parsedResp:
					bodyCh <- string(respBody)
				default:
				}
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)
		return srv, respCh, bodyCh
	}

	testCases := []struct {
		name           string
		requestID      string
		handler        http.HandlerFunc
		wantStatus     int
		wantBody       string
		wantLogSubstr  string
		wantStackTrace bool
	}{
		{
			name:      "panic before WriteHeader sends 500 and logs stack",
			requestID: "req-panic-before-header",
			handler: func(w http.ResponseWriter, r *http.Request) {
				panic("simulated handler panic")
			},
			wantStatus:     http.StatusInternalServerError,
			wantLogSubstr:  "simulated handler panic",
			wantStackTrace: true,
		},
		{
			name:      "panic after WriteHeader closes partial response",
			requestID: "req-panic-after-header",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("partial-body"))
				panic("mid-stream panic")
			},
			wantStatus:     http.StatusOK,
			wantBody:       "partial-body",
			wantLogSubstr:  "mid-stream panic",
			wantStackTrace: true,
		},
		{
			name:      "ErrAbortHandler logs concisely without stack",
			requestID: "req-abort-handler",
			handler: func(w http.ResponseWriter, r *http.Request) {
				panic(http.ErrAbortHandler)
			},
			wantStatus:     http.StatusInternalServerError,
			wantLogSubstr:  "Aborted request: [req-abort-handler]",
			wantStackTrace: false,
		},
		{
			name:      "uncomparable panic value recovers safely",
			requestID: "req-uncomparable-panic",
			handler: func(w http.ResponseWriter, r *http.Request) {
				panic([]string{"uncomparable"})
			},
			wantStatus:     http.StatusInternalServerError,
			wantLogSubstr:  "req-uncomparable-panic",
			wantStackTrace: true,
		},
		{
			name:      "normal request without panic",
			requestID: "req-normal",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte("ok"))
			},
			wantStatus: http.StatusCreated,
			wantBody:   "ok",
		},
	}

	origProxy := *proxy
	t.Cleanup(func() {
		*proxy = origProxy
	})

	origLogWriter := log.Writer()
	t.Cleanup(func() {
		log.SetOutput(origLogWriter)
	})

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			logBuf := &panicRecoveryLogBuffer{}
			log.SetOutput(logBuf)

			proxySrv, respCh, bodyCh := newFakeProxy(t, tc.requestID)
			*proxy = proxySrv.URL + "/"

			done := make(chan struct{})
			go func() {
				defer close(done)
				processOneRequest(proxySrv.Client(), tc.handler, "backend-1", tc.requestID)
			}()

			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatalf("processOneRequest(%q) did not complete before timeout", tc.requestID)
			}

			var gotResp *http.Response
			var gotBody string
			select {
			case gotResp = <-respCh:
				gotBody = <-bodyCh
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for forwarded response to proxy")
			}

			if gotResp.StatusCode != tc.wantStatus {
				t.Errorf("forwarded status = %d, want %d", gotResp.StatusCode, tc.wantStatus)
			}
			if gotBody != tc.wantBody {
				t.Errorf("forwarded body = %q, want %q", gotBody, tc.wantBody)
			}

			logs := logBuf.String()
			if tc.wantLogSubstr != "" && !strings.Contains(logs, tc.wantLogSubstr) {
				t.Errorf("logs = %q, want substring %q", logs, tc.wantLogSubstr)
			}
			hasStack := strings.Contains(logs, "goroutine ")
			if tc.wantStackTrace && !hasStack {
				t.Errorf("logs = %q, expected stack trace containing %q", logs, "goroutine ")
			}
			if tc.wantLogSubstr != "" && !tc.wantStackTrace && hasStack {
				t.Errorf("logs = %q, expected no stack trace for aborted request", logs)
			}
		})
	}
}
