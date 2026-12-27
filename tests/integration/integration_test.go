//go:build integration

package integration

import (
	"bufio"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/atas/autotunnel/internal/config"
	"golang.org/x/net/websocket"
	"gopkg.in/yaml.v3"
)

const (
	proxyAddr   = "localhost:18989" // Use non-standard port to avoid conflicts
	testTimeout = 60 * time.Second
	idleTimeout = 10 * time.Second // Short idle timeout for testing

	testNamespace = "autotunnel-test"
)

// tcpTarget is the service the jump tests reach through a jump pod.
var tcpTarget = config.TargetConfig{Host: "tcp-target.autotunnel-test.svc.cluster.local", Port: 3306}

// getTestContext returns the Kubernetes context to use for tests.
// Defaults to "default" (k3s default) but can be overridden via K8S_CONTEXT env var.
func getTestContext() string {
	if ctx := os.Getenv("K8S_CONTEXT"); ctx != "" {
		return ctx
	}
	return "default"
}

// startOPF starts the autotunnel binary with a test configuration and waits until it listens.
// The returned function stops it, and can be called again.
func startOPF(t *testing.T, configPath string) func() {
	t.Helper()

	// Find the binary (should be built by Makefile)
	binaryPath := filepath.Join("..", "..", "autotunnel")
	if _, err := os.Stat(binaryPath); os.IsNotExist(err) {
		t.Fatalf("autotunnel binary not found at %s - run 'make build' first", binaryPath)
	}

	cmd := exec.Command(binaryPath, "--config", configPath, "--verbose")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		t.Fatalf("Failed to start autotunnel: %v", err)
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()

	cleanup := func() {
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case <-exited:
		case <-time.After(30 * time.Second):
			_ = cmd.Process.Kill()
			<-exited
		}
	}

	// The HTTP port is bound last, so the TCP and jump ports are up once it accepts
	deadline := time.Now().Add(15 * time.Second)
	for {
		select {
		case <-exited:
			t.Fatal("autotunnel exited during startup")
		case <-time.After(50 * time.Millisecond):
		}
		conn, err := net.DialTimeout("tcp", proxyAddr, time.Second)
		if err == nil {
			conn.Close()
			return cleanup
		}
		if time.Now().After(deadline) {
			cleanup()
			t.Fatalf("autotunnel does not accept connections: %v", err)
		}
	}
}

// echoRoundTrip sends data to an echo service through localPort and checks that it comes back.
func echoRoundTrip(localPort int, data string) error {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("localhost:%d", localPort), testTimeout)
	if err != nil {
		return fmt.Errorf("failed to connect: %w", err)
	}
	defer conn.Close()

	if err := conn.SetDeadline(time.Now().Add(testTimeout)); err != nil {
		return fmt.Errorf("failed to set deadline: %w", err)
	}
	if _, err := conn.Write([]byte(data)); err != nil {
		return fmt.Errorf("failed to write %d bytes: %w", len(data), err)
	}
	response := make([]byte, len(data))
	if _, err := io.ReadFull(conn, response); err != nil {
		return fmt.Errorf("failed to read %d bytes: %w", len(data), err)
	}
	if string(response) != data {
		return fmt.Errorf("response = %q, want %q", response, data)
	}
	return nil
}

// get requests / from the proxy with the given Host header.
func get(t *testing.T, host string) (int, string) {
	t.Helper()
	req, err := http.NewRequest("GET", fmt.Sprintf("http://%s/", proxyAddr), nil)
	if err != nil {
		t.Fatalf("Failed to create request: %v", err)
	}
	req.Host = host

	client := &http.Client{Timeout: testTimeout}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Request to %s failed: %v", host, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("Failed to read the response from %s: %v", host, err)
	}
	return resp.StatusCode, string(body)
}

// deletePod deletes a pod left over from an earlier run, waiting until it is gone, and again
// when the test ends.
func deletePod(t *testing.T, name string) {
	t.Helper()
	del := func() error {
		// A jump pod's sleep ignores SIGTERM, so it would stay for its whole grace period
		output, err := exec.Command("kubectl", "delete", "pod", name,
			"-n", testNamespace, "--ignore-not-found", "--grace-period=1").CombinedOutput()
		if err != nil {
			return fmt.Errorf("failed to delete pod %s: %w: %s", name, err, output)
		}
		return nil
	}
	if err := del(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := del(); err != nil {
			t.Error(err)
		}
	})
}

// podField returns one field of a pod.
func podField(t *testing.T, name, jsonpath string) string {
	t.Helper()
	output, err := exec.Command("kubectl", "get", "pod", name,
		"-n", testNamespace, "-o", "jsonpath="+jsonpath).Output()
	if err != nil {
		t.Fatalf("Failed to get %s of pod %s: %v", jsonpath, name, err)
	}
	return string(output)
}

type (
	serviceConfig  = config.K8sRouteConfig
	tcpRouteConfig = config.TCPRouteConfig
)

// testConfig returns a config with the given routes. Without HTTP routes it gets a dummy one.
func testConfig(httpServices map[string]serviceConfig, tcpRoutes map[int]tcpRouteConfig, jumpRoutes map[int]config.JumpRouteConfig) *config.Config {
	kubeconfig := os.Getenv("KUBECONFIG")
	if kubeconfig == "" {
		kubeconfig = filepath.Join(os.Getenv("HOME"), ".kube", "config")
	}
	if len(httpServices) == 0 {
		httpServices = map[string]serviceConfig{
			"dummy.test": {Context: getTestContext(), Namespace: testNamespace, Service: "nginx", Port: 80},
		}
	}

	cfg := config.DefaultConfig()
	cfg.ApiVersion = config.CurrentApiVersion
	cfg.Verbose = true
	cfg.AutoReloadConfig = new(false)
	cfg.HTTP.ListenAddr = ":18989"
	cfg.HTTP.IdleTimeout = idleTimeout
	cfg.HTTP.K8s.Kubeconfig = kubeconfig
	cfg.HTTP.K8s.Routes = httpServices
	cfg.TCP.IdleTimeout = idleTimeout
	cfg.TCP.K8s.Kubeconfig = kubeconfig
	cfg.TCP.K8s.Routes = tcpRoutes
	cfg.TCP.K8s.Jump = jumpRoutes
	return cfg
}

func saveConfig(t *testing.T, path string, cfg *config.Config) {
	t.Helper()
	data, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatalf("Failed to marshal config: %v", err)
	}
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatalf("Failed to write config: %v", err)
	}
}

// writeTestConfig creates a temporary config file with HTTP routes
func writeTestConfig(t *testing.T, services map[string]serviceConfig) string {
	t.Helper()
	return writeTestConfigWithJump(t, services, nil, nil)
}

// writeTestConfigWithTCP creates a temporary config file with both HTTP and TCP routes
func writeTestConfigWithTCP(t *testing.T, httpServices map[string]serviceConfig, tcpRoutes map[int]tcpRouteConfig) string {
	t.Helper()
	return writeTestConfigWithJump(t, httpServices, tcpRoutes, nil)
}

// writeTestConfigWithJump creates a temporary config file with HTTP, TCP, and jump routes
func writeTestConfigWithJump(t *testing.T, httpServices map[string]serviceConfig, tcpRoutes map[int]tcpRouteConfig, jumpRoutes map[int]config.JumpRouteConfig) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "autotunnel.yaml")
	saveConfig(t, path, testConfig(httpServices, tcpRoutes, jumpRoutes))
	return path
}

// TestBasicProxyConnection tests that requests are proxied through a tunnel
func TestBasicProxyConnection(t *testing.T) {
	t.Log("Testing HTTP proxy to nginx and echo services; expecting 200 OK with service-specific content")

	// Create test config pointing to our test services
	configPath := writeTestConfig(t, map[string]serviceConfig{
		"nginx.test": {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Service:   "nginx",
			Port:      80,
		},
		"echo.test": {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Service:   "echo",
			Port:      8080,
		},
	})

	// Start autotunnel
	cleanup := startOPF(t, configPath)
	defer cleanup()

	// Test cases
	tests := []struct {
		name             string
		host             string
		wantStatus       int
		wantBodyContains string
	}{
		{
			name:             "nginx service",
			host:             "nginx.test",
			wantStatus:       http.StatusOK,
			wantBodyContains: "nginx",
		},
		{
			name:             "echo service",
			host:             "echo.test",
			wantStatus:       http.StatusOK,
			wantBodyContains: "autotunnel-integration-test",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, body := get(t, tt.host)
			if status != tt.wantStatus {
				t.Errorf("Status = %d, want %d", status, tt.wantStatus)
			}
			if !strings.Contains(strings.ToLower(body), strings.ToLower(tt.wantBodyContains)) {
				t.Errorf("Body does not contain %q: %s", tt.wantBodyContains, body)
			}
		})
	}
}

// TestUnknownHostReturns502 tests that unknown hosts return 502
func TestUnknownHostReturns502(t *testing.T) {
	t.Log("Requesting unknown host; expecting 502 Bad Gateway")

	configPath := writeTestConfig(t, map[string]serviceConfig{
		"nginx.test": {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Service:   "nginx",
			Port:      80,
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	status, _ := get(t, "unknown.test")
	if status != http.StatusBadGateway {
		t.Errorf("Status = %d, want %d", status, http.StatusBadGateway)
	}
}

// TestMultipleRequestsReusesTunnel tests that multiple requests reuse the same tunnel
func TestMultipleRequestsReusesTunnel(t *testing.T) {
	t.Log("Sending 5 sequential requests to nginx.test; verifying tunnel reuse with all 200 OK")

	configPath := writeTestConfig(t, map[string]serviceConfig{
		"nginx.test": {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Service:   "nginx",
			Port:      80,
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	// Make multiple requests
	for i := 0; i < 5; i++ {
		if status, _ := get(t, "nginx.test"); status != http.StatusOK {
			t.Errorf("Request %d: Status = %d, want %d", i, status, http.StatusOK)
		}
	}
}

// TestGracefulShutdown tests that the server shuts down gracefully
func TestGracefulShutdown(t *testing.T) {
	t.Log("Testing graceful shutdown after SIGINT with active nginx tunnel")

	configPath := writeTestConfig(t, map[string]serviceConfig{
		"nginx.test": {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Service:   "nginx",
			Port:      80,
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	// Make a request to create a tunnel
	get(t, "nginx.test")

	start := time.Now()
	cleanup()
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("Process took %v to exit", elapsed)
	}
}

// ============================================================================
// Priority 1 Tests: High Value, Easy (using existing or simple services)
// ============================================================================

// TestDirectPodTargeting tests routing directly to a pod without going through a Service
func TestDirectPodTargeting(t *testing.T) {
	t.Log("Routing to standalone-pod directly (no Service); expecting 200 OK with 'direct-pod-test'")

	configPath := writeTestConfig(t, map[string]serviceConfig{
		"standalone.test": {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Pod:       "standalone-pod",
			Port:      8080,
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	status, body := get(t, "standalone.test")
	if status != http.StatusOK {
		t.Errorf("Status = %d, want %d", status, http.StatusOK)
	}

	if !strings.Contains(body, "direct-pod-test") {
		t.Errorf("Body does not contain 'direct-pod-test': %s", body)
	}
}

// TestXForwardedHeaders tests that X-Forwarded-* headers are set correctly
func TestXForwardedHeaders(t *testing.T) {
	t.Log("Verifying X-Forwarded-Proto/Host/For headers via echo-headers service")

	configPath := writeTestConfig(t, map[string]serviceConfig{
		"headers.test": {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Service:   "echo-headers",
			Port:      80,
			// Scheme defaults to "http" - use HTTP backend with HTTP scheme
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	status, body := get(t, "headers.test")
	if status != http.StatusOK {
		t.Errorf("Status = %d, want %d", status, http.StatusOK)
	}

	// Parse JSON response from echo-server
	var response map[string]interface{}
	if err := json.Unmarshal([]byte(body), &response); err != nil {
		t.Logf("Response body: %s", body)
		t.Fatalf("Failed to parse JSON response: %v", err)
	}

	// Check headers in the response
	request, ok := response["request"].(map[string]interface{})
	if !ok {
		t.Fatalf("No 'request' field in response: %s", body)
	}
	headers, ok := request["headers"].(map[string]interface{})
	if !ok {
		t.Fatalf("No 'headers' field in request: %s", body)
	}

	// Check X-Forwarded-Proto
	proto, ok := headers["x-forwarded-proto"].(string)
	if !ok || proto != "http" {
		t.Errorf("X-Forwarded-Proto = %q, want 'http'", proto)
	}

	// Check X-Forwarded-Host
	host, ok := headers["x-forwarded-host"].(string)
	if !ok || host != "headers.test" {
		t.Errorf("X-Forwarded-Host = %q, want 'headers.test'", host)
	}

	// Check X-Forwarded-For is set
	xff, ok := headers["x-forwarded-for"].(string)
	if !ok || xff == "" {
		t.Errorf("X-Forwarded-For not set or empty")
	}
}

// TestConcurrentRequestsSameHost tests that concurrent requests to the same host work correctly
func TestConcurrentRequestsSameHost(t *testing.T) {
	t.Log("Sending 50 concurrent requests to nginx.test; expecting all 200 OK")

	configPath := writeTestConfig(t, map[string]serviceConfig{
		"nginx.test": {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Service:   "nginx",
			Port:      80,
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	client := &http.Client{Timeout: testTimeout}
	numRequests := 50
	var wg sync.WaitGroup
	errors := make(chan error, numRequests)

	for i := 0; i < numRequests; i++ {
		wg.Add(1)
		go func(reqNum int) {
			defer wg.Done()

			req, err := http.NewRequest("GET", fmt.Sprintf("http://%s/", proxyAddr), nil)
			if err != nil {
				errors <- fmt.Errorf("request %d: failed to create: %v", reqNum, err)
				return
			}
			req.Host = "nginx.test"

			resp, err := client.Do(req)
			if err != nil {
				errors <- fmt.Errorf("request %d: failed: %v", reqNum, err)
				return
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				errors <- fmt.Errorf("request %d: status = %d, want %d", reqNum, resp.StatusCode, http.StatusOK)
				return
			}
		}(i)
	}

	wg.Wait()
	close(errors)

	var allErrors []error
	for err := range errors {
		allErrors = append(allErrors, err)
	}

	if len(allErrors) > 0 {
		for _, err := range allErrors {
			t.Error(err)
		}
		t.Fatalf("%d out of %d concurrent requests failed", len(allErrors), numRequests)
	}
}

// TestHostHeaderWithPort tests that Host headers with port numbers are handled correctly
func TestHostHeaderWithPort(t *testing.T) {
	t.Log("Testing Host header with port (nginx.test:18989); expecting correct routing")

	configPath := writeTestConfig(t, map[string]serviceConfig{
		"nginx.test": {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Service:   "nginx",
			Port:      80,
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	// Host header includes port number - should still route correctly
	status, body := get(t, "nginx.test:18989") // Host with port
	if status != http.StatusOK {
		t.Errorf("Status = %d, want %d", status, http.StatusOK)
	}

	if !strings.Contains(strings.ToLower(body), "nginx") {
		t.Errorf("Body does not contain 'nginx': %s", body)
	}
}

// ============================================================================
// Priority 2 Tests: High Value, Medium Effort
// ============================================================================

// TestTLSPassthrough tests TLS passthrough functionality
func TestTLSPassthrough(t *testing.T) {
	t.Log("Testing TLS passthrough to nginx-tls service; expecting successful HTTPS handshake")

	configPath := writeTestConfig(t, map[string]serviceConfig{
		"nginx-tls.test": {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Service:   "nginx-tls",
			Port:      443,
			Scheme:    "https",
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	// Create TLS config with SNI set
	tlsConfig := &tls.Config{
		ServerName:         "nginx-tls.test",
		InsecureSkipVerify: true, // Self-signed cert
	}

	// Connect with TLS through the proxy
	conn, err := tls.Dial("tcp", proxyAddr, tlsConfig)
	if err != nil {
		t.Fatalf("TLS dial failed: %v", err)
	}
	defer conn.Close()

	// Set read/write deadlines
	if err := conn.SetDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatalf("Failed to set deadline: %v", err)
	}

	// Send HTTP request over TLS
	req := "GET / HTTP/1.1\r\nHost: nginx-tls.test\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatalf("Failed to write request: %v", err)
	}

	// Read response
	reader := bufio.NewReader(conn)
	statusLine, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("Failed to read status line: %v", err)
	}

	if !strings.Contains(statusLine, "200") {
		t.Errorf("Status line = %q, want 200 OK", strings.TrimSpace(statusLine))
	}

	// Read rest of response
	var bodyBuilder strings.Builder
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			break
		}
		bodyBuilder.WriteString(line)
	}
	body := bodyBuilder.String()

	if !strings.Contains(body, "autotunnel-tls-integration-test") {
		t.Errorf("Response body does not contain expected text: %s", body)
	}
}

// TestTLSPassthroughCertFromBackend verifies the cert comes from the backend (passthrough)
func TestTLSPassthroughCertFromBackend(t *testing.T) {
	t.Log("Verifying TLS cert comes from nginx-tls backend (CN=nginx-tls.test)")

	configPath := writeTestConfig(t, map[string]serviceConfig{
		"nginx-tls.test": {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Service:   "nginx-tls",
			Port:      443,
			Scheme:    "https",
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	tlsConfig := &tls.Config{
		ServerName:         "nginx-tls.test",
		InsecureSkipVerify: true,
	}

	conn, err := tls.Dial("tcp", proxyAddr, tlsConfig)
	if err != nil {
		t.Fatalf("TLS dial failed: %v", err)
	}
	defer conn.Close()

	// Check that we got a certificate from the backend
	state := conn.ConnectionState()
	if len(state.PeerCertificates) == 0 {
		t.Fatal("No peer certificates received")
	}

	cert := state.PeerCertificates[0]
	// The cert should be from nginx-tls.test (our init container generated it)
	if cert.Subject.CommonName != "nginx-tls.test" {
		t.Errorf("Certificate CN = %q, want 'nginx-tls.test'", cert.Subject.CommonName)
	}
}

// TestNamedPortResolution tests that named ports are resolved correctly
func TestNamedPortResolution(t *testing.T) {
	t.Log("Testing named port resolution via echo-named-ports service")

	configPath := writeTestConfig(t, map[string]serviceConfig{
		"named-port.test": {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Service:   "echo-named-ports",
			Port:      80, // Service port (will be resolved to named targetPort "http")
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	status, body := get(t, "named-port.test")
	if status != http.StatusOK {
		t.Errorf("Status = %d, want %d", status, http.StatusOK)
	}

	if !strings.Contains(body, "named-port-test") {
		t.Errorf("Body does not contain 'named-port-test': %s", body)
	}
}

// ============================================================================
// Priority 3 Tests: Medium Value
// ============================================================================

// TestMultiPortServiceRouting tests routing to different ports on the same service
func TestMultiPortServiceRouting(t *testing.T) {
	t.Log("Routing to multi-port service on ports 8080/8081/8082; verifying port-specific responses")

	configPath := writeTestConfig(t, map[string]serviceConfig{
		"api.test": {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Service:   "multi-port",
			Port:      8080,
		},
		"admin.test": {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Service:   "multi-port",
			Port:      8081,
		},
		"metrics.test": {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Service:   "multi-port",
			Port:      8082,
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	tests := []struct {
		host         string
		expectedBody string
	}{
		{"api.test", "api-response"},
		{"admin.test", "admin-response"},
		{"metrics.test", "metrics-response"},
	}

	for _, tt := range tests {
		t.Run(tt.host, func(t *testing.T) {
			status, body := get(t, tt.host)
			if status != http.StatusOK {
				t.Errorf("Status = %d, want %d", status, http.StatusOK)
			}

			if !strings.Contains(body, tt.expectedBody) {
				t.Errorf("Body does not contain %q: %s", tt.expectedBody, body)
			}
		})
	}
}

// TestConcurrentRequestsDifferentHosts tests concurrent requests to different hosts
func TestConcurrentRequestsDifferentHosts(t *testing.T) {
	t.Log("Sending 10 concurrent requests each to nginx.test, echo.test, api.test")

	configPath := writeTestConfig(t, map[string]serviceConfig{
		"nginx.test": {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Service:   "nginx",
			Port:      80,
		},
		"echo.test": {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Service:   "echo",
			Port:      8080,
		},
		"api.test": {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Service:   "multi-port",
			Port:      8080,
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	client := &http.Client{Timeout: testTimeout}
	hosts := []string{"nginx.test", "echo.test", "api.test"}
	requestsPerHost := 10

	var wg sync.WaitGroup
	errors := make(chan error, len(hosts)*requestsPerHost)

	for _, host := range hosts {
		for i := 0; i < requestsPerHost; i++ {
			wg.Add(1)
			go func(h string, reqNum int) {
				defer wg.Done()

				req, err := http.NewRequest("GET", fmt.Sprintf("http://%s/", proxyAddr), nil)
				if err != nil {
					errors <- fmt.Errorf("%s request %d: failed to create: %v", h, reqNum, err)
					return
				}
				req.Host = h

				resp, err := client.Do(req)
				if err != nil {
					errors <- fmt.Errorf("%s request %d: failed: %v", h, reqNum, err)
					return
				}
				defer resp.Body.Close()

				if resp.StatusCode != http.StatusOK {
					errors <- fmt.Errorf("%s request %d: status = %d", h, reqNum, resp.StatusCode)
					return
				}
			}(host, i)
		}
	}

	wg.Wait()
	close(errors)

	var allErrors []error
	for err := range errors {
		allErrors = append(allErrors, err)
	}

	if len(allErrors) > 0 {
		for _, err := range allErrors {
			t.Error(err)
		}
		t.Fatalf("%d concurrent requests failed", len(allErrors))
	}
}

// TestServiceNotFound tests error handling when service doesn't exist
func TestServiceNotFound(t *testing.T) {
	t.Log("Requesting nonexistent-service; expecting 502 Bad Gateway")

	configPath := writeTestConfig(t, map[string]serviceConfig{
		"nonexistent.test": {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Service:   "nonexistent-service",
			Port:      80,
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	status, _ := get(t, "nonexistent.test")

	// Should get 502 Bad Gateway for a service that can't be reached
	if status != http.StatusBadGateway {
		t.Errorf("Status = %d, want %d (Bad Gateway)", status, http.StatusBadGateway)
	}
}

// ============================================================================
// Priority 4 Tests: Nice to Have
// ============================================================================

// TestWebSocketConnection tests WebSocket upgrade through the proxy
func TestWebSocketConnection(t *testing.T) {
	t.Log("Testing WebSocket upgrade through proxy to websocket-echo service")

	configPath := writeTestConfig(t, map[string]serviceConfig{
		"ws.test": {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Service:   "websocket-echo",
			Port:      8080,
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	// Create WebSocket connection through the proxy
	// We need to set the Host in config.Location, not config.Header,
	// because the websocket library uses Location.Host for the Host header
	origin := "http://ws.test/"
	wsURL := "ws://ws.test/"

	config, err := websocket.NewConfig(wsURL, origin)
	if err != nil {
		t.Fatalf("Failed to create WebSocket config: %v", err)
	}

	// Connect to the proxy
	conn, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatalf("Failed to dial proxy: %v", err)
	}
	defer conn.Close()

	ws, err := websocket.NewClient(config, conn)
	if err != nil {
		t.Fatalf("Failed to create WebSocket client: %v", err)
	}
	defer ws.Close()

	// The jmalloc/echo-server sends a greeting message first, then echoes
	// Read and discard the initial greeting (if any)
	greeting := make([]byte, 1024)
	n, err := ws.Read(greeting)
	if err != nil {
		t.Fatalf("Failed to read greeting: %v", err)
	}
	t.Logf("Greeting from echo server: %q", string(greeting[:n]))

	// Send a message
	testMessage := "Hello, WebSocket!"
	if _, err := ws.Write([]byte(testMessage)); err != nil {
		t.Fatalf("Failed to send message: %v", err)
	}

	// Read response - should be echoed back
	response := make([]byte, 1024)
	n, err = ws.Read(response)
	if err != nil {
		t.Fatalf("Failed to read response: %v", err)
	}

	// Echo server should echo back the message
	if !strings.Contains(string(response[:n]), testMessage) {
		t.Errorf("Response = %q, want to contain %q", string(response[:n]), testMessage)
	}
}

// TestHostHeaderCaseSensitivity tests case-insensitive host matching
func TestHostHeaderCaseSensitivity(t *testing.T) {
	t.Log("Testing case variations of nginx.test (NGINX.TEST, Nginx.Test)")

	configPath := writeTestConfig(t, map[string]serviceConfig{
		"nginx.test": {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Service:   "nginx",
			Port:      80,
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	// Test with different case variations
	hosts := []string{"NGINX.TEST", "Nginx.Test", "nGiNx.TeSt"}

	for _, host := range hosts {
		t.Run(host, func(t *testing.T) {
			status, _ := get(t, host)
			if status != http.StatusOK {
				t.Errorf("Host %q: expected status 200, got %d", host, status)
			}
		})
	}
}

// TestEmptyHostHeader tests handling of empty or missing Host header
func TestEmptyHostHeader(t *testing.T) {
	t.Log("Sending request without Host header; expecting error response")

	configPath := writeTestConfig(t, map[string]serviceConfig{
		"nginx.test": {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Service:   "nginx",
			Port:      80,
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	// Use raw TCP connection to send request without Host header
	conn, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer conn.Close()

	if err := conn.SetDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatalf("Failed to set deadline: %v", err)
	}

	// Send HTTP request without Host header
	req := "GET / HTTP/1.1\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatalf("Failed to write: %v", err)
	}

	// Read response
	reader := bufio.NewReader(conn)
	statusLine, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("Failed to read status: %v", err)
	}

	// Should get an error response (400 or 502)
	if strings.Contains(statusLine, "200") {
		t.Errorf("Expected error response, got: %s", statusLine)
	}
	t.Logf("Empty Host response: %s", strings.TrimSpace(statusLine))
}

// ============================================================================
// TCP Port-Forwarding Tests
// ============================================================================

// TestTCPBasicConnection tests basic TCP echo through tunnel
func TestTCPBasicConnection(t *testing.T) {
	t.Log("Testing TCP echo through tunnel on port 19000 to tcp-echo service")

	configPath := writeTestConfigWithTCP(t,
		map[string]serviceConfig{
			"nginx.test": {
				Context:   getTestContext(),
				Namespace: "autotunnel-test",
				Service:   "nginx",
				Port:      80,
			},
		},
		map[int]tcpRouteConfig{
			19000: {
				Context:   getTestContext(),
				Namespace: "autotunnel-test",
				Service:   "tcp-echo",
				Port:      9999,
			},
		},
	)

	cleanup := startOPF(t, configPath)
	defer cleanup()

	if err := echoRoundTrip(19000, "Hello, TCP tunnel!"); err != nil {
		t.Fatal(err)
	}
}

// TestTCPMultipleConnectionsReuseTunnel tests that multiple sequential connections reuse the same tunnel
func TestTCPMultipleConnectionsReuseTunnel(t *testing.T) {
	t.Log("Sending 5 sequential TCP connections; verifying tunnel reuse")

	configPath := writeTestConfigWithTCP(t,
		map[string]serviceConfig{
			"nginx.test": {
				Context:   getTestContext(),
				Namespace: "autotunnel-test",
				Service:   "nginx",
				Port:      80,
			},
		},
		map[int]tcpRouteConfig{
			19001: {
				Context:   getTestContext(),
				Namespace: "autotunnel-test",
				Service:   "tcp-echo",
				Port:      9999,
			},
		},
	)

	cleanup := startOPF(t, configPath)
	defer cleanup()

	for i := 0; i < 5; i++ {
		if err := echoRoundTrip(19001, fmt.Sprintf("Connection %d", i)); err != nil {
			t.Fatalf("Connection %d: %v", i, err)
		}
	}
}

// TestTCPConcurrentConnections tests multiple concurrent TCP connections
func TestTCPConcurrentConnections(t *testing.T) {
	t.Log("Sending 20 concurrent TCP connections to tcp-echo service")

	configPath := writeTestConfigWithTCP(t,
		map[string]serviceConfig{
			"nginx.test": {
				Context:   getTestContext(),
				Namespace: "autotunnel-test",
				Service:   "nginx",
				Port:      80,
			},
		},
		map[int]tcpRouteConfig{
			19002: {
				Context:   getTestContext(),
				Namespace: "autotunnel-test",
				Service:   "tcp-echo",
				Port:      9999,
			},
		},
	)

	cleanup := startOPF(t, configPath)
	defer cleanup()

	numConnections := 20
	var wg sync.WaitGroup
	errors := make(chan error, numConnections)

	for i := 0; i < numConnections; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := echoRoundTrip(19002, fmt.Sprintf("Concurrent connection %d", i)); err != nil {
				errors <- fmt.Errorf("connection %d: %w", i, err)
			}
		}()
	}

	wg.Wait()
	close(errors)

	var allErrors []error
	for err := range errors {
		allErrors = append(allErrors, err)
	}

	if len(allErrors) > 0 {
		for _, err := range allErrors {
			t.Error(err)
		}
		t.Fatalf("%d out of %d concurrent TCP connections failed", len(allErrors), numConnections)
	}
}

// TestTCPDirectPodTargeting tests TCP routing directly to a pod (no service)
func TestTCPDirectPodTargeting(t *testing.T) {
	t.Log("TCP routing directly to tcp-echo-standalone pod on port 19003")

	configPath := writeTestConfigWithTCP(t,
		map[string]serviceConfig{
			"nginx.test": {
				Context:   getTestContext(),
				Namespace: "autotunnel-test",
				Service:   "nginx",
				Port:      80,
			},
		},
		map[int]tcpRouteConfig{
			19003: {
				Context:   getTestContext(),
				Namespace: "autotunnel-test",
				Pod:       "tcp-echo-standalone",
				Port:      9999,
			},
		},
	)

	cleanup := startOPF(t, configPath)
	defer cleanup()

	if err := echoRoundTrip(19003, "Direct pod TCP test"); err != nil {
		t.Fatal(err)
	}
}

// TestTCPMultipleRoutes tests multiple TCP routes on different ports
func TestTCPMultipleRoutes(t *testing.T) {
	t.Log("Testing two TCP routes: tcp-echo (19004) and tcp-echo-alt (19005)")

	configPath := writeTestConfigWithTCP(t,
		map[string]serviceConfig{
			"nginx.test": {
				Context:   getTestContext(),
				Namespace: "autotunnel-test",
				Service:   "nginx",
				Port:      80,
			},
		},
		map[int]tcpRouteConfig{
			19004: {
				Context:   getTestContext(),
				Namespace: "autotunnel-test",
				Service:   "tcp-echo",
				Port:      9999,
			},
			19005: {
				Context:   getTestContext(),
				Namespace: "autotunnel-test",
				Service:   "tcp-echo-alt",
				Port:      9998,
			},
		},
	)

	cleanup := startOPF(t, configPath)
	defer cleanup()

	tests := []struct {
		name string
		port int
		data string
	}{
		{"tcp-echo route", 19004, "Route 1 test data"},
		{"tcp-echo-alt route", 19005, "Route 2 test data"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := echoRoundTrip(tt.port, tt.data); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestTCPBidirectionalData tests bidirectional data transfer with various sizes
func TestTCPBidirectionalData(t *testing.T) {
	t.Log("Testing TCP bidirectional transfer with 100/1000/10000 byte payloads")

	configPath := writeTestConfigWithTCP(t,
		map[string]serviceConfig{
			"nginx.test": {
				Context:   getTestContext(),
				Namespace: "autotunnel-test",
				Service:   "nginx",
				Port:      80,
			},
		},
		map[int]tcpRouteConfig{
			19006: {
				Context:   getTestContext(),
				Namespace: "autotunnel-test",
				Service:   "tcp-echo",
				Port:      9999,
			},
		},
	)

	cleanup := startOPF(t, configPath)
	defer cleanup()

	sizes := []int{100, 1000, 10000}

	for _, size := range sizes {
		t.Run(fmt.Sprintf("size_%d", size), func(t *testing.T) {
			data := strings.Repeat("ABCDEFGHIJKLMNOPQRSTUVWXYZ", size/26+1)[:size]
			if err := echoRoundTrip(19006, data); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// ============================================================================
// Jump-Host TCP Forwarding Tests
// ============================================================================

// TestJumpBasicConnection tests basic connectivity through a jump pod via service
func TestJumpBasicConnection(t *testing.T) {
	t.Log("Testing jump connection via bastion-jump service to tcp-target")

	configPath := writeTestConfigWithJump(t, nil, nil, map[int]config.JumpRouteConfig{
		19100: {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Via:       config.ViaConfig{Service: "bastion-jump"},
			Target:    tcpTarget,
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	if err := echoRoundTrip(19100, "Hello via jump host!\n"); err != nil {
		t.Fatal(err)
	}
}

// TestJumpViaPod tests jump-host routing using direct pod targeting
func TestJumpViaPod(t *testing.T) {
	t.Log("Testing jump connection via bastion-standalone pod directly")

	configPath := writeTestConfigWithJump(t, nil, nil, map[int]config.JumpRouteConfig{
		19101: {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Via:       config.ViaConfig{Pod: "bastion-standalone"},
			Target:    tcpTarget,
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	if err := echoRoundTrip(19101, "Direct pod jump test!\n"); err != nil {
		t.Fatal(err)
	}
}

// TestJumpBidirectionalData tests bidirectional data transfer with various sizes through jump host
func TestJumpBidirectionalData(t *testing.T) {
	t.Log("Testing bidirectional data (100/1000/5000 bytes) through jump host")

	configPath := writeTestConfigWithJump(t, nil, nil, map[int]config.JumpRouteConfig{
		19102: {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Via:       config.ViaConfig{Service: "bastion-jump"},
			Target:    tcpTarget,
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	sizes := []int{100, 1000, 5000}

	for _, size := range sizes {
		t.Run(fmt.Sprintf("size_%d", size), func(t *testing.T) {
			data := strings.Repeat("ABCDEFGHIJKLMNOPQRSTUVWXYZ", size/26+1)[:size]
			if err := echoRoundTrip(19102, data); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestJumpMultipleConnections tests multiple sequential connections through jump host
func TestJumpMultipleConnections(t *testing.T) {
	t.Log("Sending 5 sequential connections through bastion-jump")

	configPath := writeTestConfigWithJump(t, nil, nil, map[int]config.JumpRouteConfig{
		19103: {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Via:       config.ViaConfig{Service: "bastion-jump"},
			Target:    tcpTarget,
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	for i := 0; i < 5; i++ {
		t.Run(fmt.Sprintf("connection_%d", i), func(t *testing.T) {
			if err := echoRoundTrip(19103, fmt.Sprintf("Connection %d test data\n", i)); err != nil {
				t.Fatalf("Connection %d: %v", i, err)
			}
		})
	}
}

// TestJumpMultipleRoutes tests multiple jump routes on different ports
func TestJumpMultipleRoutes(t *testing.T) {
	t.Log("Testing two jump routes: via service (19104) and via pod (19105)")

	configPath := writeTestConfigWithJump(t, nil, nil, map[int]config.JumpRouteConfig{
		19104: {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Via:       config.ViaConfig{Service: "bastion-jump"},
			Target:    tcpTarget,
		},
		19105: {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Via:       config.ViaConfig{Pod: "bastion-standalone"},
			Target:    tcpTarget,
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	tests := []struct {
		name string
		port int
		data string
	}{
		{"via-service", 19104, "Route via service\n"},
		{"via-pod", 19105, "Route via direct pod\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := echoRoundTrip(tt.port, tt.data); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestJumpConcurrentConnections tests multiple concurrent connections through jump host
func TestJumpConcurrentConnections(t *testing.T) {
	t.Log("Sending 10 concurrent connections through bastion-jump")

	configPath := writeTestConfigWithJump(t, nil, nil, map[int]config.JumpRouteConfig{
		19106: {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Via:       config.ViaConfig{Service: "bastion-jump"},
			Target:    tcpTarget,
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	numConnections := 10
	var wg sync.WaitGroup
	errors := make(chan error, numConnections)

	for i := 0; i < numConnections; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := echoRoundTrip(19106, fmt.Sprintf("Concurrent connection %d\n", i)); err != nil {
				errors <- fmt.Errorf("connection %d: %w", i, err)
			}
		}()
	}

	wg.Wait()
	close(errors)

	var allErrors []error
	for err := range errors {
		allErrors = append(allErrors, err)
	}

	if len(allErrors) > 0 {
		for _, err := range allErrors {
			t.Error(err)
		}
		t.Fatalf("%d out of %d concurrent jump connections failed", len(allErrors), numConnections)
	}
}

// TestJumpMixedWithTCPRoutes tests that jump routes work alongside direct TCP routes
func TestJumpMixedWithTCPRoutes(t *testing.T) {
	t.Log("Testing direct TCP (19107) and jump (19108) routes together")

	configPath := writeTestConfigWithJump(t, nil,
		map[int]tcpRouteConfig{
			19107: {
				Context:   getTestContext(),
				Namespace: "autotunnel-test",
				Service:   "tcp-echo",
				Port:      9999,
			},
		},
		map[int]config.JumpRouteConfig{
			19108: {
				Context:   getTestContext(),
				Namespace: "autotunnel-test",
				Via:       config.ViaConfig{Service: "bastion-jump"},
				Target:    tcpTarget,
			},
		},
	)

	cleanup := startOPF(t, configPath)
	defer cleanup()

	// Test direct TCP route
	t.Run("direct-tcp-route", func(t *testing.T) {
		if err := echoRoundTrip(19107, "Direct TCP route test\n"); err != nil {
			t.Fatal(err)
		}
	})

	// Test jump route
	t.Run("jump-route", func(t *testing.T) {
		if err := echoRoundTrip(19108, "Jump route test\n"); err != nil {
			t.Fatal(err)
		}
	})
}

// TestJumpAutoCreatePod tests that autotunnel creates a jump pod if it doesn't exist
// when the via.create config is specified
func TestJumpAutoCreatePod(t *testing.T) {
	t.Log("Testing auto-creation of jump pod (autotunnel-jump-test) with alpine/socat")

	podName := "autotunnel-jump-test"
	deletePod(t, podName)

	// Create config with auto-create enabled
	// Using nicolaka/netshoot which has socat pre-installed
	configPath := writeTestConfigWithJump(t, nil, nil, map[int]config.JumpRouteConfig{
		19200: {
			Context:   getTestContext(),
			Namespace: testNamespace,
			Via: config.ViaConfig{
				Pod:    podName,
				Create: &config.CreateConfig{Image: "alpine/socat:latest"},
			},
			Target: tcpTarget,
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	// Connect through the jump route - this should trigger pod creation
	if err := echoRoundTrip(19200, "Auto-created jump pod test!\n"); err != nil {
		t.Fatal(err)
	}

	// Verify the pod was created with correct labels
	output := podField(t, podName, "{.metadata.labels.app\\.kubernetes\\.io/managed-by}")
	if output != "autotunnel" {
		t.Errorf("Pod managed-by label = %q, want 'autotunnel'", output)
	}

	// Verify the name label
	nameLabel := podField(t, podName, "{.metadata.labels.app\\.kubernetes\\.io/name}")
	if nameLabel != "autotunnel-jump" {
		t.Errorf("Pod name label = %q, want 'autotunnel-jump'", nameLabel)
	}

	t.Logf("Successfully verified auto-created pod %s/%s with correct labels", testNamespace, podName)
}

// TestJumpAutoCreatePodAlreadyExists tests that autotunnel uses an existing pod
// when via.create is configured but the pod already exists
func TestJumpAutoCreatePodAlreadyExists(t *testing.T) {
	t.Log("Verifying existing pod is reused when auto-create is configured")

	podName := "autotunnel-jump-preexist"
	deletePod(t, podName)

	// Pre-create the pod manually (simulating an existing pod)
	createCmd := exec.Command("kubectl", "run", podName,
		"-n", testNamespace,
		"--image=alpine/socat:latest",
		"--restart=Never",
		"--labels=app.kubernetes.io/name=preexist-test,app.kubernetes.io/managed-by=manual",
		"--command", "--", "sleep", "infinity")
	if err := createCmd.Run(); err != nil {
		t.Fatalf("Failed to pre-create pod: %v", err)
	}

	// Wait for pod to be ready
	waitCmd := exec.Command("kubectl", "wait", "--for=condition=Ready",
		"pod/"+podName, "-n", testNamespace, "--timeout=120s")
	if err := waitCmd.Run(); err != nil {
		t.Fatalf("Pod did not become ready: %v", err)
	}

	// Create config with auto-create enabled (even though pod exists)
	configPath := writeTestConfigWithJump(t, nil, nil, map[int]config.JumpRouteConfig{
		19201: {
			Context:   getTestContext(),
			Namespace: testNamespace,
			Via: config.ViaConfig{
				Pod:    podName,
				Create: &config.CreateConfig{Image: "alpine:3.19"}, // Different image - should NOT be used
			},
			Target: tcpTarget,
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	// Connect through the jump route
	if err := echoRoundTrip(19201, "Pre-existing pod test!\n"); err != nil {
		t.Fatal(err)
	}

	// Verify the existing pod was used (labels should NOT have been changed)
	output := podField(t, podName, "{.metadata.labels.app\\.kubernetes\\.io/managed-by}")

	// The original labels should still be there (not overwritten)
	if output != "manual" {
		t.Errorf("Pod managed-by label = %q, want 'manual' (should use existing pod)", output)
	}

	t.Logf("Successfully verified existing pod %s/%s was used (not recreated)", testNamespace, podName)
}

// TestJumpMultiContainerPod tests selecting a specific container in a multi-container pod
func TestJumpMultiContainerPod(t *testing.T) {
	t.Log("Testing container selection in multi-container-bastion (socat container)")

	configPath := writeTestConfigWithJump(t, nil, nil, map[int]config.JumpRouteConfig{
		19300: {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Via:       config.ViaConfig{Pod: "multi-container-bastion", Container: "socat"}, // Specify the socat container (not main)
			Target:    tcpTarget,
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	if err := echoRoundTrip(19300, "Multi-container pod test via socat container!\n"); err != nil {
		t.Fatal(err)
	}

	t.Logf("Successfully connected via multi-container pod using specific container 'socat'")
}

// TestJumpAutoCreatePodCustomCommand tests auto-creating a jump pod with a custom command
func TestJumpAutoCreatePodCustomCommand(t *testing.T) {
	t.Log("Testing auto-create with custom command (tail -f /dev/null)")

	podName := "autotunnel-custom-cmd"
	deletePod(t, podName)

	// Create config with auto-create enabled and custom command
	configPath := writeTestConfigWithJump(t, nil, nil, map[int]config.JumpRouteConfig{
		19301: {
			Context:   getTestContext(),
			Namespace: testNamespace,
			Via: config.ViaConfig{
				Pod:    podName,
				Create: &config.CreateConfig{Image: "alpine/socat:latest", Command: []string{"tail", "-f", "/dev/null"}}, // Custom command instead of default sleep
			},
			Target: tcpTarget,
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	// Connect through the jump route - this should trigger pod creation
	if err := echoRoundTrip(19301, "Custom command pod test!\n"); err != nil {
		t.Fatal(err)
	}

	// Verify the pod was created with the custom command
	output := podField(t, podName, "{.spec.containers[0].command}")

	// The command should contain "tail" (our custom command)
	if !strings.Contains(output, "tail") {
		t.Errorf("Pod command = %q, expected to contain 'tail'", output)
	}

	t.Logf("Successfully verified auto-created pod %s/%s with custom command: %s", testNamespace, podName, output)
}

// TestJumpNetcatFallback tests that nc fallback works when socat is not available
// Uses busybox which has nc but not socat
func TestJumpNetcatFallback(t *testing.T) {
	t.Log("Testing nc fallback via nc-only-bastion (busybox without socat)")

	configPath := writeTestConfigWithJump(t, nil, nil, map[int]config.JumpRouteConfig{
		19302: {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Via:       config.ViaConfig{Pod: "nc-only-bastion"}, // Busybox pod with nc but no socat
			Target:    tcpTarget,
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	if err := echoRoundTrip(19302, "Netcat fallback test!\n"); err != nil {
		t.Fatal(err)
	}

	t.Logf("Successfully connected using nc fallback (socat not available in busybox)")
}

// TestJumpTargetUnreachable tests graceful error handling when target is unreachable
func TestJumpTargetUnreachable(t *testing.T) {
	t.Log("Testing error handling when jump target DNS fails")

	configPath := writeTestConfigWithJump(t, nil, nil, map[int]config.JumpRouteConfig{
		19303: {
			Context:   getTestContext(),
			Namespace: "autotunnel-test",
			Via:       config.ViaConfig{Service: "bastion-jump"},
			Target:    config.TargetConfig{Host: "nonexistent.invalid.local", Port: 3306}, // This DNS lookup will fail
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	// Connection should be accepted but then fail when trying to reach target
	conn, err := net.DialTimeout("tcp", "localhost:19303", testTimeout)
	if err != nil {
		// Connection may be rejected immediately - that's acceptable error handling
		t.Logf("Connection rejected (acceptable): %v", err)
		return
	}
	defer conn.Close()

	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatalf("Failed to set deadline: %v", err)
	}

	testData := []byte("This should fail!\n")
	if _, err := conn.Write(testData); err != nil {
		// Write failure is acceptable - connection failed
		t.Logf("Write failed as expected: %v", err)
		return
	}

	// Try to read - should either timeout, fail, or return EOF
	response := make([]byte, len(testData))
	_, err = io.ReadFull(conn, response)
	if err != nil {
		// Expected: read failure due to unreachable target
		t.Logf("Read failed as expected (target unreachable): %v", err)
		return
	}

	// If we somehow got data back, that's unexpected
	t.Errorf("Unexpectedly received data from unreachable target: %q", string(response))
}

// TestJumpPodReadyTimeout tests error handling when auto-created pod never becomes ready
// Uses an invalid image to ensure pod creation fails, with a short timeout to keep CI fast
func TestJumpPodReadyTimeout(t *testing.T) {
	t.Log("Testing timeout when auto-created pod uses invalid image")

	if testing.Short() {
		t.Skip("Skipping pod timeout test in short mode")
	}

	podName := "autotunnel-timeout-test"
	podReadyTimeout := 10 * time.Second // Short timeout for CI

	deletePod(t, podName)

	// Create config with auto-create but invalid image that will never start
	configPath := writeTestConfigWithJump(t, nil, nil, map[int]config.JumpRouteConfig{
		19304: {
			Context:   getTestContext(),
			Namespace: testNamespace,
			Via: config.ViaConfig{
				Pod:    podName,
				Create: &config.CreateConfig{Image: "invalid-registry.example.com/nonexistent:v999", Timeout: podReadyTimeout}, // Image that won't exist
			},
			Target: tcpTarget,
		},
	})

	cleanup := startOPF(t, configPath)
	defer cleanup()

	// TCP connection will be accepted by the listener, but the actual jump
	// connection should fail when trying to use it (after pod ready timeout).
	startTime := time.Now()
	conn, err := net.DialTimeout("tcp", "localhost:19304", 30*time.Second)
	if err != nil {
		// Connection may be rejected immediately - that's acceptable error handling
		elapsed := time.Since(startTime)
		t.Logf("Connection rejected (acceptable): %v after %v", err, elapsed)
		return
	}
	defer conn.Close()

	// Set a deadline that accounts for the pod ready timeout plus some buffer
	if err := conn.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatalf("Failed to set deadline: %v", err)
	}

	// Try to write data - this will trigger the jump handler which will
	// attempt to create the pod and wait for it to become ready
	testData := []byte("This should fail due to pod not being ready!\n")
	if _, err := conn.Write(testData); err != nil {
		elapsed := time.Since(startTime)
		t.Logf("Write failed as expected after %v: %v", elapsed, err)
		verifyPodState(t, podName)
		return
	}

	// Try to read - should fail due to connection being closed after pod ready timeout
	response := make([]byte, len(testData))
	_, err = io.ReadFull(conn, response)
	elapsed := time.Since(startTime)

	if err != nil {
		// Expected: read failure due to pod creation timeout
		t.Logf("Read failed as expected after %v: %v", elapsed, err)
	} else {
		t.Errorf("Unexpectedly received data from unreachable pod: %q", string(response))
	}

	verifyPodState(t, podName)
}

// TestConfigHotReload tests that config file changes are automatically detected and applied
func TestConfigHotReload(t *testing.T) {
	t.Log("Testing config hot-reload: adding nginx2.localhost route dynamically")

	// Use nginx service for both routes (just different hostnames) to ensure backend works
	nginx := serviceConfig{Context: getTestContext(), Namespace: testNamespace, Service: "nginx", Port: 80}
	cfg := testConfig(map[string]serviceConfig{"nginx.localhost": nginx}, nil, nil)
	cfg.AutoReloadConfig = new(true)
	configPath := filepath.Join(t.TempDir(), "autotunnel.yaml")
	saveConfig(t, configPath, cfg)

	// Start autotunnel with hot-reload enabled
	cleanup := startOPF(t, configPath)
	defer cleanup()

	// Test 1: Request to initial route (nginx) should work
	t.Run("initial route works", func(t *testing.T) {
		if status, _ := get(t, "nginx.localhost"); status != http.StatusOK {
			t.Errorf("Expected 200, got %d", status)
		}
	})

	// Test 2: Request to non-existent route (nginx2) should fail with 502
	t.Run("new route not yet configured", func(t *testing.T) {
		if status, _ := get(t, "nginx2.localhost"); status != http.StatusBadGateway {
			t.Errorf("Expected 502 for unconfigured route, got %d", status)
		}
	})

	// Update config to add a new route (same nginx service, different hostname)
	cfg.HTTP.K8s.Routes["nginx2.localhost"] = nginx
	saveConfig(t, configPath, cfg)

	// Wait for hot-reload to detect the change (debounce is 500ms, plus some buffer)
	time.Sleep(2 * time.Second)

	// Test 3: Request to new route (nginx2) should now work after reload
	t.Run("new route works after reload", func(t *testing.T) {
		if status, _ := get(t, "nginx2.localhost"); status != http.StatusOK {
			t.Errorf("Expected 200 for new route after reload, got %d", status)
		}
	})

	// Test 4: Original route (nginx) should still work
	t.Run("original route still works after reload", func(t *testing.T) {
		if status, _ := get(t, "nginx.localhost"); status != http.StatusOK {
			t.Errorf("Expected 200 for original route after reload, got %d", status)
		}
	})
}

// verifyPodState checks and logs the state of the test pod
func verifyPodState(t *testing.T, podName string) {
	t.Helper()
	checkPodCmd := exec.Command("kubectl", "get", "pod", podName, "-n", testNamespace, "-o", "jsonpath={.status.phase}")
	output, checkErr := checkPodCmd.Output()
	if checkErr == nil {
		t.Logf("Pod exists in state: %s (will be cleaned up)", string(output))
	} else {
		t.Logf("Pod may not have been created or was already cleaned up")
	}
}
