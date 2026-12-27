package k8sutil

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// FindReadyPod finds a ready pod of the given service.
// It returns an error if no pod is running. If none is ready, it falls back to a
// running one, which might still work. A pod being deleted usually stays running and
// ready for its grace period, so it comes after other ready pods, but before one that
// is not ready, such as its replacement while that starts.
func FindReadyPod(ctx context.Context, clientset kubernetes.Interface, svc *corev1.Service) (*corev1.Pod, error) {
	// FormatLabelSelector turns this into "<none>", which the API server can't parse, and an
	// empty selector would match every pod in the namespace.
	if len(svc.Spec.Selector) == 0 {
		return nil, fmt.Errorf("service %s has no selector, so it has no pods to forward to", svc.Name)
	}

	selector := metav1.FormatLabelSelector(&metav1.LabelSelector{
		MatchLabels: svc.Spec.Selector,
	})

	pods, err := clientset.CoreV1().Pods(svc.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: selector,
		FieldSelector: "status.phase=Running",
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list pods: %w", err)
	}

	if len(pods.Items) == 0 {
		return nil, fmt.Errorf("no running pods found for service %s", svc.Name)
	}

	best := &pods.Items[0]
	for i := range pods.Items {
		if pod := &pods.Items[i]; podRank(pod) > podRank(best) {
			best = pod
		}
	}
	return best, nil
}

// podRank orders running pods by how likely a tunnel to them works and lasts.
func podRank(pod *corev1.Pod) int {
	rank := 0
	if IsPodReady(pod) {
		rank += 2
	}
	if pod.DeletionTimestamp == nil {
		rank++
	}
	return rank
}

// IsPodReady reports whether the pod has the Ready condition.
func IsPodReady(pod *corev1.Pod) bool {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}
