package tunnelmgr

import (
	"bytes"
	"context"
	"log"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/atas/autotunnel/internal/config"
	"github.com/atas/autotunnel/internal/tunnel"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// mockTunnel implements TunnelHandle for testing
type mockTunnel struct {
	mu           sync.RWMutex
	running      bool
	stopped      bool
	localPort    int
	scheme       string
	idleDuration time.Duration
	state        tunnel.State
	activeConns  int
}

func newMockTunnel(running bool) *mockTunnel {
	return &mockTunnel{
		running:   running,
		localPort: 12345,
		scheme:    "http",
		state:     tunnel.StateRunning,
	}
}

func (m *mockTunnel) IsRunning() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.running
}

func (m *mockTunnel) Start(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.running = true
	m.state = tunnel.StateRunning
	return nil
}

func (m *mockTunnel) Stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.running = false
	m.stopped = true
	m.state = tunnel.StateStopped
}

func (m *mockTunnel) LocalPort() int {
	return m.localPort
}

func (m *mockTunnel) Scheme() string {
	return m.scheme
}

func (m *mockTunnel) Acquire() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.activeConns++
}

func (m *mockTunnel) Release() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.activeConns--
}

func (m *mockTunnel) ActiveConns() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.activeConns
}

func (m *mockTunnel) IdleDuration() time.Duration {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.idleDuration
}

func (m *mockTunnel) State() tunnel.State {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.state
}

func (m *mockTunnel) MarkFailed(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.running = false
	m.state = tunnel.StateFailed
}

func (m *mockTunnel) wasStopped() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.stopped
}

// Helper to create a test config
func testConfig(routes map[string]config.K8sRouteConfig) *config.Config {
	return &config.Config{
		HTTP: config.HTTPConfig{
			ListenAddr:  ":8989",
			IdleTimeout: 60 * time.Minute,
			K8s: config.K8sConfig{
				Routes: routes,
			},
		},
	}
}

func TestGetOrCreateTunnel_UnknownHostname(t *testing.T) {
	cfg := testConfig(map[string]config.K8sRouteConfig{})
	m := NewManager(cfg)

	_, err := m.GetOrCreateTunnel("unknown.localhost")

	if err == nil {
		t.Error("Expected error for unknown hostname")
	}
	if err.Error() != "no route configured for hostname: unknown.localhost" {
		t.Errorf("Unexpected error message: %v", err)
	}
}

func TestGetOrCreateTunnel_ReturnsExistingRunning(t *testing.T) {
	routes := map[string]config.K8sRouteConfig{
		"test.localhost": {Context: "test", Namespace: "default", Service: "test", Port: 80},
	}
	cfg := testConfig(routes)
	m := NewManager(cfg)

	// Inject a running mock tunnel
	existingTunnel := newMockTunnel(true)
	m.tunnels.byKey["test.localhost"] = existingTunnel

	// Act
	result, err := m.GetOrCreateTunnel("test.localhost")

	// Assert
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if result != existingTunnel {
		t.Error("Expected to return the existing tunnel")
	}
	if got := existingTunnel.ActiveConns(); got != 1 {
		t.Errorf("ActiveConns = %d, want 1: the tunnel is handed out acquired", got)
	}
}

func TestGetOrCreateTunnel_RemovesFailedTunnel(t *testing.T) {
	routes := map[string]config.K8sRouteConfig{
		"test.localhost": {Context: "test", Namespace: "default", Service: "test", Port: 80},
	}
	cfg := testConfig(routes)
	m := NewManager(cfg)

	// Inject a failed mock tunnel (should be replaced)
	failedTunnel := newMockTunnel(false)
	failedTunnel.state = tunnel.StateFailed // Failed state should trigger replacement
	m.tunnels.byKey["test.localhost"] = failedTunnel

	// Set up factory to return a new mock - factory receives nil k8s clients in this test
	factoryCalled := false
	newTunnel := newMockTunnel(false)
	m.tunnelFactory = func(hostname string, cfg config.K8sRouteConfig,
		clientset kubernetes.Interface, restConfig *rest.Config, verbose bool) TunnelHandle {
		factoryCalled = true
		return newTunnel
	}

	// Pre-populate k8s client cache to avoid real k8s client creation
	m.clientFactory.InjectClient(nil, "test", nil, nil)

	// Act
	result, err := m.GetOrCreateTunnel("test.localhost")

	// Assert
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if !factoryCalled {
		t.Error("Expected factory to be called for new tunnel")
	}
	if result != newTunnel {
		t.Error("Expected to return a new tunnel, not the stopped one")
	}
	if got := newTunnel.ActiveConns(); got != 1 {
		t.Errorf("ActiveConns = %d, want 1: the tunnel is handed out acquired", got)
	}
	if _, exists := m.tunnels.byKey["test.localhost"]; !exists {
		t.Error("Expected new tunnel to be stored in map")
	}
}

func TestCleanupIdleTunnels_StopsIdleTunnels(t *testing.T) {
	routes := map[string]config.K8sRouteConfig{
		"idle.localhost":   {Context: "test", Namespace: "default", Service: "idle", Port: 80},
		"active.localhost": {Context: "test", Namespace: "default", Service: "active", Port: 80},
	}
	cfg := testConfig(routes)
	cfg.HTTP.IdleTimeout = 30 * time.Minute
	m := NewManager(cfg)

	// Idle tunnel (exceeded timeout)
	idleTunnel := newMockTunnel(true)
	idleTunnel.idleDuration = 60 * time.Minute // > 30m timeout

	// Active tunnel (within timeout)
	activeTunnel := newMockTunnel(true)
	activeTunnel.idleDuration = 10 * time.Minute // < 30m timeout

	m.tunnels.byKey["idle.localhost"] = idleTunnel
	m.tunnels.byKey["active.localhost"] = activeTunnel

	// Act
	var logs bytes.Buffer
	log.SetOutput(&logs)
	m.cleanupIdleTunnels()
	log.SetOutput(os.Stderr)

	// Assert
	if !idleTunnel.wasStopped() {
		t.Error("Expected idle tunnel to be stopped")
	}
	if want := "Tunnel stopped: idle.localhost (idle for 1h0m0s)"; !strings.Contains(logs.String(), want) {
		t.Errorf("logs = %q, want %q", logs.String(), want)
	}
	if activeTunnel.wasStopped() {
		t.Error("Expected active tunnel to NOT be stopped")
	}
	if _, exists := m.tunnels.byKey["idle.localhost"]; exists {
		t.Error("Expected idle tunnel to be removed from map")
	}
	if _, exists := m.tunnels.byKey["active.localhost"]; !exists {
		t.Error("Expected active tunnel to remain in map")
	}
}

// A connection still being routed while the config reloads must not open a tunnel under the
// old config, as nothing would stop it any more.
func TestGetOrCreate_RefusedAfterShutdown(t *testing.T) {
	cfg := testConfig(map[string]config.K8sRouteConfig{
		"test.localhost": {Context: "test", Namespace: "default", Service: "test", Port: 80},
	})
	cfg.TCP.K8s.Routes = map[int]config.TCPRouteConfig{
		5432: {Context: "test", Namespace: "default", Service: "postgres", Port: 5432},
	}
	m := NewManager(cfg)
	m.tunnelFactory = func(string, config.K8sRouteConfig, kubernetes.Interface, *rest.Config, bool) TunnelHandle {
		t.Error("tunnel created after Shutdown")
		return newMockTunnel(false)
	}
	m.Shutdown()
	m.clientFactory.InjectClient(nil, "test", nil, nil)

	if _, err := m.GetOrCreateTunnel("test.localhost"); err == nil {
		t.Error("GetOrCreateTunnel after Shutdown should return an error")
	}
	if _, err := m.GetOrCreateTCPTunnel(5432); err == nil {
		t.Error("GetOrCreateTCPTunnel after Shutdown should return an error")
	}
}

func TestGetOrCreateTunnel_StaticRouteInAnyCase(t *testing.T) {
	m := NewManager(testConfig(map[string]config.K8sRouteConfig{
		"test.localhost": {Context: "test", Namespace: "default", Service: "test", Port: 80},
	}))
	m.tunnelFactory = func(string, config.K8sRouteConfig, kubernetes.Interface, *rest.Config, bool) TunnelHandle {
		return newMockTunnel(false)
	}
	m.clientFactory.InjectClient(nil, "test", nil, nil)

	lower, err := m.GetOrCreateTunnel("test.localhost")
	if err != nil {
		t.Fatal(err)
	}
	mixed, err := m.GetOrCreateTunnel("Test.LocalHost")
	if err != nil {
		t.Fatal(err)
	}
	if mixed != lower {
		t.Error("one route got two tunnels")
	}
}

func TestShutdown_StopsAllTunnels(t *testing.T) {
	cfg := testConfig(map[string]config.K8sRouteConfig{})
	m := NewManager(cfg)

	tunnel1 := newMockTunnel(true)
	tunnel2 := newMockTunnel(true)
	tunnel3 := newMockTunnel(false) // not running

	m.tunnels.byKey["t1.localhost"] = tunnel1
	m.tunnels.byKey["t2.localhost"] = tunnel2
	m.tunnels.byKey["t3.localhost"] = tunnel3

	// Start manager (starts the cleanup loop)
	m.Start()

	// Shutdown
	m.Shutdown()

	// Tunnels that are not running are stopped too, as one could be starting
	if !tunnel1.wasStopped() {
		t.Error("Expected tunnel1 to be stopped")
	}
	if !tunnel2.wasStopped() {
		t.Error("Expected tunnel2 to be stopped")
	}
	if !tunnel3.wasStopped() {
		t.Error("Expected tunnel3 to be stopped")
	}

	// Tunnels map should be cleared
	if len(m.tunnels.byKey) != 0 {
		t.Errorf("Expected tunnels map to be empty, got %d entries", len(m.tunnels.byKey))
	}
}

func TestGetOrCreateTunnel_DynamicRouteResolution(t *testing.T) {
	// Config with dynamic_host but no static routes
	cfg := &config.Config{
		HTTP: config.HTTPConfig{
			ListenAddr:  ":8989",
			IdleTimeout: 60 * time.Minute,
			K8s: config.K8sConfig{
				DynamicHost: "k8s.localhost",
				Routes:      map[string]config.K8sRouteConfig{}, // empty
			},
		},
	}
	m := NewManager(cfg)

	// Set up factory to capture what config was used
	var capturedConfig config.K8sRouteConfig
	m.tunnelFactory = func(hostname string, cfg config.K8sRouteConfig,
		clientset kubernetes.Interface, restConfig *rest.Config, verbose bool) TunnelHandle {
		capturedConfig = cfg
		return newMockTunnel(false)
	}

	// Pre-populate k8s client cache
	m.clientFactory.InjectClient(nil, "microk8s", nil, nil)

	// Act - use dynamic hostname format
	_, err := m.GetOrCreateTunnel("nginx-80.svc.default.ns.microk8s.cx.k8s.localhost")

	// Assert
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if capturedConfig.Service != "nginx" {
		t.Errorf("Expected service 'nginx', got %q", capturedConfig.Service)
	}
	if capturedConfig.Port != 80 {
		t.Errorf("Expected port 80, got %d", capturedConfig.Port)
	}
	if capturedConfig.Namespace != "default" {
		t.Errorf("Expected namespace 'default', got %q", capturedConfig.Namespace)
	}
	if capturedConfig.Context != "microk8s" {
		t.Errorf("Expected context 'microk8s', got %q", capturedConfig.Context)
	}
}

func TestGetOrCreateTunnel_DynamicContextsAllowlist(t *testing.T) {
	const (
		allowed = "nginx-80.svc.default.ns.dev.cx.k8s.localhost"
		refused = "nginx-80.svc.default.ns.prod.cx.k8s.localhost"
		unknown = "nginx-80.svc.default.ns.neverbuilt.cx.k8s.localhost"
	)

	cfg := testConfig(map[string]config.K8sRouteConfig{})
	cfg.HTTP.K8s.DynamicHost = "k8s.localhost"
	cfg.HTTP.K8s.DynamicContexts = []string{"dev"}
	m := NewManager(cfg)

	var created []string
	m.tunnelFactory = func(hostname string, cfg config.K8sRouteConfig,
		clientset kubernetes.Interface, restConfig *rest.Config, verbose bool) TunnelHandle {
		created = append(created, hostname)
		return newMockTunnel(false)
	}

	// A cached client for prod means only the allowlist can refuse it
	m.clientFactory.InjectClient(nil, "dev", nil, nil)
	m.clientFactory.InjectClient(nil, "prod", nil, nil)

	if _, err := m.GetOrCreateTunnel(allowed); err != nil {
		t.Errorf("allowed context: unexpected error: %v", err)
	}

	_, err := m.GetOrCreateTunnel(refused)
	if err == nil || !strings.Contains(err.Error(), "dynamic_contexts") {
		t.Errorf("refused context: err = %v, want a dynamic_contexts error", err)
	}

	// No cached client here: reaching the factory would fail with its own error
	_, err = m.GetOrCreateTunnel(unknown)
	if err == nil || strings.Contains(err.Error(), "k8s client") {
		t.Errorf("unknown context: err = %v, want refusal before any client is built", err)
	}

	if len(created) != 1 || created[0] != allowed {
		t.Errorf("tunnels created = %v, want only %s", created, allowed)
	}
}

// The allowlist limits dynamic routing only: a static route is the user's own choice.
func TestGetOrCreateTunnel_DynamicContextsIgnoredForStaticRoutes(t *testing.T) {
	cfg := testConfig(map[string]config.K8sRouteConfig{
		"prod.localhost": {Context: "prod", Namespace: "default", Service: "app", Port: 80},
	})
	cfg.HTTP.K8s.DynamicHost = "k8s.localhost"
	cfg.HTTP.K8s.DynamicContexts = []string{"dev"}
	m := NewManager(cfg)
	m.tunnelFactory = func(hostname string, cfg config.K8sRouteConfig,
		clientset kubernetes.Interface, restConfig *rest.Config, verbose bool) TunnelHandle {
		return newMockTunnel(false)
	}
	m.clientFactory.InjectClient(nil, "prod", nil, nil)

	if _, err := m.GetOrCreateTunnel("prod.localhost"); err != nil {
		t.Errorf("static route refused: %v", err)
	}
}

func TestCleanupIdleTunnels_EvictsNonRunningEntries(t *testing.T) {
	cfg := testConfig(map[string]config.K8sRouteConfig{})
	cfg.HTTP.IdleTimeout = 30 * time.Minute
	m := NewManager(cfg)

	add := func(hostname string, state tunnel.State, idle time.Duration) {
		tun := newMockTunnel(false)
		tun.state = state
		tun.idleDuration = idle
		m.tunnels.byKey[hostname] = tun
	}
	add("never-started.localhost", tunnel.StateIdle, time.Hour)
	add("failed.localhost", tunnel.StateFailed, time.Hour)
	add("starting.localhost", tunnel.StateStarting, time.Hour)
	add("recent-failure.localhost", tunnel.StateFailed, time.Minute)

	failedTCP := newMockTunnel(false)
	failedTCP.state = tunnel.StateFailed
	failedTCP.idleDuration = time.Hour
	m.tcpTunnels.byKey[5432] = failedTCP

	m.cleanupIdleTunnels()

	if len(m.tcpTunnels.byKey) != 0 {
		t.Error("expected the failed TCP tunnel to be evicted")
	}

	for _, gone := range []string{"never-started.localhost", "failed.localhost"} {
		if _, exists := m.tunnels.byKey[gone]; exists {
			t.Errorf("expected %s to be evicted", gone)
		}
	}
	for _, kept := range []string{"starting.localhost", "recent-failure.localhost"} {
		if _, exists := m.tunnels.byKey[kept]; !exists {
			t.Errorf("expected %s to stay", kept)
		}
	}
}

func TestManager_ConcurrentGetOrCreateTunnel(t *testing.T) {
	routes := map[string]config.K8sRouteConfig{
		"test1.localhost": {Context: "test", Namespace: "default", Service: "test1", Port: 80},
		"test2.localhost": {Context: "test", Namespace: "default", Service: "test2", Port: 80},
	}
	cfg := testConfig(routes)
	m := NewManager(cfg)

	// Pre-populate k8s client cache
	m.clientFactory.InjectClient(nil, "test", nil, nil)

	// Set up factory
	m.tunnelFactory = func(hostname string, cfg config.K8sRouteConfig,
		clientset kubernetes.Interface, restConfig *rest.Config, verbose bool) TunnelHandle {
		return newMockTunnel(false)
	}

	var wg sync.WaitGroup
	const goroutines = 50

	// Concurrent access should be safe
	for range goroutines {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = m.GetOrCreateTunnel("test1.localhost")
		}()
		go func() {
			defer wg.Done()
			_, _ = m.GetOrCreateTunnel("test2.localhost")
		}()
	}

	wg.Wait()
}

func TestManager_CleanupIdleTunnels_NoTunnels(t *testing.T) {
	cfg := testConfig(map[string]config.K8sRouteConfig{})
	m := NewManager(cfg)

	// Should not panic with empty tunnels map
	m.cleanupIdleTunnels()

	if len(m.tunnels.byKey) != 0 {
		t.Errorf("Expected 0 tunnels, got %d", len(m.tunnels.byKey))
	}
}

func TestCleanupIdleTunnels_KeepsTunnelsWithActiveConnections(t *testing.T) {
	cfg := testConfig(map[string]config.K8sRouteConfig{})
	cfg.HTTP.IdleTimeout = 30 * time.Minute
	m := NewManager(cfg)

	// A long psql session or WebSocket: no new connection for far longer than the timeout
	httpTunnel := newMockTunnel(true)
	httpTunnel.idleDuration = 60 * time.Minute
	httpTunnel.activeConns = 1
	m.tunnels.byKey["busy.localhost"] = httpTunnel

	tcpTunnel := newMockTunnel(true)
	tcpTunnel.idleDuration = 60 * time.Minute
	tcpTunnel.activeConns = 1
	m.tcpTunnels.byKey[5432] = tcpTunnel

	m.cleanupIdleTunnels()

	if httpTunnel.wasStopped() {
		t.Error("HTTP tunnel with an active connection should not be stopped")
	}
	if tcpTunnel.wasStopped() {
		t.Error("TCP tunnel with an active connection should not be stopped")
	}
	if _, ok := m.tunnels.byKey["busy.localhost"]; !ok {
		t.Error("HTTP tunnel with an active connection should stay in the map")
	}
	if _, ok := m.tcpTunnels.byKey[5432]; !ok {
		t.Error("TCP tunnel with an active connection should stay in the map")
	}

	// Once the connections end, the idle timeout applies again
	httpTunnel.activeConns = 0
	tcpTunnel.activeConns = 0

	m.cleanupIdleTunnels()

	if !httpTunnel.wasStopped() {
		t.Error("idle HTTP tunnel with no connections should be stopped")
	}
	if !tcpTunnel.wasStopped() {
		t.Error("idle TCP tunnel with no connections should be stopped")
	}
}

func TestManager_CleanupIdleTCPTunnels(t *testing.T) {
	cfg := &config.Config{
		HTTP: config.HTTPConfig{
			IdleTimeout: 30 * time.Minute,
		},
		TCP: config.TCPConfig{
			IdleTimeout: 0, // Should fall back to HTTP idle timeout
			K8s: config.TCPK8sConfig{
				Routes: map[int]config.TCPRouteConfig{
					5432: {Context: "test", Namespace: "default", Service: "postgres", Port: 5432},
				},
			},
		},
	}
	m := NewManager(cfg)

	// Add idle TCP tunnel
	idleTunnel := newMockTunnel(true)
	idleTunnel.idleDuration = 60 * time.Minute // > 30m timeout (uses HTTP fallback)
	m.tcpTunnels.byKey[5432] = idleTunnel

	// Active TCP tunnel
	activeTunnel := newMockTunnel(true)
	activeTunnel.idleDuration = 10 * time.Minute
	m.tcpTunnels.byKey[3306] = activeTunnel

	// Act
	m.cleanupIdleTunnels()

	// Idle tunnel should be stopped
	if !idleTunnel.wasStopped() {
		t.Error("Expected idle TCP tunnel to be stopped")
	}
	if activeTunnel.wasStopped() {
		t.Error("Expected active TCP tunnel to NOT be stopped")
	}
}

// A tunnel that finishes starting while cleanup looks at it must be stopped, not just dropped
// from the map, or its port-forward keeps running with nothing to stop it.
func TestCleanupIdleTunnels_StopsTunnelThatJustStarted(t *testing.T) {
	cfg := testConfig(map[string]config.K8sRouteConfig{})
	cfg.HTTP.IdleTimeout = 30 * time.Minute
	m := NewManager(cfg)

	// IsRunning still reports the start, State already reports it running
	tun := newMockTunnel(false)
	tun.state = tunnel.StateRunning
	tun.idleDuration = 60 * time.Minute
	m.tunnels.byKey["slow.localhost"] = tun

	m.cleanupIdleTunnels()

	if !tun.wasStopped() {
		t.Error("tunnel removed from the map without being stopped")
	}
	if _, ok := m.tunnels.byKey["slow.localhost"]; ok {
		t.Error("idle tunnel should be removed from the map")
	}
}
