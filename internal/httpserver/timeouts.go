package httpserver

import "time"

// Timeout constants for HTTP server operations
const (
	// HTTPReadHeaderTimeout is the deadline for a client to send its first byte, and then
	// for its request headers
	HTTPReadHeaderTimeout = 30 * time.Second

	// BackendIdleConnTimeout is how long an unused connection to a backend stays open.
	// Each one holds a port-forward stream.
	BackendIdleConnTimeout = 90 * time.Second

	// BackendTLSHandshakeTimeout is the deadline for the TLS handshake with an https backend.
	// net/http lets a handshake go on after the client has left, so without a limit each request
	// to a silent backend leaks a port-forward stream. It must stay above the 30s after which
	// client-go gives up on a stream: only then is a black-holed tunnel failed, and a request
	// retried before that gets the same dead tunnel again.
	BackendTLSHandshakeTimeout = 45 * time.Second

	// BackendProbeDelay is how long a request waits for its response before the port-forward is
	// probed. Slow but healthy requests are probed too, so it is not shorter.
	BackendProbeDelay = 10 * time.Second

	// TLSErrorPageDeadline is the deadline for completing TLS error page handshake
	TLSErrorPageDeadline = 10 * time.Second

	// TLSClientHelloDeadline is the deadline for reading TLS ClientHello
	TLSClientHelloDeadline = 10 * time.Second

	// TLSBackendDialTimeout is the timeout for dialing the backend service
	TLSBackendDialTimeout = 10 * time.Second
)
