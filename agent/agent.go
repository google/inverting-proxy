/*
Copyright 2016 Google Inc. All rights reserved.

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

// Command agent forwards requests from an inverting proxy to a backend server.
//
// To build, run:
//
//    $ make
//
// And to use, run:
//
//    $ $(GOPATH)/bin/proxy-forwarding-agent -proxy <proxy-url> -backend <backend-ID>

package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httputil"
	"net/url"
	runtimedebug "runtime/debug"
	"strings"
	"sync/atomic"
	"time"

	"github.com/golang/groupcache/lru"
	"golang.org/x/net/http2"
	"golang.org/x/net/publicsuffix"
	"golang.org/x/oauth2/google"
	compute "google.golang.org/api/compute/v1"

	"github.com/google/inverting-proxy/agent/banner"
	"github.com/google/inverting-proxy/agent/metrics"
	"github.com/google/inverting-proxy/agent/sessions"
	"github.com/google/inverting-proxy/agent/utils"
	"github.com/google/inverting-proxy/agent/websockets"
)

const (
	requestCacheLimit   = 1000
	emailScope          = "email"
	headerAuthorization = "Authorization"

	// statusServerTimeout limits how long the local status server takes to read
	// a request and to write its response, and how long it keeps an idle
	// connection open.
	statusServerTimeout = 5 * time.Second

	// healthStalenessTimeoutFactor is how many --proxy-timeout intervals may pass
	// since the last successful poll before /healthz reports unhealthy.
	healthStalenessTimeoutFactor = 3

	// initialPollServerTimeout is how long the agent asks the proxy server to
	// wait for pending requests before the first poll succeeds. It is short so
	// that /healthz can report healthy soon after startup, even if there are no
	// pending requests.
	initialPollServerTimeout = 5 * time.Second
)

var (
	proxy                     = flag.String("proxy", "", "URL (including scheme) of the inverting proxy")
	proxyTimeout              = flag.Duration("proxy-timeout", 60*time.Second, "Timeout for polling the inverting proxy for new requests")
	requestForwardingTimeout  = flag.Duration("request-forwarding-timeout", 0*time.Second, "Timeout for forwarding individual requests to the backend and returning a response (matches proxy-timeout by default)")
	host                      = flag.String("host", "localhost:8080", "Hostname (including port) of the backend server")
	forceHTTP2                = flag.Bool("force-http2", false, "Force connections to the backend host to be performed using HTTP/2")
	backendID                 = flag.String("backend", "", "Unique ID for this backend.")
	debug                     = flag.Bool("debug", false, "Whether or not to print debug log messages")
	disableSSLForTest         = flag.Bool("disable-ssl-for-test", false, "Disable requirements for SSL when running tests locally")
	favIconURL                = flag.String("favicon-url", "", "URL of the favicon")
	forwardUserID             = flag.Bool("forward-user-id", false, "Whether or not to include the ID (email address) of the end user in requests to the backend")
	injectBanner              = flag.String("inject-banner", "", "HTML snippet to inject in served webpages")
	bannerHeight              = flag.String("banner-height", "40px", "Height of the injected banner. This is ignored if no banner is set.")
	shimWebsockets            = flag.Bool("shim-websockets", false, "Whether or not to replace websockets with a shim")
	websocketShimTimeout      = flag.Duration("websocket-shim-timeout", 60*time.Minute, "Timeout for websocket shim connections to expire due to inactivity.")
	shimPath                  = flag.String("shim-path", "", "Path under which to handle websocket shim requests")
	healthCheckPath           = flag.String("health-check-path", "/", "Path on backend host to issue health checks against.  Defaults to the root.")
	healthCheckFreq           = flag.Int("health-check-interval-seconds", 0, "Wait time in seconds between health checks.  Set to zero to disable health checks.  Checks disabled by default.")
	healthCheckUnhealthy      = flag.Int("health-check-unhealthy-threshold", 2, "A so-far healthy backend will be marked unhealthy after this many consecutive failures. The minimum value is 1.")
	disableGCEVM              = flag.Bool("disable-gce-vm-header", false, "Disable the agent from adding a GCE VM header.")
	requireGCEVM              = flag.Bool("require-gce-vm-header", false, "Require the agent to add a GCE VM header. The agent will wait until it can read the VM's default service account from the metadata server before it starts polling the proxy, rather than falling back to omitting the header.")
	enableWebsocketsInjection = flag.Bool("enable-websockets-injection", false, "Enables the injection of HTTP headers into websocket messages. "+
		"Websocket message injection will inject all headers from the HTTP request to /data and inject them "+
		"into JSON-serialized websocket messages at the JSONPath `resource.headers`")

	sessionCookieName       = flag.String("session-cookie-name", "", "Name of the session cookie; an empty value disables agent-based session tracking")
	sessionCookieTimeout    = flag.Duration("session-cookie-timeout", 12*time.Hour, "Expiration flag for the session cookie")
	sessionCookieCacheLimit = flag.Int("session-cookie-cache-limit", 1000, "Upper bound on the number of concurrent sessions that can be tracked by the agent")
	rewriteWebsocketHost    = flag.Bool("rewrite-websocket-host", false, "Whether to rewrite the Host header to the original request when shimming a websocket connection")
	stripCredentials        = flag.Bool("strip-credentials", false, "Whether to strip the Authorization header from all requests.")

	projectID                = flag.String("monitoring-project-id", "", "Name of the GCP project id")
	metricDomain             = flag.String("metric-domain", "", "Domain under which to write metrics eg. notebooks.googleapis.com")
	monitoringEndpoint       = flag.String("monitoring-endpoint", "monitoring.googleapis.com:443", "The endpoint to which to write metrics. Eg: monitoring.googleapis.com corresponds to Cloud Monarch")
	monitoringResourceType   = flag.String("monitoring-resource-type", "gce_instance", "The monitoring resource type. Eg: gce_instance")
	monitoringResourceLabels = flag.String("monitoring-resource-labels", "", "Comma separated key value pairs specifying the resource labels. Eg: 'instance-id=12345678901234,instance-zone=us-west1-a")
	gracefulShutdownTimeout  = flag.Duration("graceful-shutdown-timeout", 0, "Timeout for graceful shutdown. Enabled only if greater than 0.")
	statusAddress            = flag.String("status-address", "", "Local address (host:port) on which to serve /healthz status requests reflecting ListPendingRequests polling health. Disabled when empty.")

	sessionLRU          *sessions.Cache
	metricHandler       *metrics.MetricHandler
	lastSuccessUnixNano atomic.Int64
	isStopping          atomic.Bool
)

func hostProxy(ctx context.Context, host, shimPath string, injectShimCode, forceHTTP2 bool) (http.Handler, error) {
	hostProxy := httputil.NewSingleHostReverseProxy(&url.URL{
		Scheme: "http",
		Host:   host,
	})
	if forceHTTP2 {
		hostProxy.Transport = &http2.Transport{
			AllowHTTP: true,
			DialTLSContext: func(ctx context.Context, network string, addr string, cfg *tls.Config) (net.Conn, error) {
				return net.Dial(network, addr)
			},
		}
	}
	hostProxy.FlushInterval = 100 * time.Millisecond
	var h http.Handler = hostProxy
	h = sessionLRU.SessionHandler(h, metricHandler)
	if shimPath != "" {
		var err error
		// Note that we pass in the sessionHandler to the websocket proxy twice (h and sessionLRU.SessionHandler)
		// h is the wrapped handler that will handle all non-websocket-shim requests
		// sessionLRU.SessionHandler will be called for websocket open requests
		// This is necessary to handle an edge case in session handling. Websocket open requests arrive with a path
		// of `/$shimPath/open`. The original target URL and path are encoded in the request body, which is
		// restored in the websocket handler. This means that attempting to restore session cookies that are
		// restricted to a path prefix not equal to "/" will fail for websocket open requests. Passing in the
		// sessionHandler twice allows the websocket handler to ensure that cookies are applied based on the
		// correct, restored path.
		h, err = websockets.Proxy(ctx, h, host, shimPath, *rewriteWebsocketHost, *enableWebsocketsInjection, sessionLRU.SessionHandler,
			metricHandler, *websocketShimTimeout)
		if injectShimCode {
			shimFunc, err := websockets.ShimBody(shimPath)
			if err != nil {
				return nil, err
			}
			hostProxy.ModifyResponse = shimFunc
		}
		if err != nil {
			return nil, err
		}
	}
	if *injectBanner == "" {
		return h, nil
	}
	return banner.Proxy(ctx, h, *injectBanner, *bannerHeight, *favIconURL, metricHandler)
}

// forwardRequest forwards the given request from the proxy to
// the backend server and reports the response back to the proxy.
func forwardRequest(client *http.Client, hostProxy http.Handler, request *utils.ForwardedRequest) error {
	httpRequest := request.Contents.WithContext(utils.ContextWithUserID(request.Contents.Context(), request.User))
	if *debug {
		log.Printf("Request %s: %s %s %v\n", request.RequestID, request.Contents.Method, request.Contents.Host, request.Contents.ContentLength)
	}
	utils.SanitizeClientHeaders(httpRequest)
	if *forwardUserID {
		httpRequest.Header.Set(utils.HeaderUserID, request.User)
	}
	if *stripCredentials {
		httpRequest.Header.Del(headerAuthorization)
	}
	responseForwarder, err := utils.NewResponseForwarder(client, *proxy, request.BackendID, request.RequestID, httpRequest, metricHandler)
	if err != nil {
		return fmt.Errorf("failed to create the response forwarder: %v", err)
	}
	panicked := true
	defer func() {
		if panicked {
			// Ensure the streaming pipes and background proxy POST complete instead of leaking
			// goroutines if hostProxy.ServeHTTP panics. WriteHeader is a no-op if headers were
			// already sent.
			responseForwarder.WriteHeader(http.StatusInternalServerError)
			_ = responseForwarder.Close()
		}
	}()
	hostProxy.ServeHTTP(responseForwarder, httpRequest)
	panicked = false
	if *debug {
		log.Printf("Backend latency for request %s: %s\n", request.RequestID, time.Since(request.StartTime).String())
	}
	if err := responseForwarder.Close(); err != nil {
		return fmt.Errorf("failed to close the response forwarder: %v", err)
	}
	return nil
}

// healthCheck issues a health check against the backend server
// and returns the result.
func healthCheck() error {
	resp, err := http.Get("http://" + *host + *healthCheckPath)
	if err != nil {
		log.Printf("Health Check request failed: %s", err.Error())
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		log.Printf("Health Check request had non-200 status code: %d", resp.StatusCode)
		return fmt.Errorf("Bad Health Check Response Code: %s", resp.Status)
	}
	return nil
}

// processOneRequest reads a single request from the proxy and forwards it to the backend server.
func processOneRequest(client *http.Client, hostProxy http.Handler, backendID string, requestID string) {
	defer func() {
		if r := recover(); r != nil {
			if r == http.ErrAbortHandler {
				log.Printf("Aborted request: [%s]\n", requestID)
				return
			}
			log.Printf("Recovered from panic forwarding request [%s]: %v\n%s", requestID, r, runtimedebug.Stack())
		}
	}()
	requestForwarder := func(client *http.Client, request *utils.ForwardedRequest) error {
		if err := forwardRequest(client, hostProxy, request); err != nil {
			log.Printf("Failure forwarding a request: [%s] %q\n", requestID, err.Error())
			return fmt.Errorf("failed to forward the request %q: %v", requestID, err)
		}
		return nil
	}
	if err := utils.ReadRequest(client, *proxy, backendID, requestID, requestForwarder, metricHandler); err != nil {
		log.Printf("Failed to forward a request: [%s] %q\n", requestID, err.Error())
	}
}

// pollForNewRequests repeatedly reaches out to the proxy server to ask if any pending are available, and then
// processes any newly-seen ones.
func pollForNewRequests(pollingCtx context.Context, client *http.Client, hostProxy http.Handler, backendID string) {
	previouslySeenRequests := lru.New(requestCacheLimit)

	// When the status server is enabled, polls ask the proxy server for a short
	// wait until one succeeds, so that /healthz does not stay unhealthy for the
	// server's full wait on an instance with no traffic. Skip this when
	// --proxy-timeout is not longer than initialPollServerTimeout, so the header
	// cannot ask a proxy to wait past the client's own timeout.
	var serverTimeout time.Duration
	if *statusAddress != "" && initialPollServerTimeout < *proxyTimeout {
		serverTimeout = initialPollServerTimeout
	}

	var retryCount uint
	for {
		select {
		case <-pollingCtx.Done():
			log.Printf("Request polling context completed with ctx err: %v\n", pollingCtx.Err())
			return
		default:
			listRequestsCtx, cancel := context.WithTimeout(pollingCtx, *proxyTimeout)
			requests, err := utils.ListPendingRequestsWithServerTimeout(listRequestsCtx, client, *proxy, backendID, metricHandler, serverTimeout)
			cancel()
			if err != nil {
				log.Printf("Failed to read pending requests: %q\n", err.Error())
				time.Sleep(utils.ExponentialBackoffDuration(retryCount))
				retryCount++
			} else {
				lastSuccessUnixNano.Store(time.Now().UnixNano())
				serverTimeout = 0
				retryCount = 0
				for _, requestID := range requests {
					if _, ok := previouslySeenRequests.Get(requestID); !ok {
						previouslySeenRequests.Add(requestID, requestID)
						go processOneRequest(client, hostProxy, backendID, requestID)
					}
				}
			}
		}
	}
}

func getGoogleClient(ctx context.Context) (*http.Client, error) {
	sdkConfig, err := google.NewSDKConfig("")
	if err == nil {
		return sdkConfig.Client(ctx), nil
	}

	client, err := google.DefaultClient(ctx, compute.CloudPlatformScope, emailScope)
	if err != nil {
		return nil, err
	}
	if *requireGCEVM {
		client.Transport = utils.RoundTripperWithRequiredVMIdentity(ctx, client.Transport, *proxy)
	} else {
		client.Transport = utils.RoundTripperWithVMIdentity(ctx, client.Transport, *proxy, *disableGCEVM)
	}
	client.Jar, err = cookiejar.New(&cookiejar.Options{
		PublicSuffixList: publicsuffix.List,
	})
	if err != nil {
		return nil, err
	}
	return client, nil
}

// waitForHealthy runs health checks against the backend and returns
// the first time it sees a healthy check.
func waitForHealthy() {
	if *healthCheckFreq <= 0 {
		return
	}
	if healthCheck() == nil {
		return
	}
	ticker := time.NewTicker(time.Duration(*healthCheckFreq) * time.Second)
	for range ticker.C {
		if healthCheck() == nil {
			ticker.Stop()
			return
		}
	}
}

// runHealthChecks runs health checks against the backend and shuts down
// the proxy if the backend is unhealthy.
func runHealthChecks() {
	if *healthCheckFreq <= 0 {
		return
	}
	if *healthCheckUnhealthy < 1 {
		*healthCheckUnhealthy = 1
	}
	// Always start in the unhealthy state, but only require a single positive
	// health check to become healthy for the first time, and do the first check
	// immediately.
	ticker := time.NewTicker(time.Duration(*healthCheckFreq) * time.Second)
	badHealthChecks := 0
	for range ticker.C {
		if healthCheck() != nil {
			badHealthChecks++
		} else {
			badHealthChecks = 0
		}
		if badHealthChecks >= *healthCheckUnhealthy {
			ticker.Stop()
			log.Fatal("Too many unhealthy checks")
		}
	}
}

// isAgentHealthy reports whether the agent has completed at least one
// successful ListPendingRequests poll of the proxy server within maxStaleness
// and is not shutting down. It does not reflect per-request read/forward
// errors or backend server health.
func isAgentHealthy(now time.Time, maxStaleness time.Duration) bool {
	if isStopping.Load() || maxStaleness <= 0 {
		return false
	}
	lastSuccess := lastSuccessUnixNano.Load()
	if lastSuccess <= 0 {
		return false
	}
	return now.Sub(time.Unix(0, lastSuccess)) <= maxStaleness
}

func newStatusMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}
		if isAgentHealthy(time.Now(), healthStalenessTimeoutFactor*(*proxyTimeout)) {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("ok"))
			return
		}
		http.Error(w, "proxy agent is unhealthy", http.StatusServiceUnavailable)
	})
	return mux
}

// newStatusServer returns the local HTTP server for /healthz. Every phase of a
// connection has a deadline, so that a client cannot hold sockets and goroutines
// in the proxy agent process indefinitely.
func newStatusServer() *http.Server {
	return &http.Server{
		Handler:           newStatusMux(),
		ReadHeaderTimeout: statusServerTimeout,
		ReadTimeout:       statusServerTimeout,
		WriteTimeout:      statusServerTimeout,
		IdleTimeout:       statusServerTimeout,
	}
}

// startStatusServer starts the local HTTP server for /healthz in the background.
// It returns an error if the listener cannot be created; serving errors after
// startup are logged. It never terminates the proxy agent process.
func startStatusServer(ctx context.Context, addr string) (net.Addr, error) {
	if addr == "" {
		return nil, nil
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	srv := newStatusServer()
	// In production ctx is context.Background(); this goroutine closes the listener when tests cancel ctx.
	go func() {
		<-ctx.Done()
		srv.Close()
	}()
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("Status server on %q failed: %v\n", addr, err)
		}
	}()
	return ln.Addr(), nil
}

// runAdapter sets up the HTTP client for the agent to use (including OAuth credentials),
// and then does the actual work of forwarding requests and responses.
func runAdapter(ctx context.Context, requestPollingCtx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	client, err := getGoogleClient(ctx)
	if err != nil {
		return err
	}

	// Request forwarding should use the larger of proxyTimeout and requestForwardingTimeout
	effectiveRequestForwardingTimeout := max(*proxyTimeout, *requestForwardingTimeout)
	client.Timeout = effectiveRequestForwardingTimeout

	log.Printf("Request forwarding timeout is %v; proxy timeout is %v\n", effectiveRequestForwardingTimeout, *proxyTimeout)

	hostProxy, err := hostProxy(ctx, *host, *shimPath, *shimWebsockets, *forceHTTP2)
	if err != nil {
		return err
	}
	pollForNewRequests(requestPollingCtx, client, hostProxy, *backendID)
	return nil
}

func main() {
	flag.Parse()
	ctx := context.Background()

	if *proxy == "" {
		log.Fatal("You must specify the address of the proxy")
	}
	if *backendID == "" {
		log.Fatal("You must specify a backend ID")
	}
	if *disableGCEVM && *requireGCEVM {
		log.Fatal("You cannot specify both -disable-gce-vm-header and -require-gce-vm-header")
	}
	if !strings.HasPrefix(*healthCheckPath, "/") {
		*healthCheckPath = "/" + *healthCheckPath
	}
	if *sessionCookieName != "" {
		sessionLRU = sessions.NewCache(*sessionCookieName, *sessionCookieTimeout, *sessionCookieCacheLimit, *disableSSLForTest)
	}
	mh, err := metrics.NewMetricHandler(ctx, *projectID, *monitoringResourceType, *monitoringResourceLabels, *metricDomain, *monitoringEndpoint)
	metricHandler = mh
	if err != nil {
		log.Printf("Unable to create metric handler: %v", err)
	}

	if _, err := startStatusServer(ctx, *statusAddress); err != nil {
		log.Printf("Unable to start status server on %q: %v\n", *statusAddress, err)
	}

	waitForHealthy()
	go runHealthChecks()

	requestPollingCtx, requestPollingCancel := context.WithCancel(ctx)

	go func(ctx context.Context) {
		if err := runAdapter(ctx, requestPollingCtx); err != nil {
			log.Fatal(err.Error())
		}
	}(ctx)

	osShutdownSignalCh := utils.ShutdownSignalChan()
	<-osShutdownSignalCh
	isStopping.Store(true)

	if *gracefulShutdownTimeout > 0 {
		requestPollingCancel()
		log.Printf("Begin graceful shutdown. Wait for: %v\n", *gracefulShutdownTimeout)
		time.Sleep(*gracefulShutdownTimeout)
		log.Fatal("Graceful shutdown wait timer end. Shutting down server.")
	}
}
