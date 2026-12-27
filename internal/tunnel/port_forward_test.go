package tunnel

import (
	"context"
	"strings"
	"testing"

	"github.com/atas/autotunnel/internal/config"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
)

func TestDiscoverTargetPod(t *testing.T) {
	clientset := fake.NewSimpleClientset(
		&corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "test-svc", Namespace: "test-ns"},
			Spec: corev1.ServiceSpec{
				Selector: map[string]string{"app": "test"},
				Ports: []corev1.ServicePort{
					{Name: "http", Port: 80, TargetPort: intstr.FromInt32(8080)},
					{Name: "https", Port: 443, TargetPort: intstr.FromString("https")},
				},
			},
		},
		&corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "empty-svc", Namespace: "test-ns"},
			Spec: corev1.ServiceSpec{
				Selector: map[string]string{"app": "none"},
				Ports:    []corev1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(8080)}},
			},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "test-ns", Labels: map[string]string{"app": "test"}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name:  "main",
				Ports: []corev1.ContainerPort{{Name: "https", ContainerPort: 8443}},
			}}},
			Status: corev1.PodStatus{
				Phase:      corev1.PodRunning,
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			},
		},
	)

	tests := []struct {
		name     string
		route    config.K8sRouteConfig
		wantPod  string
		wantPort int
		wantErr  string
	}{
		{name: "pod route", route: config.K8sRouteConfig{Pod: "my-pod", Port: 9090}, wantPod: "my-pod", wantPort: 9090},
		{name: "numeric target port", route: config.K8sRouteConfig{Service: "test-svc", Port: 80}, wantPod: "test-pod", wantPort: 8080},
		{name: "named target port", route: config.K8sRouteConfig{Service: "test-svc", Port: 443}, wantPod: "test-pod", wantPort: 8443},
		{name: "missing service", route: config.K8sRouteConfig{Service: "nonexistent-svc", Port: 80}, wantErr: "failed to get service"},
		{name: "service without pods", route: config.K8sRouteConfig{Service: "empty-svc", Port: 80}, wantErr: "no running pods"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.route.Namespace = "test-ns"
			tunnel := NewTunnel("test.localhost", tt.route, clientset, nil, false)

			pod, port, err := tunnel.discoverTargetPod(context.Background())
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("discoverTargetPod() error = %v, want one containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("discoverTargetPod() error = %v", err)
			}
			if pod != tt.wantPod || port != tt.wantPort {
				t.Errorf("discoverTargetPod() = %q, %d, want %q, %d", pod, port, tt.wantPod, tt.wantPort)
			}
		})
	}
}
