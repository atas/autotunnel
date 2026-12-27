package tunnelmgr

import (
	"errors"
	"sync"
	"time"

	"github.com/atas/autotunnel/internal/tunnel"
)

var errShutDown = errors.New("tunnel manager is shut down")

// tunnelSet holds the tunnels of one kind: HTTP by hostname, TCP by local port. The two are
// kept apart so that a hostname sent by a client can never name a TCP tunnel.
type tunnelSet[K comparable] struct {
	mu     sync.Mutex
	byKey  map[K]TunnelHandle
	closed bool
}

// getOrCreate returns the tunnel for key, calling create if there is none or it can't be used any
// more. The tunnel is acquired under the lock, so that closeIdle cannot stop it before the caller
// uses it. The caller must Release it.
func (s *tunnelSet[K]) getOrCreate(key K, create func() (TunnelHandle, error)) (TunnelHandle, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil, errShutDown
	}

	if tun, ok := s.byKey[key]; ok {
		// Preserve tunnels that are idle, starting, or running
		if state := tun.State(); state != tunnel.StateStopped && state != tunnel.StateFailed {
			tun.Acquire()
			return tun, nil
		}
		delete(s.byKey, key)
	}

	tun, err := create()
	if err != nil {
		return nil, err
	}
	s.byKey[key] = tun
	tun.Acquire()
	return tun, nil
}

// closeIdle stops and drops the tunnels unused for longer than timeout, calling logStop before
// it stops a running one.
func (s *tunnelSet[K]) closeIdle(timeout time.Duration, logStop func(key K, tun TunnelHandle)) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for key, tun := range s.byKey {
		// A tunnel with open connections is in use however long since its last request
		if tun.IdleDuration() <= timeout || tun.ActiveConns() > 0 {
			continue
		}
		// Read once: a tunnel that finished starting between two reads would be dropped
		// from the map without Stop, leaving its port-forward running
		switch tun.State() {
		case tunnel.StateRunning:
			logStop(key, tun)
			tun.Stop()
			delete(s.byKey, key)
		case tunnel.StateStarting:
		default:
			// Never started or failed: no port-forward to stop, only a map entry.
			// Dynamic hostnames are client-supplied, so these would pile up forever.
			delete(s.byKey, key)
		}
	}
}

// stopAll stops every tunnel, calling logStop before it stops a running one. Later calls to
// getOrCreate fail, as nothing would stop a tunnel created after this.
func (s *tunnelSet[K]) stopAll(logStop func(key K)) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.closed = true
	for key, tun := range s.byKey {
		if tun.IsRunning() {
			logStop(key)
		}
		tun.Stop() // also ends a start in progress
	}
	clear(s.byKey)
}
