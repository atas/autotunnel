package httpserver

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"time"
)

// sendTLSErrorPage completes the TLS handshake with a self-signed certificate and
// returns an HTTP error. Without this, browsers just show "connection reset".
func (s *Server) sendTLSErrorPage(conn net.Conn, clientHello []byte, hostname string, statusCode int, errMsg string) {
	if s.tlsErrorCert == nil {
		return
	}

	tlsConfig := &tls.Config{
		Certificates: []tls.Certificate{*s.tlsErrorCert},
		MinVersion:   tls.VersionTLS12,
	}

	// we already consumed the ClientHello, need to replay it for TLS handshake
	replayConn := &peekConn{
		Conn:   conn,
		reader: bufio.NewReader(io.MultiReader(bytes.NewReader(clientHello), conn)),
	}

	tlsConn := tls.Server(replayConn, tlsConfig)
	defer tlsConn.Close()

	if err := tlsConn.SetDeadline(time.Now().Add(TLSErrorPageDeadline)); err != nil {
		if s.config.Verbose {
			log.Printf("[tls] [%s] Failed to set deadline for error page: %v", hostname, err)
		}
		return
	}

	if err := tlsConn.Handshake(); err != nil {
		if s.config.Verbose {
			log.Printf("[tls] [%s] Error page handshake failed: %v", hostname, err)
		}
		return
	}

	body := []byte(errMsg)

	response := fmt.Sprintf(
		"HTTP/1.1 %d %s\r\n"+
			"Content-Type: text/plain; charset=utf-8\r\n"+
			"Content-Length: %d\r\n"+
			"Connection: close\r\n"+
			"\r\n",
		statusCode,
		http.StatusText(statusCode),
		len(body),
	)

	_, _ = tlsConn.Write([]byte(response))
	_, _ = tlsConn.Write(body)
}
