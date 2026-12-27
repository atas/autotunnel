package netutil

import (
	"io"
	"net"
	"testing"
	"time"
)

// tcpPair returns the two ends of a TCP connection.
func tcpPair(t *testing.T) (*net.TCPConn, *net.TCPConn) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	dialed, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	for _, conn := range []net.Conn{dialed, accepted} {
		t.Cleanup(func() { _ = conn.Close() })
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	}
	return dialed.(*net.TCPConn), accepted.(*net.TCPConn)
}

// A client can end its side and still wait for the answer, such as one that sends a request
// and then EOF.
func TestBidirectionalCopy_HalfClose(t *testing.T) {
	client, clientSide := tcpPair(t)
	backendSide, backend := tcpPair(t)
	done := make(chan struct{})
	go func() {
		BidirectionalCopy(backendSide, clientSide)
		close(done)
	}()

	if _, err := client.Write([]byte("request")); err != nil {
		t.Fatal(err)
	}
	if err := client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(backend); err != nil || string(got) != "request" {
		t.Fatalf("backend read %q, %v, want the request and EOF", got, err)
	}

	if _, err := backend.Write([]byte("response")); err != nil {
		t.Fatal(err)
	}
	if err := backend.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(client); err != nil || string(got) != "response" {
		t.Fatalf("client read %q, %v, want the response and EOF", got, err)
	}

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("BidirectionalCopy did not return after both sides ended")
	}
}
