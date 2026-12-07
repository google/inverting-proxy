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
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/inverting-proxy/agent/utils"
)

func resetAgentHealthState(t *testing.T, timeout time.Duration) {
	t.Helper()
	origTimeout := *proxyTimeout
	*proxyTimeout = timeout
	lastSuccessUnixNano.Store(0)
	isStopping.Store(false)
	t.Cleanup(func() {
		*proxyTimeout = origTimeout
		lastSuccessUnixNano.Store(0)
		isStopping.Store(false)
	})
}

func TestIsAgentHealthy(t *testing.T) {
	resetAgentHealthState(t, 60*time.Second)
	now := time.Unix(1700000000, 0)
	maxStaleness := 3 * 60 * time.Second

	if isAgentHealthy(now, maxStaleness) {
		t.Fatal("isAgentHealthy() = true before first successful poll, want false")
	}

	lastSuccessUnixNano.Store(now.Add(-2 * time.Minute).UnixNano())
	if !isAgentHealthy(now, maxStaleness) {
		t.Fatal("isAgentHealthy() = false within staleness window, want true")
	}

	lastSuccessUnixNano.Store(now.Add(-maxStaleness).UnixNano())
	if !isAgentHealthy(now, maxStaleness) {
		t.Fatal("isAgentHealthy() = false at exact staleness boundary, want true")
	}

	lastSuccessUnixNano.Store(now.Add(-maxStaleness - time.Nanosecond).UnixNano())
	if isAgentHealthy(now, maxStaleness) {
		t.Fatal("isAgentHealthy() = true past staleness window, want false")
	}

	lastSuccessUnixNano.Store(now.UnixNano())
	if isAgentHealthy(now, 0) {
		t.Fatal("isAgentHealthy() = true with non-positive maxStaleness, want false")
	}

	isStopping.Store(true)
	if isAgentHealthy(now, maxStaleness) {
		t.Fatal("isAgentHealthy() = true while shutting down, want false")
	}
}

func TestHealthzEndpointLifecycle(t *testing.T) {
	resetAgentHealthState(t, time.Second)

	statusServer := httptest.NewServer(newStatusMux())
	defer statusServer.Close()

	checkStatus := func(wantCode int) {
		t.Helper()
		resp, err := http.Get(statusServer.URL + "/healthz")
		if err != nil {
			t.Fatalf("GET /healthz failed: %v", err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		if resp.StatusCode != wantCode {
			t.Fatalf("GET /healthz status = %d, want %d", resp.StatusCode, wantCode)
		}
	}

	// 1. Non-GET/HEAD methods return 405 Method Not Allowed.
	postResp, err := http.Post(statusServer.URL+"/healthz", "text/plain", strings.NewReader("body"))
	if err != nil {
		t.Fatalf("POST /healthz failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, postResp.Body)
	postResp.Body.Close()
	if postResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /healthz status = %d, want %d", postResp.StatusCode, http.StatusMethodNotAllowed)
	}

	// 2. Initially unhealthy (503) before any poll completes.
	checkStatus(http.StatusServiceUnavailable)

	// 3. Start pollForNewRequests against an in-memory proxy server returning 200 [].
	pollDelivered := make(chan struct{}, 1)
	fakeProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/pending" {
			http.Error(w, "unexpected path", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("[]"))
		select {
		case pollDelivered <- struct{}{}:
		default:
		}
	}))
	defer fakeProxy.Close()

	origProxy := *proxy
	*proxy = fakeProxy.URL + "/"
	defer func() { *proxy = origProxy }()

	pollCtx, pollCancel := context.WithCancel(context.Background())
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		pollForNewRequests(pollCtx, fakeProxy.Client(), http.NotFoundHandler(), "test-backend")
	}()

	select {
	case <-pollDelivered:
	case <-time.After(2 * time.Second):
		t.Fatal("Timed out waiting for pollForNewRequests to poll fake proxy")
	}

	// Wait briefly for pollForNewRequests to process the response and store lastSuccessUnixNano.
	deadline := time.Now().Add(time.Second)
	for lastSuccessUnixNano.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	// 4. Healthy (200) for both GET and HEAD while poller is running and after a successful poll.
	checkStatus(http.StatusOK)
	headResp, err := http.Head(statusServer.URL + "/healthz")
	if err != nil {
		t.Fatalf("HEAD /healthz failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, headResp.Body)
	headResp.Body.Close()
	if headResp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD /healthz status = %d, want %d", headResp.StatusCode, http.StatusOK)
	}

	pollCancel()
	<-pollDone

	// 5. Unhealthy (503) once 3 * proxyTimeout has elapsed without a successful poll.
	lastSuccessUnixNano.Store(time.Now().Add(-4 * (*proxyTimeout)).UnixNano())
	checkStatus(http.StatusServiceUnavailable)

	// 6. Unhealthy (503) during graceful shutdown even if lastSuccessUnixNano is fresh.
	lastSuccessUnixNano.Store(time.Now().UnixNano())
	checkStatus(http.StatusOK)
	isStopping.Store(true)
	checkStatus(http.StatusServiceUnavailable)
}

func TestStartStatusServerServesAndHandlesBindFailureNonFatally(t *testing.T) {
	resetAgentHealthState(t, 60*time.Second)

	// Occupy a local TCP port so a second listener on the same address fails to bind.
	occupiedListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Failed to listen on ephemeral port: %v", err)
	}
	defer occupiedListener.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Binding to an already-occupied port must return an error without crashing the process.
	if _, err := startStatusServer(ctx, occupiedListener.Addr().String()); err == nil {
		t.Fatal("startStatusServer() on occupied port returned nil error, want error")
	}

	// Empty address is a no-op.
	if addr, err := startStatusServer(ctx, ""); addr != nil || err != nil {
		t.Fatalf("startStatusServer(\"\") = (%v, %v), want (nil, nil)", addr, err)
	}

	// Ephemeral port allocation ("127.0.0.1:0") binds synchronously and returns the bound address.
	boundAddr, err := startStatusServer(ctx, "127.0.0.1:0")
	if err != nil {
		t.Fatalf("startStatusServer(\"127.0.0.1:0\") failed: %v", err)
	}
	lastSuccessUnixNano.Store(time.Now().UnixNano())

	resp, err := http.Get("http://" + boundAddr.String() + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz on %s failed: %v", boundAddr, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
}

func TestPollForNewRequestsInitialPollServerTimeout(t *testing.T) {
	short := initialPollServerTimeout.String()

	tests := []struct {
		name          string
		statusAddress string
		proxyTimeout  time.Duration
		// statusCodes are the fake proxy's responses to successive polls. The last
		// one is repeated for any further polls.
		statusCodes []int
		// wantTimeouts are the list-pending timeouts expected on successive polls,
		// where "" means that the header is not sent.
		wantTimeouts []string
	}{
		{
			name:          "NotRequestedWithoutStatusServer",
			statusAddress: "",
			proxyTimeout:  time.Minute,
			statusCodes:   []int{http.StatusInternalServerError, http.StatusOK},
			wantTimeouts:  []string{"", "", ""},
		},
		{
			name:          "NotRequestedWhenProxyTimeoutShorterThanInitialPollTimeout",
			statusAddress: "127.0.0.1:0",
			proxyTimeout:  initialPollServerTimeout / 2,
			statusCodes:   []int{http.StatusInternalServerError, http.StatusOK},
			wantTimeouts:  []string{"", "", ""},
		},
		{
			name:          "NotRequestedWhenProxyTimeoutEqualsInitialPollTimeout",
			statusAddress: "127.0.0.1:0",
			proxyTimeout:  initialPollServerTimeout,
			statusCodes:   []int{http.StatusInternalServerError, http.StatusOK},
			wantTimeouts:  []string{"", "", ""},
		},
		{
			name:          "RequestedUntilFirstSuccessfulPoll",
			statusAddress: "127.0.0.1:0",
			proxyTimeout:  time.Minute,
			statusCodes: []int{
				http.StatusInternalServerError,
				http.StatusInternalServerError,
				http.StatusOK,
				http.StatusInternalServerError,
				http.StatusOK,
			},
			wantTimeouts: []string{short, short, short, "", "", ""},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resetAgentHealthState(t, tc.proxyTimeout)
			origStatusAddress := *statusAddress
			*statusAddress = tc.statusAddress
			defer func() { *statusAddress = origStatusAddress }()

			var mu sync.Mutex
			var gotTimeouts []string
			gotAllPolls := make(chan struct{})
			fakeProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				poll := len(gotTimeouts)
				if poll >= len(tc.wantTimeouts) {
					// Hold any further poll until the test stops the poller.
					mu.Unlock()
					<-r.Context().Done()
					return
				}
				gotTimeouts = append(gotTimeouts, r.Header.Get(utils.HeaderListPendingTimeout))
				if len(gotTimeouts) == len(tc.wantTimeouts) {
					close(gotAllPolls)
				}
				mu.Unlock()

				statusCode := tc.statusCodes[min(poll, len(tc.statusCodes)-1)]
				w.WriteHeader(statusCode)
				if statusCode == http.StatusOK {
					w.Write([]byte("[]"))
				}
			}))
			defer fakeProxy.Close()

			origProxy := *proxy
			*proxy = fakeProxy.URL + "/"
			defer func() { *proxy = origProxy }()

			pollCtx, pollCancel := context.WithCancel(context.Background())
			pollDone := make(chan struct{})
			go func() {
				defer close(pollDone)
				pollForNewRequests(pollCtx, fakeProxy.Client(), http.NotFoundHandler(), "test-backend")
			}()
			defer func() {
				pollCancel()
				<-pollDone
			}()

			select {
			case <-gotAllPolls:
			case <-time.After(30 * time.Second):
				t.Fatalf("Timed out waiting for %d polls of the fake proxy", len(tc.wantTimeouts))
			}

			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(gotTimeouts, tc.wantTimeouts) {
				t.Errorf("pollForNewRequests() sent %q headers %q, want %q", utils.HeaderListPendingTimeout, gotTimeouts, tc.wantTimeouts)
			}
		})
	}
}

func TestNewStatusServerBoundsConnectionLifetimes(t *testing.T) {
	srv := newStatusServer()

	if srv.Handler == nil {
		t.Error("newStatusServer().Handler = nil, want the status handler")
	}
	// A zero timeout means no limit, which would let a client hold a connection
	// to the status server open indefinitely.
	for _, tc := range []struct {
		name string
		got  time.Duration
	}{
		{name: "ReadHeaderTimeout", got: srv.ReadHeaderTimeout},
		{name: "ReadTimeout", got: srv.ReadTimeout},
		{name: "WriteTimeout", got: srv.WriteTimeout},
		{name: "IdleTimeout", got: srv.IdleTimeout},
	} {
		if tc.got != statusServerTimeout {
			t.Errorf("newStatusServer().%s = %v, want %v", tc.name, tc.got, statusServerTimeout)
		}
	}
}
