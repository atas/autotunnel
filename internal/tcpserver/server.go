package tcpserver

import (
	"context"
	"fmt"
	"log"
	"net"
	"sync"
	"time"

	"github.com/atas/autotunnel/internal/config"
	"github.com/atas/autotunnel/internal/netutil"
	"github.com/atas/autotunnel/internal/tunnelmgr"
)

type listenerType int

const (
	listenerTypeRoute listenerType = iota // direct port-forward
	listenerTypeJump                      // jump-host via exec+socat/nc
)

type Server struct {
	config  *config.Config
	manager Manager
	verbose bool

	mu        sync.RWMutex
	listeners map[int]*portListener

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

type portListener struct {
	port         int
	listenerType listenerType
	listener     net.Listener
}

func NewServer(cfg *config.Config, mgr Manager) *Server {
	ctx, cancel := context.WithCancel(context.Background())
	return &Server{
		config:    cfg,
		manager:   mgr,
		verbose:   cfg.Verbose,
		listeners: make(map[int]*portListener),
		ctx:       ctx,
		cancel:    cancel,
	}
}

func (s *Server) Start() error {
	for port := range s.config.TCP.K8s.Routes {
		if err := s.startListener(port, listenerTypeRoute); err != nil {
			s.Shutdown()
			return err
		}
	}

	for port := range s.config.TCP.K8s.Jump {
		if err := s.startListener(port, listenerTypeJump); err != nil {
			s.Shutdown()
			return err
		}
	}

	return nil
}

func (s *Server) startListener(port int, lt listenerType) error {
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("failed to listen on TCP port %d: %w", port, err)
	}

	pl := &portListener{
		port:         port,
		listenerType: lt,
		listener:     listener,
	}

	s.mu.Lock()
	s.listeners[port] = pl
	s.mu.Unlock()

	s.wg.Add(1)
	go s.acceptLoop(pl)

	var destStr string
	if lt == listenerTypeJump {
		jumpCfg := s.config.TCP.K8s.Jump[port]
		destStr = fmt.Sprintf("-> %s:%d via %s/%s (jump)",
			jumpCfg.Target.Host, jumpCfg.Target.Port, jumpCfg.Namespace, jumpCfg.Via.TargetDisplay())
	} else {
		routeCfg := s.config.TCP.K8s.Routes[port]
		destStr = fmt.Sprintf("-> %s/%s:%d", routeCfg.Namespace, routeCfg.TargetDisplay(), routeCfg.Port)
	}
	log.Printf("TCP listener started on %s %s", addr, destStr)
	return nil
}

func (s *Server) acceptLoop(pl *portListener) {
	defer s.wg.Done()

	var retryDelay time.Duration
	for {
		conn, err := pl.listener.Accept()
		if err != nil {
			if s.ctx.Err() != nil {
				return
			}
			log.Printf("[tcp:%d] Accept error: %v", pl.port, err)
			retryDelay = netutil.WaitAcceptRetry(s.ctx, retryDelay)
			continue
		}
		retryDelay = 0

		if pl.listenerType == listenerTypeJump {
			go s.handleJumpConnection(pl.port, conn)
		} else {
			go s.handleConnection(pl.port, conn)
		}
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

	s.mu.RLock()
	route, exists := s.config.TCP.K8s.Jump[localPort]
	kubeconfigs := s.config.TCP.K8s.ResolvedKubeconfigs
	s.mu.RUnlock()

	if !exists {
		log.Printf("[jump:%d] No route configured", localPort)
		return
	}

	clientset, restConfig, err := s.manager.GetClientForContext(kubeconfigs, route.Context)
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

	s.mu.Lock()
	for port, pl := range s.listeners {
		pl.listener.Close()
		log.Printf("TCP listener stopped on port %d", port)
	}
	s.listeners = make(map[int]*portListener)
	s.mu.Unlock()

	s.wg.Wait()
}
