package k8sutil

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

const ready, notReady = corev1.ConditionTrue, corev1.ConditionFalse

// pod returns a running pod that testService(app=test) selects.
func pod(name string, ready corev1.ConditionStatus, terminating bool) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test-ns", Labels: map[string]string{"app": "test"}},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: ready}},
		},
	}
	if terminating {
		p.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	}
	return p
}

func testService(selector map[string]string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "test-svc", Namespace: "test-ns"},
		Spec:       corev1.ServiceSpec{Selector: selector},
	}
}

func TestFindReadyPod_PrefersReadyPod(t *testing.T) {
	fakeClient := fake.NewSimpleClientset(pod("pod-not-ready", notReady, false), pod("pod-ready", ready, false))

	got, err := FindReadyPod(context.Background(), fakeClient, testService(map[string]string{"app": "test"}))
	if err != nil {
		t.Fatalf("FindReadyPod() error = %v", err)
	}
	if got.Name != "pod-ready" {
		t.Errorf("FindReadyPod() selected %q, want %q", got.Name, "pod-ready")
	}
}

func TestFindReadyPod_FallsBackToRunning(t *testing.T) {
	fakeClient := fake.NewSimpleClientset(pod("pod-running", notReady, false))

	got, err := FindReadyPod(context.Background(), fakeClient, testService(map[string]string{"app": "test"}))
	if err != nil {
		t.Fatalf("FindReadyPod() error = %v", err)
	}
	if got.Name != "pod-running" {
		t.Errorf("FindReadyPod() selected %q, want %q", got.Name, "pod-running")
	}
}

func TestFindReadyPod_NoMatchingPods(t *testing.T) {
	otherLabels := pod("other-labels", ready, false)
	otherLabels.Labels = map[string]string{"app": "other"}
	otherNamespace := pod("other-ns", ready, false)
	otherNamespace.Namespace = "other-ns"
	fakeClient := fake.NewSimpleClientset(otherLabels, otherNamespace)

	_, err := FindReadyPod(context.Background(), fakeClient, testService(map[string]string{"app": "test"}))
	if err == nil || !strings.Contains(err.Error(), "no running pods found for service test-svc") {
		t.Errorf("FindReadyPod() error = %v, want one saying the service has no running pods", err)
	}
}

func TestFindReadyPod_MultipleLabels(t *testing.T) {
	oneLabel := pod("a-one-label", ready, false)
	allLabels := pod("b-all-labels", ready, false)
	allLabels.Labels = map[string]string{"app": "test", "version": "v1", "tier": "backend"}
	fakeClient := fake.NewSimpleClientset(oneLabel, allLabels)

	got, err := FindReadyPod(context.Background(), fakeClient, testService(map[string]string{"app": "test", "version": "v1"}))
	if err != nil {
		t.Fatalf("FindReadyPod() error = %v", err)
	}
	if got.Name != "b-all-labels" {
		t.Errorf("FindReadyPod() selected %q, want %q", got.Name, "b-all-labels")
	}
}

// A pod being deleted stays running and ready for its grace period.
func TestFindReadyPod_TerminatingPods(t *testing.T) {
	// The fake clientset lists pods by name
	tests := []struct {
		name string
		pods []*corev1.Pod
		want string
	}{
		{"ready pod wins", []*corev1.Pod{pod("a", ready, true), pod("b", notReady, false), pod("c", ready, false)}, "c"},
		{"ready beats a replacement that is still starting", []*corev1.Pod{pod("a", notReady, false), pod("b", ready, true)}, "b"},
		{"none ready, running pod wins", []*corev1.Pod{pod("a", notReady, true), pod("b", notReady, false)}, "b"},
		{"only terminating", []*corev1.Pod{pod("a", notReady, true), pod("b", ready, true)}, "b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := fake.NewSimpleClientset()
			for _, p := range tt.pods {
				if err := fakeClient.Tracker().Add(p); err != nil {
					t.Fatal(err)
				}
			}
			got, err := FindReadyPod(context.Background(), fakeClient, testService(map[string]string{"app": "test"}))
			if err != nil {
				t.Fatalf("FindReadyPod() error = %v", err)
			}
			if got.Name != tt.want {
				t.Errorf("FindReadyPod() selected %q, want %q", got.Name, tt.want)
			}
		})
	}
}

func TestFindReadyPod_NoSelector(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()

	_, err := FindReadyPod(context.Background(), fakeClient, testService(nil))
	if err == nil || !strings.Contains(err.Error(), "service test-svc has no selector") {
		t.Errorf("FindReadyPod() error = %v, want one saying the service has no selector", err)
	}
	if n := len(fakeClient.Actions()); n != 0 {
		t.Errorf("FindReadyPod() made %d API calls, want none", n)
	}
}
