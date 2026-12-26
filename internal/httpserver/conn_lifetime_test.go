package httpserver

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureLog(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return buf
}

// listeningServer has bound a port but does not serve, so nothing takes HTTP connections.
func listeningServer(t *testing.T) *Server {
	t.Helper()
	cfg := testHTTPConfig()
	cfg.HTTP.ListenAddr = "127.0.0.1:0"
	s := NewServer(cfg, &mockManager{err: errors.New("no route")})
	if err := s.Listen(); err != nil {
		t.Fatal(err)
	}
	return s
}

// failingListener fails every Accept, as when the process is out of file descriptors.
type failingListener struct {
	net.Listener
	accepts atomic.Int32
}

func (l *failingListener) Accept() (net.Conn, error) {
	l.accepts.Add(1)
	return nil, syscall.EMFILE
}

func TestServe_BacksOffWhenAcceptFails(t *testing.T) {
	logs := captureLog(t)
	s := listeningServer(t)
	failing := &failingListener{Listener: s.listener.Listener}
	s.listener.Listener = failing

	served := make(chan error, 1)
	go func() { served <- s.Serve() }()
	time.Sleep(200 * time.Millisecond)

	// 5, 10, 20, 40, 80 and 160ms apart
	if got := failing.accepts.Load(); got > 10 {
		t.Errorf("Accept called %d times in 200ms, want a handful", got)
	}
	if !strings.Contains(logs.String(), "Accept error") {
		t.Error("Accept error was not logged")
	}

	_ = s.Shutdown(context.Background())
	select {
	case err := <-served:
		if err != nil {
			t.Errorf("Serve = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after Shutdown")
	}
}

// expectClosed fails unless the server closes the client's connection.
func expectClosed(t *testing.T, client net.Conn) {
	t.Helper()
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := client.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("read = %v, want the connection closed", err)
	}
}

func TestHandleConnection_ClosesSilentConnection(t *testing.T) {
	s := listeningServer(t)
	defer func() { _ = s.Shutdown(context.Background()) }()
	s.firstByteTimeout = 20 * time.Millisecond

	expectClosed(t, dialThroughServer(t, s))
}

// The first-byte deadline must not cut a connection that is in use.
func TestHandleConnection_ClearsFirstByteDeadline(t *testing.T) {
	s := listeningServer(t)
	defer func() { _ = s.Shutdown(context.Background()) }()
	s.firstByteTimeout = 200 * time.Millisecond

	client := dialThroughServer(t, s)
	if _, err := client.Write([]byte("G")); err != nil {
		t.Fatal(err)
	}
	conn := <-s.listener.httpConns
	defer conn.Close()
	time.AfterFunc(400*time.Millisecond, func() { _, _ = client.Write([]byte("ET")) })
	if _, err := io.ReadFull(conn, make([]byte, 3)); err != nil {
		t.Errorf("read after the first-byte deadline: %v", err)
	}
}

// A connection that arrives as the server shuts down is closed, not left in a queue.
func TestShutdown_ClosesUnacceptedHTTPConnection(t *testing.T) {
	s := listeningServer(t)
	client := dialThroughServer(t, s)
	if _, err := client.Write([]byte("GET / HTTP/1.1\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // let it reach the hand-over; closing it earlier is fine too

	_ = s.Shutdown(context.Background())
	expectClosed(t, client)
}

// blockingTunnel starts for as long as its context allows.
type blockingTunnel struct {
	tlsMockTunnel
	starting chan struct{}
}

func (b *blockingTunnel) Start(ctx context.Context) error {
	close(b.starting)
	<-ctx.Done()
	return ctx.Err()
}

func TestShutdown_EndsTLSTunnelStart(t *testing.T) {
	s := listeningServer(t)
	tun := &blockingTunnel{starting: make(chan struct{})}
	s.manager = &tlsMockManager{tunnel: tun}

	client := dialThroughServer(t, s)
	if _, err := client.Write(generateClientHello("test.localhost")); err != nil {
		t.Fatal(err)
	}
	<-tun.starting
	_ = client.(*net.TCPConn).CloseWrite() // so that the error page does not wait for the client

	_ = s.Shutdown(context.Background())
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.Copy(io.Discard, client); errors.Is(err, os.ErrDeadlineExceeded) {
		t.Error("the tunnel start went on after Shutdown")
	}
}

func TestExposureWarning(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:8989": true, "127.0.0.2:8989": true, "[::1]:8989": true,
		":8989": false, "0.0.0.0:8989": false, "[::]:8989": false, "192.168.1.10:8989": false,
	} {
		tcp, err := net.ResolveTCPAddr("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		if got := isLoopback(tcp); got != want {
			t.Errorf("isLoopback(%s) = %v, want %v", addr, got, want)
		}
	}

	addr := &net.TCPAddr{IP: net.IPv4zero, Port: 8989}
	if got := exposureWarning(addr, ""); !strings.Contains(got, "0.0.0.0:8989") || strings.Contains(got, "dynamic_host") {
		t.Errorf("without dynamic routing: %q", got)
	}
	if got := exposureWarning(addr, "k8s.localhost"); !strings.Contains(got, "dynamic_host") {
		t.Errorf("with dynamic routing: %q", got)
	}
}
