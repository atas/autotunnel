package tunnelmgr

import (
	"maps"
	"testing"

	"github.com/atas/autotunnel/internal/config"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// testConfigWithTCP creates a test config with TCP routes
func testConfigWithTCP(tcpRoutes map[int]config.TCPRouteConfig) *config.Config {
	return &config.Config{
		TCP: config.TCPConfig{
			K8s: config.TCPK8sConfig{
				Routes:              tcpRoutes,
				ResolvedKubeconfigs: []string{"/fake/kubeconfig"},
			},
		},
	}
}

func TestGetOrCreateTCPTunnel_UnknownPort(t *testing.T) {
	cfg := testConfigWithTCP(map[int]config.TCPRouteConfig{})
	m := NewManager(cfg)

	_, err := m.GetOrCreateTCPTunnel(9999)

	if err == nil {
		t.Fatal("Expected error for unknown port")
	}
	expectedErr := "no TCP route configured for port 9999"
	if err.Error() != expectedErr {
		t.Errorf("Expected error %q, got %q", expectedErr, err.Error())
	}
}

func TestGetOrCreateTCPTunnel_RouteTarget(t *testing.T) {
	m := NewManager(testConfigWithTCP(map[int]config.TCPRouteConfig{
		5432:  {Context: "test", Namespace: "databases", Service: "pg", Port: 5433},
		27017: {Context: "test", Namespace: "mongo", Pod: "mongo-0", Port: 27018},
	}))
	m.clientFactory.InjectClient([]string{"/fake/kubeconfig"}, "test", nil, nil)

	got := map[string]config.K8sRouteConfig{}
	m.tunnelFactory = func(hostname string, cfg config.K8sRouteConfig,
		clientset kubernetes.Interface, restConfig *rest.Config, verbose bool) TunnelHandle {
		got[hostname] = cfg
		return newMockTunnel(false)
	}

	for _, port := range []int{5432, 27017} {
		if _, err := m.GetOrCreateTCPTunnel(port); err != nil {
			t.Fatalf("GetOrCreateTCPTunnel(%d) error = %v", port, err)
		}
	}

	want := map[string]config.K8sRouteConfig{
		"tcp:5432":  {Context: "test", Namespace: "databases", Service: "pg", Port: 5433, Scheme: "tcp"},
		"tcp:27017": {Context: "test", Namespace: "mongo", Pod: "mongo-0", Port: 27018, Scheme: "tcp"},
	}
	if !maps.Equal(got, want) {
		t.Errorf("tunnels created for %+v, want %+v", got, want)
	}
}
