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
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/gorilla/websocket"

	"github.com/google/inverting-proxy/agent/metrics"
	"github.com/google/inverting-proxy/agent/utils"
)

var sessionIDHexPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

func encodeTestJWT(headerJSON, payloadJSON, sigRaw string) string {
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(headerJSON)) + "." +
		enc.EncodeToString([]byte(payloadJSON)) + "." +
		enc.EncodeToString([]byte(sigRaw))
}

func startEchoWebsocketServer(t *testing.T) (*httptest.Server, *url.URL, func() []string) {
	t.Helper()
	var (
		mu       sync.Mutex
		closed   bool
		received []string
		conns    []*websocket.Conn
		wg       sync.WaitGroup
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
			t.Logf("failed to upgrade test websocket: %v", err)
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
			mu.Lock()
			received = append(received, string(msg))
			mu.Unlock()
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
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("url.Parse(%q) failed: %v", srv.URL, err)
	}
	snapshot := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := make([]string, len(received))
		copy(out, received)
		return out
	}
	return srv, u, snapshot
}

func doShimRequest(handler http.Handler, fullPath, body string, hasUser bool, userID string, headers http.Header) (int, string) {
	req := httptest.NewRequest(http.MethodPost, fullPath, strings.NewReader(body))
	for k, vs := range headers {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if hasUser {
		req = req.WithContext(utils.ContextWithUserID(req.Context(), userID))
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func mustOpenShimSession(t *testing.T, handler http.Handler, shimPath, targetURL string, hasUser bool, userID string) string {
	t.Helper()
	code, body := doShimRequest(handler, path.Join(shimPath, "open"), targetURL, hasUser, userID, nil)
	if code != http.StatusOK {
		t.Fatalf("shim open(%q) status = %d, want %d (body: %q)", userID, code, http.StatusOK, body)
	}
	var opened sessionMessage
	if err := json.Unmarshal([]byte(body), &opened); err != nil {
		t.Fatalf("json.Unmarshal open response %q failed: %v", body, err)
	}
	return opened.ID
}

func marshalDataBatch(t *testing.T, msgs []sessionMessage) string {
	t.Helper()
	b, err := json.Marshal(msgs)
	if err != nil {
		t.Fatalf("json.Marshal(%+v) failed: %v", msgs, err)
	}
	return string(b)
}

func marshalSessionID(t *testing.T, id string) string {
	t.Helper()
	b, err := json.Marshal(&sessionMessage{ID: id})
	if err != nil {
		t.Fatalf("json.Marshal(id=%q) failed: %v", id, err)
	}
	return string(b)
}

func TestGenerateSessionID(t *testing.T) {
	const count = 1000
	seen := make(map[string]bool, count)
	for i := 0; i < count; i++ {
		id, err := generateSessionID()
		if err != nil {
			t.Fatalf("generateSessionID() returned unexpected error on iteration %d: %v", i, err)
		}
		if !sessionIDHexPattern.MatchString(id) {
			t.Errorf("generateSessionID() = %q, want 32 lowercase hex chars", id)
		}
		if seen[id] {
			t.Fatalf("generateSessionID() produced duplicate ID %q on iteration %d", id, i)
		}
		seen[id] = true
	}
}

func TestStoreConnection(t *testing.T) {
	t.Run("direct_store", func(t *testing.T) {
		var connections sync.Map
		conn := &Connection{owner: "raw:alice"}
		got, err := storeConnection(&connections, conn, func() (string, error) {
			return "deadbeef", nil
		})
		if err != nil {
			t.Fatalf("storeConnection() returned unexpected error: %v", err)
		}
		if got != "deadbeef" {
			t.Errorf("storeConnection() = %q, want %q", got, "deadbeef")
		}
		loaded, ok := connections.Load("deadbeef")
		if !ok || loaded != conn {
			t.Errorf("connections.Load(%q) = (%v, %v), want (%p, true)", "deadbeef", loaded, ok, conn)
		}
	})

	t.Run("collision_rejected_and_preserves_existing", func(t *testing.T) {
		var connections sync.Map
		existing := &Connection{owner: "raw:alice"}
		connections.Store("dup-id", existing)

		_, err := storeConnection(&connections, &Connection{owner: "raw:new"}, func() (string, error) {
			return "dup-id", nil
		})
		if err == nil {
			t.Fatal("storeConnection() error = nil, want non-nil on collision")
		}
		if gotExisting, _ := connections.Load("dup-id"); gotExisting != existing {
			t.Errorf("existing entry at %q was overwritten on collision", "dup-id")
		}
	})

	t.Run("generator_error", func(t *testing.T) {
		var connections sync.Map
		wantErr := errors.New("entropy failure")
		_, err := storeConnection(&connections, &Connection{}, func() (string, error) {
			return "", wantErr
		})
		if err == nil {
			t.Fatal("storeConnection() error = nil, want non-nil on generator error")
		}
	})

	t.Run("empty_id_rejected", func(t *testing.T) {
		var connections sync.Map
		_, err := storeConnection(&connections, &Connection{}, func() (string, error) {
			return "", nil
		})
		if err == nil {
			t.Fatal("storeConnection() error = nil, want non-nil on empty ID")
		}
		if _, ok := connections.Load(""); ok {
			t.Error("storeConnection() stored empty session ID key")
		}
	})
}

func TestShimSessionIDsRandomHex(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	backend, backendURL, _ := startEchoWebsocketServer(t)
	shimPath := "/websocket-shim/"
	shim := createShimChannel(
		ctx,
		backendURL.Host,
		shimPath,
		false,
		func(h http.Handler, m *metrics.MetricHandler) http.Handler { return h },
		false,
		nil,
		30*time.Second,
	)

	seen := make(map[string]bool)
	for i := 0; i < 20; i++ {
		id := mustOpenShimSession(t, shim, shimPath, backend.URL, true, "alice@example.com")
		if !sessionIDHexPattern.MatchString(id) {
			t.Errorf("opened session ID #%d = %q, want 32 lowercase hex chars", i, id)
		}
		if id == fmt.Sprintf("%d", i+1) {
			t.Errorf("opened session ID #%d = %q, must not be sequential integer", i, id)
		}
		if seen[id] {
			t.Errorf("duplicate session ID %q opened on iteration %d", id, i)
		}
		seen[id] = true
		code, body := doShimRequest(shim, path.Join(shimPath, "close"), marshalSessionID(t, id), true, "alice@example.com", nil)
		if code != http.StatusOK {
			t.Errorf("close(%q) status = %d, want %d (body: %q)", id, code, http.StatusOK, body)
		}
	}
	// Check protocol version header is preserved before publishing the session.
	vCode, vBody := doShimRequest(shim, path.Join(shimPath, "open"), backend.URL, true, "alice@example.com", http.Header{"X-Websocket-Shim-Version": []string{"1"}})
	if vCode != http.StatusOK {
		t.Fatalf("versioned /open status = %d, want %d (body: %q)", vCode, http.StatusOK, vBody)
	}
	var vOpened sessionMessage
	if err := json.Unmarshal([]byte(vBody), &vOpened); err != nil {
		t.Fatalf("json.Unmarshal versioned open response %q failed: %v", vBody, err)
	}
	if !sessionIDHexPattern.MatchString(vOpened.ID) {
		t.Errorf("versioned session ID = %q, want 32 lowercase hex chars", vOpened.ID)
	}
	if vOpened.Version != 1 {
		t.Errorf("versioned session Version = %d, want 1", vOpened.Version)
	}
	if code, body := doShimRequest(shim, path.Join(shimPath, "close"), marshalSessionID(t, vOpened.ID), true, "alice@example.com", nil); code != http.StatusOK {
		t.Errorf("close versioned session status = %d, want %d (body: %q)", code, http.StatusOK, body)
	}
}

func TestShimOwnershipCrossUserRejected(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	backend, backendURL, snapshot := startEchoWebsocketServer(t)
	shimPath := "/websocket-shim/"
	shim := createShimChannel(
		ctx,
		backendURL.Host,
		shimPath,
		false,
		func(h http.Handler, m *metrics.MetricHandler) http.Handler { return h },
		false,
		nil,
		30*time.Second,
	)

	const (
		owner     = "alice-identity@example.com"
		otherUser = "bob-identity@example.com"
	)
	ownerID := mustOpenShimSession(t, shim, shimPath, backend.URL, true, owner)

	// Enqueue an echoed message belonging to owner before other-user probes.
	if code, body := doShimRequest(shim, path.Join(shimPath, "data"), marshalDataBatch(t, []sessionMessage{{ID: ownerID, Message: "alice-msg-1"}}), true, owner, nil); code != http.StatusOK {
		t.Fatalf("owner /data status = %d, want %d (body: %q)", code, http.StatusOK, body)
	}

	// Set the owner identity inside the HTTP header; the shim must consult only r.Context().
	overrideHeader := http.Header{utils.HeaderUserID: []string{owner}}

	for _, tc := range []struct {
		name     string
		endpoint string
		body     string
		headers  http.Header
	}{
		{
			name:     "poll_cross_user",
			endpoint: "poll",
			body:     marshalSessionID(t, ownerID),
			headers:  overrideHeader,
		},
		{
			name:     "data_cross_user",
			endpoint: "data",
			body:     marshalDataBatch(t, []sessionMessage{{ID: ownerID, Message: "from-other-user"}}),
			headers:  overrideHeader,
		},
		{
			name:     "close_cross_user",
			endpoint: "close",
			body:     marshalSessionID(t, ownerID),
			headers:  overrideHeader,
		},
	} {
		code, respBody := doShimRequest(shim, path.Join(shimPath, tc.endpoint), tc.body, true, otherUser, tc.headers)
		if code != http.StatusForbidden {
			t.Errorf("%s: status = %d, want %d (body: %q)", tc.name, code, http.StatusForbidden, respBody)
		}
		if strings.TrimSpace(respBody) != "forbidden" {
			t.Errorf("%s: body = %q, want generic %q", tc.name, respBody, "forbidden")
		}
		for _, forbidden := range []string{owner, otherUser, ownerID} {
			if strings.Contains(respBody, forbidden) {
				t.Errorf("%s: 403 body %q leaked sensitive value %q", tc.name, respBody, forbidden)
			}
		}
	}

	// Victim session must still be open, readable, and contain only owner's message.
	pollCode, pollBody := doShimRequest(shim, path.Join(shimPath, "poll"), marshalSessionID(t, ownerID), true, owner, nil)
	if pollCode != http.StatusOK {
		t.Fatalf("owner /poll after other-user probes status = %d, want %d (body: %q)", pollCode, http.StatusOK, pollBody)
	}
	var echoed []string
	if err := json.Unmarshal([]byte(pollBody), &echoed); err != nil {
		t.Fatalf("json.Unmarshal poll response %q failed: %v", pollBody, err)
	}
	if diff := cmp.Diff([]string{"alice-msg-1"}, echoed); diff != "" {
		t.Errorf("owner /poll messages diff (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{"alice-msg-1"}, snapshot()); diff != "" {
		t.Errorf("backend received messages diff (-want +got):\n%s", diff)
	}

	// Unauthorized /poll on an empty buffer must return 403 immediately instead
	// of waiting for ReadServerMessages(15s).
	start := time.Now()
	emptyCode, emptyBody := doShimRequest(shim, path.Join(shimPath, "poll"), marshalSessionID(t, ownerID), true, otherUser, overrideHeader)
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Errorf("unauthorized /poll on empty buffer took %v, want immediate 403", elapsed)
	}
	if emptyCode != http.StatusForbidden {
		t.Errorf("unauthorized /poll on empty buffer status = %d, want %d (body: %q)", emptyCode, http.StatusForbidden, emptyBody)
	}

	if code, body := doShimRequest(shim, path.Join(shimPath, "close"), marshalSessionID(t, ownerID), true, owner, nil); code != http.StatusOK {
		t.Errorf("owner /close status = %d, want %d (body: %q)", code, http.StatusOK, body)
	}
}

func TestShimDataBatchAtomicity(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	backend, backendURL, snapshot := startEchoWebsocketServer(t)
	shimPath := "/websocket-shim/"
	shim := createShimChannel(
		ctx,
		backendURL.Host,
		shimPath,
		false,
		func(h http.Handler, m *metrics.MetricHandler) http.Handler { return h },
		false,
		nil,
		30*time.Second,
	)

	aliceID1 := mustOpenShimSession(t, shim, shimPath, backend.URL, true, "alice@example.com")
	aliceID2 := mustOpenShimSession(t, shim, shimPath, backend.URL, true, "alice@example.com")
	bobID := mustOpenShimSession(t, shim, shimPath, backend.URL, true, "bob@example.com")
	defer doShimRequest(shim, path.Join(shimPath, "close"), marshalSessionID(t, aliceID1), true, "alice@example.com", nil)
	defer doShimRequest(shim, path.Join(shimPath, "close"), marshalSessionID(t, aliceID2), true, "alice@example.com", nil)
	defer doShimRequest(shim, path.Join(shimPath, "close"), marshalSessionID(t, bobID), true, "bob@example.com", nil)

	tests := []struct {
		name     string
		batch    []sessionMessage
		wantCode int
	}{
		{
			name: "own_then_other",
			batch: []sessionMessage{
				{ID: aliceID1, Message: "must-not-send-1"},
				{ID: bobID, Message: "must-not-send-2"},
			},
			wantCode: http.StatusForbidden,
		},
		{
			name: "other_then_own",
			batch: []sessionMessage{
				{ID: bobID, Message: "must-not-send-3"},
				{ID: aliceID1, Message: "must-not-send-4"},
			},
			wantCode: http.StatusForbidden,
		},
		{
			name: "own_then_missing",
			batch: []sessionMessage{
				{ID: aliceID1, Message: "must-not-send-5"},
				{ID: "nonexistent-session-id", Message: "must-not-send-6"},
			},
			wantCode: http.StatusBadRequest,
		},
		{
			name: "other_then_missing",
			batch: []sessionMessage{
				{ID: bobID, Message: "must-not-send-7"},
				{ID: "nonexistent-session-id", Message: "must-not-send-8"},
			},
			wantCode: http.StatusForbidden,
		},
		{
			name: "missing_then_other",
			batch: []sessionMessage{
				{ID: "nonexistent-session-id", Message: "must-not-send-9"},
				{ID: bobID, Message: "must-not-send-10"},
			},
			wantCode: http.StatusBadRequest,
		},
		{
			name:     "empty_batch",
			batch:    []sessionMessage{},
			wantCode: http.StatusOK,
		},
	}

	for _, tc := range tests {
		code, body := doShimRequest(shim, path.Join(shimPath, "data"), marshalDataBatch(t, tc.batch), true, "alice@example.com", nil)
		if code != tc.wantCode {
			t.Errorf("%s: /data status = %d, want %d (body: %q)", tc.name, code, tc.wantCode, body)
		}
	}

	// Pause briefly to ensure no message raced into the backend server.
	time.Sleep(50 * time.Millisecond)
	if got := snapshot(); len(got) != 0 {
		t.Fatalf("backend received leaked frames from rejected batches: %q", got)
	}

	// Same-user multi-session and multi-message batch must succeed and deliver all frames in order.
	sameUserBatch := []sessionMessage{
		{ID: aliceID1, Message: "hello-one"},
		{ID: aliceID1, Message: "hello-one-again"},
		{ID: aliceID2, Message: "hello-two"},
	}
	if code, body := doShimRequest(shim, path.Join(shimPath, "data"), marshalDataBatch(t, sameUserBatch), true, "alice@example.com", nil); code != http.StatusOK {
		t.Fatalf("same-user batch /data status = %d, want %d (body: %q)", code, http.StatusOK, body)
	}

	readMessages := func(id string, wantCount int) []string {
		var collected []string
		deadline := time.Now().Add(2 * time.Second)
		for len(collected) < wantCount && time.Now().Before(deadline) {
			code, body := doShimRequest(shim, path.Join(shimPath, "poll"), marshalSessionID(t, id), true, "alice@example.com", nil)
			if code == http.StatusRequestTimeout {
				continue
			}
			if code != http.StatusOK {
				t.Fatalf("poll(%q) status = %d, want %d (body: %q)", id, code, http.StatusOK, body)
			}
			var got []string
			if err := json.Unmarshal([]byte(body), &got); err != nil {
				t.Fatalf("json.Unmarshal poll response %q failed: %v", body, err)
			}
			collected = append(collected, got...)
		}
		return collected
	}
	if diff := cmp.Diff([]string{"hello-one", "hello-one-again"}, readMessages(aliceID1, 2)); diff != "" {
		t.Errorf("poll(%q) diff (-want +got):\n%s", aliceID1, diff)
	}
	if diff := cmp.Diff([]string{"hello-two"}, readMessages(aliceID2, 1)); diff != "" {
		t.Errorf("poll(%q) diff (-want +got):\n%s", aliceID2, diff)
	}
}

func TestShimDataOwnershipWithHeaderInjection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	backend, backendURL, snapshot := startEchoWebsocketServer(t)
	shimPath := "/websocket-shim/"
	shim := createShimChannel(
		ctx,
		backendURL.Host,
		shimPath,
		false,
		func(h http.Handler, m *metrics.MetricHandler) http.Handler { return h },
		true,
		nil,
		30*time.Second,
	)

	aliceID := mustOpenShimSession(t, shim, shimPath, backend.URL, true, "alice@example.com")
	bobID := mustOpenShimSession(t, shim, shimPath, backend.URL, true, "bob@example.com")
	defer doShimRequest(shim, path.Join(shimPath, "close"), marshalSessionID(t, aliceID), true, "alice@example.com", nil)
	defer doShimRequest(shim, path.Join(shimPath, "close"), marshalSessionID(t, bobID), true, "bob@example.com", nil)

	payload := `{"resource":{"headers":{}}}`
	mixedBatch := []sessionMessage{
		{ID: aliceID, Message: payload},
		{ID: bobID, Message: payload},
	}
	injHeaders := http.Header{"X-Test-Header": []string{"injected-val"}}
	if code, body := doShimRequest(shim, path.Join(shimPath, "data"), marshalDataBatch(t, mixedBatch), true, "alice@example.com", injHeaders); code != http.StatusForbidden {
		t.Fatalf("mixed /data with injection status = %d, want %d (body: %q)", code, http.StatusForbidden, body)
	}
	time.Sleep(50 * time.Millisecond)
	if got := snapshot(); len(got) != 0 {
		t.Fatalf("backend received leaked frames from rejected injection batch: %q", got)
	}

	// Owner's own batch still gets the header injected into resource.headers.
	ownBatch := []sessionMessage{{ID: aliceID, Message: payload}}
	if code, body := doShimRequest(shim, path.Join(shimPath, "data"), marshalDataBatch(t, ownBatch), true, "alice@example.com", injHeaders); code != http.StatusOK {
		t.Fatalf("owner /data with injection status = %d, want %d (body: %q)", code, http.StatusOK, body)
	}
	pollCode, pollBody := doShimRequest(shim, path.Join(shimPath, "poll"), marshalSessionID(t, aliceID), true, "alice@example.com", nil)
	if pollCode != http.StatusOK {
		t.Fatalf("owner /poll status = %d, want %d (body: %q)", pollCode, http.StatusOK, pollBody)
	}
	var got []string
	if err := json.Unmarshal([]byte(pollBody), &got); err != nil {
		t.Fatalf("json.Unmarshal(%q) failed: %v", pollBody, err)
	}
	wantPayload := `{"resource":{"headers":{"X-Test-Header":"injected-val"}}}`
	if diff := cmp.Diff([]string{wantPayload}, got); diff != "" {
		t.Errorf("owner /poll injected message diff (-want +got):\n%s", diff)
	}
}

func TestShimOwnershipAuthVsEmptyIsolation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	backend, backendURL, _ := startEchoWebsocketServer(t)
	shimPath := "/websocket-shim/"
	shim := createShimChannel(
		ctx,
		backendURL.Host,
		shimPath,
		false,
		func(h http.Handler, m *metrics.MetricHandler) http.Handler { return h },
		false,
		nil,
		30*time.Second,
	)

	authID := mustOpenShimSession(t, shim, shimPath, backend.URL, true, "alice@example.com")
	emptyID := mustOpenShimSession(t, shim, shimPath, backend.URL, false, "")
	defer doShimRequest(shim, path.Join(shimPath, "close"), marshalSessionID(t, authID), true, "alice@example.com", nil)
	defer doShimRequest(shim, path.Join(shimPath, "close"), marshalSessionID(t, emptyID), false, "", nil)

	// Unauthenticated callers (missing key and explicit empty string) must not access an authenticated session.
	for _, hasUser := range []bool{false, true} {
		if code, _ := doShimRequest(shim, path.Join(shimPath, "poll"), marshalSessionID(t, authID), hasUser, "", nil); code != http.StatusForbidden {
			t.Errorf("empty caller (hasUser=%v) /poll on auth session status = %d, want %d", hasUser, code, http.StatusForbidden)
		}
		if code, _ := doShimRequest(shim, path.Join(shimPath, "data"), marshalDataBatch(t, []sessionMessage{{ID: authID, Message: "x"}}), hasUser, "", nil); code != http.StatusForbidden {
			t.Errorf("empty caller (hasUser=%v) /data on auth session status = %d, want %d", hasUser, code, http.StatusForbidden)
		}
		if code, _ := doShimRequest(shim, path.Join(shimPath, "close"), marshalSessionID(t, authID), hasUser, "", nil); code != http.StatusForbidden {
			t.Errorf("empty caller (hasUser=%v) /close on auth session status = %d, want %d", hasUser, code, http.StatusForbidden)
		}
	}

	// Authenticated caller must not access an unauthenticated session.
	if code, _ := doShimRequest(shim, path.Join(shimPath, "poll"), marshalSessionID(t, emptyID), true, "alice@example.com", nil); code != http.StatusForbidden {
		t.Errorf("auth caller /poll on empty session status = %d, want %d", code, http.StatusForbidden)
	}
	if code, _ := doShimRequest(shim, path.Join(shimPath, "data"), marshalDataBatch(t, []sessionMessage{{ID: emptyID, Message: "x"}}), true, "alice@example.com", nil); code != http.StatusForbidden {
		t.Errorf("auth caller /data on empty session status = %d, want %d", code, http.StatusForbidden)
	}
	if code, _ := doShimRequest(shim, path.Join(shimPath, "close"), marshalSessionID(t, emptyID), true, "alice@example.com", nil); code != http.StatusForbidden {
		t.Errorf("auth caller /close on empty session status = %d, want %d", code, http.StatusForbidden)
	}

	// Explicit empty user context must work interchangeably with absent context key (standalone mode).
	if code, body := doShimRequest(shim, path.Join(shimPath, "data"), marshalDataBatch(t, []sessionMessage{{ID: emptyID, Message: "standalone"}}), true, "", nil); code != http.StatusOK {
		t.Errorf("standalone empty-user /data status = %d, want %d (body: %q)", code, http.StatusOK, body)
	}
	if code, body := doShimRequest(shim, path.Join(shimPath, "poll"), marshalSessionID(t, emptyID), false, "", nil); code != http.StatusOK {
		t.Errorf("standalone absent-user /poll status = %d, want %d (body: %q)", code, http.StatusOK, body)
	}
}

func TestShimOwnershipJWTRotationAndDomainSeparation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	backend, backendURL, _ := startEchoWebsocketServer(t)
	shimPath := "/websocket-shim/"
	shim := createShimChannel(
		ctx,
		backendURL.Host,
		shimPath,
		false,
		func(h http.Handler, m *metrics.MetricHandler) http.Handler { return h },
		false,
		nil,
		30*time.Second,
	)

	const sub = "accounts.example.com:98765"
	jwtOpen := encodeTestJWT(`{"alg":"RS256","typ":"JWT","kid":"k1"}`, `{"sub":"`+sub+`","groups":["g1"],"ip":"192.0.2.1"}`, "signature-epoch-1")
	jwtData := encodeTestJWT(`{"alg":"RS256","typ":"JWT","kid":"k2"}`, `{"sub":"`+sub+`","groups":["g1","g2"],"ip":"192.0.2.2","email":"alice@example.com"}`, "signature-epoch-2")
	jwtPoll := encodeTestJWT(`{"alg":"RS256","typ":"jwt"}`, `{"sub":"`+sub+`"}`, "signature-epoch-3")
	jwtClose := encodeTestJWT(`{"alg":"RS256"}`, `{"sub":"`+sub+`"}`, "signature-epoch-4")
	jwtOtherSub := encodeTestJWT(`{"alg":"RS256","typ":"JWT"}`, `{"sub":"accounts.example.com:other"}`, "signature-other")
	jwtAlgNone := encodeTestJWT(`{"alg":"none","typ":"JWT"}`, `{"sub":"`+sub+`"}`, "signature-none")

	sessionID := mustOpenShimSession(t, shim, shimPath, backend.URL, true, jwtOpen)

	// Different sub, raw literal sub, prefixed raw literal, and alg=none must all be rejected.
	for _, tc := range []struct {
		name string
		user string
	}{
		{name: "different_sub", user: jwtOtherSub},
		{name: "raw_literal_sub", user: sub},
		{name: "raw_prefixed_sub", user: "jwt-sub:" + sub},
		{name: "alg_none_same_sub", user: jwtAlgNone},
	} {
		code, body := doShimRequest(shim, path.Join(shimPath, "poll"), marshalSessionID(t, sessionID), true, tc.user, nil)
		if code != http.StatusForbidden {
			t.Errorf("%s: /poll status = %d, want %d (body: %q)", tc.name, code, http.StatusForbidden, body)
		}
		if strings.Contains(body, sub) || strings.Contains(body, jwtOpen) {
			t.Errorf("%s: /poll 403 body %q leaked JWT or subject", tc.name, body)
		}
	}

	// Same sub across rotated RS256 JWTs must succeed on /data, /poll, and /close.
	if code, body := doShimRequest(shim, path.Join(shimPath, "data"), marshalDataBatch(t, []sessionMessage{{ID: sessionID, Message: "rotated-ok"}}), true, jwtData, nil); code != http.StatusOK {
		t.Fatalf("/data with rotated JWT status = %d, want %d (body: %q)", code, http.StatusOK, body)
	}
	pollCode, pollBody := doShimRequest(shim, path.Join(shimPath, "poll"), marshalSessionID(t, sessionID), true, jwtPoll, nil)
	if pollCode != http.StatusOK {
		t.Fatalf("/poll with rotated JWT status = %d, want %d (body: %q)", pollCode, http.StatusOK, pollBody)
	}
	var got []string
	if err := json.Unmarshal([]byte(pollBody), &got); err != nil {
		t.Fatalf("json.Unmarshal(%q) failed: %v", pollBody, err)
	}
	if diff := cmp.Diff([]string{"rotated-ok"}, got); diff != "" {
		t.Errorf("/poll with rotated JWT diff (-want +got):\n%s", diff)
	}
	if code, body := doShimRequest(shim, path.Join(shimPath, "close"), marshalSessionID(t, sessionID), true, jwtClose, nil); code != http.StatusOK {
		t.Errorf("/close with rotated JWT status = %d, want %d (body: %q)", code, http.StatusOK, body)
	}
}

func TestShimOwnershipMalformedTokenRawStability(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	backend, backendURL, _ := startEchoWebsocketServer(t)
	shimPath := "/websocket-shim/"
	shim := createShimChannel(
		ctx,
		backendURL.Host,
		shimPath,
		false,
		func(h http.Handler, m *metrics.MetricHandler) http.Handler { return h },
		false,
		nil,
		30*time.Second,
	)

	malformedA := "not-a-jwt.missing-json.sigA"
	malformedB := "not-a-jwt.missing-json.sigB"
	sessionID := mustOpenShimSession(t, shim, shimPath, backend.URL, true, malformedA)

	// Different malformed value and empty caller are both rejected.
	if code, _ := doShimRequest(shim, path.Join(shimPath, "poll"), marshalSessionID(t, sessionID), true, malformedB, nil); code != http.StatusForbidden {
		t.Errorf("different malformed token /poll status = %d, want %d", code, http.StatusForbidden)
	}
	if code, _ := doShimRequest(shim, path.Join(shimPath, "poll"), marshalSessionID(t, sessionID), true, "", nil); code != http.StatusForbidden {
		t.Errorf("empty user /poll on malformed token session status = %d, want %d", code, http.StatusForbidden)
	}

	// Exact same malformed value succeeds.
	if code, body := doShimRequest(shim, path.Join(shimPath, "data"), marshalDataBatch(t, []sessionMessage{{ID: sessionID, Message: "ping"}}), true, malformedA, nil); code != http.StatusOK {
		t.Fatalf("matching malformed token /data status = %d, want %d (body: %q)", code, http.StatusOK, body)
	}
	if code, body := doShimRequest(shim, path.Join(shimPath, "poll"), marshalSessionID(t, sessionID), true, malformedA, nil); code != http.StatusOK {
		t.Fatalf("matching malformed token /poll status = %d, want %d (body: %q)", code, http.StatusOK, body)
	}
	if code, body := doShimRequest(shim, path.Join(shimPath, "close"), marshalSessionID(t, sessionID), true, malformedA, nil); code != http.StatusOK {
		t.Errorf("matching malformed token /close status = %d, want %d (body: %q)", code, http.StatusOK, body)
	}
}

func TestShimUnauthorizedPollDoesNotBlockOrKeepAliveReaper(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	backend, backendURL, _ := startEchoWebsocketServer(t)
	shimPath := "/websocket-shim/"
	idleTimeout := 200 * time.Millisecond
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

	sessionID := mustOpenShimSession(t, shim, shimPath, backend.URL, true, "alice@example.com")

	// Repeated unauthorized /poll calls must return 403 immediately and must NOT
	// refresh lastActivityTime, so the inactivity reaper still closes the session.
	deadline := time.Now().Add(5 * time.Second)
	reaped := false
	for time.Now().Before(deadline) {
		code, _ := doShimRequest(shim, path.Join(shimPath, "poll"), marshalSessionID(t, sessionID), true, "mallory@example.com", nil)
		if code == http.StatusBadRequest {
			reaped = true
			break
		}
		if code != http.StatusForbidden {
			t.Fatalf("other-user /poll status = %d, want 403 before reap or 400 after reap", code)
		}
		time.Sleep(40 * time.Millisecond)
	}
	if !reaped {
		t.Fatalf("session %q was not reaped within 5s while otherUser polled it", sessionID)
	}

	// Owner now observes 400 Bad Request because the reaper removed the idle session.
	if code, _ := doShimRequest(shim, path.Join(shimPath, "poll"), marshalSessionID(t, sessionID), true, "alice@example.com", nil); code != http.StatusBadRequest {
		t.Errorf("owner /poll after idle reap status = %d, want %d", code, http.StatusBadRequest)
	}
}

func TestShimUnauthorizedPollDoesNotDeleteClosedSession(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	closed := make(chan struct{})
	upgrader := websocket.Upgrader{}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		conn.Close()
		close(closed)
	}))
	defer backend.Close()
	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatalf("url.Parse(%q) failed: %v", backend.URL, err)
	}

	shimPath := "/websocket-shim/"
	shim := createShimChannel(
		ctx,
		backendURL.Host,
		shimPath,
		false,
		func(h http.Handler, m *metrics.MetricHandler) http.Handler { return h },
		false,
		nil,
		30*time.Second,
	)

	sessionID := mustOpenShimSession(t, shim, shimPath, backend.URL, true, "alice@example.com")
	<-closed
	// Wait slightly so the reader goroutine finishes observing EOF and closes serverMessages.
	time.Sleep(50 * time.Millisecond)

	// Unauthorized caller gets 403 and must NOT remove the closed entry.
	if code, _ := doShimRequest(shim, path.Join(shimPath, "poll"), marshalSessionID(t, sessionID), true, "bob@example.com", nil); code != http.StatusForbidden {
		t.Errorf("other-user /poll on backend-closed session status = %d, want %d", code, http.StatusForbidden)
	}
	// Repeat check confirms the session entry is still retained for the owner.
	if code, _ := doShimRequest(shim, path.Join(shimPath, "poll"), marshalSessionID(t, sessionID), true, "bob@example.com", nil); code != http.StatusForbidden {
		t.Errorf("second other-user /poll on backend-closed session status = %d, want %d", code, http.StatusForbidden)
	}
	// Owner receives 400 indicating the closed session and removes it.
	code, body := doShimRequest(shim, path.Join(shimPath, "poll"), marshalSessionID(t, sessionID), true, "alice@example.com", nil)
	if code != http.StatusBadRequest {
		t.Errorf("owner /poll on backend-closed session status = %d, want %d (body: %q)", code, http.StatusBadRequest, body)
	}
	if !strings.Contains(body, "closed session") {
		t.Errorf("owner /poll body = %q, want message mentioning closed session", body)
	}
}

func TestShimConcurrentMultiUserSessions(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	backend, backendURL, _ := startEchoWebsocketServer(t)
	shimPath := "/websocket-shim/"
	shim := createShimChannel(
		ctx,
		backendURL.Host,
		shimPath,
		false,
		func(h http.Handler, m *metrics.MetricHandler) http.Handler { return h },
		false,
		nil,
		30*time.Second,
	)

	const numUsers = 10
	type userSession struct {
		user string
		id   string
	}
	sessions := make([]userSession, numUsers)
	var wg sync.WaitGroup
	for i := 0; i < numUsers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			user := fmt.Sprintf("user-%d@example.com", i)
			code, body := doShimRequest(shim, path.Join(shimPath, "open"), backend.URL, true, user, nil)
			if code != http.StatusOK {
				t.Errorf("user %q /open status = %d, want %d (body: %q)", user, code, http.StatusOK, body)
				return
			}
			var opened sessionMessage
			if err := json.Unmarshal([]byte(body), &opened); err != nil {
				t.Errorf("user %q /open unmarshal failed: %v", user, err)
				return
			}
			if !sessionIDHexPattern.MatchString(opened.ID) {
				t.Errorf("user %q opened session ID = %q, want 32 hex chars", user, opened.ID)
			}
			sessions[i] = userSession{user: user, id: opened.ID}
		}()
	}
	wg.Wait()

	// Exercise concurrent owner data/poll alongside cross-user rejection attempts.
	for i := 0; i < numUsers; i++ {
		i := i
		if sessions[i].id == "" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			own := sessions[i]
			peer := sessions[(i+1)%numUsers]
			msg := fmt.Sprintf("hello-from-%d", i)
			batch, err := json.Marshal([]sessionMessage{{ID: own.id, Message: msg}})
			if err != nil {
				t.Errorf("marshal batch failed: %v", err)
				return
			}
			if code, body := doShimRequest(shim, path.Join(shimPath, "data"), string(batch), true, own.user, nil); code != http.StatusOK {
				t.Errorf("owner %q /data status = %d, want %d (body: %q)", own.user, code, http.StatusOK, body)
				return
			}
			if peer.id != "" {
				peerPoll, _ := json.Marshal(&sessionMessage{ID: peer.id})
				if code, _ := doShimRequest(shim, path.Join(shimPath, "poll"), string(peerPoll), true, own.user, nil); code != http.StatusForbidden {
					t.Errorf("user %q /poll on peer %q status = %d, want %d", own.user, peer.user, code, http.StatusForbidden)
				}
			}
			ownPoll, _ := json.Marshal(&sessionMessage{ID: own.id})
			code, body := doShimRequest(shim, path.Join(shimPath, "poll"), string(ownPoll), true, own.user, nil)
			if code != http.StatusOK {
				t.Errorf("owner %q /poll status = %d, want %d (body: %q)", own.user, code, http.StatusOK, body)
				return
			}
			var got []string
			if err := json.Unmarshal([]byte(body), &got); err != nil {
				t.Errorf("owner %q /poll unmarshal %q failed: %v", own.user, body, err)
				return
			}
			if diff := cmp.Diff([]string{msg}, got); diff != "" {
				t.Errorf("owner %q /poll diff (-want +got):\n%s", own.user, diff)
			}
		}()
	}
	wg.Wait()

	for _, s := range sessions {
		if s.id == "" {
			continue
		}
		if code, body := doShimRequest(shim, path.Join(shimPath, "close"), marshalSessionID(t, s.id), true, s.user, nil); code != http.StatusOK {
			t.Errorf("owner %q /close status = %d, want %d (body: %q)", s.user, code, http.StatusOK, body)
		}
	}
}
