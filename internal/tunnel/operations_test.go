package tunnel

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/atas/autotunnel/internal/config"
)

func TestTunnel_LocalPort(t *testing.T) {
	tunnel := &Tunnel{localPort: 12345}

	if got := tunnel.LocalPort(); got != 12345 {
		t.Errorf("LocalPort() = %d, want %d", got, 12345)
	}
}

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

func TestTunnel_ConcurrentLocalPortAccess(t *testing.T) {
	tunnel := &Tunnel{localPort: 8080}

	var wg sync.WaitGroup
	const goroutines = 100

	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			port := tunnel.LocalPort()
			if port != 8080 {
				t.Errorf("LocalPort() = %d, want 8080", port)
			}
		}()
	}

	wg.Wait()
}

func TestTunnel_MarkFailed_FromRunning(t *testing.T) {
	stopChan := make(chan struct{})
	tun := &Tunnel{
		hostname: "test.localhost",
		state:    StateRunning,
		stopChan: stopChan,
	}

	testErr := &testError{msg: "connection reset by peer"}
	tun.MarkFailed(testErr)

	if tun.state != StateFailed {
		t.Errorf("state = %v, want %v", tun.state, StateFailed)
	}
	if tun.lastError != testErr {
		t.Errorf("lastError = %v, want %v", tun.lastError, testErr)
	}

	// stopChan should have been closed
	select {
	case <-stopChan:
		// expected
	default:
		t.Error("stopChan should have been closed")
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

func TestTunnel_MarkFailed_FromFailed(t *testing.T) {
	tun := &Tunnel{
		hostname: "test.localhost",
		state:    StateFailed,
	}

	tun.MarkFailed(&testError{msg: "second error"})

	// Already failed -- should remain failed but not panic
	if tun.state != StateFailed {
		t.Errorf("state = %v, want %v", tun.state, StateFailed)
	}
}

func TestTunnel_MarkFailed_NilStopChan(t *testing.T) {
	tun := &Tunnel{
		hostname: "test.localhost",
		state:    StateRunning,
		stopChan: nil,
	}

	// Should not panic with nil stopChan
	tun.MarkFailed(&testError{msg: "test"})

	if tun.state != StateFailed {
		t.Errorf("state = %v, want %v", tun.state, StateFailed)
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
