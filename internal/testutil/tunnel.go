package testutil

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/atas/autotunnel/internal/tunnelmgr"
)

// CountingTunnel is a running tunnel to Port that counts the connections using it.
type CountingTunnel struct {
	tunnelmgr.TunnelHandle
	Port   int
	active atomic.Int32
}

func (c *CountingTunnel) IsRunning() bool             { return true }
func (c *CountingTunnel) Start(context.Context) error { return nil }
func (c *CountingTunnel) LocalPort() int              { return c.Port }
func (c *CountingTunnel) Scheme() string              { return "http" }
func (c *CountingTunnel) Touch()                      {}
func (c *CountingTunnel) Acquire()                    { c.active.Add(1) }
func (c *CountingTunnel) Release()                    { c.active.Add(-1) }
func (c *CountingTunnel) ActiveConns() int            { return int(c.active.Load()) }
func (c *CountingTunnel) MarkFailed(error)            {}

// StaleTunnel failed after the manager handed it out, as when another request marked it failed.
type StaleTunnel struct {
	tunnelmgr.TunnelHandle
	active atomic.Int32
}

func (s *StaleTunnel) IsRunning() bool { return false }
func (s *StaleTunnel) Start(context.Context) error {
	return fmt.Errorf("%w: port-forward died", tunnelmgr.ErrTunnelFailed)
}
func (s *StaleTunnel) Acquire()         { s.active.Add(1) }
func (s *StaleTunnel) Release()         { s.active.Add(-1) }
func (s *StaleTunnel) ActiveConns() int { return int(s.active.Load()) }
