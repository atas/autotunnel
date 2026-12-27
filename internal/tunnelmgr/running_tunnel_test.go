package tunnelmgr

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
)

// startableTunnel counts connections and starts with a fixed result.
type startableTunnel struct {
	TunnelHandle
	startErr error
	starts   int
	active   int
}

func (s *startableTunnel) Start(context.Context) error { s.starts++; return s.startErr }
func (s *startableTunnel) Acquire()                    { s.active++ }
func (s *startableTunnel) Release()                    { s.active-- }

func TestRunningTunnel(t *testing.T) {
	stale := fmt.Errorf("%w: port-forward died", ErrTunnelFailed)
	noPod := errors.New("no pod")
	noRoute := errors.New("no route")

	tests := []struct {
		name      string
		startErrs []error // of the tunnels the manager hands out, before getErr
		getErr    error
		wantErr   error
	}{
		{name: "starts", startErrs: []error{nil}},
		{name: "no tunnel", getErr: noRoute, wantErr: noRoute},
		{name: "start fails", startErrs: []error{noPod}, wantErr: noPod},
		{name: "replaced", startErrs: []error{stale, nil}},
		{name: "replacement fails", startErrs: []error{stale, noPod}, wantErr: noPod},
		{name: "replacement failed too", startErrs: []error{stale, stale}, wantErr: ErrTunnelFailed},
		{name: "no replacement", startErrs: []error{stale}, getErr: noRoute, wantErr: noRoute},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var handedOut []*startableTunnel
			got, err := RunningTunnel(context.Background(), func() (TunnelHandle, error) {
				if len(handedOut) == len(tt.startErrs) {
					if tt.getErr == nil {
						t.Fatal("asked for one tunnel too many")
					}
					return nil, tt.getErr
				}
				tun := &startableTunnel{startErr: tt.startErrs[len(handedOut)]}
				handedOut = append(handedOut, tun)
				tun.Acquire() // as the manager does
				return tun, nil
			})

			if !errors.Is(err, tt.wantErr) {
				t.Errorf("err = %v, want %v", err, tt.wantErr)
			}
			if len(handedOut) != len(tt.startErrs) {
				t.Errorf("asked for %d tunnels, want %d", len(handedOut), len(tt.startErrs))
			}
			if err != nil && got != nil {
				t.Error("returned a tunnel with the error")
			}
			if err == nil && got != handedOut[len(handedOut)-1] {
				t.Error("returned the wrong tunnel")
			}
			for i, tun := range handedOut {
				wantActive := 0
				if err == nil && i == len(handedOut)-1 {
					wantActive = 1 // the caller releases it
				}
				if tun.active != wantActive || tun.starts != 1 {
					t.Errorf("tunnel %d: active = %d, starts = %d, want %d and 1", i, tun.active, tun.starts, wantActive)
				}
			}
		})
	}
}

// hangingTunnel starts for as long as its context lets it, as with an API server that never answers.
type hangingTunnel struct{ startableTunnel }

func (h *hangingTunnel) Start(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }

func TestRunningTunnel_StartIsLimited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tun := &hangingTunnel{}
		// Without the limit, the bubble deadlocks and the test fails
		_, err := RunningTunnel(context.Background(), func() (TunnelHandle, error) {
			tun.Acquire()
			return tun, nil
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("err = %v, want %v", err, context.DeadlineExceeded)
		}
		if tun.active != 0 {
			t.Errorf("active = %d, want the tunnel released", tun.active)
		}
	})
}
