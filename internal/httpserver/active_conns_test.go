package httpserver

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/atas/autotunnel/internal/testutil"
)

func waitForActiveConns(t *testing.T, tun *testutil.CountingTunnel, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for tun.ActiveConns() != want {
		if time.Now().After(deadline) {
			t.Fatalf("ActiveConns = %d, want %d", tun.ActiveConns(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestHandleTLSConnection_CountsConnectionWhileOpen(t *testing.T) {
	clientHello := generateClientHello("test.localhost")

	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	go func() {
		conn, err := backend.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.Copy(conn, conn)
	}()

	tun := &testutil.CountingTunnel{Port: backend.Addr().(*net.TCPAddr).Port}
	s := NewServer(testHTTPConfig(), newMockManager(tun))

	client, server := net.Pipe()
	defer client.Close()
	done := make(chan struct{})
	go func() {
		s.handleTLSConnection(newPeekConn(server))
		close(done)
	}()

	// The echoed ClientHello proves the handler is in the copy
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := client.Write(clientHello); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(client, make([]byte, len(clientHello))); err != nil {
		t.Fatal(err)
	}
	if got := tun.ActiveConns(); got != 1 {
		t.Errorf("ActiveConns during the connection = %d, want 1", got)
	}

	client.Close()
	<-done

	if got := tun.ActiveConns(); got != 0 {
		t.Errorf("ActiveConns after the connection = %d, want 0", got)
	}
}

// A WebSocket lives inside one ReverseProxy.ServeHTTP call, however long it stays open.
func TestServeHTTP_CountsUpgradedConnectionWhileOpen(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "Upgrade")
		w.Header().Set("Upgrade", "websocket")
		w.WriteHeader(http.StatusSwitchingProtocols)
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = rw.Flush()
		_, _ = io.Copy(conn, rw)
	}))
	defer backend.Close()

	tun := &testutil.CountingTunnel{Port: backend.Listener.Addr().(*net.TCPAddr).Port}
	front := httptest.NewServer(NewServer(testHTTPConfig(), newMockManager(tun)))
	defer front.Close()

	client, err := net.Dial("tcp", front.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))

	fmt.Fprint(client, "GET /ws HTTP/1.1\r\nHost: test.localhost\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
	reader := bufio.NewReader(client)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}

	if _, err := client.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(reader, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	if got := tun.ActiveConns(); got != 1 {
		t.Errorf("ActiveConns during the WebSocket = %d, want 1", got)
	}

	client.Close()
	waitForActiveConns(t, tun, 0)
}

func echoBackend(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	return l.Addr().(*net.TCPAddr).Port
}

// A request holding a tunnel that failed meanwhile is served by the manager's replacement.
func TestServeHTTP_StaleFailedTunnelUsesReplacement(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer backend.Close()

	fresh := &testutil.CountingTunnel{Port: backend.Listener.Addr().(*net.TCPAddr).Port}
	mgr := newMockManager(&testutil.StaleTunnel{}, fresh)
	front := httptest.NewServer(NewServer(testHTTPConfig(), mgr))
	defer front.Close()

	resp, err := http.Get(front.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
	if len(mgr.getCalls()) != 2 {
		t.Errorf("GetOrCreateTunnel calls = %d, want 2", len(mgr.getCalls()))
	}
}

func TestHandleTLSConnection_StaleFailedTunnelUsesReplacement(t *testing.T) {
	clientHello := generateClientHello("test.localhost")
	stale := &testutil.StaleTunnel{}
	fresh := &testutil.CountingTunnel{Port: echoBackend(t)}
	s := NewServer(testHTTPConfig(), newMockManager(stale, fresh))

	client, server := net.Pipe()
	defer client.Close()
	done := make(chan struct{})
	go func() {
		s.handleTLSConnection(newPeekConn(server))
		close(done)
	}()

	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := client.Write(clientHello); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(client, make([]byte, len(clientHello))); err != nil {
		t.Fatalf("connection not served by the replacement: %v", err)
	}
	if got := fresh.ActiveConns(); got != 1 {
		t.Errorf("replacement ActiveConns = %d, want 1", got)
	}
	if got := stale.ActiveConns(); got != 0 {
		t.Errorf("failed tunnel still counted: %d", got)
	}

	client.Close()
	<-done
	if got := fresh.ActiveConns(); got != 0 {
		t.Errorf("replacement ActiveConns after = %d, want 0", got)
	}
}

// The retry after a failed proxy can be handed a tunnel that another request has failed since.
// It gets the next replacement too.
func TestServeHTTP_RetryStaleFailedTunnelUsesReplacement(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer backend.Close()

	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadPort := closed.Addr().(*net.TCPAddr).Port
	_ = closed.Close()

	dead := &testutil.CountingTunnel{Port: deadPort}
	stale := &testutil.StaleTunnel{}
	fresh := &testutil.CountingTunnel{Port: backend.Listener.Addr().(*net.TCPAddr).Port}
	mgr := newMockManager(dead, stale, fresh)
	front := httptest.NewServer(NewServer(testHTTPConfig(), mgr))

	resp, err := http.Get(front.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	front.Close() // waits for the handler to finish
	if d, s, f := dead.ActiveConns(), stale.ActiveConns(), fresh.ActiveConns(); d != 0 || s != 0 || f != 0 {
		t.Errorf("connections still counted: dead %d, stale %d, fresh %d", d, s, f)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
	if len(mgr.getCalls()) != 3 {
		t.Errorf("GetOrCreateTunnel calls = %d, want 3", len(mgr.getCalls()))
	}
}
