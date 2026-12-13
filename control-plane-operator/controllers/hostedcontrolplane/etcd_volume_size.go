package hostedcontrolplane

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	etcdv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/etcd"
	"github.com/openshift/hypershift/support/reconcilerpolicy"
	"github.com/openshift/hypershift/support/statuspatching"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// reconcileEtcdVolumeSize grows the etcd data PVCs to the size in the HCP spec and records the
// outcome in the EtcdVolumeSizeUpToDate condition. StatefulSet volumeClaimTemplates cannot be
// updated, so the PVCs are resized directly. Volumes are never shrunk. The condition is only set
// in memory; the caller persists it. A resize cannot be undone, so nothing is done unless the
// configuration has been validated.
func (r *HostedControlPlaneReconciler) reconcileEtcdVolumeSize(ctx context.Context, hcp *hyperv1.HostedControlPlane) error {
	if paused, _ := reconcilerpolicy.IsReconciliationPaused(r.Log, hcp.Spec.PausedUntil); paused || !hcp.DeletionTimestamp.IsZero() ||
		!meta.IsStatusConditionTrue(hcp.Status.Conditions, string(hyperv1.ValidHostedControlPlaneConfiguration)) {
		return nil
	}

	managed := hcp.Spec.Etcd.Managed
	if hcp.Spec.Etcd.ManagementType != hyperv1.Managed || managed == nil ||
		managed.Storage.PersistentVolume == nil || managed.Storage.PersistentVolume.Size == nil {
		meta.RemoveStatusCondition(&hcp.Status.Conditions, string(hyperv1.EtcdVolumeSizeUpToDate))
		return nil
	}
	desired := *managed.Storage.PersistentVolume.Size

	condition, err := r.etcdVolumeSizeCondition(ctx, hcp, desired)
	if err != nil {
		// An earlier True must not outlive a state that can no longer be observed. The text is fixed
		// because error text can differ on each retry, and every status write triggers a reconcile.
		condition = metav1.Condition{Status: metav1.ConditionUnknown, Reason: hyperv1.StatusUnknownReason,
			Message: etcdVolumeSizeReadFailedMessage}
	}
	condition.Type = string(hyperv1.EtcdVolumeSizeUpToDate)
	condition.ObservedGeneration = hcp.Generation
	condition.Message = truncateConditionMessage(condition.Message)
	meta.SetStatusCondition(&hcp.Status.Conditions, condition)
	return err
}

const etcdVolumeSizeReadFailedMessage = "failed to read the etcd StatefulSets or PVCs, see the control plane operator logs"

// markEtcdVolumeSizeUnknown persists Unknown over an earlier True, for a reconcile that fails before
// reconcileEtcdVolumeSize and the status update. It only logs, so the caller keeps its own error.
func (r *HostedControlPlaneReconciler) markEtcdVolumeSizeUnknown(ctx context.Context, hcp *hyperv1.HostedControlPlane) {
	if !meta.IsStatusConditionTrue(hcp.Status.Conditions, string(hyperv1.EtcdVolumeSizeUpToDate)) {
		return
	}
	if err := statuspatching.PatchStatusCondition(ctx, r.Client, hcp, &hcp.Status.Conditions, metav1.Condition{
		Type:               string(hyperv1.EtcdVolumeSizeUpToDate),
		Status:             metav1.ConditionUnknown,
		Reason:             hyperv1.StatusUnknownReason,
		Message:            etcdVolumeSizeReadFailedMessage,
		ObservedGeneration: hcp.Generation,
	}); err != nil {
		r.Log.Error(err, "failed to mark etcd volume size as unknown")
	}
}

// etcdVolumeSizeCondition grows the PVCs and returns the resulting status, reason and message.
func (r *HostedControlPlaneReconciler) etcdVolumeSizeCondition(ctx context.Context, hcp *hyperv1.HostedControlPlane, desired resource.Quantity) (metav1.Condition, error) {
	statefulSets := []string{"etcd"}
	var emptyDirShards []string
	for _, shard := range hcp.Spec.Etcd.Managed.Shards {
		switch shard.Storage.Type {
		case "", hyperv1.PersistentVolumeEtcdShardStorage:
			statefulSets = append(statefulSets, "etcd-"+shard.Name)
		case hyperv1.EmptyDirEtcdShardStorage:
			emptyDirShards = append(emptyDirShards, "etcd-"+shard.Name)
		}
	}

	var resizing, failed, notes []string
	for _, name := range emptyDirShards {
		sts := &appsv1.StatefulSet{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: hcp.Namespace, Name: name}, sts); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return metav1.Condition{}, fmt.Errorf("failed to get statefulset %s: %w", name, err)
		}
		if size := etcdv2.DataSizeLimit(sts); size != nil && size.Cmp(desired) < 0 {
			notes = append(notes, fmt.Sprintf("%s: emptyDir volume is not resized and stays at %s", name, size.String()))
		}
	}

	pvcs := &corev1.PersistentVolumeClaimList{}
	if err := r.List(ctx, pvcs, client.InNamespace(hcp.Namespace)); err != nil {
		return metav1.Condition{}, fmt.Errorf("failed to list persistentvolumeclaims: %w", err)
	}
	// The cache lists in no particular order, and a reordered message would rewrite the status.
	slices.SortFunc(pvcs.Items, func(a, b corev1.PersistentVolumeClaim) int { return strings.Compare(a.Name, b.Name) })

	for _, name := range statefulSets {
		sts := &appsv1.StatefulSet{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: hcp.Namespace, Name: name}, sts); err != nil {
			if !apierrors.IsNotFound(err) {
				return metav1.Condition{}, fmt.Errorf("failed to get statefulset %s: %w", name, err)
			}
			resizing = append(resizing, fmt.Sprintf("StatefulSet %s not found", name))
		}
		replicas := 1
		if sts.Spec.Replicas != nil {
			// At least one volume is expected even when the StatefulSet is scaled down.
			replicas = max(replicas, int(*sts.Spec.Replicas))
		}

		prefix := "data-" + name + "-"
		found := sets.New[int]()
		for i := range pvcs.Items {
			pvc := &pvcs.Items[i]
			suffix, ok := strings.CutPrefix(pvc.Name, prefix)
			if !ok {
				continue
			}
			// A non-numeric suffix belongs to another StatefulSet, e.g. data-etcd-events-0 for "etcd".
			ordinal, err := strconv.Atoi(suffix)
			// Only the form a StatefulSet generates: "007" or "+1" is some other claim.
			if err != nil || ordinal < 0 || strconv.Itoa(ordinal) != suffix {
				continue
			}
			found.Insert(ordinal)

			pending, failure := r.growPVC(ctx, pvc, desired)
			if pending != "" {
				resizing = append(resizing, pvc.Name+": "+pending)
			}
			if failure != "" {
				failed = append(failed, pvc.Name+": "+failure)
			}
		}

		for ordinal := range replicas {
			if !found.Has(ordinal) {
				resizing = append(resizing, fmt.Sprintf("%s%d: not found", prefix, ordinal))
			}
		}
	}

	// Failures and notes come first so that truncation drops progress messages first.
	condition := metav1.Condition{Status: metav1.ConditionTrue, Reason: hyperv1.AsExpectedReason}
	messages := slices.Concat(failed, notes, resizing)
	switch {
	case len(failed) > 0:
		condition.Status, condition.Reason = metav1.ConditionFalse, hyperv1.EtcdVolumeResizeFailedReason
	case len(resizing) > 0:
		condition.Status, condition.Reason = metav1.ConditionFalse, hyperv1.EtcdVolumeResizingReason
	default:
		messages = append([]string{hyperv1.AllIsWellMessage}, notes...)
	}
	condition.Message = strings.Join(messages, "; ")
	return condition, nil
}

// truncateConditionMessage keeps a message within the API limit, which would otherwise make the
// whole HostedControlPlane status patch invalid.
func truncateConditionMessage(message string) string {
	const maxLength, suffix = 32768, "..."
	if len(message) <= maxLength {
		return message
	}
	return strings.ToValidUTF8(message[:maxLength-len(suffix)], "") + suffix
}

// growPVC requests the desired size for a bound PVC that asks for less. It returns why the volume
// is not yet at the desired size (pending) or why the resize failed (failure); both are empty
// once the capacity is large enough.
func (r *HostedControlPlaneReconciler) growPVC(ctx context.Context, pvc *corev1.PersistentVolumeClaim, desired resource.Quantity) (pending, failure string) {
	if !pvc.DeletionTimestamp.IsZero() {
		return "being deleted", ""
	}
	// The API server rejects resizing unbound claims; they are retried once bound.
	if pvc.Status.Phase != corev1.ClaimBound {
		return fmt.Sprintf("waiting to be bound (phase %q)", pvc.Status.Phase), ""
	}

	// A volume can be larger than its request, e.g. a pre-provisioned PV.
	capacity := pvc.Status.Capacity[corev1.ResourceStorage]
	if capacity.Cmp(desired) >= 0 {
		return "", ""
	}
	request := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	if desired.Cmp(request) > 0 {
		original := pvc.DeepCopy()
		if pvc.Spec.Resources.Requests == nil {
			pvc.Spec.Resources.Requests = corev1.ResourceList{}
		}
		pvc.Spec.Resources.Requests[corev1.ResourceStorage] = desired.DeepCopy()
		// The lock keeps a concurrent, larger request from being overwritten.
		if err := r.Patch(ctx, pvc, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
			if apierrors.IsConflict(err) {
				return "changed concurrently, retrying", ""
			}
			r.Log.Error(err, "failed to resize etcd volume", "persistentVolumeClaim", pvc.Name, "size", desired.String())
			// Every status write triggers a reconcile, and error text (webhook request IDs,
			// connection ports) can differ on each retry. Report fixed text; the log has the error.
			// BadRequest is how an admission webhook denial without a status code arrives.
			if apierrors.IsForbidden(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) {
				return "", fmt.Sprintf("failed to request %s: the API server rejected it (%s). Check that the StorageClass allows volume expansion, and see the control plane operator logs",
					desired.String(), apierrors.ReasonForError(err))
			}
			return "", fmt.Sprintf("failed to request %s, see the control plane operator logs", desired.String())
		}
		r.Log.Info("Requested etcd volume resize", "persistentVolumeClaim", pvc.Name, "size", desired.String())
		return "resize to " + desired.String() + " requested", ""
	}
	messages := []string{fmt.Sprintf("capacity %s, waiting for %s", capacity.String(), desired.String())}
	failedResize := false
	switch pvc.Status.AllocatedResourceStatuses[corev1.ResourceStorage] {
	case corev1.PersistentVolumeClaimControllerResizeInfeasible, corev1.PersistentVolumeClaimNodeResizeInfeasible:
		failedResize = true
		messages = append(messages, string(pvc.Status.AllocatedResourceStatuses[corev1.ResourceStorage]))
	}
	// The resizer does not keep these in a fixed order.
	conditions := slices.Clone(pvc.Status.Conditions)
	slices.SortFunc(conditions, func(a, b corev1.PersistentVolumeClaimCondition) int {
		return strings.Compare(string(a.Type), string(b.Type))
	})
	for _, c := range conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch c.Type {
		case corev1.PersistentVolumeClaimControllerResizeError, corev1.PersistentVolumeClaimNodeResizeError:
			failedResize = true
			// A driver can put an attempt ID in this message, which would rewrite the status on
			// every retry. The full message stays on the PVC.
			messages = append(messages, string(c.Type)+" (see the PVC conditions)")
			continue
		case corev1.PersistentVolumeClaimResizing, corev1.PersistentVolumeClaimFileSystemResizePending:
		default:
			continue
		}
		messages = append(messages, strings.TrimSpace(string(c.Type)+" "+c.Message))
	}
	if failedResize {
		return "", strings.Join(messages, ", ")
	}
	return strings.Join(messages, ", "), ""
}
