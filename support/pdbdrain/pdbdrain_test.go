package pdbdrain

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
)

func zeroDisruptionBudget() *policyv1.PodDisruptionBudget {
	return &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Generation: 2},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MaxUnavailable: ptr.To(intstr.FromInt32(0)),
		},
		Status: policyv1.PodDisruptionBudgetStatus{
			ObservedGeneration: 2,
			ExpectedPods:       3,
			DesiredHealthy:     3,
			CurrentHealthy:     3,
		},
	}
}

func TestClassifyPodDisruptionBudget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*policyv1.PodDisruptionBudget)
		want   BudgetState
	}{
		{
			name: "When maxUnavailable is zero and no evictions are allowed, it should report a structural blocker",
			want: BudgetBlocking,
		},
		{
			name: "When maxUnavailable is zero percent, it should report a structural blocker",
			mutate: func(budget *policyv1.PodDisruptionBudget) {
				budget.Spec.MaxUnavailable = ptr.To(intstr.FromString("0%"))
			},
			want: BudgetBlocking,
		},
		{
			name: "When minAvailable is one hundred percent, it should report a structural blocker",
			mutate: func(budget *policyv1.PodDisruptionBudget) {
				budget.Spec.MaxUnavailable = nil
				budget.Spec.MinAvailable = ptr.To(intstr.FromString("100%"))
			},
			want: BudgetBlocking,
		},
		{
			name: "When minAvailable is one hundred percent with leading zeros, it should report a structural blocker",
			mutate: func(budget *policyv1.PodDisruptionBudget) {
				budget.Spec.MaxUnavailable = nil
				budget.Spec.MinAvailable = ptr.To(intstr.FromString("0100%"))
			},
			want: BudgetBlocking,
		},
		{
			name: "When maxUnavailable is zero percent with leading zeros, it should report a structural blocker",
			mutate: func(budget *policyv1.PodDisruptionBudget) {
				budget.Spec.MaxUnavailable = ptr.To(intstr.FromString("00%"))
			},
			want: BudgetBlocking,
		},
		{
			name: "When integer minAvailable equals the observed Pod count, it should exclude a possible temporary shortage",
			mutate: func(budget *policyv1.PodDisruptionBudget) {
				budget.Spec.MaxUnavailable = nil
				budget.Spec.MinAvailable = ptr.To(intstr.FromInt32(1))
				budget.Status.ExpectedPods = 1
				budget.Status.DesiredHealthy = 1
				budget.Status.CurrentHealthy = 1
			},
			want: BudgetNotBlocking,
		},
		{
			name: "When a budget allows an unavailable Pod but has zero disruptions available, it should exclude a possible temporary shortage",
			mutate: func(budget *policyv1.PodDisruptionBudget) {
				budget.Spec.MaxUnavailable = ptr.To(intstr.FromInt32(1))
				budget.Status.DesiredHealthy = 2
				budget.Status.CurrentHealthy = 2
			},
			want: BudgetNotBlocking,
		},
		{
			name: "When the budget allows an eviction during surge, it should report no current blocker",
			mutate: func(budget *policyv1.PodDisruptionBudget) {
				budget.Status.CurrentHealthy = 4
				budget.Status.DisruptionsAllowed = 1
			},
			want: BudgetNotBlocking,
		},
		{
			name: "When there are no expected Pods, it should report no blocker",
			mutate: func(budget *policyv1.PodDisruptionBudget) {
				budget.Status.ExpectedPods = 0
				budget.Status.DesiredHealthy = 0
				budget.Status.CurrentHealthy = 0
			},
			want: BudgetNotBlocking,
		},
		{
			name: "When an explicit zero-disruption budget has not observed the current generation, it should report unknown",
			mutate: func(budget *policyv1.PodDisruptionBudget) {
				budget.Status.ObservedGeneration--
			},
			want: BudgetUnknown,
		},
		{
			name: "When the budget controller reports a synchronization failure, it should report unknown despite earlier counts",
			mutate: func(budget *policyv1.PodDisruptionBudget) {
				budget.Status.Conditions = []metav1.Condition{{
					Type:   policyv1.DisruptionAllowedCondition,
					Status: metav1.ConditionFalse,
					Reason: policyv1.SyncFailedReason,
				}}
			},
			want: BudgetUnknown,
		},
		{
			name: "When the observed healthy target disagrees with the explicit specification, it should report unknown",
			mutate: func(budget *policyv1.PodDisruptionBudget) {
				budget.Status.DesiredHealthy--
			},
			want: BudgetUnknown,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			budget := zeroDisruptionBudget()
			if tc.mutate != nil {
				tc.mutate(budget)
			}
			if got := ClassifyPodDisruptionBudget(budget); got != tc.want {
				t.Fatalf("classification = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestIsPlatformNamespace(t *testing.T) {
	prefixes := []string{"openshift-", "kube-", "redhat-"}
	cases := []struct {
		name      string
		namespace string
		want      bool
	}{
		{name: "When a namespace has the OpenShift prefix, it should be classified as platform", namespace: "openshift-monitoring", want: true},
		{name: "When a namespace has the Kubernetes prefix, it should be classified as platform", namespace: "kube-system", want: true},
		{name: "When a namespace has a configured prefix, it should be classified as platform", namespace: "redhat-ods", want: true},
		{name: "When the namespace is openshift, it should be classified as platform", namespace: "openshift", want: true},
		{name: "When the namespace is default, it should be classified as customer", namespace: "default"},
		{name: "When the namespace is a customer app, it should be classified as customer", namespace: "my-app"},
		{name: "When the namespace is a customer team, it should be classified as customer", namespace: "team-payments"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsPlatformNamespace(tc.namespace, prefixes); got != tc.want {
				t.Errorf("namespace %q: got %v want %v", tc.namespace, got, tc.want)
			}
		})
	}
}

func TestPlatformNamespacePrefixes(t *testing.T) {
	for _, tc := range []struct {
		name       string
		additional string
		want       []string
	}{
		{
			name: "When no prefixes are configured, it should retain the built-in prefixes",
			want: []string{"openshift-", "kube-"},
		},
		{
			name:       "When managed prefixes are configured, it should add them to the built-in prefixes",
			additional: " redhat-, open-cluster-management ",
			want:       []string{"openshift-", "kube-", "redhat-", "open-cluster-management"},
		},
		{
			name:       "When prefixes repeat or contain empty entries, it should ignore duplicates and empty entries",
			additional: ",redhat-,,openshift-,redhat-,",
			want:       []string{"openshift-", "kube-", "redhat-"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := PlatformNamespacePrefixes(tc.additional)
			if len(got) != len(tc.want) {
				t.Fatalf("prefixes = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("prefixes = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestIsBlockingPod(t *testing.T) {
	for _, tc := range []struct {
		name         string
		mutatePod    func(*corev1.Pod)
		mutateBudget func(*policyv1.PodDisruptionBudget)
		want         bool
	}{
		{
			name: "When a Ready running Pod is scheduled on a worker, it should be subject to its budget",
			want: true,
		},
		{
			name: "When an AlwaysAllow budget covers a Ready Pod, it should still be subject to its budget",
			mutateBudget: func(budget *policyv1.PodDisruptionBudget) {
				budget.Spec.UnhealthyPodEvictionPolicy = ptr.To(policyv1.AlwaysAllow)
			},
			want: true,
		},
		{
			name: "When a Pod is unready, it should be outside the supported check",
			mutatePod: func(pod *corev1.Pod) {
				pod.Status.Conditions[0].Status = corev1.ConditionFalse
			},
		},
		{
			name: "When a Pod has no readiness condition, it should be outside the supported check",
			mutatePod: func(pod *corev1.Pod) {
				pod.Status.Conditions = nil
			},
		},
		{
			name: "When a Pod is unscheduled, it should be outside the supported check",
			mutatePod: func(pod *corev1.Pod) {
				pod.Spec.NodeName = ""
			},
		},
		{
			name: "When a Pod is pending, it should be outside the supported check",
			mutatePod: func(pod *corev1.Pod) {
				pod.Status.Phase = corev1.PodPending
			},
		},
		{
			name: "When a Pod already succeeded, it should be outside the supported check",
			mutatePod: func(pod *corev1.Pod) {
				pod.Status.Phase = corev1.PodSucceeded
			},
		},
		{
			name: "When a Pod is terminating, it should be outside the supported check",
			mutatePod: func(pod *corev1.Pod) {
				pod.DeletionTimestamp = ptr.To(metav1.Now())
			},
		},
		{
			name: "When the budget already allowed disruption of a Pod, it should be outside the supported check",
			mutateBudget: func(budget *policyv1.PodDisruptionBudget) {
				budget.Status.DisruptedPods = map[string]metav1.Time{"web-abc": metav1.Now()}
			},
		},
		{
			name: "When a Pod is a mirror Pod, it should be outside the supported check",
			mutatePod: func(pod *corev1.Pod) {
				pod.Annotations = map[string]string{corev1.MirrorPodAnnotationKey: "static"}
			},
		},
		{
			name: "When a DaemonSet controls the Pod, it should be outside the supported check",
			mutatePod: func(pod *corev1.Pod) {
				pod.OwnerReferences = []metav1.OwnerReference{{Kind: "DaemonSet", Controller: ptr.To(true)}}
			},
		},
		{
			name: "When the Cluster API drain label says skip, it should be outside the supported check",
			mutatePod: func(pod *corev1.Pod) {
				pod.Labels = map[string]string{capiv1.PodDrainLabel: "skip"}
			},
		},
		{
			name: "When the Cluster API drain label says wait for completion, it should be outside the supported check",
			mutatePod: func(pod *corev1.Pod) {
				pod.Labels = map[string]string{capiv1.PodDrainLabel: "wait-completed"}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			budget := zeroDisruptionBudget()
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "web-abc",
					OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Controller: ptr.To(true)}},
				},
				Spec: corev1.PodSpec{NodeName: "worker-0"},
				Status: corev1.PodStatus{
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			}
			if tc.mutatePod != nil {
				tc.mutatePod(pod)
			}
			if tc.mutateBudget != nil {
				tc.mutateBudget(budget)
			}
			if got := IsBlockingPod(budget, pod); got != tc.want {
				t.Fatalf("IsBlockingPod() = %v, want %v", got, tc.want)
			}
		})
	}
}
