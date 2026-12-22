package cvowithchecker

import (
	"context"
	"fmt"

	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/crdcompatibility"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	legacyOperator = "compatibility-requirements-operator"
	legacyOperand  = "compatibility-requirements-controllers"
)

// stopLegacyCheckers stops the operator first so it cannot recreate the operand.
// A free Lease or a missing Deployment does not prove that its Pods have stopped.
func stopLegacyCheckers(ctx context.Context, guest client.Client) (bool, error) {
	for _, name := range []string{legacyOperator, legacyOperand} {
		stopped, err := stopLegacyDeployment(ctx, guest, name)
		if err != nil || !stopped {
			return false, err
		}
	}
	return true, nil
}

// hasLegacyCheckers detects workloads without deleting them. A Deployment
// that is being deleted, an orphaned ReplicaSet, or a terminating Pod can
// still have a live writer.
func hasLegacyCheckers(ctx context.Context, guest client.Reader) (bool, error) {
	for _, name := range []string{legacyOperator, legacyOperand} {
		key := client.ObjectKey{Namespace: crdcompatibility.GuestNamespace, Name: name}
		err := guest.Get(ctx, key, &appsv1.Deployment{})
		if err == nil {
			return true, nil
		}
		if !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("read legacy deployment %s: %w", key, err)
		}
		sets, err := listLegacyReplicaSets(ctx, guest, key)
		if err != nil {
			return false, err
		}
		stopped, err := legacyReplicasStopped(ctx, guest, key, sets)
		if err != nil || !stopped {
			return !stopped, err
		}
	}
	return false, nil
}

func stopLegacyDeployment(ctx context.Context, guest client.Client, name string) (bool, error) {
	key := client.ObjectKey{Namespace: crdcompatibility.GuestNamespace, Name: name}
	log := ctrl.LoggerFrom(ctx).WithValues("guestNamespace", crdcompatibility.GuestNamespace, "workload", name)
	deployment := &appsv1.Deployment{}
	switch err := guest.Get(ctx, key, deployment); {
	case err == nil:
		if deployment.DeletionTimestamp.IsZero() {
			// Foreground deletion lets Kubernetes stop the controlled ReplicaSets
			// and Pods. Check for remaining Pods separately on the next reconcile.
			uid := deployment.UID
			err := guest.Delete(ctx, deployment, client.PropagationPolicy(metav1.DeletePropagationForeground), client.Preconditions{UID: &uid})
			if client.IgnoreNotFound(err) != nil {
				return false, fmt.Errorf("delete legacy deployment %s: %w", key, err)
			}
			if err == nil {
				log.Info("Requested deletion of the detected legacy checker Deployment")
			}
		} else {
			log.Info("Waiting for the legacy checker Deployment to finish deleting")
		}
		return false, nil
	case !apierrors.IsNotFound(err):
		return false, fmt.Errorf("read legacy deployment %s: %w", key, err)
	}

	sets, err := listLegacyReplicaSets(ctx, guest, key)
	if err != nil {
		return false, err
	}
	for _, rs := range sets {
		if !rs.DeletionTimestamp.IsZero() || metav1.GetControllerOfNoCopy(&rs) != nil || ptr.Deref(rs.Spec.Replicas, 1) == 0 {
			continue
		}
		// An orphan has no Deployment to scale it down. Use an optimistic
		// lock so we don't change it if another controller adopts it first.
		original := rs.DeepCopy()
		rs.Spec.Replicas = ptr.To[int32](0)
		if err := guest.Patch(ctx, &rs, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
			return false, fmt.Errorf("scale down orphaned legacy ReplicaSet %s: %w", client.ObjectKeyFromObject(&rs), err)
		}
		log.Info("Scaled down orphaned legacy checker ReplicaSet", "replicaSet", rs.Name)
		return false, nil
	}

	return legacyReplicasStopped(ctx, guest, key, sets)
}

// listLegacyReplicaSets uses the workload's payload label, including orphans.
func listLegacyReplicaSets(ctx context.Context, guest client.Reader, key client.ObjectKey) ([]appsv1.ReplicaSet, error) {
	sets := &appsv1.ReplicaSetList{}
	if err := guest.List(ctx, sets, client.InNamespace(key.Namespace), client.MatchingLabels{"k8s-app": key.Name}); err != nil {
		return nil, fmt.Errorf("list legacy replica sets for %s: %w", key, err)
	}
	return sets.Items, nil
}

// legacyReplicasStopped checks for writers that can outlive their Deployment.
func legacyReplicasStopped(ctx context.Context, guest client.Reader, key client.ObjectKey, sets []appsv1.ReplicaSet) (bool, error) {
	log := ctrl.LoggerFrom(ctx).WithValues("guestNamespace", key.Namespace, "workload", key.Name)
	for _, rs := range sets {
		if rs.Spec.Replicas == nil || *rs.Spec.Replicas != 0 || rs.Status.ObservedGeneration < rs.Generation {
			log.Info("Waiting for a legacy checker ReplicaSet to observe scale-down", "replicaSet", rs.Name)
			return false, nil
		}
	}
	pods := &corev1.PodList{}
	if err := guest.List(ctx, pods, client.InNamespace(key.Namespace), client.MatchingLabels{"k8s-app": key.Name}); err != nil {
		return false, fmt.Errorf("list legacy pods for %s: %w", key, err)
	}
	for _, pod := range pods.Items {
		if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
			log.Info("Waiting for a legacy checker Pod to stop", "pod", pod.Name)
			return false, nil
		}
	}
	return true, nil
}
