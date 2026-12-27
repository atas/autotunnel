package tunnel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/atas/autotunnel/internal/config"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/httpstream"      //nolint:staticcheck // client-go's portforward still takes these types
	"k8s.io/apimachinery/pkg/util/httpstream/spdy" //nolint:staticcheck // client-go's portforward still takes these types
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// fakeAPIServer speaks just enough SPDY port-forward for the real Tunnel and
// client-go code to run. Data streams echo unless quietBackend is set.
type fakeAPIServer struct {
	srv        *httptest.Server
	restConfig *rest.Config
	clientset  kubernetes.Interface

	dialDelay     atomic.Int64 // nanoseconds before each SPDY upgrade
	rejectStreams atomic.Bool  // reset new streams, as a dying connection does
	quietBackend  atomic.Bool  // accept connections, never send a byte
	connError     atomic.Value // string: what the kubelet reports for each new connection, which then ends
	dials         atomic.Int64

	onServiceGet func(r *http.Request) // runs before each service lookup is answered

	mu    sync.Mutex
	conns map[httpstream.Connection]struct{}
}

func newFakeAPIServer(t *testing.T) *fakeAPIServer {
	t.Helper()
	f := &fakeAPIServer{conns: make(map[httpstream.Connection]struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc("/", f.portForward)
	mux.HandleFunc("GET /api/v1/namespaces/ns/services/svc", f.getService)
	mux.HandleFunc("GET /api/v1/namespaces/ns/pods", f.listPods)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(func() {
		f.killConnections()
		f.srv.Close()
	})
	f.restConfig = &rest.Config{Host: f.srv.URL}
	clientset, err := kubernetes.NewForConfig(f.restConfig)
	if err != nil {
		t.Fatal(err)
	}
	f.clientset = clientset
	return f
}

func (f *fakeAPIServer) getService(w http.ResponseWriter, r *http.Request) {
	if f.onServiceGet != nil {
		f.onServiceGet(r)
	}
	writeJSON(w, corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns"},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "test"},
			Ports:    []corev1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(80)}},
		},
	})
}

func (f *fakeAPIServer) listPods(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, corev1.PodList{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"},
		Items: []corev1.Pod{{
			ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "ns"},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		}},
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeAPIServer) portForward(w http.ResponseWriter, r *http.Request) {
	time.Sleep(time.Duration(f.dialDelay.Load()))

	if _, err := httpstream.Handshake(r, w, []string{"portforward.k8s.io"}); err != nil {
		return
	}
	// Counted before the upgrade: the client can go on as soon as it has the response
	f.dials.Add(1)
	streams := make(chan httpstream.Stream, 64)
	conn := spdy.NewResponseUpgrader().UpgradeResponse(w, r, func(s httpstream.Stream, _ <-chan struct{}) error {
		if f.rejectStreams.Load() {
			return errors.New("rejected")
		}
		streams <- s
		return nil
	})
	if conn == nil {
		return
	}
	f.mu.Lock()
	f.conns[conn] = struct{}{}
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.conns, conn)
		f.mu.Unlock()
		_ = conn.Close()
	}()

	for {
		select {
		case <-conn.CloseChan():
			return
		case s := <-streams:
			if s.Headers().Get(corev1.StreamType) == corev1.StreamTypeError {
				if msg, _ := f.connError.Load().(string); msg != "" {
					_, _ = s.Write([]byte(msg))
				}
				s.Close() // closing it empty means "no error" to client-go
				continue
			}
			if msg, _ := f.connError.Load().(string); msg != "" {
				s.Close()
				continue
			}
			go f.serveData(s)
		}
	}
}

func (f *fakeAPIServer) serveData(data httpstream.Stream) {
	defer data.Close()
	if f.quietBackend.Load() {
		_, _ = io.Copy(io.Discard, data)
		return
	}
	_, _ = io.Copy(data, data)
}

// killConnections closes every port-forward from the server side, like a pod restart.
func (f *fakeAPIServer) killConnections() {
	f.mu.Lock()
	conns := make([]httpstream.Connection, 0, len(f.conns))
	for c := range f.conns {
		conns = append(conns, c)
	}
	f.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (f *fakeAPIServer) activeConnections() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.conns)
}

func (f *fakeAPIServer) newTunnel() *Tunnel {
	cfg := config.K8sRouteConfig{Namespace: "ns", Pod: "pod", Port: 80}
	return NewTunnel("test.localhost", cfg, f.clientset, f.restConfig, false)
}

func (f *fakeAPIServer) newServiceTunnel() *Tunnel {
	cfg := config.K8sRouteConfig{Namespace: "ns", Service: "svc", Port: 80}
	return NewTunnel("test.localhost", cfg, f.clientset, f.restConfig, false)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (t *Tunnel) hasStopChan() bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.stopChan != nil
}

func dialTunnel(t *testing.T, tun *Tunnel) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(tun.LocalPort())), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func expectEcho(t *testing.T, conn net.Conn) {
	t.Helper()
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != "ping" {
		t.Errorf("got %q", buf)
	}
}

func TestFakeAPIServer_ForwardsTraffic(t *testing.T) {
	f := newFakeAPIServer(t)
	tun := f.newTunnel()
	var logs bytes.Buffer
	log.SetOutput(&logs)
	err := tun.Start(context.Background())
	log.SetOutput(os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	defer tun.Stop()
	if want := "Tunnel started: test.localhost -> ns/pod/pod:80\n"; !strings.HasSuffix(logs.String(), want) {
		t.Errorf("logs = %q, want %q", logs.String(), want)
	}

	expectEcho(t, dialTunnel(t, tun))
}

// A handler holding a stale handle must not bring a failed tunnel back, and a
// second MarkFailed on it must not close the stop channel again.
func TestTunnel_Start_RefusesFailedTunnel(t *testing.T) {
	f := newFakeAPIServer(t)
	tun := f.newTunnel()
	if err := tun.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	tun.MarkFailed(errors.New("backend dial failed"))

	if err := tun.Start(context.Background()); err == nil {
		t.Error("Start on a failed tunnel should return an error")
	}
	if got := tun.State(); got != StateFailed {
		t.Errorf("state = %v, want %v", got, StateFailed)
	}
	if got := f.dials.Load(); got != 1 {
		t.Errorf("dials = %d, want 1: a failed tunnel must not open a new port-forward", got)
	}

	tun.MarkFailed(errors.New("second failure")) // must not panic
}

// Used to panic with "close of closed channel".
func TestTunnel_MarkFailedWhileStarting_ThenCancel(t *testing.T) {
	f := newFakeAPIServer(t)
	f.dialDelay.Store(int64(300 * time.Millisecond))
	tun := f.newTunnel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- tun.Start(ctx) }()

	waitFor(t, "the port-forward to be created", tun.hasStopChan)
	tun.MarkFailed(errors.New("backend dial failed"))
	cancel()

	if err := <-done; err == nil {
		t.Error("Start should return an error")
	}
	if got := tun.State(); got != StateFailed {
		t.Errorf("state = %v, want %v: cancelling must not hide the failure", got, StateFailed)
	}
}

// Used to overwrite Failed with Running and return nil.
func TestTunnel_MarkFailedWhileStarting_StaysFailed(t *testing.T) {
	f := newFakeAPIServer(t)
	f.dialDelay.Store(int64(200 * time.Millisecond))
	tun := f.newTunnel()

	done := make(chan error, 1)
	go func() { done <- tun.Start(context.Background()) }()

	waitFor(t, "the port-forward to be created", tun.hasStopChan)
	tun.MarkFailed(errors.New("backend dial failed"))

	if err := <-done; err == nil {
		t.Error("Start should return an error when the tunnel failed while starting")
	}
	if got := tun.State(); got != StateFailed {
		t.Errorf("state = %v, want %v", got, StateFailed)
	}
	waitFor(t, "the port-forward to close", func() bool { return f.activeConnections() == 0 })
}

// MarkFailed can land while the pod is still being looked up, before there is a stop channel.
func TestTunnel_MarkFailedBeforePortForwardCreated(t *testing.T) {
	f := newFakeAPIServer(t)
	tun := f.newTunnel()
	tun.state = StateStarting

	tun.MarkFailed(errors.New("backend dial failed"))

	if err := tun.startPortForward(context.Background()); err == nil {
		t.Error("startPortForward should return an error")
	}
	if got := tun.State(); got != StateFailed {
		t.Errorf("state = %v, want %v", got, StateFailed)
	}
	// Give an unwanted dial time to show up.
	time.Sleep(100 * time.Millisecond)
	if got := f.dials.Load(); got != 0 {
		t.Errorf("dials = %d, want 0", got)
	}
}

// A client that gives up while the service is looked up must not fail the others waiting
// for the same tunnel.
func TestTunnel_CancelledLookupLetsWaiterRetry(t *testing.T) {
	f := newFakeAPIServer(t)
	lookups := make(chan struct{}, 2)
	var calls atomic.Int32
	f.onServiceGet = func(r *http.Request) {
		lookups <- struct{}{}
		if calls.Add(1) == 1 {
			<-r.Context().Done() // the first caller gives up before the answer
		}
	}
	tun := f.newServiceTunnel()
	defer tun.Stop()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := make(chan error, 1)
	go func() { first <- tun.Start(ctx) }()
	<-lookups

	second := make(chan error, 1)
	go func() { second <- tun.Start(context.Background()) }()
	time.Sleep(20 * time.Millisecond) // let it join the first start; it must also succeed if it is late
	cancel()

	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled Start = %v, want context.Canceled", err)
	}
	if err := <-second; err != nil {
		t.Errorf("Start of the other caller = %v, want nil", err)
	}
	if got := tun.State(); got != StateRunning {
		t.Errorf("state = %v, want %v", got, StateRunning)
	}
}

// Shutdown stops tunnels that are still starting. Nobody owns them afterwards, so they must
// not come up, whatever the start does next.
func TestTunnel_StopWhileStarting(t *testing.T) {
	expectStopped := func(t *testing.T, f *fakeAPIServer, tun *Tunnel, starts ...chan error) {
		t.Helper()
		for _, start := range starts {
			select {
			case err := <-start:
				if err == nil {
					t.Error("Start of a stopped tunnel should return an error")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Start did not return after Stop")
			}
		}
		if got := tun.State(); got != StateStopped {
			t.Errorf("state = %v, want %v", got, StateStopped)
		}
		if err := tun.Start(context.Background()); !errors.Is(err, ErrFailed) {
			t.Errorf("Start after Stop = %v, want ErrFailed", err)
		}
		waitFor(t, "the port-forward to close", func() bool { return f.activeConnections() == 0 })
	}
	start := func(ctx context.Context, tun *Tunnel) chan error {
		done := make(chan error, 1)
		go func() { done <- tun.Start(ctx) }()
		return done
	}

	t.Run("during the service lookup", func(t *testing.T) {
		f := newFakeAPIServer(t)
		entered, release := make(chan struct{}), make(chan struct{})
		f.onServiceGet = func(*http.Request) { close(entered); <-release }
		tun := f.newServiceTunnel()

		first := start(context.Background(), tun)
		<-entered
		waiter := start(context.Background(), tun)
		tun.Stop()
		close(release)

		expectStopped(t, f, tun, first, waiter)
		if got := f.dials.Load(); got != 0 {
			t.Errorf("dials = %d, want 0", got)
		}
	})

	t.Run("during the port-forward dial", func(t *testing.T) {
		f := newFakeAPIServer(t)
		f.dialDelay.Store(int64(200 * time.Millisecond))
		tun := f.newTunnel()

		first := start(context.Background(), tun)
		waitFor(t, "the port-forward to be created", tun.hasStopChan)
		tun.Stop()

		expectStopped(t, f, tun, first)
	})

	t.Run("then cancelled", func(t *testing.T) {
		f := newFakeAPIServer(t)
		f.onServiceGet = func(r *http.Request) { <-r.Context().Done() }
		tun := f.newServiceTunnel()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		first := start(ctx, tun)
		waitFor(t, "the start", func() bool { return tun.State() == StateStarting })
		tun.Stop()
		cancel()

		expectStopped(t, f, tun, first)
	})
}

// Runs handler-shaped goroutines against a port-forward that keeps dying, with a
// manager-shaped replacement of failed tunnels. Meant for go test -race: both the
// double close and the stopChan data race show up here. It is paced, because each
// connection uses an ephemeral port and an unpaced run can exhaust them.
func TestTunnel_BurstDuringPortForwardDeath(t *testing.T) {
	f := newFakeAPIServer(t)

	var mu sync.Mutex
	current := f.newTunnel()
	all := []*Tunnel{current}
	getOrCreate := func() *Tunnel {
		mu.Lock()
		defer mu.Unlock()
		if state := current.State(); state == StateFailed || state == StateStopped {
			current = f.newTunnel()
			all = append(all, current)
		}
		return current
	}

	deadline := time.Now().Add(time.Second)
	var wg sync.WaitGroup

	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
				tun := getOrCreate()
				if !tun.IsRunning() {
					// Some callers give up mid-start, like a cancelled HTTP request.
					ctx, cancel := context.WithTimeout(context.Background(), time.Duration(i+1)*time.Millisecond)
					err := tun.Start(ctx)
					cancel()
					if err != nil {
						continue
					}
				}
				conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(tun.LocalPort())), time.Second)
				if err != nil {
					tun.MarkFailed(err)
					continue
				}
				_ = conn.(*net.TCPConn).SetLinger(0) // no TIME_WAIT
				conn.Close()
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for time.Now().Before(deadline) {
			f.killConnections()
			time.Sleep(10 * time.Millisecond)
			getOrCreate().Stop() // what idle cleanup does
			time.Sleep(10 * time.Millisecond)
		}
	}()

	wg.Wait()

	if len(all) < 2 {
		t.Errorf("only %d tunnel created, the port-forward never failed during the test", len(all))
	}

	// A stop channel still set would be a port-forward nobody can stop any more
	for _, tun := range all {
		tun.Stop()
		if tun.hasStopChan() {
			t.Errorf("tunnel in state %v still has a port-forward running", tun.State())
		}
	}
}

// TUN-7: a stream the API server will not open is what a dead port-forward looks
// like. The next connection must get a fresh tunnel.
func TestTunnel_StreamFailureMarksTunnelFailed(t *testing.T) {
	f := newFakeAPIServer(t)
	tun := f.newTunnel()
	if err := tun.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer tun.Stop()

	f.rejectStreams.Store(true)
	dialTunnel(t, tun)

	waitFor(t, "the tunnel to be marked failed", func() bool { return tun.State() == StateFailed })
	if err := tun.Start(context.Background()); !errors.Is(err, ErrFailed) || !strings.Contains(err.Error(), "stream") {
		t.Errorf("Start = %v, want ErrFailed with the stream failure", err)
	}
}

// A client that sees its connection end can come back at once. By then the tunnel must be failed,
// or it is handed the same dying port-forward again.
func TestTunnel_FailedBeforeClientSeesPodGone(t *testing.T) {
	f := newFakeAPIServer(t)
	f.connError.Store("container not running")

	for range 20 { // a race: without the fix, some attempts still get it right
		tun := f.newTunnel()
		if err := tun.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		conn := dialTunnel(t, tun)
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, err := conn.Read(make([]byte, 1))
		state := tun.State()
		tun.Stop()

		if err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("read = %v, want the connection to end", err)
		}
		if state != StateFailed {
			t.Fatalf("state = %v when the client's connection ended, want %v", state, StateFailed)
		}
	}
}

// A backend that resets one connection says nothing about the others in the same tunnel.
func TestTunnel_BackendResetEndsOnlyItsConnection(t *testing.T) {
	const prefix = "error forwarding port 80 to pod x, uid : failed to execute portforward in network namespace " +
		`"/var/run/netns/cni-x": `
	for _, reason := range []string{
		"read tcp4 127.0.0.1:41000->127.0.0.1:80: read: connection reset by peer",
		"write tcp4 127.0.0.1:41000->127.0.0.1:80: write: broken pipe",
	} {
		t.Run(reason, func(t *testing.T) {
			f := newFakeAPIServer(t)
			tun := f.newTunnel()
			if err := tun.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			defer tun.Stop()

			other := dialTunnel(t, tun)
			expectEcho(t, other)

			f.connError.Store(prefix + reason)
			conn := dialTunnel(t, tun)
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			if _, err := conn.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("read = %v, want the connection to end", err)
			}

			if got := tun.State(); got != StateRunning {
				t.Errorf("state = %v, want %v", got, StateRunning)
			}
			expectEcho(t, other)
		})
	}
}

// TUN-7: a backend that says nothing is not a dead port-forward. Silent servers,
// client-first protocols and connections closed without a byte must leave it up.
func TestTunnel_QuietBackendKeepsTunnelRunning(t *testing.T) {
	f := newFakeAPIServer(t)
	f.quietBackend.Store(true)
	tun := f.newTunnel()
	if err := tun.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer tun.Stop()

	conn := dialTunnel(t, tun)
	_, _ = conn.Write([]byte("hello?"))
	_ = conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if n, err := conn.Read(make([]byte, 1)); n != 0 || err == nil {
		t.Fatalf("expected a silent backend, got n=%d err=%v", n, err)
	}
	conn.Close()
	time.Sleep(100 * time.Millisecond)

	if got := tun.State(); got != StateRunning {
		t.Errorf("state = %v, want %v after a connection with no backend bytes", got, StateRunning)
	}

	f.quietBackend.Store(false)
	expectEcho(t, dialTunnel(t, tun))
}

func TestTunnel_AcquireRelease(t *testing.T) {
	tun := &Tunnel{lastAccess: time.Now().Add(-time.Hour)}

	tun.Acquire()
	tun.Acquire()
	if got := tun.ActiveConns(); got != 2 {
		t.Errorf("ActiveConns = %d, want 2", got)
	}
	if tun.IdleDuration() < time.Hour {
		t.Error("Acquire should not refresh lastAccess")
	}

	tun.Release()
	if tun.IdleDuration() > time.Minute {
		t.Error("Release should refresh lastAccess, so the timeout counts from the end of the connection")
	}

	tun.Release()
	if got := tun.ActiveConns(); got != 0 {
		t.Errorf("ActiveConns = %d, want 0", got)
	}
}

// client-go also closes the connection when a start fails, before it returns why. Start has to
// report that reason, not the lost connection.
func TestTunnel_ConnectionClosedWhileStarting(t *testing.T) {
	stopChan := make(chan struct{})
	tun := &Tunnel{hostname: "test.localhost", state: StateStarting, stopChan: stopChan}

	tun.failForward(stopChan, errors.New("lost connection to pod"))

	if tun.State() != StateStarting || tun.lastError != nil {
		t.Errorf("state = %v, lastError = %v, want %v and none", tun.State(), tun.lastError, StateStarting)
	}
}

// A late error from a port-forward that was already stopped must not fail its replacement.
func TestTunnel_LateErrorFromOldPortForwardIsIgnored(t *testing.T) {
	old := make(chan struct{})
	current := make(chan struct{})
	tun := &Tunnel{hostname: "test.localhost", state: StateRunning, stopChan: current}

	errChan := make(chan error, 1)
	errChan <- errors.New("lost connection to pod")
	tun.monitorErrors(errChan, old)

	if got := tun.State(); got != StateRunning {
		t.Errorf("state = %v, want %v", got, StateRunning)
	}

	errChan <- errors.New("lost connection to pod")
	tun.monitorErrors(errChan, current)

	if got := tun.State(); got != StateFailed {
		t.Errorf("state = %v, want %v", got, StateFailed)
	}
}
