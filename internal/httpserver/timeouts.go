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

	// BackendProbeDelay is how long a request waits for its response before the port-forward is
	// probed. Slow but healthy requests are probed too, so it is not shorter.
	BackendProbeDelay = 10 * time.Second

	// TLSErrorPageDeadline is the deadline for completing TLS error page handshake
	TLSErrorPageDeadline = 10 * time.Second

	// TLSClientHelloDeadline is the deadline for reading TLS ClientHello
	TLSClientHelloDeadline = 10 * time.Second

	// TLSTunnelStartTimeout is the timeout for starting a tunnel for TLS connections
	TLSTunnelStartTimeout = 30 * time.Second

	// TLSBackendDialTimeout is the timeout for dialing the backend service
	TLSBackendDialTimeout = 10 * time.Second
)
