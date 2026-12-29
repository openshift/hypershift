// Package statuspatching provides helpers for safely mutating Kubernetes
// status subresources using optimistic locking.
//
// Multiple HyperShift controllers (CPO, HCCO, HO, karpenter-operator) write
// to shared status objects such as HostedControlPlane. Without optimistic
// locking, concurrent writers silently overwrite each other's changes.
// These helpers enforce the correct pattern: deep-copy before mutation,
// skip no-op updates, and always use MergeFromWithOptimisticLock so that
// stale writes return a conflict error instead of succeeding silently.
package statuspatching

import (
	"context"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// PatchStatus re-fetches the object, applies mutate, and patches with
// MergeFromWithOptimisticLock. On conflict the whole cycle is retried
// automatically, so callers never need to handle 409s themselves.
// mutate must only modify status fields on obj.
//
// obj always ends up holding persisted state: the patched object on success, or
// the last fetched object, without the mutation, when mutate or the patch fails.
func PatchStatus[T any, PT interface {
	*T
	client.Object
}](ctx context.Context, c client.Client, obj PT, mutate func() error) error {
	var fetched PT
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			return err
		}
		fetched = obj.DeepCopyObject().(PT)
		if err := mutate(); err != nil {
			return err
		}
		if equality.Semantic.DeepEqual(fetched, obj) {
			return nil
		}
		return c.Status().Patch(ctx, obj, client.MergeFromWithOptions(fetched, client.MergeFromWithOptimisticLock{}))
	})
	// On failure, overwrite the caller's object with the last fetched state. fetched is nil only if
	// no Get succeeded, in which case obj was never mutated.
	if err != nil && fetched != nil {
		*obj = *fetched
	}
	return err
}

// PatchStatusCondition sets a single condition using optimistic-lock patching.
// It uses SetStatusCondition's own change detection to skip no-ops reliably,
// avoiding false positives from LastTransitionTime being stamped with time.Now().
// Pass a pointer to the object's conditions slice (e.g. &hcp.Status.Conditions)
// since HCP types expose conditions as a bare field, not via getter/setter methods.
// Like PatchStatus, obj holds the last fetched object, without the condition,
// when the patch fails.
func PatchStatusCondition[T any, PT interface {
	*T
	client.Object
}](ctx context.Context, c client.Client, obj PT, conditions *[]metav1.Condition, condition metav1.Condition) error {
	var fetched PT
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			return err
		}
		fetched = obj.DeepCopyObject().(PT)
		changed := meta.SetStatusCondition(conditions, condition)
		if !changed {
			return nil
		}
		return c.Status().Patch(ctx, obj, client.MergeFromWithOptions(fetched, client.MergeFromWithOptimisticLock{}))
	})
	// On failure, overwrite the caller's object with the last fetched state. fetched is nil only if
	// no Get succeeded, in which case obj was never mutated.
	if err != nil && fetched != nil {
		*obj = *fetched
	}
	return err
}

// SyncCondition copies a single condition by type from src to dst: if present in
// src it's set on dst, if absent it's removed from dst. Useful when a caller
// computes status on a working copy (to avoid PatchStatus's re-fetch clobbering
// in-memory mutations) and needs to carry a specific condition back into the
// live object's mutate callback.
func SyncCondition(src []metav1.Condition, dst *[]metav1.Condition, conditionType string) {
	if c := meta.FindStatusCondition(src, conditionType); c != nil {
		meta.SetStatusCondition(dst, *c)
	} else {
		meta.RemoveStatusCondition(dst, conditionType)
	}
}
