package netutil

import (
	"context"
	"time"
)

// WaitAcceptRetry waits before the caller retries a failed Accept, or until ctx ends. Errors
// such as running out of file descriptors repeat at once, so an accept loop without a wait
// takes a full core and floods the log. Pass the returned delay to the next call, or zero
// once Accept has succeeded: like in net/http, it goes from 5ms to 1s.
func WaitAcceptRetry(ctx context.Context, last time.Duration) time.Duration {
	delay := min(max(2*last, 5*time.Millisecond), time.Second)
	select {
	case <-ctx.Done():
	case <-time.After(delay):
	}
	return delay
}
