package tcpserver

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"sync"
	"syscall"
	"time"

	"github.com/atas/autotunnel/internal/config"
	"github.com/atas/autotunnel/internal/netutil"
	"github.com/atas/autotunnel/internal/tunnelmgr"
)

type Server struct {
	config  *config.Config
	manager Manager
	verbose bool

	listeners []net.Listener

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func NewServer(cfg *config.Config, mgr Manager) *Server {
	ctx, cancel := context.WithCancel(context.Background())
	return &Server{
		config:  cfg,
		manager: mgr,
		verbose: cfg.Verbose,
		ctx:     ctx,
		cancel:  cancel,
	}
}

// Start and Shutdown must not run at the same time.
func (s *Server) Start() error {
	for port, route := range s.config.TCP.K8s.Routes {
		dest := fmt.Sprintf("%s/%s:%d", route.Namespace, route.TargetDisplay(), route.Port)
		if err := s.startListener(port, dest, s.handleConnection); err != nil {
			s.Shutdown()
			return err
		}
	}

	for port, route := range s.config.TCP.K8s.Jump {
		dest := fmt.Sprintf("%s:%d via %s/%s (jump)", route.Target.Host, route.Target.Port, route.Namespace, route.Via.TargetDisplay())
		if err := s.startListener(port, dest, s.handleJumpConnection); err != nil {
			s.Shutdown()
			return err
		}
	}

	return nil
}

func (s *Server) startListener(port int, dest string, handle func(int, net.Conn)) error {
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return fmt.Errorf("failed to listen on TCP port %d: %w", port, err)
	}
	s.serve(port, listener, handle)
	log.Printf("TCP listener started on %s -> %s", listener.Addr(), dest)

	// Many clients try ::1 first for "localhost", and would reach whoever else listens there.
	// It is optional: any other error means there is no IPv6 loopback to reach.
	listener, err = net.Listen("tcp", fmt.Sprintf("[::1]:%d", port))
	if err == nil {
		s.serve(port, listener, handle)
	} else if errors.Is(err, syscall.EADDRINUSE) {
		log.Printf("Warning: another process listens on [::1]:%d, and clients using localhost may reach it. Use 127.0.0.1:%d instead", port, port)
	}
	return nil
}

func (s *Server) serve(port int, listener net.Listener, handle func(int, net.Conn)) {
	s.listeners = append(s.listeners, listener)
	s.wg.Add(1)
	go s.acceptLoop(port, listener, handle)
}

func (s *Server) acceptLoop(port int, listener net.Listener, handle func(int, net.Conn)) {
	defer s.wg.Done()

	var retryDelay time.Duration
	for {
		conn, err := listener.Accept()
		if err != nil {
			if s.ctx.Err() != nil {
				return
			}
			log.Printf("[tcp:%d] Accept error: %v", port, err)
			retryDelay = netutil.WaitAcceptRetry(s.ctx, retryDelay)
			continue
		}
		retryDelay = 0

		go handle(port, conn)
	}
}

func (s *Server) handleConnection(localPort int, conn net.Conn) {
	defer conn.Close()

	// Get or create tunnel for this port
	getTunnel := func() (tunnelmgr.TunnelHandle, error) { return s.manager.GetOrCreateTCPTunnel(localPort) }
	tunnel, err := getTunnel()
	if err != nil {
		log.Printf("[tcp:%d] Failed to get tunnel: %v", localPort, err)
		return
	}
	tunnel.Acquire()
	defer func() { tunnel.Release() }() // the tunnel in use when it returns

	// Ensure tunnel is started
	startCtx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	if tunnel, err = tunnelmgr.StartTunnel(startCtx, tunnel, getTunnel); err != nil {
		log.Printf("[tcp:%d] Failed to start tunnel: %v", localPort, err)
		return
	}

	// Connect to tunnel's local port
	backendAddr := fmt.Sprintf("127.0.0.1:%d", tunnel.LocalPort())
	backend, err := net.DialTimeout("tcp", backendAddr, 10*time.Second)
	if err != nil {
		log.Printf("[tcp:%d] Failed to connect to backend %s: %v", localPort, backendAddr, err)
		tunnel.MarkFailed(fmt.Errorf("backend dial failed: %w", err))
		return
	}
	defer backend.Close()

	tunnel.Touch()

	if s.verbose {
		log.Printf("[tcp:%d] Connection established -> backend port %d", localPort, tunnel.LocalPort())
	}

	netutil.BidirectionalCopy(backend, conn)

	if s.verbose {
		log.Printf("[tcp:%d] Connection closed", localPort)
	}
}

func (s *Server) handleJumpConnection(localPort int, conn net.Conn) {
	defer conn.Close()

	route := s.config.TCP.K8s.Jump[localPort]
	clientset, restConfig, err := s.manager.GetClientForContext(s.config.TCP.K8s.ResolvedKubeconfigs, route.Context)
	if err != nil {
		log.Printf("[jump:%d] Failed to get K8s client: %v", localPort, err)
		return
	}

	handler := NewJumpHandler(route, clientset, restConfig, s.verbose)
	if err := handler.HandleConnection(s.ctx, conn, localPort); err != nil {
		log.Printf("[jump:%d] Connection error: %v", localPort, err)
	}
}

func (s *Server) Shutdown() {
	s.cancel()

	for _, listener := range s.listeners {
		listener.Close()
		log.Printf("TCP listener stopped on %s", listener.Addr())
	}
	s.listeners = nil

	s.wg.Wait()
}
