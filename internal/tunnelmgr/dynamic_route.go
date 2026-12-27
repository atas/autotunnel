package tunnelmgr

import (
	"strconv"
	"strings"

	"github.com/atas/autotunnel/internal/config"
	"k8s.io/apimachinery/pkg/util/validation"
)

// ParseDynamicHostname extracts k8s routing info from specially formatted hostnames.
// Format: {name}-{port}.{svc|pod}.{namespace}.ns.{context}.cx.{suffix}
// e.g. argocd-server-443.svc.argocd.ns.microk8s.cx.k8s.localhost
//
// The scheme is always http. It says how to proxy an HTTP request, which TLS passthrough
// does not do, and both share the tunnel, so it can't depend on which came first.
func ParseDynamicHostname(hostname, dynamicHost string) (*config.K8sRouteConfig, bool) {
	if dynamicHost == "" {
		return nil, false
	}

	// Build expected suffix: ".cx.k8s.localhost", in any case like every hostname
	suffix := ".cx." + dynamicHost
	n := len(hostname) - len(suffix)
	if n <= 0 || !strings.EqualFold(hostname[n:], suffix) {
		return nil, false
	}

	// Strip suffix → "argocd-server-443.svc.argocd.ns.my-cluster"
	core := hostname[:n]

	// Find ".ns." to extract context (everything after .ns.)
	nsIdx := strings.LastIndex(core, ".ns.")
	if nsIdx == -1 {
		return nil, false
	}
	context := core[nsIdx+4:] // Skip ".ns."
	core = core[:nsIdx]       // "argocd-server-443.svc.argocd"

	// Try to find ".svc." or ".pod." marker
	var namespace, targetPort string
	var isService bool

	if svcIdx := strings.LastIndex(core, ".svc."); svcIdx != -1 {
		namespace = core[svcIdx+5:] // Skip ".svc."
		targetPort = core[:svcIdx]  // "argocd-server-443"
		isService = true
	} else if podIdx := strings.LastIndex(core, ".pod."); podIdx != -1 {
		namespace = core[podIdx+5:] // Skip ".pod."
		targetPort = core[:podIdx]  // "nginx-2fxac-80"
		isService = false
	} else {
		return nil, false
	}

	// Validate extracted parts are not empty
	if context == "" || namespace == "" || targetPort == "" {
		return nil, false
	}

	// Split target-port by last "-" to get name and port
	lastDash := strings.LastIndex(targetPort, "-")
	if lastDash == -1 {
		return nil, false
	}

	name := targetPort[:lastDash]
	portStr := targetPort[lastDash+1:]

	if name == "" || portStr == "" {
		return nil, false
	}

	// Tunnels are keyed by hostname, so "080" or "+80" would each open another
	// tunnel to the same target. Only the canonical spelling of a port parses.
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 || strconv.Itoa(port) != portStr {
		return nil, false
	}

	// Pod names may be DNS subdomains; services and namespaces are labels.
	validName := validation.IsDNS1123Subdomain
	if isService {
		validName = validation.IsDNS1123Label
	}
	if len(validName(name)) > 0 || len(validation.IsDNS1123Label(namespace)) > 0 {
		return nil, false
	}

	// Context names come from kubeconfig and need not be DNS names (gke_proj_zone_cluster),
	// but no real one needs control characters.
	if strings.ContainsFunc(context, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return nil, false
	}

	cfg := &config.K8sRouteConfig{
		Context:   context,
		Namespace: namespace,
		Port:      port,
		Scheme:    "http",
	}

	if isService {
		cfg.Service = name
	} else {
		cfg.Pod = name
	}

	return cfg, true
}
