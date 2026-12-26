package tunnelmgr

import (
	"context"
	"time"

	"github.com/atas/autotunnel/internal/tunnel"
)

// ErrTunnelFailed is what Start returns for a tunnel that failed or was stopped after the
// manager handed it out. Asking the manager again gives its replacement, see StartTunnel.
var ErrTunnelFailed = tunnel.ErrFailed

type TunnelHandle interface {
	IsRunning() bool
	Start(ctx context.Context) error
	Stop()
	LocalPort() int
	Scheme() string
	Touch()
	Acquire()
	Release()
	ActiveConns() int
	IdleDuration() time.Duration
	State() tunnel.State
	MarkFailed(err error)
}
