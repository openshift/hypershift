package crdcompatibility

import (
	"context"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// hostedCheckerFencePassed checks whether the CVO rollout has stopped the old
// Pods before HyperShift removes the legacy checker Deployments. An unfiltered
// CVO can recreate those Deployments from its local payload copy.
//
// Use live management API reads, not cached rollout status. The Deployment must
// have a filtered template, all matching unfiltered ReplicaSets must have
// observed scale-down, and no nonterminal old Pod may remain. At least one
// nonterminating Pod from a filtered ReplicaSet owned by this Deployment must
// exist. That Pod can still be in bootstrap: the old webhook may block the CRD
// writes it needs to become ready.
//
// These reads cannot rule out an in-flight Pod creation. Before deleting the
// legacy workloads, the caller also installs a guest admission policy that
// denies their recreation once the policy is enforced.
func hostedCheckerFencePassed(ctx context.Context, reader client.Reader, deployment *appsv1.Deployment) (bool, error) {
	log := ctrl.LoggerFrom(ctx)
	if !hasCheckerPayloadFilter(&deployment.Spec.Template.Spec) || !deployment.DeletionTimestamp.IsZero() {
		log.Info("Waiting for a non-deleting CVO Deployment with a filtered template")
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
		if hasCheckerPayloadFilter(&rs.Spec.Template.Spec) {
			if metav1.IsControlledBy(&rs, deployment) {
				filtered[rs.UID] = true
			}
			continue
		}
		// Include orphaned old sets and wait for the ReplicaSet controller to
		// observe scale-down before trusting a Pod list with no old Pods.
		if ptr.Deref(rs.Spec.Replicas, 1) != 0 || rs.Status.ObservedGeneration < rs.Generation {
			log.Info("Waiting for an unfiltered CVO ReplicaSet to observe scale-down", "replicaSet", rs.Name)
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
		if owner == nil || owner.Kind != "ReplicaSet" || !filtered[owner.UID] || !hasCheckerPayloadFilter(&pod.Spec) {
			// A terminating old Pod can still be running. Do not start the handoff.
			log.Info("Waiting for an old CVO Pod to stop", "pod", pod.Name)
			return false, nil
		}
		replacement = replacement || pod.DeletionTimestamp.IsZero()
	}
	if !replacement {
		log.Info("Waiting for a filtered replacement CVO Pod")
	}
	return replacement, nil
}
