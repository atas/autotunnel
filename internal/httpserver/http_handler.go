package httpserver

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/atas/autotunnel/internal/tunnelmgr"
)

// backendTransport is shared by all requests, so connections are pooled and closed when
// idle. It speaks HTTP/1.1 to the backend, because a custom TLS config turns off
// Transport's automatic HTTP/2.
var backendTransport = &http.Transport{
	TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
	TLSHandshakeTimeout: BackendTLSHandshakeTimeout,
	IdleConnTimeout:     BackendIdleConnTimeout,
	// Browsers open several connections per host, and each new one to the backend costs
	// round trips to the cluster. Go keeps only 2 by default.
	MaxIdleConnsPerHost: 32,
	// As in http.DefaultTransport: let the backend refuse an upload before it is sent
	ExpectContinueTimeout: time.Second,
	// Requests and bodies pass through as they are: don't ask for gzip and unpack it here
	DisableCompression: true,
}

// isDynamicHost reports whether host resolves through dynamic routing. Static
// routes take priority, as they do in the manager.
func (s *Server) isDynamicHost(host string) bool {
	if _, static := s.config.HTTPRoute(host); static {
		return false
	}
	_, dynamic := tunnelmgr.ParseDynamicHostname(host, s.config.HTTP.K8s.DynamicHost)
	return dynamic
}

// allowedOnDynamicHost refuses requests a browser made on behalf of another page,
// because a dynamic hostname lets that page choose the context, namespace and
// target. Links still work: a top-level GET or HEAD navigation is let through.
// Clients sending neither header (curl, scripts) pass, as they can set any header.
func allowedOnDynamicHost(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "cross-site", "same-site": // same-site: every dynamic host shares one site
		navigation := r.Header.Get("Sec-Fetch-Mode") == "navigate" && r.Header.Get("Sec-Fetch-Dest") == "document"
		if !navigation || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
			return false
		}
	}

	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	// "null", sent by sandboxed pages and cross-site form POSTs, parses with an empty Host
	u, err := url.Parse(origin)
	return err == nil && strings.EqualFold(u.Host, r.Host)
}

// stripCookieDomains keeps a backend's cookies on its own dynamic host, so they
// cannot reach the other tunnels under dynamic_host. This only covers Set-Cookie
// headers seen here: a page can still set the same cookie from script, and TLS
// passthrough responses are never seen at all.
func stripCookieDomains(resp *http.Response) error {
	cookies := resp.Header["Set-Cookie"]
	for i, cookie := range cookies {
		// The first part is name=value, even for a cookie named "domain"
		parts := strings.Split(cookie, ";")
		kept := parts[:1]
		for _, attr := range parts[1:] {
			name, _, _ := strings.Cut(attr, "=")
			if !strings.EqualFold(strings.TrimSpace(name), "domain") {
				kept = append(kept, attr)
			}
		}
		cookies[i] = strings.Join(kept, ";")
	}
	return nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host := r.Host
	if idx := strings.LastIndex(host, ":"); idx != -1 {
		host = host[:idx]
	}

	if s.config.Verbose {
		log.Printf("[http] [%s] %s %s", host, r.Method, r.URL.EscapedPath())
	}

	// WebSocket upgrades arrive here like any other request
	if s.isDynamicHost(host) && !allowedOnDynamicHost(r) {
		log.Printf("[http] [%s] Refused request from another page (Origin: %q, Sec-Fetch-Site: %q)",
			host, r.Header.Get("Origin"), r.Header.Get("Sec-Fetch-Site"))
		http.Error(w, "Dynamic routes refuse requests from other pages. See the Security Note in the autotunnel README.", http.StatusForbidden)
		return
	}

	getTunnel := func() (tunnelmgr.TunnelHandle, error) { return s.manager.GetOrCreateTunnel(host) }
	tunnel, err := tunnelmgr.RunningTunnel(r.Context(), getTunnel)
	if err != nil {
		log.Printf("[http] [%s] No tunnel: %v", host, err)
		http.Error(w, fmt.Sprintf("No tunnel for host '%s': %v", host, err), http.StatusBadGateway)
		return
	}
	defer tunnel.Release()

	proxyErr := s.proxyRequest(w, r, host, tunnel)
	if proxyErr == nil {
		return
	}

	// The client's connection ended, which says nothing about the tunnel. It may
	// still be reading (a half-close also cancels the context), so answer it:
	// returning without a response would make net/http send a 200.
	if r.Context().Err() != nil {
		http.Error(w, "Request cancelled", http.StatusBadGateway)
		return
	}

	// The backend controls this text, which can quote megabytes of a malformed header
	log.Printf("[http] [%s] Proxy error: %.1000v", host, proxyErr)

	// A failed dial means the port-forward's local listener is gone and the backend
	// never saw the request, so get a fresh tunnel and send it again. Any other error
	// can come from the backend, so it leaves the shared tunnel alone, and the request
	// is only sent again if that is safe. A black-holed port-forward, or one whose pod is
	// gone, has been failed by the tunnel itself by now, so the retry gets a fresh one. That
	// takes a new stream, and a request on a pooled connection opens none: the probe in
	// proxyRequest does.
	retry := isSafeToRepeat(r)
	if isDialError(proxyErr) {
		tunnel.MarkFailed(proxyErr)
		retry = true
	}
	if !retry {
		http.Error(w, fmt.Sprintf("Proxy error for host '%s': %.1000v", host, proxyErr), http.StatusBadGateway)
		return
	}
	log.Printf("[http] [%s] Retrying", host)

	next, err := tunnelmgr.RunningTunnel(r.Context(), getTunnel)
	if err != nil {
		log.Printf("[http] [%s] No tunnel for the retry: %v", host, err)
		http.Error(w, fmt.Sprintf("No tunnel for host '%s': %v", host, err), http.StatusBadGateway)
		return
	}
	defer next.Release()

	if retryErr := s.proxyRequest(w, r, host, next); retryErr != nil {
		// Retry also failed, send error to client
		log.Printf("[http] [%s] Retry proxy error: %.1000v", host, retryErr)
		http.Error(w, fmt.Sprintf("Proxy error for host '%s': %.1000v", host, retryErr), http.StatusBadGateway)
	}
}

func isDialError(err error) bool {
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

// isSafeToRepeat reports whether the request can be sent again after the backend
// may have received it: it has no side effects and no body already consumed.
func isSafeToRepeat(r *http.Request) bool {
	// An upgrade can fail after the proxy has taken over the client's connection
	if r.Header.Get("Upgrade") != "" {
		return false
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return r.ContentLength == 0
	}
	return false
}

// proxyRequest forwards the HTTP request to the tunnel's local port.
// Returns a non-nil error if the proxy got no response from the backend, in which
// case nothing was written to the client and the caller must respond.
// Returns nil when the response was proxied.
func (s *Server) proxyRequest(w http.ResponseWriter, r *http.Request, host string, tun tunnelmgr.TunnelHandle) error {
	scheme := tun.Scheme()
	targetURL := &url.URL{
		Scheme: scheme,
		Host:   fmt.Sprintf("127.0.0.1:%d", tun.LocalPort()),
	}

	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(targetURL)
			pr.Out.Host = pr.In.Host
			// Rewrite strips query parameters Go can't parse, such as ones using
			// ";". Keep the original string so the backend sees what the client sent.
			pr.Out.URL.RawQuery = pr.In.URL.RawQuery
			pr.SetXForwarded()
			pr.Out.Header.Set("X-Forwarded-Proto", scheme)
		},
		Transport: backendTransport,
	}

	var proxyErr error
	proxy.ErrorHandler = func(rw http.ResponseWriter, req *http.Request, err error) {
		proxyErr = err
		// Don't write an HTTP error response here -- let the caller decide
		// whether to retry or report the error.
	}

	// A new connection makes the port-forward open a stream, which fails the tunnel, and with it
	// this request, if the port-forward is black-holed. Once per request: a healthy backend gets
	// an empty connection, and a draining one that refuses it ends the whole port-forward.
	probe := time.AfterFunc(s.backendProbeDelay, func() {
		if conn, err := net.DialTimeout("tcp", targetURL.Host, time.Second); err == nil {
			_ = conn.Close()
		}
	})
	defer probe.Stop()
	proxy.ModifyResponse = func(resp *http.Response) error {
		probe.Stop() // the port-forward works, so don't risk a long response or a WebSocket
		if s.isDynamicHost(host) {
			return stripCookieDomains(resp)
		}
		return nil
	}

	if r.Body != nil {
		r = r.WithContext(r.Context()) // a copy, so the retry wraps the client's body afresh
		r.Body = &attemptBody{body: r.Body}
	}
	proxy.ServeHTTP(w, r)

	return proxyErr
}

// attemptBody lends the client's request body to one proxy attempt. The transport closes the
// body even when it could not connect, and since Go 1.27 ReverseProxy passes that on, which
// would leave nothing for the retry to send. net/http closes the real body after the handler.
type attemptBody struct {
	body   io.Reader
	closed atomic.Bool
}

func (b *attemptBody) Read(p []byte) (int, error) {
	if b.closed.Load() {
		return 0, http.ErrBodyReadAfterClose
	}
	return b.body.Read(p)
}

func (b *attemptBody) Close() error {
	b.closed.Store(true)
	return nil
}
