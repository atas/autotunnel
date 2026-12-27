package tunnelmgr

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

// startableTunnel counts connections and starts with a fixed result.
type startableTunnel struct {
	TunnelHandle
	running  bool
	startErr error
	starts   int
	active   int
}

func (s *startableTunnel) IsRunning() bool             { return s.running }
func (s *startableTunnel) Start(context.Context) error { s.starts++; return s.startErr }
func (s *startableTunnel) Acquire()                    { s.active++ }
func (s *startableTunnel) Release()                    { s.active-- }

func TestStartTunnel(t *testing.T) {
	stale := fmt.Errorf("%w: port-forward died", ErrTunnelFailed)
	noPod := errors.New("no pod")
	noRoute := errors.New("no route")

	tests := []struct {
		name       string
		first      startableTunnel
		next       startableTunnel
		againErr   error
		wantAgain  bool
		wantNext   bool // the caller ends up with next
		wantErr    error
		wantStarts int // of first
	}{
		{name: "running", first: startableTunnel{running: true}},
		{name: "starts", wantStarts: 1},
		{name: "start fails", first: startableTunnel{startErr: noPod}, wantErr: noPod, wantStarts: 1},
		{name: "replaced", first: startableTunnel{startErr: stale}, wantAgain: true, wantNext: true, wantStarts: 1},
		{
			name: "replacement fails", first: startableTunnel{startErr: stale}, next: startableTunnel{startErr: noPod},
			wantAgain: true, wantNext: true, wantErr: noPod, wantStarts: 1,
		},
		{
			name: "no replacement", first: startableTunnel{startErr: stale}, againErr: noRoute,
			wantAgain: true, wantErr: noRoute, wantStarts: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			first, next := &tt.first, &tt.next
			asked := false
			first.Acquire()
			got, err := StartTunnel(context.Background(), first, func() (TunnelHandle, error) {
				asked = true
				if tt.againErr != nil {
					return nil, tt.againErr
				}
				next.Acquire() // as the manager does
				return next, nil
			})

			if !errors.Is(err, tt.wantErr) {
				t.Errorf("err = %v, want %v", err, tt.wantErr)
			}
			if asked != tt.wantAgain {
				t.Errorf("asked for a replacement = %v, want %v", asked, tt.wantAgain)
			}
			held, dropped := first, next
			if tt.wantNext {
				held, dropped = next, first
			}
			if got != held {
				t.Error("returned the wrong tunnel")
			}
			if held.active != 1 || dropped.active != 0 {
				t.Errorf("active: held %d, other %d, want 1 and 0", held.active, dropped.active)
			}
			if first.starts != tt.wantStarts {
				t.Errorf("starts = %d, want %d", first.starts, tt.wantStarts)
			}
		})
	}
}
