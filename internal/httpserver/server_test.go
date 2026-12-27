package httpserver

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPeekConn_IsTLS(t *testing.T) {
	tests := []struct {
		name     string
		data     []byte
		expected bool
	}{
		{
			name:     "TLS handshake starts with 0x16",
			data:     []byte{0x16, 0x03, 0x01, 0x00, 0x05}, // TLS 1.0 handshake
			expected: true,
		},
		{
			name:     "TLS 1.2 handshake",
			data:     []byte{0x16, 0x03, 0x03, 0x00, 0x05}, // TLS 1.2 handshake
			expected: true,
		},
		{
			name:     "HTTP GET request",
			data:     []byte("GET / HTTP/1.1\r\n"),
			expected: false,
		},
		{
			name:     "HTTP POST request",
			data:     []byte("POST /api HTTP/1.1\r\n"),
			expected: false,
		},
		{
			name:     "HTTP PUT request",
			data:     []byte("PUT /resource HTTP/1.1\r\n"),
			expected: false,
		},
		{
			name:     "Random data not TLS",
			data:     []byte{0x00, 0x01, 0x02, 0x03},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create a pipe to simulate a connection
			client, server := net.Pipe()
			defer func() { _ = client.Close() }()
			defer func() { _ = server.Close() }()

			// Write test data from client side
			go func() {
				_, _ = client.Write(tt.data)
			}()

			// Create peekConn and test
			pc := newPeekConn(server)
			result, err := pc.isTLS()
			if err != nil {
				t.Fatal(err)
			}

			if result != tt.expected {
				t.Errorf("isTLS() = %v, expected %v", result, tt.expected)
			}
		})
	}
}

// generateClientHello creates a minimal TLS 1.2 ClientHello with SNI extension
func generateClientHello(serverName string) []byte {
	// This is a simplified ClientHello - in real tests you might use crypto/tls
	sniExtension := make([]byte, 0, 9+len(serverName))
	// Extension type: server_name (0x0000)
	sniExtension = append(sniExtension, 0x00, 0x00)
	// Extension length
	sniExtensionLen := 5 + len(serverName)
	sniExtension = append(sniExtension, byte(sniExtensionLen>>8), byte(sniExtensionLen))
	// SNI list length
	sniListLen := 3 + len(serverName)
	sniExtension = append(sniExtension, byte(sniListLen>>8), byte(sniListLen))
	// Name type: hostname (0)
	sniExtension = append(sniExtension, 0x00)
	// Name length
	sniExtension = append(sniExtension, byte(len(serverName)>>8), byte(len(serverName)))
	// Name
	sniExtension = append(sniExtension, []byte(serverName)...)

	// Extensions length
	extensions := make([]byte, 0)
	extensions = append(extensions, byte(len(sniExtension)>>8), byte(len(sniExtension)))
	extensions = append(extensions, sniExtension...)

	// Build ClientHello
	clientHello := make([]byte, 0)
	// Handshake type: ClientHello (1)
	clientHello = append(clientHello, 0x01)
	// Length placeholder (3 bytes) - will fill in later
	clientHello = append(clientHello, 0x00, 0x00, 0x00)
	// Version: TLS 1.2
	clientHello = append(clientHello, 0x03, 0x03)
	// Random (32 bytes)
	clientHello = append(clientHello, make([]byte, 32)...)
	// Session ID length (0)
	clientHello = append(clientHello, 0x00)
	// Cipher suites length (2) + one cipher suite
	clientHello = append(clientHello, 0x00, 0x02, 0x00, 0x2f) // TLS_RSA_WITH_AES_128_CBC_SHA
	// Compression methods length (1) + null compression
	clientHello = append(clientHello, 0x01, 0x00)
	// Extensions
	clientHello = append(clientHello, extensions...)

	// Fill in handshake length
	handshakeLen := len(clientHello) - 4
	clientHello[1] = byte(handshakeLen >> 16)
	clientHello[2] = byte(handshakeLen >> 8)
	clientHello[3] = byte(handshakeLen)

	// Wrap in TLS record
	record := make([]byte, 0)
	// Content type: Handshake (22 = 0x16)
	record = append(record, 0x16)
	// Version: TLS 1.0 (for compatibility)
	record = append(record, 0x03, 0x01)
	// Length
	record = append(record, byte(len(clientHello)>>8), byte(len(clientHello)))
	// ClientHello
	record = append(record, clientHello...)

	return record
}

func TestSNIExtraction_RealTLSClientHello(t *testing.T) {
	// Create a TLS server
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	// Get certificate for client
	cert := server.Certificate()
	certPool := x509.NewCertPool()
	certPool.AddCert(cert)

	// Create a listener to capture the ClientHello
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Failed to create listener: %v", err)
	}
	defer listener.Close()

	addr := listener.Addr().String()
	testSNI := "test.example.com"

	// Client goroutine - will send real TLS ClientHello
	go func() {
		time.Sleep(50 * time.Millisecond) // Let server start accepting
		conf := &tls.Config{
			ServerName:         testSNI,
			InsecureSkipVerify: true,
		}
		conn, err := tls.Dial("tcp", addr, conf)
		if err != nil {
			// Expected to fail since we're not completing handshake
			return
		}
		conn.Close()
	}()

	// Accept and read ClientHello
	conn, err := listener.Accept()
	if err != nil {
		t.Fatalf("Accept failed: %v", err)
	}
	defer conn.Close()

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 16384)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("Read failed: %v", err)
	}

	// Extract SNI from real ClientHello
	sni, err := extractSNI(buf[:n])
	if err != nil {
		t.Fatalf("extractSNI failed: %v", err)
	}

	if sni != testSNI {
		t.Errorf("Expected SNI %q, got %q", testSNI, sni)
	}
}

func TestPeekConn_ReadAfterPeek(t *testing.T) {
	// Verify that data can still be read after peeking
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	testData := []byte("GET /test HTTP/1.1\r\nHost: example.com\r\n\r\n")

	go func() {
		_, _ = client.Write(testData)
		client.Close()
	}()

	pc := newPeekConn(server)

	// Peek at first byte
	peeked, err := pc.reader.Peek(1)
	if err != nil {
		t.Fatalf("Peek failed: %v", err)
	}
	if peeked[0] != 'G' {
		t.Errorf("Expected 'G', got %c", peeked[0])
	}

	// Now read all data - should get full content including peeked byte
	all, err := io.ReadAll(pc)
	if err != nil {
		t.Fatalf("ReadAll failed: %v", err)
	}

	if string(all) != string(testData) {
		t.Errorf("Expected %q, got %q", testData, all)
	}
}

// Shutdown right after Listen, before Serve has run, must still free the port.
func TestServer_ShutdownAfterListenFreesPort(t *testing.T) {
	cfg := testHTTPConfig()
	cfg.HTTP.ListenAddr = "127.0.0.1:0"
	l, err := net.Listen("tcp", cfg.HTTP.ListenAddr)
	if err != nil {
		t.Fatal(err)
	}
	cfg.HTTP.ListenAddr = l.Addr().String()
	_ = l.Close()

	s := NewServer(cfg, &mockManager{})
	if err := s.Listen(); err != nil {
		t.Fatal(err)
	}
	s.Shutdown()
	s.Shutdown() // a second call does nothing

	served := make(chan struct{})
	go func() { s.Serve(); close(served) }()
	select {
	case <-served:
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after Shutdown")
	}

	l, err = net.Listen("tcp", cfg.HTTP.ListenAddr)
	if err != nil {
		t.Fatalf("port still held after Shutdown: %v", err)
	}
	_ = l.Close()
}
