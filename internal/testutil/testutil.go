// Package testutil has helpers shared by the tests of several packages. Only _test.go files import it.
package testutil

import (
	"bytes"
	"log"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
)

// SyncBuffer is a bytes.Buffer that can be read while others write to it.
type SyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *SyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *SyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// CaptureLog collects log output until the test ends.
func CaptureLog(t *testing.T) *SyncBuffer {
	t.Helper()
	buf := &SyncBuffer{}
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return buf
}

// HoldPort listens on a free loopback port until the test ends.
func HoldPort(t *testing.T) (int, net.Listener) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Failed to listen: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l.Addr().(*net.TCPAddr).Port, l
}

// FailingListener fails every Accept, as when the process is out of file descriptors.
type FailingListener struct {
	net.Listener
	Accepts atomic.Int32
}

func (l *FailingListener) Accept() (net.Conn, error) {
	l.Accepts.Add(1)
	return nil, syscall.EMFILE
}
