package k8sutil

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func TestResolveServicePort_SkipsOtherProtocols(t *testing.T) {
	for _, protocol := range []corev1.Protocol{corev1.ProtocolTCP, ""} { // empty means TCP
		svc := &corev1.Service{Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{
			{Port: 443, Protocol: corev1.ProtocolUDP, TargetPort: intstr.FromInt32(8444)},
			{Port: 443, Protocol: protocol, TargetPort: intstr.FromInt32(8443)},
		}}}
		if port, name := ResolveServicePort(svc, 443); port != 8443 || name != "" {
			t.Errorf("protocol %q: ResolveServicePort() = %d, %q, want 8443", protocol, port, name)
		}
	}
}

func TestResolveNamedPort_Found(t *testing.T) {
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "main",
					Ports: []corev1.ContainerPort{
						{Name: "http", ContainerPort: 8080},
						{Name: "metrics", ContainerPort: 9090},
					},
				},
			},
		},
	}

	port, err := ResolveNamedPort(pod, "http")
	if err != nil {
		t.Fatalf("ResolveNamedPort() error = %v", err)
	}
	if port != 8080 {
		t.Errorf("ResolveNamedPort() = %d, want 8080", port)
	}
}

func TestResolveNamedPort_NotFound(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pod"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "main",
					Ports: []corev1.ContainerPort{
						{Name: "http", ContainerPort: 8080},
					},
				},
			},
		},
	}

	_, err := ResolveNamedPort(pod, "nonexistent")
	if err == nil {
		t.Fatal("ResolveNamedPort() expected error, got nil")
	}
}

func TestResolveNamedPort_MultipleContainers(t *testing.T) {
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "sidecar",
					Ports: []corev1.ContainerPort{
						{Name: "proxy", ContainerPort: 15000},
					},
				},
				{
					Name: "main",
					Ports: []corev1.ContainerPort{
						{Name: "http", ContainerPort: 8080},
					},
				},
			},
		},
	}

	// Should find port in second container
	port, err := ResolveNamedPort(pod, "http")
	if err != nil {
		t.Fatalf("ResolveNamedPort() error = %v", err)
	}
	if port != 8080 {
		t.Errorf("ResolveNamedPort() = %d, want 8080", port)
	}

	// Should find port in first container
	port, err = ResolveNamedPort(pod, "proxy")
	if err != nil {
		t.Fatalf("ResolveNamedPort() error = %v", err)
	}
	if port != 15000 {
		t.Errorf("ResolveNamedPort() = %d, want 15000", port)
	}
}

func TestResolveNamedPort_InitContainers(t *testing.T) {
	ports := func(name string, port int32) []corev1.ContainerPort {
		return []corev1.ContainerPort{{Name: name, ContainerPort: port}}
	}
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{
				{Name: "setup", Ports: ports("setup", 7000)},
				{Name: "setup-once", Ports: ports("once", 7001), RestartPolicy: new(corev1.ContainerRestartPolicyNever)},
				{Name: "auth", Ports: ports("proxy", 4180), RestartPolicy: new(corev1.ContainerRestartPolicyAlways)},
			},
			Containers: []corev1.Container{{Name: "main", Ports: ports("http", 8080)}},
		},
	}

	port, err := ResolveNamedPort(pod, "proxy")
	if err != nil || port != 4180 {
		t.Errorf("native sidecar: ResolveNamedPort() = %d, %v, want 4180", port, err)
	}
	for _, name := range []string{"setup", "once"} {
		if port, err := ResolveNamedPort(pod, name); err == nil {
			t.Errorf("ordinary init container: ResolveNamedPort(%q) = %d, want an error", name, port)
		}
	}
}

func TestResolveNamedPort_EmptyContainers(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "empty-pod"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{},
		},
	}

	_, err := ResolveNamedPort(pod, "http")
	if err == nil {
		t.Fatal("ResolveNamedPort() expected error for empty containers")
	}
}
