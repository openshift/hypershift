package crdcompatibility

import (
	"context"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// hostedCheckerFencePassed uses live API reads. A replacement Pod can be stuck
// in bootstrap: its creation (following Recreate), not readiness, is the fence.
func hostedCheckerFencePassed(ctx context.Context, reader client.Reader, deployment *appsv1.Deployment) (bool, error) {
	if deployment.Spec.Template.Annotations[hostedCheckerPayloadAnnotation] != "true" || !deployment.DeletionTimestamp.IsZero() {
		return false, nil
	}
	selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
	if err != nil {
		return false, err
	}
	options := []client.ListOption{client.InNamespace(deployment.Namespace), client.MatchingLabelsSelector{Selector: selector}}
	sets := &appsv1.ReplicaSetList{}
	if err := reader.List(ctx, sets, options...); err != nil {
		return false, err
	}
	filtered := map[types.UID]bool{}
	for _, rs := range sets.Items {
		if !metav1.IsControlledBy(&rs, deployment) {
			continue
		}
		if rs.Spec.Template.Annotations[hostedCheckerPayloadAnnotation] == "true" {
			filtered[rs.UID] = true
		} else if ptr.Deref(rs.Spec.Replicas, 1) != 0 {
			return false, nil
		}
	}
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, options...); err != nil {
		return false, err
	}
	replacement := false
	for _, pod := range pods.Items {
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		owner := metav1.GetControllerOf(&pod)
		if owner == nil || owner.Kind != "ReplicaSet" || !filtered[owner.UID] || pod.Annotations[hostedCheckerPayloadAnnotation] != "true" {
			// A terminating old Pod can still be running. Do not start the handoff.
			return false, nil
		}
		replacement = replacement || pod.DeletionTimestamp.IsZero()
	}
	return replacement, nil
}
