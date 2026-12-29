package ignitionpayload

import (
	"context"
	"errors"
	"fmt"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	payloadstore "github.com/openshift/hypershift/support/ignitionpayload"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// retentionCap is the most generations retained for one CR, current included. The generator
// keeps every generation above the consumer's spec.retiredRolloutGeneration watermark, but never
// more than this many: a consumer that stalls or never maintains the watermark has its oldest
// generations freed, and RetentionLimitExceeded reports it. A consumer that honors the
// PayloadGenerated gate lags by at most one generation, so in practice only current and the
// generation being drained are retained.
const retentionCap int64 = 5

// retainedFloor returns the lowest generation to retain for a CR whose current generation is
// current: everything above the consumer's watermark, but at most retentionCap generations, and never
// above current.
func retainedFloor(retired, current int64) int64 {
	floor := max(retired+1, current-retentionCap+1)
	return min(max(floor, 1), current)
}

// setRetentionStatus raises status.oldestRetainedRolloutGeneration to the floor the watermark and cap
// require for status.current, never lowering it (a stale watermark read by an overlapping leader
// cannot move it back), and sets RetentionLimitExceeded: True while the cap holds the floor above the
// watermark, i.e. generations the consumer has not released have been (or are about to be) freed.
func setRetentionStatus(cr *hyperv1.IgnitionPayload) {
	current := cr.Status.Current.RolloutGeneration
	if current == 0 {
		return
	}
	cr.Status.OldestRetainedRolloutGeneration = max(cr.Status.OldestRetainedRolloutGeneration,
		retainedFloor(cr.Spec.RetiredRolloutGeneration, current))
	cond := metav1.Condition{
		Type: hyperv1.IgnitionPayloadRetentionLimitExceededCondition, Status: metav1.ConditionFalse,
		Reason: hyperv1.AsExpectedReason, Message: "every generation above retiredRolloutGeneration is retained",
	}
	if cr.Status.OldestRetainedRolloutGeneration > cr.Spec.RetiredRolloutGeneration+1 {
		cond.Status = metav1.ConditionTrue
		cond.Reason = hyperv1.IgnitionPayloadRetentionCapExceededReason
		cond.Message = fmt.Sprintf("more than %d generations are above retiredRolloutGeneration %d; generations below %d are no longer retained",
			retentionCap, cr.Spec.RetiredRolloutGeneration, cr.Status.OldestRetainedRolloutGeneration)
	}
	apimeta.SetStatusCondition(&cr.Status.Conditions, cond)
}

// reclaimUnretainedGenerations frees every generation below the committed retention floor, then
// commits a higher floor if the consumer's watermark moved. A generation released by that commit is
// freed by the next reconcile, which the commit's own watch event drives (see "Prepare, then
// commit" in the package doc). The floor is raised even when freeing fails, which the next
// reconcile retries.
func (r *Reconciler) reclaimUnretainedGenerations(ctx context.Context, rec *generatorReconcile) error {
	sweepErr := r.freeUnretainedGenerations(ctx, rec.owner, rec.cr)
	floorErr := r.advanceRetentionFloor(ctx, rec.cr, rec.committedGen)
	return errors.Join(sweepErr, floorErr)
}

// advanceRetentionFloor commits a higher retention floor once the consumer's watermark has moved,
// or records the floor for a status that has none yet. It only raises the floor; the next reconcile
// frees the generations below it.
func (r *Reconciler) advanceRetentionFloor(ctx context.Context, cr *hyperv1.IgnitionPayload, committedGen int64) error {
	if committedGen == 0 {
		return nil
	}
	return r.commitIfChanged(ctx, cr, committedGen, setRetentionStatus)
}

// belowRetentionFloor reports whether committed status no longer retains generation g. A generation
// above current is retained too: a rollout always prepares current+1, so it is an uncommitted
// prepare that the next rollout reuses or overwrites, and at most one can exist. A status without a
// floor frees nothing.
func belowRetentionFloor(cr *hyperv1.IgnitionPayload, g int64) bool {
	return g < cr.Status.OldestRetainedRolloutGeneration
}

// freeUnretainedGenerations deletes the userData Secrets and store entries of every generation
// below the retention floor. Outside deletion, it is the only place generations are freed, so
// evicted, retired, and abandoned generations are all freed the same way.
func (r *Reconciler) freeUnretainedGenerations(ctx context.Context, owner payloadstore.OwnerRef, cr *hyperv1.IgnitionPayload) error {
	if err := r.deleteUnretainedUserDataSecrets(ctx, cr); err != nil {
		return err
	}
	return r.deleteStoreEntries(ctx, owner, func(g int64) bool { return belowRetentionFloor(cr, g) })
}

// deleteUnretainedUserDataSecrets deletes the userData Secrets this CR controls whose generation is
// below the retention floor. Ownership is matched by controller reference, because
// <name>-<generation> names of different CRs can overlap, and a CR-controlled Secret not named
// <name>-<generation> is left alone. Listing from the cache is safe: the floor comes from committed
// status, so a lagging cache can only defer a deletion.
func (r *Reconciler) deleteUnretainedUserDataSecrets(ctx context.Context, cr *hyperv1.IgnitionPayload) error {
	secrets := &corev1.SecretList{}
	if err := r.List(ctx, secrets, client.InNamespace(cr.Namespace)); err != nil {
		return err
	}
	for i := range secrets.Items {
		secret := &secrets.Items[i]
		if !metav1.IsControlledBy(secret, cr) {
			continue
		}
		g, ok := userDataSecretGeneration(cr.Name, secret.Name)
		if !ok || !belowRetentionFloor(cr, g) {
			continue
		}
		if err := r.Delete(ctx, secret); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// deleteStoreEntries deletes every store entry of owner whose generation matches.
func (r *Reconciler) deleteStoreEntries(ctx context.Context, owner payloadstore.OwnerRef, match func(rolloutGeneration int64) bool) error {
	gens, err := r.Store.ListByOwner(ctx, owner)
	if err != nil {
		return err
	}
	for _, g := range gens {
		if !match(g) {
			continue
		}
		if err := r.Store.Delete(ctx, owner, g); err != nil {
			return err
		}
	}
	return nil
}
