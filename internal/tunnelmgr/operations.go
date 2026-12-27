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

// startTimeout only guards against an API server that never answers. It leaves time for an exec
// credential plugin that asks the user to log in. On a pod route that login is part of the
// port-forward, so the shorter tunnel.PortForwardReadyTimeout applies.
const startTimeout = 2 * time.Minute

// RunningTunnel calls get, which returns an acquired tunnel, and starts that tunnel unless it is
// running. If it failed after the manager handed it out, the manager has a replacement, so this
// tries once more. The caller must Release the returned tunnel; on error there is none.
func RunningTunnel(ctx context.Context, get func() (TunnelHandle, error)) (TunnelHandle, error) {
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()

	for retried := false; ; retried = true {
		tun, err := get()
		if err != nil {
			return nil, err
		}
		if err = tun.Start(ctx); err == nil {
			return tun, nil
		}
		tun.Release()
		if retried || !errors.Is(err, ErrTunnelFailed) {
			return nil, err
		}
	}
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
