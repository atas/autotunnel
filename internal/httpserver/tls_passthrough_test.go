package httpserver

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/atas/autotunnel/internal/config"
	"github.com/atas/autotunnel/internal/testutil"
	"github.com/atas/autotunnel/internal/tunnelmgr"
)

func TestExtractSNI_EmptyData(t *testing.T) {
	_, err := extractSNI([]byte{})
	if err == nil {
		t.Error("Expected error for empty data")
	}
}

func TestExtractSNI_TooShort(t *testing.T) {
	testCases := []struct {
		name string
		data []byte
	}{
		{"1 byte", []byte{0x16}},
		{"2 bytes", []byte{0x16, 0x03}},
		{"3 bytes", []byte{0x16, 0x03, 0x01}},
		{"4 bytes", []byte{0x16, 0x03, 0x01, 0x00}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := extractSNI(tc.data)
			if err == nil {
				t.Errorf("Expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestExtractSNI_NotTLSHandshake(t *testing.T) {
	// First byte is not 0x16 (TLS handshake)
	data := []byte{0x17, 0x03, 0x01, 0x00, 0x05, 0x00, 0x00, 0x00, 0x00, 0x00}
	_, err := extractSNI(data)
	if err == nil {
		t.Error("Expected error for non-TLS handshake")
	}
}

func TestExtractSNI_NotClientHello(t *testing.T) {
	// TLS record with handshake type != 0x01 (not ClientHello)
	data := []byte{
		0x16, 0x03, 0x01, 0x00, 0x05, // TLS record header
		0x02, 0x00, 0x00, 0x01, 0x00, // Handshake type 0x02 (ServerHello)
	}
	_, err := extractSNI(data)
	if err == nil {
		t.Error("Expected error for non-ClientHello")
	}
}

func TestExtractSNI_MultipleHosts(t *testing.T) {
	testHosts := []string{
		"localhost",
		"api.example.com",
		"sub.domain.example.org",
		"very-long-subdomain.with-many-parts.example.com",
	}

	for _, host := range testHosts {
		t.Run(host, func(t *testing.T) {
			clientHello := generateClientHello(host)
			sni, err := extractSNI(clientHello)
			if err != nil {
				t.Fatalf("extractSNI failed for %q: %v", host, err)
			}
			if sni != host {
				t.Errorf("Expected %q, got %q", host, sni)
			}
		})
	}
}

// The name is written to logs and to the error page, so nothing a hostname can't
// have may come through, and the error must not repeat it either.
func TestExtractSNI_InvalidName(t *testing.T) {
	for name, sni := range map[string]string{
		"empty":           "",
		"newline":         "a.localhost\nFAKE LOG LINE",
		"terminal escape": "a\x1b[2Jb.localhost",
		"space":           "a b.localhost",
		"non-ASCII":       "a\u009b.localhost",
		"over-long":       strings.Repeat("a", 256),
	} {
		t.Run(name, func(t *testing.T) {
			got, err := extractSNI(generateClientHello(sni))
			if err == nil {
				t.Fatalf("extractSNI = %q, want an error", got)
			}
			if sni != "" && strings.Contains(err.Error(), sni) {
				t.Errorf("error repeats the name: %q", err)
			}
		})
	}
}

func TestHandleTLSConnection_TunnelStartError(t *testing.T) {
	mockTun := &mockTunnel{
		running:  false,
		startErr: errors.New("failed to start tunnel"),
	}
	mockMgr := newMockManager(mockTun)

	cfg := &config.Config{
		Verbose: false,
		HTTP: config.HTTPConfig{
			ListenAddr: ":8989",
		},
	}

	server := NewServer(cfg, mockMgr)

	client, serverConn := net.Pipe()
	defer serverConn.Close()

	testSNI := "test.localhost"
	clientHello := generateClientHello(testSNI)

	go func() {
		_, _ = client.Write(clientHello)
		time.Sleep(50 * time.Millisecond)
		client.Close()
	}()

	pc := newPeekConn(serverConn)
	server.handleTLSConnection(pc)

	if !mockTun.startCalled {
		t.Error("Expected Start() to be called for non-running tunnel")
	}
}

// unansweringBackend reads size bytes of each connection and closes it without an answer. It
// reports when it has the first byte.
func unansweringBackend(t *testing.T, size int) (port int, started <-chan struct{}) {
	t.Helper()
	port, l := testutil.HoldPort(t)
	ch := make(chan struct{}, 2)
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			_, _ = io.CopyN(io.Discard, conn, 1)
			ch <- struct{}{}
			_, _ = io.CopyN(io.Discard, conn, int64(size-1))
			_ = conn.Close()
		}
	}()
	return port, ch
}

// lostTunnel starts, and has failed by the time its connection ends. A port-forward only learns
// that its pod is gone when the next connection opens a stream, and then drops that connection.
type lostTunnel struct{ testutil.CountingTunnel }

func (*lostTunnel) IsRunning() bool { return false }

func TestHandleTLSConnection_RetriesOnReplacement(t *testing.T) {
	hello := generateClientHello("test.localhost")
	lostPort, _ := unansweringBackend(t, len(hello))
	refusedPort, l := testutil.HoldPort(t)
	_ = l.Close()

	for name, first := range map[string]tunnelmgr.TunnelHandle{
		"tunnel lost without an answer": &lostTunnel{testutil.CountingTunnel{Port: lostPort}},
		"dial refused":                  &testutil.CountingTunnel{Port: refusedPort},
	} {
		t.Run(name, func(t *testing.T) {
			mgr := newMockManager(first, &testutil.CountingTunnel{Port: echoBackend(t)})
			client := dialThroughServer(t, NewServer(testHTTPConfig(), mgr))
			_ = client.SetDeadline(time.Now().Add(5 * time.Second))

			// The second write shows that the client can still send after the retry
			for _, data := range [][]byte{hello, []byte("more")} {
				if _, err := client.Write(data); err != nil {
					t.Fatal(err)
				}
				got := make([]byte, len(data))
				if _, err := io.ReadFull(client, got); err != nil || !bytes.Equal(got, data) {
					t.Fatalf("read %q, %v, want %q from the replacement", got, err, data)
				}
			}
			if calls := mgr.getCalls(); len(calls) != 2 {
				t.Errorf("GetOrCreateTunnel calls = %v, want 2", calls)
			}
			if got := first.ActiveConns(); got != 0 {
				t.Errorf("first tunnel still counted: %d", got)
			}
		})
	}
}

// Only the last try answers the client, or the retry would have nobody to serve.
func TestHandleTLSConnection_ErrorPageAfterFailedRetry(t *testing.T) {
	refusedPort, l := testutil.HoldPort(t)
	_ = l.Close()
	mgr := newMockManager(&testutil.CountingTunnel{Port: refusedPort})
	client := dialThroughServer(t, NewServer(testHTTPConfig(), mgr))
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))

	tlsClient := tls.Client(client, &tls.Config{ServerName: "test.localhost", InsecureSkipVerify: true})
	resp, err := http.ReadResponse(bufio.NewReader(tlsClient), nil) // does the handshake first
	if err != nil {
		t.Fatalf("no error page: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(body), "Failed to connect to backend") {
		t.Errorf("error page = %d %q, want 502 with the dial error", resp.StatusCode, body)
	}
	if calls := mgr.getCalls(); len(calls) != 2 {
		t.Errorf("GetOrCreateTunnel calls = %v, want 2", calls)
	}
}

func TestHandleTLSConnection_DoesNotRetry(t *testing.T) {
	hello := generateClientHello("test.localhost")

	for name, tt := range map[string]struct {
		running bool
		more    string // sent after the hello, so replaying the hello alone would lose it
	}{
		"tunnel still running":          {running: true},
		"client sent more than a hello": {more: "more"},
	} {
		t.Run(name, func(t *testing.T) {
			port, started := unansweringBackend(t, len(hello)+len(tt.more))
			var tun tunnelmgr.TunnelHandle = &lostTunnel{testutil.CountingTunnel{Port: port}}
			if tt.running {
				tun = &testutil.CountingTunnel{Port: port}
			}
			mgr := newMockManager(tun)
			client := dialThroughServer(t, NewServer(testHTTPConfig(), mgr))

			if _, err := client.Write(hello); err != nil {
				t.Fatal(err)
			}
			<-started // the hello has been read, so the rest comes separately
			if _, err := client.Write([]byte(tt.more)); err != nil {
				t.Fatal(err)
			}
			expectClosed(t, client)
			if calls := mgr.getCalls(); len(calls) != 1 {
				t.Errorf("GetOrCreateTunnel calls = %v, want 1", calls)
			}
		})
	}
}
