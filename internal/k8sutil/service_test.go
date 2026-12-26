package k8sutil

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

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
