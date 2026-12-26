package httpserver

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/atas/autotunnel/internal/config"
	"github.com/atas/autotunnel/internal/netutil"
	"github.com/atas/autotunnel/internal/tunnelmgr"
)

type Manager interface {
	GetOrCreateTunnel(hostname string) (tunnelmgr.TunnelHandle, error)
}

type Server struct {
	config               *config.Config
	manager              Manager
	listener             *muxListener
	server               *http.Server
	tlsErrorCertProvider *tlsErrorCertProvider
	firstByteTimeout     time.Duration

	ctx    context.Context // ends at Shutdown
	cancel context.CancelFunc
}

func NewServer(cfg *config.Config, mgr Manager) *Server {
	// cert generation can fail (rare) - we just won't show TLS error pages then
	certProvider, _ := newTLSErrorCertProvider()

	ctx, cancel := context.WithCancel(context.Background())
	return &Server{
		config:               cfg,
		manager:              mgr,
		tlsErrorCertProvider: certProvider,
		firstByteTimeout:     HTTPReadHeaderTimeout,
		ctx:                  ctx,
		cancel:               cancel,
	}
}

// Start listens and then serves until Shutdown.
func (s *Server) Start() error {
	if err := s.Listen(); err != nil {
		return err
	}
	return s.Serve()
}

// Listen binds the address. Run it before Serve goes to the background, so that a busy
// port is reported at once and a Shutdown that comes right after closes the listener.
func (s *Server) Listen() error {
	mux, err := newMuxListener(s.config.HTTP.ListenAddr)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", s.config.HTTP.ListenAddr, err)
	}
	s.listener = mux
	if !isLoopback(mux.Addr()) {
		log.Print(exposureWarning(mux.Addr(), s.config.HTTP.K8s.DynamicHost))
	}

	s.server = &http.Server{
		Handler: s,
		// Only the headers get a deadline. ReadTimeout and WriteTimeout would
		// also cut proxied streams, slow responses and slow uploads.
		ReadHeaderTimeout: HTTPReadHeaderTimeout,
		IdleTimeout:       120 * time.Second,
	}
	return nil
}

func isLoopback(addr net.Addr) bool {
	tcp, ok := addr.(*net.TCPAddr)
	return ok && tcp.IP.IsLoopback()
}

func exposureWarning(addr net.Addr, dynamicHost string) string {
	reach := "the configured routes"
	if dynamicHost != "" {
		reach = "any service or pod, as dynamic_host is set"
	}
	return fmt.Sprintf("Warning: http.listen %s is not a loopback address. There is no authentication: "+
		"anyone who can reach the port uses your kubeconfig credentials to reach %s", addr, reach)
}

// Serve handles connections on the listener from Listen until Shutdown.
func (s *Server) Serve() error {
	mux := s.listener
	go func() {
		err := s.server.Serve(mux.httpListener())
		// these errors are expected during shutdown, don't spam the logs
		if err != nil && err != http.ErrServerClosed && !strings.Contains(err.Error(), "use of closed network connection") {
			log.Printf("HTTP server error: %v", err)
		}
	}()

	log.Printf("Server listening on %s (HTTP + TLS passthrough)", s.config.HTTP.ListenAddr)

	var retryDelay time.Duration
	for {
		conn, err := mux.Listener.Accept()
		if err != nil {
			if s.ctx.Err() != nil {
				return nil
			}
			log.Printf("Accept error: %v", err)
			retryDelay = netutil.WaitAcceptRetry(s.ctx, retryDelay)
			continue
		}
		retryDelay = 0

		go s.handleConnection(conn)
	}
}

func (s *Server) handleConnection(conn net.Conn) {
	peekConn := newPeekConn(conn)

	// A client that connects and stays silent must not hold the connection forever
	_ = conn.SetReadDeadline(time.Now().Add(s.firstByteTimeout))
	isTLS, err := peekConn.isTLS()
	if err != nil {
		_ = conn.Close()
		return
	}
	_ = conn.SetReadDeadline(time.Time{}) // both handlers set their own

	if isTLS {
		s.handleTLSConnection(peekConn)
	} else {
		select {
		case s.listener.httpConns <- peekConn:
		case <-s.ctx.Done():
			_ = conn.Close()
		}
	}
}

func (s *Server) Shutdown(ctx context.Context) error {
	s.cancel()
	// Close listener first - unblocks Accept() calls
	if s.listener != nil {
		_ = s.listener.Close()
	}
	if s.server != nil {
		_ = s.server.Close()
	}
	return nil
}
