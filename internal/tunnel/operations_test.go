package tunnel

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/atas/autotunnel/internal/config"
)

func TestTunnel_Scheme(t *testing.T) {
	tests := []struct {
		name     string
		scheme   string
		expected string
	}{
		{"empty defaults to http", "", "http"},
		{"explicit http", "http", "http"},
		{"explicit https", "https", "https"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tunnel := &Tunnel{
				config: config.K8sRouteConfig{Scheme: tt.scheme},
			}
			if got := tunnel.Scheme(); got != tt.expected {
				t.Errorf("Scheme() = %q, want %q", got, tt.expected)
			}
		})
	}
}

type testError struct {
	msg string
}

func (e *testError) Error() string {
	return e.msg
}

func TestTunnel_ConcurrentAcquireRelease(t *testing.T) {
	tunnel := NewTunnel("test.localhost", config.K8sRouteConfig{}, nil, nil, false)

	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			tunnel.Acquire()
			_ = tunnel.IdleDuration()
			tunnel.Release()
		})
	}
	wg.Wait()

	if got := tunnel.ActiveConns(); got != 0 {
		t.Errorf("ActiveConns = %d, want 0", got)
	}
}

func TestTunnel_MarkFailed_FromIdle(t *testing.T) {
	tun := &Tunnel{
		hostname: "test.localhost",
		state:    StateIdle,
	}

	tun.MarkFailed(&testError{msg: "should not change state"})

	// Idle tunnels should not be marked failed (they're already stopped)
	if tun.state != StateIdle {
		t.Errorf("state = %v, want %v (should remain idle)", tun.state, StateIdle)
	}
}

// Callers holding a failed tunnel tell this error apart, to ask the manager for its replacement.
func TestTunnel_StartAfterFailedReturnsErrFailed(t *testing.T) {
	cause := &testError{msg: "connection reset by peer"}
	tun := &Tunnel{hostname: "test.localhost", state: StateRunning, stopChan: make(chan struct{})}
	tun.MarkFailed(cause)

	err := tun.Start(context.Background())
	if !errors.Is(err, ErrFailed) {
		t.Errorf("Start = %v, want ErrFailed", err)
	}
	if !errors.Is(err, cause) {
		t.Errorf("Start = %v, want it to wrap %v", err, cause)
	}
}
