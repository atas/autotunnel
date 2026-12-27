package tunnelmgr

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
)

// GetOrCreateTunnel returns the tunnel for a hostname, acquired: the caller must Release it.
func (m *Manager) GetOrCreateTunnel(hostname string) (TunnelHandle, error) {
	// static routes take priority, then try dynamic pattern matching
	routeConfig, static := m.config.HTTPRoute(hostname)
	if static {
		hostname = strings.ToLower(hostname) // one tunnel per route, however its host is spelled
	}

	return m.tunnels.getOrCreate(hostname, func() (TunnelHandle, error) {
		if !static {
			parsed, ok := ParseDynamicHostname(hostname, m.config.HTTP.K8s.DynamicHost)
			if !ok {
				return nil, fmt.Errorf("no route configured for hostname: %s", hostname)
			}
			if allowed := m.config.HTTP.K8s.DynamicContexts; len(allowed) > 0 && !slices.Contains(allowed, parsed.Context) {
				return nil, fmt.Errorf("context %q is not in dynamic_contexts", parsed.Context)
			}
			routeConfig = *parsed
			log.Printf("[dynamic] Resolved %s -> %s/%s:%d (context: %s)",
				hostname, routeConfig.Namespace, routeConfig.TargetDisplay(), routeConfig.Port, routeConfig.Context)
		}

		clientset, restConfig, err := m.clientFactory.GetClientForContext(m.config.HTTP.K8s.ResolvedKubeconfigs, routeConfig.Context)
		if err != nil {
			return nil, fmt.Errorf("failed to get k8s client for context %s: %w", routeConfig.Context, err)
		}

		return m.tunnelFactory(hostname, routeConfig, clientset, restConfig, m.config.Verbose), nil
	})
}

// StartTunnel starts tun unless it is running. If tun failed after the manager handed it out,
// the manager has a replacement: again gets it, acquired like tun, and it is started instead of
// tun, which is released. The returned tunnel is the one the caller now has to release, also
// when there is an error.
func StartTunnel(ctx context.Context, tun TunnelHandle, again func() (TunnelHandle, error)) (TunnelHandle, error) {
	if tun.IsRunning() {
		return tun, nil
	}
	err := tun.Start(ctx)
	if !errors.Is(err, ErrTunnelFailed) {
		return tun, err
	}
	next, err := again()
	if err != nil {
		return tun, err
	}
	tun.Release()
	return next, next.Start(ctx)
}

func (m *Manager) idleCleanupLoop() {
	defer m.wg.Done()

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			m.cleanupIdleTunnels()
		}
	}
}

func (m *Manager) cleanupIdleTunnels() {
	m.tunnels.closeIdle(m.config.HTTP.IdleTimeout, func(hostname string, tun TunnelHandle) {
		log.Printf("Tunnel stopped: %s (idle for %v)", hostname, tun.IdleDuration().Round(time.Second))
	})

	// TCP idle timeout falls back to HTTP idle timeout if not specified
	tcpIdleTimeout := m.config.TCP.IdleTimeout
	if tcpIdleTimeout == 0 {
		tcpIdleTimeout = m.config.HTTP.IdleTimeout
	}
	m.tcpTunnels.closeIdle(tcpIdleTimeout, func(port int, tun TunnelHandle) {
		target := m.config.TCP.K8s.Routes[port]
		log.Printf("Tunnel stopped: tcp://localhost:%d -> %s/%s (idle for %v)",
			port, target.Namespace, target.TargetDisplay(), tun.IdleDuration().Round(time.Second))
	})
}
