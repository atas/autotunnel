package tcpserver

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/atas/autotunnel/internal/config"
	"github.com/atas/autotunnel/internal/k8sutil"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
)

// jumpCloseGrace is how long a jump connection stays open without traffic after
// one direction has ended. A client can half-close and still wait for a response,
// and that cannot be told apart from a full close, so this is the only limit on
// that wait. socat gets the same value as its -t.
const jumpCloseGrace = 30 * time.Second

// jumpPodPollInterval is how often a jump pod that is not ready yet is checked.
const jumpPodPollInterval = 1 * time.Second

// maxStderrLog is how much of a connection's stderr is logged. The jump container writes it, so
// without a limit it could fill the disk.
const maxStderrLog = 16 * 1024

// JumpHandler forwards TCP via kubectl exec + socat into a pod.
// Used for reaching VPC-internal services like RDS through a jump pod.
type JumpHandler struct {
	route      config.JumpRouteConfig
	clientset  kubernetes.Interface
	restConfig *rest.Config
	verbose    bool
}

func NewJumpHandler(route config.JumpRouteConfig, clientset kubernetes.Interface, restConfig *rest.Config, verbose bool) *JumpHandler {
	return &JumpHandler{
		route:      route,
		clientset:  clientset,
		restConfig: restConfig,
		verbose:    verbose,
	}
}

// HandleConnection forwards a TCP connection through the jump pod using exec + socat/nc
func (h *JumpHandler) HandleConnection(ctx context.Context, conn net.Conn, localPort int) error {
	// Check for required restConfig
	if h.restConfig == nil {
		return fmt.Errorf("restConfig is nil, cannot create SPDY executor")
	}

	// Discover the jump pod
	podName, containerName, err := h.discoverJumpPod(ctx)
	if err != nil {
		return fmt.Errorf("failed to discover jump pod: %w", err)
	}

	if h.verbose {
		if h.route.Via.Service != "" {
			log.Printf("[jump:%d] Connecting via service %s (pod %s/%s) to %s:%d",
				localPort, h.route.Via.Service, h.route.Namespace, podName, h.route.Target.Host, h.route.Target.Port)
		} else {
			log.Printf("[jump:%d] Connecting via pod %s/%s to %s:%d",
				localPort, h.route.Namespace, podName, h.route.Target.Host, h.route.Target.Port)
		}
	}

	cmd, err := h.buildForwardCommand()
	if err != nil {
		return fmt.Errorf("failed to build forward command: %w", err)
	}

	req := h.clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Namespace(h.route.Namespace).
		Name(podName).
		SubResource("exec")

	execOpts := &corev1.PodExecOptions{
		Command: []string{"sh", "-c", cmd},
		Stdin:   true,
		Stdout:  true,
		Stderr:  true,
		TTY:     false,
	}
	if containerName != "" {
		execOpts.Container = containerName
	}

	req.VersionedParams(execOpts, scheme.ParameterCodec)

	exec, err := remotecommand.NewSPDYExecutor(h.restConfig, "POST", req.URL())
	if err != nil {
		return fmt.Errorf("failed to create executor: %w", err)
	}

	execCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	connWrapper := &connReadWriter{conn: conn, ctx: execCtx, cancel: cancel, graceDur: jumpCloseGrace}

	// Log successful tunnel start (non-verbose, matches TCP tunnel behavior)
	log.Printf("Jump tunnel started: :%d via %s/%s -> %s:%d",
		localPort, h.route.Namespace, podName, h.route.Target.Host, h.route.Target.Port)

	err = exec.StreamWithContext(execCtx, remotecommand.StreamOptions{
		Stdin:  connWrapper,
		Stdout: connWrapper,
		Stderr: &stderrLogger{port: localPort, verbose: h.verbose, budget: maxStderrLog},
	})

	// context cancellation is normal shutdown, not an error
	if err != nil && execCtx.Err() == nil {
		return fmt.Errorf("exec stream failed: %w", err)
	}

	log.Printf("[jump:%d] Connection closed", localPort)

	return nil
}

// stderrLogger logs the stderr of a jump connection until its budget is used up, and then drops it.
// Write never fails, as that would end the copy that keeps the stream draining.
type stderrLogger struct {
	port    int
	verbose bool
	budget  int // bytes left to log
}

func (l *stderrLogger) Write(p []byte) (int, error) {
	if l.budget <= 0 {
		return len(p), nil
	}
	msg := strings.TrimSpace(string(p))
	kind := "stderr"
	if isConnectionError(msg) {
		kind = "Connection error" // important, so logged without verbose too
	} else if !l.verbose {
		return len(p), nil
	}
	line := fmt.Sprintf("[jump:%d] %s: %q", l.port, kind, msg[:min(len(msg), l.budget)])
	log.Print(line)
	if l.budget -= len(line); l.budget <= 0 {
		log.Printf("[jump:%d] further stderr not logged", l.port)
	}
	return len(p), nil
}

type connReadWriter struct {
	conn     net.Conn
	ctx      context.Context
	cancel   context.CancelFunc
	graceDur time.Duration

	mu    sync.Mutex
	grace *time.Timer // set once one direction has ended
}

func (c *connReadWriter) Read(p []byte) (int, error) {
	select {
	case <-c.ctx.Done():
		return 0, io.EOF
	default:
	}

	n, err := c.conn.Read(p)
	if err == io.EOF {
		// client-go closes the remote stdin on EOF. The response can still come.
		c.startGrace()
	} else if err != nil {
		c.cancel()
	} else {
		c.extendGrace()
	}
	return n, err
}

func (c *connReadWriter) Write(p []byte) (int, error) {
	n, err := c.conn.Write(p)
	if err != nil {
		c.cancel()
		return n, err
	}
	c.extendGrace()
	return n, nil
}

// ReadFrom is what client-go's io.Copy calls for stdout, and the only way to see
// stdout end while the remote process lives on. socat stays up for its -t period
// after the target closes, so the client has to be told here.
func (c *connReadWriter) ReadFrom(r io.Reader) (int64, error) {
	n, err := io.Copy(struct{ io.Writer }{c}, r)
	if err == nil {
		if tc, ok := c.conn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		c.startGrace()
	}
	return n, err
}

func (c *connReadWriter) startGrace() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.grace == nil {
		c.grace = time.AfterFunc(c.graceDur, c.cancel)
	}
}

// extendGrace restarts the grace period, if there is one, because data has moved.
func (c *connReadWriter) extendGrace() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.grace != nil {
		c.grace.Reset(c.graceDur)
	}
}

func (h *JumpHandler) discoverJumpPod(ctx context.Context) (podName string, containerName string, err error) {
	containerName = h.route.Via.Container

	if h.route.Via.Pod != "" {
		// Ensure pod exists (create if configured and doesn't exist)
		if err := h.ensureJumpPodExists(ctx); err != nil {
			return "", "", err
		}
		return h.route.Via.Pod, containerName, nil
	}

	svc, err := k8sutil.GetService(ctx, h.clientset, h.route.Namespace, h.route.Via.Service)
	if err != nil {
		return "", "", fmt.Errorf("failed to get service %s: %w", h.route.Via.Service, err)
	}

	pod, err := k8sutil.FindReadyPod(ctx, h.clientset, h.route.Namespace, svc.Spec.Selector, h.route.Via.Service)
	if err != nil {
		return "", "", err
	}

	return pod.Name, containerName, nil
}

func (h *JumpHandler) buildForwardCommand() (string, error) {
	host := h.route.Target.Host
	port := h.route.Target.Port

	// defense-in-depth: validate host even though config validation should catch this
	if !config.IsValidTargetHost(host) {
		return "", fmt.Errorf("invalid target host %q: must be valid hostname or IP", host)
	}

	// prefer socat (handles binary better), use nc only if socat is not installed.
	// Deciding up front means a failed socat ends the session instead of nc silently
	// opening a new connection to the target, and exec leaves no shell in between.
	// shut-close makes socat close stdout when the target closes; the plain "-" address
	// keeps it open for all of -t. See connReadWriter.ReadFrom.
	// stderr is captured for error logging (connection refused, etc.)
	graceSeconds := int(jumpCloseGrace / time.Second)
	// Only socat needs brackets around an IPv6 address. nc takes the port separately and rejects them.
	socatTarget := "TCP:" + net.JoinHostPort(host, strconv.Itoa(port))
	return fmt.Sprintf("if command -v socat >/dev/null 2>&1; then exec socat -t %d 'STDIN!!STDOUT,shut-close' %s; else exec nc %s %d; fi",
		graceSeconds, shellQuote(socatTarget), shellQuote(host), port), nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ensureJumpPodExists returns once the jump pod is ready when via.create is configured,
// creating it if missing and replacing it if it has finished or is being deleted.
//
// Each connection runs this on its own, and other machines can share the pod, so every
// step has to cope with someone else getting there first: Create can find the pod already
// there, and Delete only applies to the exact pod that was seen to be dead.
func (h *JumpHandler) ensureJumpPodExists(ctx context.Context) error {
	// If no create config, nothing to do
	if h.route.Via.Create == nil {
		return nil
	}

	podName := h.route.Via.Pod
	namespace := h.route.Namespace
	pods := h.clientset.CoreV1().Pods(namespace)

	timeout := 60 * time.Second // default
	if h.route.Via.Create.Timeout > 0 {
		timeout = h.route.Via.Create.Timeout
	}
	deadline := time.Now().Add(timeout)

	for first := true; ; first = false {
		pod, err := pods.Get(ctx, podName, metav1.GetOptions{})
		switch {
		case errors.IsNotFound(err):
			log.Printf("[jump] Creating jump pod %s/%s (image: %s)...", namespace, podName, h.route.Via.Create.Image)
			_, err := pods.Create(ctx, h.buildJumpPodSpec(), metav1.CreateOptions{})
			if err != nil && !errors.IsAlreadyExists(err) {
				return fmt.Errorf("failed to create jump pod: %w", err)
			}

		case err != nil:
			if first {
				return fmt.Errorf("failed to check if pod exists: %w", err)
			}
			// It worked before, so this is likely to pass while the pod starts
			if h.verbose {
				log.Printf("[jump] Failed to check jump pod %s/%s: %v", namespace, podName, err)
			}

		case pod.DeletionTimestamp != nil:
			// It can still report ready. Wait until it is gone.

		case pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded:
			// The name came from the user's config, so it may be someone else's pod
			if pod.Labels["app.kubernetes.io/managed-by"] != "autotunnel" {
				return fmt.Errorf("jump pod %s/%s has %s and was not created by autotunnel, delete it to continue", namespace, podName, pod.Status.Phase)
			}
			log.Printf("[jump] Replacing jump pod %s/%s (%s)", namespace, podName, pod.Status.Phase)
			err := pods.Delete(ctx, podName, metav1.DeleteOptions{Preconditions: metav1.NewUIDPreconditions(string(pod.UID))})
			if err != nil && !errors.IsNotFound(err) && !errors.IsConflict(err) {
				return fmt.Errorf("failed to delete dead jump pod: %w", err)
			}

		case k8sutil.IsPodReady(pod):
			return nil
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("jump pod %s/%s not ready after %s", namespace, podName, timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(jumpPodPollInterval):
		}
	}
}

// buildJumpPodSpec builds the Pod manifest for the jump pod
func (h *JumpHandler) buildJumpPodSpec() *corev1.Pod {
	command := h.route.Via.Create.Command
	if len(command) == 0 {
		command = []string{"sleep", "infinity"}
	}

	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      h.route.Via.Pod,
			Namespace: h.route.Namespace,
			Labels: map[string]string{
				"app.kubernetes.io/name":       "autotunnel-jump",
				"app.kubernetes.io/managed-by": "autotunnel",
			},
		},
		Spec: corev1.PodSpec{
			// Nothing in the pod calls the API. The user stays as the image has it, because a
			// custom command may need root to install socat.
			AutomountServiceAccountToken: new(false),
			Containers: []corev1.Container{
				{
					Name:    "jump",
					Image:   h.route.Via.Create.Image,
					Command: command,
					SecurityContext: &corev1.SecurityContext{
						AllowPrivilegeEscalation: new(false),
						SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("10m"),
							corev1.ResourceMemory: resource.MustParse("16Mi"),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("100m"),
							corev1.ResourceMemory: resource.MustParse("64Mi"),
						},
					},
				},
			},
			RestartPolicy: corev1.RestartPolicyAlways,
		},
	}
}

// isConnectionError checks if stderr output indicates a connection error
func isConnectionError(msg string) bool {
	msg = strings.ToLower(msg)
	errorPatterns := []string{
		"connection refused",
		"connection timed out",
		"no route to host",
		"network is unreachable",
		"host is unreachable",
		"name or service not known",
		"temporary failure in name resolution",
		"connection reset",
		"broken pipe",
	}
	for _, pattern := range errorPatterns {
		if strings.Contains(msg, pattern) {
			return true
		}
	}
	return false
}
