package tunnel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/atas/autotunnel/internal/k8sutil"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/httpstream" //nolint:staticcheck // client-go's portforward still takes these types
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
)

// startPortForward leaves the Starting state whatever happens: Running on success, and
// otherwise here, so that the steps in openPortForward only have to return their errors.
func (t *Tunnel) startPortForward(ctx context.Context) error {
	err := t.openPortForward(ctx)
	if err == nil {
		return nil
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state != StateStarting {
		return err // MarkFailed or Stop got in, and stays
	}
	t.closeStopChan()
	if ctx.Err() != nil {
		// The caller gave up. Back to Idle, so that another caller waiting for it can start it.
		t.state = StateIdle
		return ctx.Err()
	}
	t.lastError = err
	t.state = StateFailed
	return err
}

func (t *Tunnel) openPortForward(ctx context.Context) error {
	podName, targetPort, err := t.discoverTargetPod(ctx)
	if err != nil {
		return err
	}

	stopChan := make(chan struct{})
	readyChan := make(chan struct{})

	fw, errChan, err := t.createPortForwarder(podName, targetPort, stopChan, readyChan)
	if err != nil {
		return err
	}

	return t.waitForReady(ctx, fw, errChan, stopChan, readyChan)
}

// discoverTargetPod figures out which pod to connect to.
// With pod: config, we use it directly. With service: config, we look up the
// service's selector labels and find a ready pod that matches.
func (t *Tunnel) discoverTargetPod(ctx context.Context) (podName string, port int, err error) {
	port = t.config.Port

	if t.config.Pod != "" {
		if t.verbose {
			log.Printf("[%s] Direct pod targeting: %s/%s port %d", t.hostname, t.config.Namespace, t.config.Pod, port)
		}
		return t.config.Pod, port, nil
	}

	svc, err := k8sutil.GetService(ctx, t.clientset, t.config.Namespace, t.config.Service)
	if err != nil {
		return "", 0, fmt.Errorf("failed to get service: %w", err)
	}

	// K8s services can map ports (e.g. service:80 -> container:8080),
	// so we need to resolve to the actual container port
	port, targetPortName := k8sutil.ResolveServicePort(svc, t.config.Port)

	targetPod, err := k8sutil.FindReadyPod(ctx, t.clientset, t.config.Namespace, svc.Spec.Selector, t.config.Service)
	if err != nil {
		return "", 0, err
	}

	if targetPortName != "" {
		port, err = k8sutil.ResolveNamedPort(targetPod, targetPortName)
		if err != nil {
			return "", 0, err
		}
	}

	if t.verbose {
		log.Printf("[%s] Forwarding to pod %s/%s port %d (via service %s)", t.hostname, t.config.Namespace, targetPod.Name, port, t.config.Service)
	}

	return targetPod.Name, port, nil
}

func (t *Tunnel) createPortForwarder(podName string, targetPort int, stopChan, readyChan chan struct{}) (*portforward.PortForwarder, chan error, error) {
	req := t.clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Namespace(t.config.Namespace).
		Name(podName).
		SubResource("portforward")

	transport, upgrader, err := spdy.RoundTripperFor(t.restConfig)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create round tripper: %w", err)
	}

	dialer := streamWatchingDialer{
		Dialer: spdy.NewDialer(upgrader, &http.Client{Transport: transport}, http.MethodPost, req.URL()),
		onDead: func(err error) { t.failForward(stopChan, err) },
	}

	t.mu.Lock()
	if t.state != StateStarting {
		// MarkFailed or Stop got in while we were looking up the pod
		err := t.lastError
		t.mu.Unlock()
		return nil, nil, fmt.Errorf("tunnel failed while starting: %w", err)
	}
	t.stopChan = stopChan
	t.mu.Unlock()

	// port 0 = let the OS pick an available port
	ports := []string{fmt.Sprintf("0:%d", targetPort)}

	var out, errOut io.Writer = io.Discard, io.Discard
	if t.verbose {
		out = os.Stdout
		errOut = os.Stderr
	}

	fw, err := portforward.New(dialer, ports, stopChan, readyChan, out, errOut)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create port forwarder: %w", err)
	}

	// ForwardPorts blocks, so run it in background and signal errors via channel
	errChan := make(chan error, 1)
	go func() {
		errChan <- fw.ForwardPorts()
	}()

	return fw, errChan, nil
}

func (t *Tunnel) waitForReady(ctx context.Context, fw *portforward.PortForwarder, errChan chan error, stopChan, readyChan chan struct{}) error {
	select {
	case <-readyChan:
		return t.handleReady(fw, errChan, stopChan)

	case err := <-errChan:
		if err == nil {
			err = errors.New("port forward stopped before it was ready")
		}
		return fmt.Errorf("port forward failed: %w", err)

	case <-ctx.Done():
		return ctx.Err()

	case <-time.After(PortForwardReadyTimeout):
		return errors.New("timeout waiting for port forward to be ready")
	}
}

func (t *Tunnel) handleReady(fw *portforward.PortForwarder, errChan chan error, stopChan chan struct{}) error {
	forwardedPorts, err := fw.GetPorts()
	if err != nil {
		return fmt.Errorf("failed to get forwarded ports: %w", err)
	}

	if len(forwardedPorts) == 0 {
		return errors.New("no ports were forwarded")
	}

	t.mu.Lock()
	if t.state != StateStarting {
		// MarkFailed or Stop got in while the port-forward was coming up, and has stopped it
		err := t.lastError
		t.mu.Unlock()
		return fmt.Errorf("tunnel failed while starting: %w", err)
	}
	t.localPort = int(forwardedPorts[0].Local)
	t.state = StateRunning
	t.mu.Unlock()

	log.Printf("Tunnel started: %s -> %s/%s:%d",
		t.hostname, t.config.Namespace, t.config.TargetDisplay(), t.config.Port)

	// the port-forward can die anytime (pod restart, network issues, etc)
	go t.monitorErrors(errChan, stopChan)

	return nil
}

func (t *Tunnel) monitorErrors(errChan chan error, stopChan chan struct{}) {
	if err := <-errChan; err != nil {
		t.failForward(stopChan, err)
	}
}

// failForward reports a problem with the port-forward that owns stopChan. It is
// ignored if that port-forward was already stopped, so a late error from an old
// one cannot fail its replacement. While the tunnel starts, Start reports the error.
func (t *Tunnel) failForward(stopChan chan struct{}, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopChan != stopChan || t.state != StateRunning {
		return
	}
	log.Printf("[%s] Port forward error: %v", t.hostname, err)
	t.lastError = err
	t.state = StateFailed
	t.closeStopChan()
}

// streamWatchingDialer reports when the port-forward connection is dead, which shows in
// two ways.
//
// A stream cannot be opened. The far end acknowledges a new stream as soon as it arrives, before
// any bytes reach the backend, so a failure says the connection is dead or blocked, and nothing
// about how quiet or slow the backend is. client-go only logs it and keeps listening,
// so without this a black-holed connection stays Running: every new connection waits
// out the stream timeout and is dropped, and none of them gets a fresh tunnel.
//
// A local client that has stopped reading causes the same failure. All streams share the
// connection and SPDY as implemented here has no flow control per stream, so the data nobody
// reads blocks the acknowledgements too. Replacing the tunnel is still right: every connection on
// it is stuck until that client reads again, and with a new tunnel the others can reconnect.
//
// client-go closes the connection, because the far end reported that the pod is gone or
// refused the connection. client-go does that before it closes the local connection, and
// ForwardPorts returns some time after. So the tunnel has to fail on the close, or a client
// that comes back at once gets the same dying tunnel. Closing it after a stop is ignored.
//
// A backend that reset one forwarded connection is not such a case, see errorStream.
type streamWatchingDialer struct {
	httpstream.Dialer
	onDead func(error)
}

func (d streamWatchingDialer) Dial(protocols ...string) (httpstream.Connection, string, error) {
	conn, protocol, err := d.Dialer.Dial(protocols...)
	if err != nil {
		return nil, protocol, err
	}
	return streamWatchingConn{Connection: conn, onDead: d.onDead}, protocol, nil
}

type streamWatchingConn struct {
	httpstream.Connection
	onDead func(error)
}

func (c streamWatchingConn) CreateStream(headers http.Header) (httpstream.Stream, error) {
	stream, err := c.Connection.CreateStream(headers)
	if err != nil {
		c.onDead(fmt.Errorf("port forward stream failed: %w", err))
		return nil, err
	}
	if headers.Get(corev1.StreamType) == corev1.StreamTypeError {
		return &errorStream{Stream: stream}, nil
	}
	return stream, nil
}

func (c streamWatchingConn) Close() error {
	c.onDead(portforward.ErrLostConnectionToPod)
	return c.Connection.Close()
}

// errorStream is where the far end reports how one forwarded connection failed. client-go closes
// the whole port-forward on any message, so this hides the ones that say the backend reset the
// connection: the pod is there, and the other connections are fine. If the reset came from a
// dying pod, the next connection is refused, and that message ends the port-forward.
type errorStream struct {
	httpstream.Stream
	message *bytes.Reader // set by the first Read
}

func (s *errorStream) Read(p []byte) (int, error) {
	if s.message == nil {
		message, err := io.ReadAll(s.Stream)
		if err != nil {
			return 0, err
		}
		// The container runtime puts the errno text last. Elsewhere in the message it can
		// belong to something else, such as a failed connect.
		if text := string(message); strings.HasSuffix(text, "connection reset by peer") || strings.HasSuffix(text, "broken pipe") {
			message = nil
		}
		s.message = bytes.NewReader(message)
	}
	return s.message.Read(p)
}
