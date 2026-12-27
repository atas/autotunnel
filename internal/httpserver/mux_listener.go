package httpserver

import (
	"bufio"
	"net"
)

type peekConn struct {
	net.Conn
	reader *bufio.Reader
}

func newPeekConn(conn net.Conn) *peekConn {
	return &peekConn{
		Conn:   conn,
		reader: bufio.NewReader(conn),
	}
}

func (c *peekConn) Read(b []byte) (int, error) {
	return c.reader.Read(b)
}

func (c *peekConn) isTLS() (bool, error) {
	// 0x16 = TLS handshake record type
	b, err := c.reader.Peek(1)
	if err != nil {
		return false, err
	}
	return b[0] == 0x16, nil
}

// httpListener gives http.Server the connections that turned out not to be TLS.
type httpListener struct {
	net.Listener
	conns chan net.Conn   // unbuffered: a connection left in a buffer at shutdown would never be closed
	done  <-chan struct{} // ends at Shutdown
}

func (l *httpListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
