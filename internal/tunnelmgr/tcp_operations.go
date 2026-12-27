package tunnelmgr

import (
	"fmt"
	"log"
)

// GetOrCreateTCPTunnel returns the tunnel for a TCP route, acquired: the caller must Release it.
func (m *Manager) GetOrCreateTCPTunnel(localPort int) (TunnelHandle, error) {
	return m.tcpTunnels.getOrCreate(localPort, func() (TunnelHandle, error) {
		routeConfig, ok := m.config.TCP.K8s.Routes[localPort]
		if !ok {
			return nil, fmt.Errorf("no TCP route configured for port %d", localPort)
		}

		clientset, restConfig, err := m.clientFactory.GetClientForContext(m.config.TCP.K8s.ResolvedKubeconfigs, routeConfig.Context)
		if err != nil {
			return nil, fmt.Errorf("failed to get k8s client for context %s: %w", routeConfig.Context, err)
		}

		if m.config.Verbose {
			log.Printf("[tcp] Creating tunnel for port %d -> %s/%s:%d",
				localPort, routeConfig.Namespace, routeConfig.TargetDisplay(), routeConfig.Port)
		}

		return m.tunnelFactory(
			fmt.Sprintf("tcp:%d", localPort),
			routeConfig.ToK8sRouteConfig(),
			clientset,
			restConfig,
			m.config.Verbose,
		), nil
	})
}
