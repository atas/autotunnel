package netutil

import (
	"context"
	"testing"
	"time"
)

func TestWaitAcceptRetry(t *testing.T) {
	ended, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	var got []time.Duration
	for delay := time.Duration(0); len(got) < 10; {
		delay = WaitAcceptRetry(ended, delay)
		got = append(got, delay)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("waited %v after the context ended", elapsed)
	}
	if got[0] != 5*time.Millisecond || got[1] != 10*time.Millisecond || got[9] != time.Second {
		t.Errorf("delays = %v, want 5ms doubling up to 1s", got)
	}

	start = time.Now()
	WaitAcceptRetry(context.Background(), 10*time.Millisecond)
	if elapsed := time.Since(start); elapsed < 20*time.Millisecond {
		t.Errorf("waited only %v, want 20ms", elapsed)
	}
}
