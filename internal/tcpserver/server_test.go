package tcpserver

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/atas/autotunnel/internal/config"
	"github.com/atas/autotunnel/internal/testutil"
	"github.com/atas/autotunnel/internal/tunnelmgr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// mockManager implements Manager interface for testing
type mockManager struct {
	tunnelToReturn tunnelmgr.TunnelHandle
	errorToReturn  error
}

func (m *mockManager) GetOrCreateTCPTunnel(port int) (tunnelmgr.TunnelHandle, error) {
	if m.errorToReturn != nil {
		return nil, m.errorToReturn
	}
	m.tunnelToReturn.Acquire() // as the real manager does
	return m.tunnelToReturn, nil
}

func (m *mockManager) GetClientForContext(kubeconfigPaths []string, contextName string) (*kubernetes.Clientset, *rest.Config, error) {
	// Return nil for testing - jump tests would need more elaborate mocking
	return nil, nil, nil
}

// testConfig creates a config with TCP routes on high ports
func testConfig(tcpRoutes map[int]config.TCPRouteConfig) *config.Config {
	return &config.Config{
		Verbose: false,
		TCP: config.TCPConfig{
			K8s: config.TCPK8sConfig{
				Routes: tcpRoutes,
			},
		},
	}
}

func TestNewServer(t *testing.T) {
	cfg := testConfig(map[int]config.TCPRouteConfig{
		19100: {Context: "test", Namespace: "ns", Service: "svc", Port: 80},
	})
	mgr := &mockManager{}

	s := NewServer(cfg, mgr)

	if s.config != cfg {
		t.Error("Expected config to be set")
	}
	if s.manager != mgr {
		t.Error("Expected manager to be set")
	}
	if s.ctx == nil {
		t.Error("Expected context to be set")
	}
}

func TestServer_StartShutdown(t *testing.T) {
	// Use high ports to avoid conflicts
	cfg := testConfig(map[int]config.TCPRouteConfig{
		19100: {Context: "test", Namespace: "ns", Service: "svc", Port: 80},
		19101: {Context: "test", Namespace: "ns", Service: "svc2", Port: 81},
	})
	mgr := &mockManager{errorToReturn: errors.New("refused by the test")}
	s := NewServer(cfg, mgr)

	// Start server
	err := s.Start()
	if err != nil {
		t.Fatalf("Failed to start server: %v", err)
	}

	addrs := []string{"127.0.0.1:19100", "127.0.0.1:19101"}
	if hasIPv6Loopback() {
		addrs = append(addrs, "[::1]:19100", "[::1]:19101")
	}
	for _, addr := range addrs {
		if !accepts(addr) {
			t.Errorf("%s does not accept connections", addr)
		}
	}

	s.Shutdown()

	for _, addr := range addrs {
		if accepts(addr) {
			t.Errorf("%s still accepts connections after shutdown", addr)
		}
	}
}

func accepts(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

func hasIPv6Loopback() bool {
	l, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		return false
	}
	l.Close()
	return true
}

// Clients that try ::1 first for "localhost" would reach the other process.
func TestServer_Start_WarnsWhenIPv6LoopbackIsTaken(t *testing.T) {
	other, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("No IPv6 loopback: %v", err)
	}
	defer other.Close()
	port := other.Addr().(*net.TCPAddr).Port

	logs := testutil.CaptureLog(t)

	s := NewServer(testConfig(map[int]config.TCPRouteConfig{
		port: {Context: "test", Namespace: "ns", Service: "svc", Port: 80},
	}), &mockManager{})
	if err := s.Start(); err != nil {
		t.Fatalf("A busy [::1] port must not fail the start: %v", err)
	}
	s.Shutdown()

	if want := fmt.Sprintf("another process listens on [::1]:%d", port); !strings.Contains(logs.String(), want) {
		t.Errorf("logs = %q, want a warning with %q", logs.String(), want)
	}
}

func TestAcceptLoop_BacksOffWhenAcceptFails(t *testing.T) {
	s := NewServer(testConfig(nil), &mockManager{})
	_, listener := testutil.HoldPort(t)
	failing := &testutil.FailingListener{Listener: listener}
	s.serve(5432, failing, s.handleConnection)
	time.Sleep(200 * time.Millisecond)

	// 5, 10, 20, 40, 80 and 160ms apart
	if got := failing.Accepts.Load(); got > 10 {
		t.Errorf("Accept called %d times in 200ms, want a handful", got)
	}

	done := make(chan struct{})
	go func() { s.Shutdown(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not return")
	}
}

func TestServer_Start_PortConflict(t *testing.T) {
	// First, bind a port manually
	listener, err := net.Listen("tcp", "127.0.0.1:19400")
	if err != nil {
		t.Fatalf("Failed to bind test port: %v", err)
	}
	defer listener.Close()

	// Try to start server on the same port
	cfg := testConfig(map[int]config.TCPRouteConfig{
		19400: {Context: "test", Namespace: "ns", Service: "svc", Port: 80},
	})
	mgr := &mockManager{}
	s := NewServer(cfg, mgr)

	err = s.Start()
	if err == nil {
		s.Shutdown()
		t.Error("Expected error when starting server on occupied port")
	}
}

func TestServer_Start_NoRoutes(t *testing.T) {
	// Server with no routes should start successfully
	cfg := testConfig(map[int]config.TCPRouteConfig{})
	mgr := &mockManager{}
	s := NewServer(cfg, mgr)

	err := s.Start()
	if err != nil {
		t.Fatalf("Failed to start server with no routes: %v", err)
	}
	s.Shutdown()
}

func TestServer_Shutdown_MultipleCallsSafe(t *testing.T) {
	cfg := testConfig(map[int]config.TCPRouteConfig{
		19500: {Context: "test", Namespace: "ns", Service: "svc", Port: 80},
	})
	NewServer(cfg, &mockManager{}).Shutdown() // before Start

	s := NewServer(cfg, &mockManager{})
	err := s.Start()
	if err != nil {
		t.Fatalf("Failed to start server: %v", err)
	}

	// Multiple shutdown calls should be safe
	s.Shutdown()
	s.Shutdown()
	s.Shutdown()

	if accepts("127.0.0.1:19500") {
		t.Error("Port still accepts connections after shutdown")
	}
}

// recordingManager reports what each connection asks for, and refuses it.
type recordingManager struct {
	asked chan string
}

func (m *recordingManager) GetOrCreateTCPTunnel(port int) (tunnelmgr.TunnelHandle, error) {
	m.asked <- fmt.Sprintf("tunnel for %d", port)
	return nil, errors.New("refused by the test")
}

func (m *recordingManager) GetClientForContext(_ []string, contextName string) (*kubernetes.Clientset, *rest.Config, error) {
	m.asked <- "client for " + contextName
	return nil, nil, errors.New("refused by the test")
}

func TestServer_Start_MixedRoutesAndJump(t *testing.T) {
	// Test config with both regular routes and jump routes
	cfg := &config.Config{
		Verbose: false,
		TCP: config.TCPConfig{
			K8s: config.TCPK8sConfig{
				Routes: map[int]config.TCPRouteConfig{
					19600: {Context: "test", Namespace: "ns", Service: "svc1", Port: 80},
				},
				Jump: map[int]config.JumpRouteConfig{
					19601: {
						Context:   "jump-context",
						Namespace: "ns",
						Via: config.ViaConfig{
							Pod: "jump-pod",
						},
						Target: config.TargetConfig{
							Host: "database.internal",
							Port: 5432,
						},
					},
				},
			},
		},
	}
	mgr := &recordingManager{asked: make(chan string, 1)}
	s := NewServer(cfg, mgr)

	err := s.Start()
	if err != nil {
		t.Fatalf("Failed to start server with mixed routes: %v", err)
	}
	defer s.Shutdown()

	// A route asks for a tunnel, a jump for a client, whichever loopback address is used
	want := map[string]string{
		"127.0.0.1:19600": "tunnel for 19600",
		"127.0.0.1:19601": "client for jump-context",
	}
	if hasIPv6Loopback() {
		want["[::1]:19600"] = "tunnel for 19600"
		want["[::1]:19601"] = "client for jump-context"
	}
	for addr, asked := range want {
		if !accepts(addr) {
			t.Errorf("%s does not accept connections", addr)
			continue
		}
		select {
		case got := <-mgr.asked:
			if got != asked {
				t.Errorf("connection to %s asked for a %s, want a %s", addr, got, asked)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("connection to %s was not handled", addr)
		}
	}
}
