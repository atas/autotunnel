package tunnelmgr

import (
	"testing"
)

func TestParseDynamicHostname(t *testing.T) {
	tests := []struct {
		name        string
		hostname    string
		dynamicHost string
		wantService string
		wantPod     string
		wantPort    int
		wantNS      string
		wantCtx     string
		wantOK      bool
	}{
		// Service tests
		{
			name:        "valid simple service",
			hostname:    "nginx-80.svc.default.ns.microk8s.cx.k8s.localhost",
			dynamicHost: "k8s.localhost",
			wantService: "nginx",
			wantPort:    80,
			wantNS:      "default",
			wantCtx:     "microk8s",
			wantOK:      true,
		},
		{
			name:        "valid service with hyphens",
			hostname:    "argocd-server-443.svc.argocd.ns.my-cluster.cx.k8s.localhost",
			dynamicHost: "k8s.localhost",
			wantService: "argocd-server",
			wantPort:    443,
			wantNS:      "argocd",
			wantCtx:     "my-cluster",
			wantOK:      true,
		},
		{
			name:        "valid complex service name",
			hostname:    "cert-manager-webhook-9402.svc.cert-manager.ns.prod-cluster.cx.k8s.localhost",
			dynamicHost: "k8s.localhost",
			wantService: "cert-manager-webhook",
			wantPort:    9402,
			wantNS:      "cert-manager",
			wantCtx:     "prod-cluster",
			wantOK:      true,
		},
		{
			name:        "valid service with port 3000",
			hostname:    "grafana-3000.svc.monitoring.ns.docker-desktop.cx.k8s.localhost",
			dynamicHost: "k8s.localhost",
			wantService: "grafana",
			wantPort:    3000,
			wantNS:      "monitoring",
			wantCtx:     "docker-desktop",
			wantOK:      true,
		},
		// Pod tests
		{
			name:        "valid simple pod",
			hostname:    "nginx-2fxac-80.pod.default.ns.microk8s.cx.k8s.localhost",
			dynamicHost: "k8s.localhost",
			wantPod:     "nginx-2fxac",
			wantPort:    80,
			wantNS:      "default",
			wantCtx:     "microk8s",
			wantOK:      true,
		},
		{
			name:        "valid pod with complex name",
			hostname:    "argocd-server-dc21sa-443.pod.argocd.ns.my-cluster.cx.k8s.localhost",
			dynamicHost: "k8s.localhost",
			wantPod:     "argocd-server-dc21sa",
			wantPort:    443,
			wantNS:      "argocd",
			wantCtx:     "my-cluster",
			wantOK:      true,
		},
		{
			name:        "valid pod in kube-system",
			hostname:    "coredns-abc123-8080.pod.kube-system.ns.microk8s.cx.k8s.localhost",
			dynamicHost: "k8s.localhost",
			wantPod:     "coredns-abc123",
			wantPort:    8080,
			wantNS:      "kube-system",
			wantCtx:     "microk8s",
			wantOK:      true,
		},
		// Invalid tests
		{
			name:        "invalid - missing port",
			hostname:    "nginx.svc.default.ns.microk8s.cx.k8s.localhost",
			dynamicHost: "k8s.localhost",
			wantOK:      false,
		},
		{
			name:        "invalid - wrong suffix",
			hostname:    "nginx-80.svc.default.ns.microk8s.cx.other.localhost",
			dynamicHost: "k8s.localhost",
			wantOK:      false,
		},
		{
			name:        "invalid - missing .ns. segment",
			hostname:    "nginx-80.svc.default.microk8s.cx.k8s.localhost",
			dynamicHost: "k8s.localhost",
			wantOK:      false,
		},
		{
			name:        "invalid - missing .svc. or .pod. segment",
			hostname:    "nginx-80.default.ns.microk8s.cx.k8s.localhost",
			dynamicHost: "k8s.localhost",
			wantOK:      false,
		},
		{
			name:        "invalid - missing .cx. segment",
			hostname:    "nginx-80.svc.default.ns.microk8s.k8s.localhost",
			dynamicHost: "k8s.localhost",
			wantOK:      false,
		},
		{
			name:        "invalid - non-numeric port",
			hostname:    "nginx-abc.svc.default.ns.microk8s.cx.k8s.localhost",
			dynamicHost: "k8s.localhost",
			wantOK:      false,
		},
		{
			name:        "invalid - port out of range",
			hostname:    "nginx-99999.svc.default.ns.microk8s.cx.k8s.localhost",
			dynamicHost: "k8s.localhost",
			wantOK:      false,
		},
		{
			name:        "invalid - empty dynamicHost",
			hostname:    "nginx-80.svc.default.ns.microk8s.cx.k8s.localhost",
			dynamicHost: "",
			wantOK:      false,
		},
		{
			name:        "invalid - empty hostname",
			hostname:    "",
			dynamicHost: "k8s.localhost",
			wantOK:      false,
		},
		{
			name:        "invalid - port zero",
			hostname:    "nginx-0.svc.default.ns.microk8s.cx.k8s.localhost",
			dynamicHost: "k8s.localhost",
			wantOK:      false,
		},
		{
			name:        "valid service - high port number",
			hostname:    "nginx-65535.svc.default.ns.microk8s.cx.k8s.localhost",
			dynamicHost: "k8s.localhost",
			wantService: "nginx",
			wantPort:    65535,
			wantNS:      "default",
			wantCtx:     "microk8s",
			wantOK:      true,
		},
		{
			name:        "valid service - namespace with hyphens",
			hostname:    "svc-8080.svc.kube-system.ns.ctx.cx.k8s.localhost",
			dynamicHost: "k8s.localhost",
			wantService: "svc",
			wantPort:    8080,
			wantNS:      "kube-system",
			wantCtx:     "ctx",
			wantOK:      true,
		},
		{
			name:        "invalid pod - missing port",
			hostname:    "nginx-2fxac.pod.default.ns.microk8s.cx.k8s.localhost",
			dynamicHost: "k8s.localhost",
			wantOK:      false,
		},
		// Port aliases of one target must not parse, or each opens its own tunnel
		{name: "invalid - port with leading zero", hostname: "nginx-080.svc.default.ns.microk8s.cx.k8s.localhost", dynamicHost: "k8s.localhost"},
		{name: "invalid - zero padded port", hostname: "nginx-0000000080.svc.default.ns.microk8s.cx.k8s.localhost", dynamicHost: "k8s.localhost"},
		{name: "invalid - port with plus sign", hostname: "nginx-+80.svc.default.ns.microk8s.cx.k8s.localhost", dynamicHost: "k8s.localhost"},
		// Names that Kubernetes could never have
		{name: "invalid - uppercase service", hostname: "NGINX-80.svc.default.ns.microk8s.cx.k8s.localhost", dynamicHost: "k8s.localhost"},
		{name: "invalid - service with punctuation", hostname: "a_b!-80.svc.default.ns.microk8s.cx.k8s.localhost", dynamicHost: "k8s.localhost"},
		{name: "invalid - service with newline", hostname: "a\nFAKE LOG LINE-80.svc.default.ns.microk8s.cx.k8s.localhost", dynamicHost: "k8s.localhost"},
		{name: "invalid - service with dot", hostname: "a.b-80.svc.default.ns.microk8s.cx.k8s.localhost", dynamicHost: "k8s.localhost"},
		{name: "invalid - service ending in hyphen", hostname: "nginx--80.svc.default.ns.microk8s.cx.k8s.localhost", dynamicHost: "k8s.localhost"},
		{name: "invalid - pod with underscore", hostname: "a_b-80.pod.default.ns.microk8s.cx.k8s.localhost", dynamicHost: "k8s.localhost"},
		{name: "invalid - uppercase namespace", hostname: "nginx-80.svc.Default.ns.microk8s.cx.k8s.localhost", dynamicHost: "k8s.localhost"},
		{name: "invalid - namespace with dot", hostname: "nginx-80.svc.a.b.ns.microk8s.cx.k8s.localhost", dynamicHost: "k8s.localhost"},
		{name: "invalid - context with newline", hostname: "nginx-80.svc.default.ns.a\nFAKE LOG LINE.cx.k8s.localhost", dynamicHost: "k8s.localhost"},
		{
			name:        "valid pod - dotted name is a DNS-1123 subdomain",
			hostname:    "web.a-80.pod.default.ns.microk8s.cx.k8s.localhost",
			dynamicHost: "k8s.localhost",
			wantPod:     "web.a",
			wantPort:    80,
			wantNS:      "default",
			wantCtx:     "microk8s",
			wantOK:      true,
		},
		{
			name:        "valid context - kubeconfig names need not be DNS names",
			hostname:    "nginx-80.svc.default.ns.gke_my-proj_zone_Prod.cx.k8s.localhost",
			dynamicHost: "k8s.localhost",
			wantService: "nginx",
			wantPort:    80,
			wantNS:      "default",
			wantCtx:     "gke_my-proj_zone_Prod",
			wantOK:      true,
		},
		{
			name:        "valid - dynamic_host with a capital, browsers send lowercase",
			hostname:    "nginx-80.svc.default.ns.microk8s.cx.k8s.localhost",
			dynamicHost: "K8s.localhost",
			wantService: "nginx",
			wantPort:    80,
			wantNS:      "default",
			wantCtx:     "microk8s",
			wantOK:      true,
		},
		{
			name:        "valid - capitals in the suffix, context kept as spelled",
			hostname:    "nginx-80.svc.default.ns.MicroK8s.CX.K8s.LOCALHOST",
			dynamicHost: "k8s.localhost",
			wantService: "nginx",
			wantPort:    80,
			wantNS:      "default",
			wantCtx:     "MicroK8s",
			wantOK:      true,
		},
		{name: "invalid - only the suffix", hostname: ".cx.k8s.localhost", dynamicHost: "k8s.localhost"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, ok := ParseDynamicHostname(tt.hostname, tt.dynamicHost)

			if ok != tt.wantOK {
				t.Errorf("ParseDynamicHostname() ok = %v, want %v", ok, tt.wantOK)
				return
			}

			if !tt.wantOK {
				if cfg != nil {
					t.Errorf("ParseDynamicHostname() returned non-nil config for invalid input")
				}
				return
			}

			if cfg.Service != tt.wantService {
				t.Errorf("Service = %q, want %q", cfg.Service, tt.wantService)
			}
			if cfg.Pod != tt.wantPod {
				t.Errorf("Pod = %q, want %q", cfg.Pod, tt.wantPod)
			}
			if cfg.Port != tt.wantPort {
				t.Errorf("Port = %d, want %d", cfg.Port, tt.wantPort)
			}
			if cfg.Namespace != tt.wantNS {
				t.Errorf("Namespace = %q, want %q", cfg.Namespace, tt.wantNS)
			}
			if cfg.Context != tt.wantCtx {
				t.Errorf("Context = %q, want %q", cfg.Context, tt.wantCtx)
			}
			if cfg.Scheme != "http" {
				t.Errorf("Scheme = %q, want http", cfg.Scheme)
			}
		})
	}
}
