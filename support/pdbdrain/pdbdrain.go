// Package pdbdrain identifies explicit PodDisruptionBudget settings that can
// prevent eviction of a healthy Pod during node drain.
package pdbdrain

import (
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
)

// isPercentValue reports whether v is a percentage string whose numeric value
// equals target. Kubernetes admits leading-zero forms such as "00%" and
// "0100%", so the value is compared numerically rather than by exact string.
func isPercentValue(v *intstr.IntOrString, target int) bool {
	if v == nil || v.Type != intstr.String || !strings.HasSuffix(v.StrVal, "%") {
		return false
	}
	n, err := strconv.Atoi(strings.TrimSuffix(v.StrVal, "%"))
	return err == nil && n == target
}

// DefaultPlatformNamespacePrefixes are the OpenShift-core namespaces excluded by default.
// Managed deployments may extend this (e.g. "redhat-", "open-cluster-management") via config.
var DefaultPlatformNamespacePrefixes = []string{"openshift-", "kube-"}

// PlatformNamespacePrefixes returns the built-in prefixes plus configured
// additions. Empty entries are ignored so a trailing comma cannot match every
// namespace.
func PlatformNamespacePrefixes(additional string) []string {
	prefixes := append([]string(nil), DefaultPlatformNamespacePrefixes...)
	for _, raw := range strings.Split(additional, ",") {
		prefix := strings.TrimSpace(raw)
		if prefix == "" {
			continue
		}
		found := false
		for _, existing := range prefixes {
			if existing == prefix {
				found = true
				break
			}
		}
		if !found {
			prefixes = append(prefixes, prefix)
		}
	}
	return prefixes
}

// BudgetState describes the outcome of checking a PodDisruptionBudget for an
// explicit structural blocker.
type BudgetState string

const (
	BudgetNotBlocking BudgetState = "NotBlocking"
	BudgetBlocking    BudgetState = "Blocking"
	BudgetUnknown     BudgetState = "Unknown"
)

// ClassifyPodDisruptionBudget checks explicit zero-disruption settings. Integer
// minAvailable is out of scope because the disruption controller counts existing
// Pods for that setting, which can be fewer than the desired replicas.
func ClassifyPodDisruptionBudget(budget *policyv1.PodDisruptionBudget) BudgetState {
	maxUnavailable := budget.Spec.MaxUnavailable
	minAvailable := budget.Spec.MinAvailable
	requiresAllPods := isPercentValue(minAvailable, 100)
	allowsNoUnavailablePods := maxUnavailable != nil &&
		((maxUnavailable.Type == intstr.Int && maxUnavailable.IntVal == 0) || isPercentValue(maxUnavailable, 0))
	if !requiresAllPods && !allowsNoUnavailablePods {
		return BudgetNotBlocking
	}

	status := budget.Status
	if budget.Generation < 1 || status.ObservedGeneration != budget.Generation {
		return BudgetUnknown
	}
	condition := meta.FindStatusCondition(status.Conditions, policyv1.DisruptionAllowedCondition)
	if condition != nil && condition.Reason == policyv1.SyncFailedReason {
		return BudgetUnknown
	}
	if status.ExpectedPods < 0 || status.DesiredHealthy != status.ExpectedPods || status.DisruptionsAllowed < 0 {
		return BudgetUnknown
	}
	if status.ExpectedPods == 0 || status.DisruptionsAllowed > 0 {
		return BudgetNotBlocking
	}
	return BudgetBlocking
}

// IsPlatformNamespace reports whether ns is a platform/managed namespace (by prefix or exact
// match) and therefore out of scope for a customer drain-readiness check.
func IsPlatformNamespace(ns string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(ns, p) {
			return true
		}
	}
	return ns == "openshift" || ns == "kube-system"
}

// IsBlockingPod reports whether a selector-matched Pod is a healthy eviction
// candidate under a budget already classified as blocking. Unready Pods are
// out of scope because their eviction depends on the budget's health policy.
func IsBlockingPod(budget *policyv1.PodDisruptionBudget, pod *corev1.Pod) bool {
	if pod.Spec.NodeName == "" || pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil {
		return false
	}
	if _, ok := budget.Status.DisruptedPods[pod.Name]; ok {
		return false
	}
	if _, ok := pod.Annotations[corev1.MirrorPodAnnotationKey]; ok {
		return false
	}
	switch pod.Labels[capiv1.PodDrainLabel] {
	case "skip", "wait-completed":
		return false
	}
	if owner := metav1.GetControllerOfNoCopy(pod); owner != nil && owner.Kind == "DaemonSet" {
		return false
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}
