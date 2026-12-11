/*
Copyright 2017 Google Inc. All rights reserved.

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
	"context"
	"errors"
	"io"
	"io/ioutil"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/compute/metadata"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

func TestParseRequests(t *testing.T) {
	mockEmptyPendingRequestsResponse := &http.Response{
		StatusCode: http.StatusOK,
		Body:       ioutil.NopCloser(strings.NewReader("")),
	}
	emptyPendingRequests, err := parseRequestIDs(mockEmptyPendingRequestsResponse, nil)
	if err != nil {
		t.Fatal(err)
	}
	if emptyPendingRequests == nil || len(emptyPendingRequests) > 0 {
		t.Fatal("Unexpected response for empty pending requests")
	}

	mockNoPendingRequestsResponse := &http.Response{
		StatusCode:    http.StatusOK,
		ContentLength: 2,
		Body:          ioutil.NopCloser(strings.NewReader("[]")),
	}
	noPendingRequests, err := parseRequestIDs(mockNoPendingRequestsResponse, nil)
	if err != nil {
		t.Fatal(err)
	}
	if noPendingRequests == nil || len(noPendingRequests) > 0 {
		t.Fatal("Unexpected response for no pending requests")
	}

	mockFailedPendingRequestsResponse := &http.Response{
		StatusCode:    http.StatusInternalServerError,
		ContentLength: 6,
		Body:          ioutil.NopCloser(strings.NewReader("whoops")),
	}
	failedPendingRequests, err := parseRequestIDs(mockFailedPendingRequestsResponse, nil)
	if failedPendingRequests != nil {
		t.Fatal("Unexpected response for failed pending requests response")
	}
	if !strings.Contains(err.Error(), "whoops") {
		t.Fatal("Failed to cascade error message")
	}

	mockNormalPendingRequestsResponse := &http.Response{
		StatusCode:    http.StatusOK,
		ContentLength: 10,
		Body:          ioutil.NopCloser(strings.NewReader("[\"A\", \"B\"]")),
	}
	normalPendingRequests, err := parseRequestIDs(mockNormalPendingRequestsResponse, nil)
	if err != nil {
		t.Fatal(err)
	}
	if normalPendingRequests[0] != "A" || normalPendingRequests[1] != "B" {
		t.Fatal("Unexpected response for normal pending requests")
	}
}

func TestParseRequestFromProxyResponse(t *testing.T) {
	mockFailedProxyResponse := &http.Response{
		StatusCode:    http.StatusInternalServerError,
		ContentLength: 6,
		Body:          ioutil.NopCloser(strings.NewReader("whoops")),
	}
	failedRequest, err := parseRequestFromProxyResponse("uh", "oh", mockFailedProxyResponse, nil)
	if failedRequest != nil {
		t.Fatal("Unexpected response for failed proxy response")
	}
	if err == nil {
		t.Fatal("Failed to report proxy error")
	}

	mockForwardedRequest, err := http.NewRequest(http.MethodGet, "/", strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	requestReader, requestWriter := io.Pipe()
	go func() {
		mockForwardedRequest.Write(requestWriter)
		requestWriter.Close()
	}()
	mockResponseHeader := make(http.Header)
	mockProxyResponse := &http.Response{
		StatusCode:    http.StatusOK,
		ContentLength: 0,
		Header:        mockResponseHeader,
		Body:          requestReader,
	}
	mockResponseHeader.Add(HeaderUserID, "someone")
	mockStartTime := time.Now()
	mockResponseHeader.Add(HeaderRequestStartTime, mockStartTime.Format(time.RFC3339Nano))

	forwardedRequest, err := parseRequestFromProxyResponse("some-backend", "some-request", mockProxyResponse, nil)
	if err != nil {
		t.Fatal(err)
	}
	if forwardedRequest.BackendID != "some-backend" || forwardedRequest.RequestID != "some-request" || forwardedRequest.User != "someone" || !(forwardedRequest.StartTime.Equal(mockStartTime)) {
		t.Fatal("Unexpected request parsed from a proxy response")
	}
}

func TestListPendingRequestsServerTimeout(t *testing.T) {
	tests := []struct {
		name          string
		serverTimeout time.Duration
		wantHeader    string
	}{
		{name: "NoServerTimeout", serverTimeout: 0, wantHeader: ""},
		{name: "ServerTimeout", serverTimeout: 5 * time.Second, wantHeader: "5s"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotPath, gotBackendID, gotHeader string
			proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				gotBackendID = r.Header.Get(HeaderBackendID)
				gotHeader = r.Header.Get(HeaderListPendingTimeout)
				w.Write([]byte(`["request-1"]`))
			}))
			defer proxyServer.Close()

			got, err := ListPendingRequestsWithServerTimeout(context.Background(), proxyServer.Client(), proxyServer.URL+"/", "backend", nil, tc.serverTimeout)
			if err != nil {
				t.Fatalf("ListPendingRequestsWithServerTimeout() failed: %v", err)
			}
			if diff := cmp.Diff([]string{"request-1"}, got); diff != "" {
				t.Errorf("ListPendingRequestsWithServerTimeout() returned unexpected request IDs (-want +got):\n%s", diff)
			}
			if want := "/agent/pending"; gotPath != want {
				t.Errorf("Request path = %q, want %q", gotPath, want)
			}
			if want := "backend"; gotBackendID != want {
				t.Errorf("%s header = %q, want %q", HeaderBackendID, gotBackendID, want)
			}
			if gotHeader != tc.wantHeader {
				t.Errorf("%s header = %q, want %q", HeaderListPendingTimeout, gotHeader, tc.wantHeader)
			}
		})
	}
}

func TestReadRequestWithRetries(t *testing.T) {
	mockFwdReq, err := http.NewRequest(http.MethodGet, "/", strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	try := 0
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.URL.Path, "/agent/request"; got != want {
			t.Errorf("Wrong request path: got %v, want %v", got, want)
			http.Error(w, "Wrong request path", http.StatusInternalServerError)
			return
		}
		try++
		if try == 1 {
			// Simulate an error on first attempt - violating redirect policy.
			http.Redirect(w, r, r.URL.String(), http.StatusMovedPermanently)
			return
		}
		if try == 2 {
			// Simulate an error on second attempt - proxy internal error.
			http.Error(w, "Proxy internal error", http.StatusInternalServerError)
			return
		}
		w.Header().Set(HeaderUserID, "someone")
		w.Header().Set(HeaderRequestStartTime, time.Now().Format(time.RFC3339Nano))
		w.WriteHeader(http.StatusOK)
		mockFwdReq.Write(w)
	}))
	defer proxyServer.Close()
	proxyClient := proxyServer.Client()
	proxyClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return errors.New("no redirects")
	}
	proxyHost := proxyServer.URL + "/"
	var gotFwdReq *ForwardedRequest
	callback := func(client *http.Client, fr *ForwardedRequest) error {
		gotFwdReq = fr
		return nil
	}

	err = ReadRequest(proxyClient, proxyHost, "backend", "request", callback, nil)
	if err != nil {
		t.Fatal(err)
	}

	if got, want := gotFwdReq.User, "someone"; got != want {
		t.Errorf("Unexpected user in read request: got %v, want %v", got, want)
	}
}

func TestBufferedReadSeeker(t *testing.T) {
	r := bytes.NewReader([]byte{1, 2, 3, 4, 5, 6, 7, 8, 9})
	brs := newBufferedReadSeeker(r, 5)
	p1 := make([]byte, 4)
	p2 := make([]byte, 6)
	wantN := 2
	wantO := int64(0)

	// Pass 1: read 2 + 2 = 4 bytes, which is less than buffer size.
	if gotN, gotErr := brs.Read(p1[0:2]); gotN != wantN || gotErr != nil {
		t.Errorf("Read(pass 1 part 1): got %v, %v; want %v, %v", gotN, gotErr, wantN, nil)
	}
	if gotN, gotErr := brs.Read(p1[2:4]); gotN != wantN || gotErr != nil {
		t.Errorf("Read(pass 1 part 2): got %v, %v; want %v, %v", gotN, gotErr, wantN, nil)
	}
	// Reset offset to 0: succeeds because the buffer has not been filled up.
	if gotO, gotErr := brs.Seek(0, io.SeekStart); gotO != wantO || gotErr != nil {
		t.Errorf("Seek(buffer not filled up): got %v, %v; want %v, %v", gotO, gotErr, wantO, nil)
	}
	// Pass 2: read 2 + 2 + 2 = 6 bytes, which exceeds buffer size.
	if gotN, gotErr := brs.Read(p2[0:2]); gotN != wantN || gotErr != nil {
		t.Errorf("Read(pass 2 part 1): got %v, %v; want %v, %v", gotN, gotErr, wantN, nil)
	}
	if gotN, gotErr := brs.Read(p2[2:4]); gotN != wantN || gotErr != nil {
		t.Errorf("Read(pass 2 part 2): got %v, %v; want %v, %v", gotN, gotErr, wantN, nil)
	}
	if gotN, gotErr := brs.Read(p2[4:6]); gotN != wantN || gotErr != nil {
		t.Errorf("Read(pass 2 part 3): got %v, %v; want %v, %v", gotN, gotErr, wantN, nil)
	}
	// Reset offset to 0: fails because the buffer has been filled up.
	if gotO, gotErr := brs.Seek(0, io.SeekStart); gotErr == nil {
		t.Errorf("Seek(buffer filled up): got %v, %v; want error", gotO, gotErr)
	}

	if got, want := p1, []byte{1, 2, 3, 4}; !bytes.Equal(got, want) {
		t.Errorf("Unexpected values read in pass 1: got %v, want %v", got, want)
	}
	if got, want := p2, []byte{1, 2, 3, 4, 5, 6}; !bytes.Equal(got, want) {
		t.Errorf("Unexpected values read in pass 2: got %v, want %v", got, want)
	}
}

func TestStreamingResponseWriter(t *testing.T) {
	testCases := []struct {
		Description      string
		Request          *http.Request
		Handler          http.Handler
		WantResponse     *http.Response
		WantResponseBody string
	}{
		{
			Description: "Empty response",
			Request:     &http.Request{},
			Handler:     http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
			WantResponse: &http.Response{
				Status:     http.StatusText(http.StatusOK),
				StatusCode: http.StatusOK,
				Header:     http.Header{},
			},
			WantResponseBody: "",
		},
		{
			Description: "HTTP/1.1 Request",
			Request: &http.Request{
				ProtoMajor: 1,
				ProtoMinor: 1,
				Proto:      "HTTP/1.1",
			},
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
			WantResponse: &http.Response{
				Proto:      "HTTP/1.1",
				ProtoMajor: 1,
				ProtoMinor: 1,
				Status:     http.StatusText(http.StatusOK),
				StatusCode: http.StatusOK,
				Header:     http.Header{},
			},
			WantResponseBody: "",
		},
		{
			Description: "HTTP/2 Request",
			Request: &http.Request{
				ProtoMajor: 2,
				Proto:      "HTTP/2",
			},
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
			WantResponse: &http.Response{
				Proto:      "HTTP/2",
				ProtoMajor: 2,
				Status:     http.StatusText(http.StatusOK),
				StatusCode: http.StatusOK,
				Header:     http.Header{},
			},
			WantResponseBody: "",
		},
		{
			Description: "Declared trailer",
			Request:     &http.Request{},
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Add("Trailer", "Foo")
				w.Write([]byte("OK"))
				w.Header().Add("Foo", "Bar")
			}),
			WantResponse: &http.Response{
				Status:     http.StatusText(http.StatusOK),
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Trailer: http.Header{
					"Foo": []string{"Bar"},
				},
			},
			WantResponseBody: "OK",
		},
		{
			Description: "Coalesced trailer",
			Request:     &http.Request{},
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Add("Trailer", "Foo, Bar")
				w.Write([]byte("OK"))
				w.Header().Add("Foo", "Baz")
				w.Header().Add("Bar", "Baz")
			}),
			WantResponse: &http.Response{
				Status:     http.StatusText(http.StatusOK),
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Trailer: http.Header{
					"Foo": []string{"Baz"},
					"Bar": []string{"Baz"},
				},
			},
			WantResponseBody: "OK",
		},
		{
			Description: "Undeclared trailer",
			Request:     &http.Request{},
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte("OK"))
				w.Header().Add("Trailer:Foo", "Bar")
			}),
			WantResponse: &http.Response{
				Status:     http.StatusText(http.StatusOK),
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Trailer: http.Header{
					"Foo": []string{"Bar"},
				},
			},
			WantResponseBody: "OK",
		},
		{
			Description: "Filter hop headers",
			Request:     &http.Request{},
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Add("A", "B")
				w.Header().Add("C", "D")
				w.Header().Add("Connection", "FooBar")
				w.Header().Add("Trailer", "Foo")
				w.Write([]byte("OK"))
				w.Header().Add("Foo", "Bar")
			}),
			WantResponse: &http.Response{
				Status:     http.StatusText(http.StatusOK),
				StatusCode: http.StatusOK,
				Header: http.Header{
					"A": []string{"B"},
					"C": []string{"D"},
				},
				Trailer: http.Header{
					"Foo": []string{"Bar"},
				},
			},
			WantResponseBody: "OK",
		},
		{
			Description: "Filter hop trailers",
			Request:     &http.Request{},
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Add("Trailer", "Foo")
				w.Header().Add("Trailer", "Connection")
				w.Write([]byte("OK"))
				w.Header().Add("Foo", "Bar")
				w.Header().Add("Connection", "FooBar")
				w.Header().Add("Trailer:Baz", "Bat")
				w.Header().Add("Trailer:Upgrade", "BarFoo")
			}),
			WantResponse: &http.Response{
				Status:     http.StatusText(http.StatusOK),
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Trailer: http.Header{
					"Foo": []string{"Bar"},
					"Baz": []string{"Bat"},
				},
			},
			WantResponseBody: "OK",
		},
		{
			Description: "Error response",
			Request:     &http.Request{},
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Add("Trailer", "Foo")
				w.Header().Add("Trailer", "Connection")
				http.Error(w, "test error", http.StatusInternalServerError)
				w.Header().Add("Foo", "Bar")
				w.Header().Add("Connection", "FooBar")
				w.Header().Add("Trailer:Baz", "Bat")
				w.Header().Add("Trailer:Upgrade", "BarFoo")
			}),
			WantResponse: &http.Response{
				Status:     http.StatusText(http.StatusInternalServerError),
				StatusCode: http.StatusInternalServerError,
				Header: http.Header{
					"Content-Type":           {"text/plain; charset=utf-8"},
					"X-Content-Type-Options": {"nosniff"},
				},
				Trailer: http.Header{
					"Foo": []string{"Bar"},
					"Baz": []string{"Bat"},
				},
			},
			WantResponseBody: "test error\n",
		},
	}
	for _, testCase := range testCases {
		respChan := make(chan *http.Response, 1)
		rw := NewStreamingResponseWriter(respChan, testCase.Request)
		go func() {
			testCase.Handler.ServeHTTP(rw, testCase.Request)
			rw.Close()
		}()
		resp := <-respChan
		defer resp.Body.Close()
		if diff := cmp.Diff(resp, testCase.WantResponse, cmpopts.IgnoreFields(http.Response{}, "Body", "Trailer")); len(diff) > 0 {
			t.Errorf("Unexpected diff in response for %q: %s", testCase.Description, diff)
		}
		gotBody, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Errorf("Failure reading the response body for %q: %v", testCase.Description, err)
		} else if got, want := string(gotBody), testCase.WantResponseBody; got != want {
			t.Errorf("Unexpected response body for %q: got %q, want %q", testCase.Description, got, want)
		}
		lessFunc := func(a, b string) bool {
			return a < b
		}
		if diff := cmp.Diff(testCase.WantResponse.Trailer, resp.Trailer, cmpopts.SortMaps(lessFunc), cmpopts.SortSlices(lessFunc), cmpopts.EquateEmpty()); len(diff) > 0 {
			t.Errorf("Unexpected diff for trailers for %q: %s", testCase.Description, diff)
		}
	}
}

func TestResponseForwarder(t *testing.T) {
	const (
		backendID      = "backend"
		requestID      = "request"
		endUserMessage = "hello"
		backendMessage = "ok"
	)
	expectedResponse := strings.Join([]string{endUserMessage, backendMessage}, "\n")
	endUserRequest := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(endUserMessage))
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response, err := http.ReadResponse(bufio.NewReader(r.Body), endUserRequest)
		if err != nil {
			t.Errorf("Failure reading the proxied response: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if got, want := response.Proto, endUserRequest.Proto; got != want {
			t.Errorf("Unexpected response proto: got %q, want %q", got, want)
		}
		responseBytes, err := ioutil.ReadAll(response.Body)
		if err != nil {
			t.Errorf("Failure reading the response body: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if got, want := string(responseBytes), expectedResponse; got != want {
			t.Errorf("Unexpected backend response; got %q, want %q", got, want)
		}
		w.Write([]byte("ok"))
	}))
	defer proxyServer.Close()
	proxyClient := proxyServer.Client()
	responseForwarder, err := NewResponseForwarder(proxyClient, proxyServer.URL+"/", backendID, requestID, endUserRequest, nil)
	if err != nil {
		t.Fatal(err)
	}

	backendHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestBytes, err := ioutil.ReadAll(r.Body)
		if err != nil {
			t.Errorf("Failure reading the proxied request: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		respMessage := strings.Join([]string{string(requestBytes), backendMessage}, "\n")
		w.Write([]byte(respMessage))
	})
	backendHandler.ServeHTTP(responseForwarder, endUserRequest)
	if err := responseForwarder.Close(); err != nil {
		t.Errorf("failed to close the response forwarder: %v", err)
	}
}

func TestResponseForwarderWithProxyHangup(t *testing.T) {
	const (
		backendID      = "backend"
		requestID      = "request"
		endUserMessage = "hello"
		backendMessage = "ok"
	)
	endUserRequest := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(endUserMessage))
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ioutil.ReadAll(r.Body)
	}))
	defer proxyServer.Close()
	proxyClient := proxyServer.Client()
	responseForwarder, err := NewResponseForwarder(proxyClient, proxyServer.URL+"/", backendID, requestID, endUserRequest, nil)
	if err != nil {
		t.Fatal(err)
	}

	backendHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Kill the proxy server, forcing the response forwarding to fail
		proxyServer.Close()
		w.Write([]byte("ok"))
	})
	backendHandler.ServeHTTP(responseForwarder, endUserRequest)
	if err := responseForwarder.Close(); err == nil {
		t.Errorf("missing expected error forwarding to a closed proxy")
	}
}

func TestResponseForwarderWithRequestCancellation(t *testing.T) {
	const (
		backendID      = "backend"
		requestID      = "request"
		endUserMessage = "hello"
		backendMessage = "ok"
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	endUserRequest := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(endUserMessage)).WithContext(ctx)
	errsChan := make(chan error, 1)
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(errsChan)
		if _, err := ioutil.ReadAll(r.Body); err != nil {
			errsChan <- err
		}
	}))
	defer proxyServer.Close()
	defer proxyServer.CloseClientConnections()
	proxyClient := proxyServer.Client()
	rf, err := NewResponseForwarder(proxyClient, proxyServer.URL+"/", backendID, requestID, endUserRequest, nil)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	rf.WriteHeader(http.StatusOK)
	_, err = rf.Write([]byte(http.StatusText(http.StatusOK)))
	if got, want := err, io.ErrClosedPipe; got != want {
		t.Errorf("Unexepcted error writing a response for a cancelled request: got %v, want %v", got, want)
	}
	select {
	case err := <-errsChan:
		if err != nil {
			t.Errorf("Unexpected error reading the posted proxy request body: %+v", err)
		}
	case <-time.After(time.Second):
		t.Errorf("Timeout waiting for the proxy request to be posted")
	}
}

func TestResponseForwarderWithRetries(t *testing.T) {
	endUserRequest := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("hello"))
	try := 0
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		try++
		if try == 1 {
			// Simulate an error on first attempt - violating redirect policy.
			w.WriteHeader(http.StatusMovedPermanently)
			return
		}
		if try == 2 {
			// Simulate an error on second attempt - proxy internal error.
			http.Error(w, "Proxy internal error", http.StatusInternalServerError)
			return
		}
		response, err := http.ReadResponse(bufio.NewReader(r.Body), endUserRequest)
		if err != nil {
			t.Errorf("Failure reading the proxied response: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		responseBytes, err := ioutil.ReadAll(response.Body)
		if err != nil {
			t.Errorf("Failure reading the response body: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if got, want := string(responseBytes), "test backend response"; got != want {
			t.Errorf("Unexpected backend response; got %q, want %q", got, want)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer proxyServer.Close()
	proxyClient := proxyServer.Client()
	proxyClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return errors.New("no redirects")
	}
	responseForwarder, err := NewResponseForwarder(proxyClient, proxyServer.URL+"/", "backend", "request", endUserRequest, nil)
	if err != nil {
		t.Fatal(err)
	}

	backendHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("test backend response"))
	})
	backendHandler.ServeHTTP(responseForwarder, endUserRequest)
	if err := responseForwarder.Close(); err != nil {
		t.Errorf("failed to close the response forwarder: %v", err)
	}
}

func TestResponseForwarderHTTP2(t *testing.T) {
	const (
		backendID      = "backend"
		requestID      = "request"
		endUserMessage = "hello"
		backendMessage = "ok"
	)
	expectedResponse := strings.Join([]string{endUserMessage, backendMessage}, "\n")
	endUserRequest := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(endUserMessage))
	endUserRequest.Proto = "HTTP/2.0"
	endUserRequest.ProtoMajor = 2
	endUserRequest.ProtoMinor = 0
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response, err := http.ReadResponse(bufio.NewReader(r.Body), endUserRequest)
		if err != nil {
			t.Errorf("Failure reading the proxied response: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if got, want := response.Proto, endUserRequest.Proto; got != want {
			t.Errorf("Unexpected response proto: got %q, want %q", got, want)
		}
		responseBytes, err := ioutil.ReadAll(response.Body)
		if err != nil {
			t.Errorf("Failure reading the response body: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if got, want := string(responseBytes), expectedResponse; got != want {
			t.Errorf("Unexpected backend response; got %q, want %q", got, want)
		}
		w.Write([]byte("ok"))
	}))
	defer proxyServer.Close()
	proxyClient := proxyServer.Client()
	responseForwarder, err := NewResponseForwarder(proxyClient, proxyServer.URL+"/", backendID, requestID, endUserRequest, nil)
	if err != nil {
		t.Fatal(err)
	}

	backendHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestBytes, err := ioutil.ReadAll(r.Body)
		if err != nil {
			t.Errorf("Failure reading the proxied request: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		respMessage := strings.Join([]string{string(requestBytes), backendMessage}, "\n")
		w.Write([]byte(respMessage))
	})
	backendHandler.ServeHTTP(responseForwarder, endUserRequest)
	if err := responseForwarder.Close(); err != nil {
		t.Errorf("failed to close the response forwarder: %v", err)
	}
}

func TestExponentialBackoffDurationDoesntOverflow(t *testing.T) {
	maxRetry := uint(40)

	prevDuration := time.Nanosecond * 0

	for i := uint(0); i < maxRetry; i++ {
		i := ExponentialBackoffDuration(i)

		// Get the minimum acceptable % of the previous retry duration.
		minAcceptablePercentage := float64(1 - 2*JitterPercent)

		// Have to multiply and divide by 100 because time.Duration can't handle
		// floats
		if i < (prevDuration*time.Duration(minAcceptablePercentage*100))/100 {
			t.Errorf("duration shrank too much. Old: %d, Curr: %d", prevDuration, i)
		}

		prevDuration = i
	}
}

func TestHasVMServiceAccount(t *testing.T) {
	origOnGCE, origMetadataGet, origBackoffSleep, origNow := onGCE, metadataGet, backoffSleep, now
	defer func() {
		onGCE, metadataGet, backoffSleep, now = origOnGCE, origMetadataGet, origBackoffSleep, origNow
	}()

	transientErr := errors.New("dial tcp 169.254.169.254:80: connect: network is unreachable")
	notDefinedErr := metadata.NotDefinedError("instance/service-accounts/default/email")

	for _, tc := range []struct {
		name     string
		required bool
		isOnGCE  bool
		// errs are returned by successive metadataGet calls; once exhausted,
		// metadataGet succeeds.
		errs []error
		// sleep is how far the fake clock advances on each backoffSleep call.
		sleep        time.Duration
		want         bool
		wantAttempts int
		wantRetries  []uint
	}{
		{
			name:         "not_on_gce",
			isOnGCE:      false,
			want:         false,
			wantAttempts: 0,
		},
		{
			name:         "retries_transient_errors",
			isOnGCE:      true,
			errs:         []error{transientErr, transientErr, transientErr},
			sleep:        time.Second,
			want:         true,
			wantAttempts: 4,
			wantRetries:  []uint{0, 1, 2},
		},
		{
			name:         "gives_up_after_timeout",
			isOnGCE:      true,
			errs:         []error{transientErr, transientErr, transientErr, transientErr},
			sleep:        vmServiceAccountRetryTimeout / 2,
			want:         false,
			wantAttempts: 3,
			wantRetries:  []uint{0, 1},
		},
		{
			name:         "does_not_retry_missing_service_account",
			isOnGCE:      true,
			errs:         []error{notDefinedErr},
			sleep:        time.Second,
			want:         false,
			wantAttempts: 1,
		},
		{
			name:         "required_skips_gce_check_and_retries_past_timeout",
			required:     true,
			isOnGCE:      false,
			errs:         []error{transientErr, notDefinedErr, transientErr, transientErr},
			sleep:        vmServiceAccountRetryTimeout,
			want:         true,
			wantAttempts: 5,
			wantRetries:  []uint{0, 1, 2, 3},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts int
			var retries []uint
			clock := time.Unix(0, 0)
			now = func() time.Time { return clock }
			onGCE = func() bool {
				if tc.required {
					t.Error("onGCE() called when the VM identity is required")
				}
				return tc.isOnGCE
			}
			backoffSleep = func(r uint) {
				retries = append(retries, r)
				clock = clock.Add(tc.sleep)
			}
			metadataGet = func(suffix string) (string, error) {
				if got, want := suffix, "instance/service-accounts/default/email"; got != want {
					t.Fatalf("metadataGet(%q): got suffix %q, want %q", suffix, got, want)
				}
				attempts++
				if attempts <= len(tc.errs) {
					return "", tc.errs[attempts-1]
				}
				return "default@developer.gserviceaccount.com", nil
			}

			if got := hasVMServiceAccount(tc.required); got != tc.want {
				t.Errorf("hasVMServiceAccount(%v) = %v, want %v", tc.required, got, tc.want)
			}
			if attempts != tc.wantAttempts {
				t.Errorf("hasVMServiceAccount(%v) attempts = %d, want %d", tc.required, attempts, tc.wantAttempts)
			}
			if diff := cmp.Diff(tc.wantRetries, retries); diff != "" {
				t.Errorf("hasVMServiceAccount(%v) retries diff (-want +got):\n%s", tc.required, diff)
			}
		})
	}

	t.Run("disable_gce_vm_short_circuits", func(t *testing.T) {
		onGCE = func() bool {
			t.Fatal("onGCE() called when disableGCEVM is true")
			return true
		}
		if got := RoundTripperWithVMIdentity(context.Background(), http.DefaultTransport, "https://proxy/", true); got != http.DefaultTransport {
			t.Errorf("RoundTripperWithVMIdentity(..., disableGCEVM=true) = %v, want %v", got, http.DefaultTransport)
		}
	})
}

func TestUserIDContext(t *testing.T) {
	if got, ok := UserIDFromContext(context.Background()); ok || got != "" {
		t.Errorf("UserIDFromContext(Background) = (%q, %v), want (\"\", false)", got, ok)
	}

	tests := []struct {
		name   string
		userID string
	}{
		{name: "empty_string", userID: ""},
		{name: "email", userID: "alice@example.com"},
		{name: "whitespace", userID: "   "},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			ctx := ContextWithUserID(context.Background(), tc.userID)
			if got, ok := UserIDFromContext(ctx); !ok || got != tc.userID {
				t.Errorf("UserIDFromContext(ContextWithUserID(bg, %q)) = (%q, %v), want (%q, true)", tc.userID, got, ok, tc.userID)
			}
		})
	}

	base := ContextWithUserID(context.Background(), "alice@example.com")
	overridden := ContextWithUserID(base, "bob@example.com")
	if got, ok := UserIDFromContext(overridden); !ok || got != "bob@example.com" {
		t.Errorf("UserIDFromContext(overridden) = (%q, %v), want (\"bob@example.com\", true)", got, ok)
	}
	if got, ok := UserIDFromContext(base); !ok || got != "alice@example.com" {
		t.Errorf("UserIDFromContext(base) = (%q, %v), want (\"alice@example.com\", true)", got, ok)
	}
}
