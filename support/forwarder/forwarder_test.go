package forwarder

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestGetRunningKubeAPIServerPod(t *testing.T) {
	const cpNamespace = "clusters-example"

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add corev1 to scheme: %v", err)
	}

	kasLabels := map[string]string{
		"app":                              "kube-apiserver",
		hyperv1.ControlPlaneComponentLabel: "kube-apiserver",
	}
	type podOption func(*corev1.Pod)
	ready := func(pod *corev1.Pod) {
		pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue})
	}
	notReady := func(pod *corev1.Pod) {
		pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionFalse})
	}
	terminating := func(pod *corev1.Pod) {
		// The fake client only accepts objects with a deletion timestamp when they also carry a finalizer.
		deletionTime := metav1.NewTime(time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC))
		pod.DeletionTimestamp = &deletionTime
		pod.Finalizers = []string{"hypershift.openshift.io/test-finalizer"}
	}
	newPod := func(name string, phase corev1.PodPhase, opts ...podOption) *corev1.Pod {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: cpNamespace,
				Labels:    kasLabels,
			},
			Status: corev1.PodStatus{Phase: phase},
		}
		for _, opt := range opts {
			opt(pod)
		}
		return pod
	}

	listErr := errors.New("the server is currently unable to handle the request")

	tests := []struct {
		name string
		// pods are returned by List in exactly this order.
		pods        []*corev1.Pod
		listErr     error
		wantPod     string
		errContains string
		wantErrIs   error
	}{
		{
			name:    "When a single running and ready kube-apiserver pod exists, it should return that pod",
			pods:    []*corev1.Pod{newPod("kube-apiserver-7d9f8b6c5d-abcde", corev1.PodRunning, ready)},
			wantPod: "kube-apiserver-7d9f8b6c5d-abcde",
		},
		{
			name: "When several running and ready kube-apiserver pods exist, it should return the first one in list order",
			pods: []*corev1.Pod{
				newPod("kube-apiserver-7d9f8b6c5d-zzzzz", corev1.PodRunning, ready),
				newPod("kube-apiserver-7d9f8b6c5d-aaaaa", corev1.PodRunning, ready),
			},
			wantPod: "kube-apiserver-7d9f8b6c5d-zzzzz",
		},
		{
			name: "When a terminating running and ready pod is listed before a ready pod, it should return the non-terminating ready pod",
			pods: []*corev1.Pod{
				newPod("kube-apiserver-7d9f8b6c5d-old01", corev1.PodRunning, ready, terminating),
				newPod("kube-apiserver-5c4b3a2f1e-new01", corev1.PodRunning, ready),
			},
			wantPod: "kube-apiserver-5c4b3a2f1e-new01",
		},
		{
			name: "When a running but not ready pod is listed before a ready pod, it should return the ready pod",
			pods: []*corev1.Pod{
				newPod("kube-apiserver-5c4b3a2f1e-new01", corev1.PodRunning, notReady),
				newPod("kube-apiserver-7d9f8b6c5d-old01", corev1.PodRunning, ready),
			},
			wantPod: "kube-apiserver-7d9f8b6c5d-old01",
		},
		{
			name: "When a ready pod is listed before a running but not ready pod, it should return the ready pod",
			pods: []*corev1.Pod{
				newPod("kube-apiserver-7d9f8b6c5d-old01", corev1.PodRunning, ready),
				newPod("kube-apiserver-5c4b3a2f1e-new01", corev1.PodRunning, notReady),
			},
			wantPod: "kube-apiserver-7d9f8b6c5d-old01",
		},
		{
			name: "When no eligible pod is ready, it should return the first non-terminating running pod",
			pods: []*corev1.Pod{
				newPod("kube-apiserver-7d9f8b6c5d-old01", corev1.PodRunning, ready, terminating),
				newPod("kube-apiserver-5c4b3a2f1e-new01", corev1.PodRunning, notReady),
				newPod("kube-apiserver-5c4b3a2f1e-new02", corev1.PodRunning),
			},
			wantPod: "kube-apiserver-5c4b3a2f1e-new01",
		},
		{
			name: "When only pending or failed pods report ready, it should return the no running pod error",
			pods: []*corev1.Pod{
				newPod("kube-apiserver-5c4b3a2f1e-new01", corev1.PodPending, ready),
				newPod("kube-apiserver-7d9f8b6c5d-old01", corev1.PodFailed, ready),
			},
			errContains: "did not find running kube-apiserver pod",
		},
		{
			name: "When the only running pods are terminating, it should return the no running pod error",
			pods: []*corev1.Pod{
				newPod("kube-apiserver-7d9f8b6c5d-old01", corev1.PodRunning, ready, terminating),
				newPod("kube-apiserver-7d9f8b6c5d-old02", corev1.PodRunning, notReady, terminating),
			},
			errContains: "did not find running kube-apiserver pod",
		},
		{
			name: "When no kube-apiserver pods exist in the control plane namespace, it should return the no running pod error",
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "other-pod", Namespace: cpNamespace},
					Status:     corev1.PodStatus{Phase: corev1.PodRunning},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "kube-apiserver-7d9f8b6c5d-abcde", Namespace: "clusters-other", Labels: kasLabels},
					Status:     corev1.PodStatus{Phase: corev1.PodRunning},
				},
			},
			errContains: "did not find running kube-apiserver pod",
		},
		{
			name:        "When listing pods fails, it should return the wrapped list error",
			listErr:     listErr,
			errContains: "failed to list kube-apiserver pods in control plane namespace",
			wantErrIs:   listErr,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := make([]client.Object, 0, len(tt.pods))
			for _, pod := range tt.pods {
				objects = append(objects, pod)
			}
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if tt.listErr != nil {
							return tt.listErr
						}
						if err := c.List(ctx, list, opts...); err != nil {
							return err
						}
						// The fake client sorts by name; restore the order declared by the test case.
						podList := list.(*corev1.PodList)
						slices.SortStableFunc(podList.Items, func(a, b corev1.Pod) int {
							return declaredIndex(tt.pods, a.Name) - declaredIndex(tt.pods, b.Name)
						})
						return nil
					},
				}).
				Build()

			got, err := GetRunningKubeAPIServerPod(t.Context(), fakeClient, cpNamespace)

			if tt.errContains != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got pod %v", tt.errContains, got)
				}
				if !strings.Contains(err.Error(), tt.errContains) {
					t.Errorf("expected error containing %q, got %v", tt.errContains, err)
				}
				if tt.wantErrIs != nil && !errors.Is(err, tt.wantErrIs) {
					t.Errorf("expected error to wrap %v, got %v", tt.wantErrIs, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got == nil {
				t.Fatal("expected pod but got nil")
			}
			if got.Name != tt.wantPod {
				t.Errorf("expected pod %q, got %q", tt.wantPod, got.Name)
			}
			if got.Namespace != cpNamespace {
				t.Errorf("expected pod namespace %q, got %q", cpNamespace, got.Namespace)
			}
		})
	}
}

// declaredIndex returns the position of the named pod in the declared list order.
func declaredIndex(pods []*corev1.Pod, name string) int {
	return slices.IndexFunc(pods, func(pod *corev1.Pod) bool { return pod.Name == name })
}
