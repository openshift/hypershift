package hostedcontrolplane

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	etcdrecoverymanifests "github.com/openshift/hypershift/pkg/manifests/etcdrecovery"
	"github.com/openshift/hypershift/support/podspec"
	"github.com/openshift/hypershift/support/reconcilerpolicy"
	"github.com/openshift/hypershift/support/statuspatching"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// etcdMemberStallTimeout is how long a replaced etcd member may take to become ready before the
// migration reports it as stalled. Syncing an 8 GiB database from the other members takes minutes.
const etcdMemberStallTimeout = 20 * time.Minute

// etcdStorageClassTarget is an etcd StatefulSet and the StorageClass its volumes should use.
type etcdStorageClassTarget struct {
	statefulSet  string
	storageClass string
}

// etcdStorageClassTargets returns the etcd StatefulSets with PersistentVolumes that have a
// StorageClass requested, the main one first. Volumes on the default StorageClass are left out:
// their PVCs record the name of the default at creation, which cannot be compared.
func etcdStorageClassTargets(managed *hyperv1.ManagedEtcdSpec) []etcdStorageClassTarget {
	main := ""
	if pv := managed.Storage.PersistentVolume; pv != nil {
		main = ptr.Deref(pv.StorageClassName, "")
	}
	var targets []etcdStorageClassTarget
	if main != "" {
		targets = append(targets, etcdStorageClassTarget{statefulSet: "etcd", storageClass: main})
	}
	for _, shard := range managed.Shards {
		if shard.Storage.Type == hyperv1.EmptyDirEtcdShardStorage {
			continue
		}
		class := shard.Storage.PersistentVolume.StorageClassName
		if class == "" {
			class = main
		}
		if class != "" {
			targets = append(targets, etcdStorageClassTarget{statefulSet: "etcd-" + shard.Name, storageClass: class})
		}
	}
	return targets
}

// reconcileEtcdVolumes resizes the etcd volumes and moves them to the requested StorageClass. Neither
// is fatal: they must not block the status update or the rest of the reconcile, and the periodic
// requeue retries and tracks progress. An etcd StatefulSet whose volumeClaimTemplates must change is
// only reported here; recreateEtcdStatefulSets deletes it after the components are applied.
func (r *HostedControlPlaneReconciler) reconcileEtcdVolumes(ctx context.Context, hcp *hyperv1.HostedControlPlane) {
	if err := r.reconcileEtcdVolumeSize(ctx, hcp); err != nil {
		r.Log.Error(err, "failed to reconcile etcd volume size")
	}
	if err := r.reconcileEtcdStorageClass(ctx, hcp); err != nil {
		r.Log.Error(err, "failed to reconcile etcd StorageClass")
	}
}

const etcdStorageClassReadFailedMessage = "failed to read the etcd StatefulSets, PVCs or pods, see the control plane operator logs"

// markEtcdVolumesUnknown persists Unknown over an earlier True of EtcdVolumeSizeUpToDate and
// EtcdStorageClassUpToDate, for a reconcile that fails before reconcileEtcdVolumes and the status
// update. It only logs, so the caller keeps its own error.
func (r *HostedControlPlaneReconciler) markEtcdVolumesUnknown(ctx context.Context, hcp *hyperv1.HostedControlPlane) {
	r.markEtcdVolumeSizeUnknown(ctx, hcp)
	if !meta.IsStatusConditionTrue(hcp.Status.Conditions, string(hyperv1.EtcdStorageClassUpToDate)) {
		return
	}
	if err := statuspatching.PatchStatusCondition(ctx, r.Client, hcp, &hcp.Status.Conditions, metav1.Condition{
		Type:               string(hyperv1.EtcdStorageClassUpToDate),
		Status:             metav1.ConditionUnknown,
		Reason:             hyperv1.StatusUnknownReason,
		Message:            etcdStorageClassReadFailedMessage,
		ObservedGeneration: hcp.Generation,
	}); err != nil {
		r.Log.Error(err, "failed to mark etcd StorageClass as unknown")
	}
}

// reconcileEtcdStorageClass moves the etcd volumes to the StorageClass in the HCP spec and records
// the outcome in the EtcdStorageClassUpToDate condition. Once recreateEtcdStatefulSets has given a
// StatefulSet the new volumeClaimTemplates, its members are replaced one at a time: the PVC and pod
// of a member are deleted, as etcd recovery does, and the StatefulSet creates both again. The
// reset-member init container finds no data and rejoins the member, which syncs from the others.
// The condition is only set in memory; the caller persists it.
func (r *HostedControlPlaneReconciler) reconcileEtcdStorageClass(ctx context.Context, hcp *hyperv1.HostedControlPlane) error {
	if paused, _ := reconcilerpolicy.IsReconciliationPaused(r.Log, hcp.Spec.PausedUntil); paused || !hcp.DeletionTimestamp.IsZero() ||
		!meta.IsStatusConditionTrue(hcp.Status.Conditions, string(hyperv1.ValidHostedControlPlaneConfiguration)) {
		return nil
	}

	managed := hcp.Spec.Etcd.Managed
	var targets []etcdStorageClassTarget
	if hcp.Spec.Etcd.ManagementType == hyperv1.Managed && managed != nil {
		targets = etcdStorageClassTargets(managed)
	}
	if len(targets) == 0 {
		meta.RemoveStatusCondition(&hcp.Status.Conditions, string(hyperv1.EtcdStorageClassUpToDate))
		return nil
	}

	// While a migration runs, the condition is not True. Then it only becomes True once the replaced
	// members are ready. Otherwise readiness is left to EtcdAvailable, so that an etcd restart, for
	// example during an upgrade, does not flip this condition.
	previous := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.EtcdStorageClassUpToDate))
	settling := previous != nil && previous.Status != metav1.ConditionTrue
	condition, err := r.etcdStorageClassCondition(ctx, hcp.Namespace, targets, settling)
	if err != nil {
		// An earlier True must not outlive a state that can no longer be observed. The text is fixed
		// because error text can differ on each retry, and every status write triggers a reconcile.
		condition = metav1.Condition{Status: metav1.ConditionUnknown, Reason: hyperv1.StatusUnknownReason,
			Message: etcdStorageClassReadFailedMessage}
	}
	condition.Type = string(hyperv1.EtcdStorageClassUpToDate)
	condition.ObservedGeneration = hcp.Generation
	condition.Message = truncateConditionMessage(condition.Message)
	meta.SetStatusCondition(&hcp.Status.Conditions, condition)
	return err
}

// etcdStorageClassStep is the state of one StatefulSet's migration.
type etcdStorageClassStep struct {
	reason  string
	message string
}

// etcdStorageClassCondition migrates the first StatefulSet that is not done and returns the
// resulting status. StatefulSets are migrated one at a time, so the others are only reported. When
// settling, a StatefulSet is only done once its members are ready.
func (r *HostedControlPlaneReconciler) etcdStorageClassCondition(ctx context.Context, namespace string, targets []etcdStorageClassTarget, settling bool) (metav1.Condition, error) {
	var steps []etcdStorageClassStep
	busy := ""
	for _, target := range targets {
		step, done, err := r.migrateEtcdStatefulSet(ctx, namespace, target, busy == "", settling)
		if err != nil {
			return metav1.Condition{}, err
		}
		if done {
			continue
		}
		if busy == "" && step.reason != hyperv1.EtcdStorageClassSingleMemberReason {
			busy = target.statefulSet
		}
		steps = append(steps, step)
	}

	if len(steps) == 0 {
		return metav1.Condition{Status: metav1.ConditionTrue, Reason: hyperv1.AsExpectedReason, Message: hyperv1.AllIsWellMessage}, nil
	}
	// The most severe reason wins. Messages keep the StatefulSet order.
	reason := hyperv1.EtcdStorageClassMigratingReason
	for _, candidate := range []string{hyperv1.EtcdStorageClassMigrationStalledReason, hyperv1.EtcdStorageClassMigrationBlockedReason,
		hyperv1.EtcdStorageClassSingleMemberReason} {
		if containsReason(steps, candidate) {
			reason = candidate
			break
		}
	}
	messages := make([]string, 0, len(steps))
	for _, step := range steps {
		messages = append(messages, step.message)
	}
	return metav1.Condition{Status: metav1.ConditionFalse, Reason: reason, Message: strings.Join(messages, "; ")}, nil
}

func containsReason(steps []etcdStorageClassStep, reason string) bool {
	for _, step := range steps {
		if step.reason == reason {
			return true
		}
	}
	return false
}

// etcdMember is one etcd StatefulSet ordinal with its data PVC and pod, either of which can be nil.
type etcdMember struct {
	name string
	pvc  *corev1.PersistentVolumeClaim
	pod  *corev1.Pod
}

func (m etcdMember) storageClass() string {
	if m.pvc == nil {
		return ""
	}
	return ptr.Deref(m.pvc.Spec.StorageClassName, "")
}

// on reports whether the member has a PVC on class that is not being deleted. A PVC being deleted
// belongs to a replacement that has not finished, whatever its StorageClass, for example when the
// StorageClass is set back to the previous one in the middle of a replacement.
func (m etcdMember) on(class string) bool {
	return m.pvc != nil && m.pvc.DeletionTimestamp.IsZero() && m.storageClass() == class
}

// created returns when the member was last created: the later creation of its PVC and pod, or zero
// when it has neither.
func (m etcdMember) created() time.Time {
	var created time.Time
	if m.pvc != nil {
		created = m.pvc.CreationTimestamp.Time
	}
	if m.pod != nil && m.pod.CreationTimestamp.After(created) {
		created = m.pod.CreationTimestamp.Time
	}
	return created
}

// ready reports whether the member's volume and pod exist, are not being deleted, and the pod is ready.
func (m etcdMember) ready() bool {
	return m.pvc != nil && m.pvc.DeletionTimestamp.IsZero() && m.pod != nil && m.pod.DeletionTimestamp.IsZero() && podspec.IsPodReady(m.pod)
}

// step returns a step for this StatefulSet with the given reason and message.
func (t etcdStorageClassTarget) step(reason, format string, args ...any) etcdStorageClassStep {
	return etcdStorageClassStep{reason: reason, message: t.statefulSet + ": " + fmt.Sprintf(format, args...)}
}

// migrateEtcdStatefulSet moves one StatefulSet's members to the target StorageClass. It changes
// nothing unless act is true. It returns done when every member uses the target StorageClass and,
// when settling, every member is ready.
func (r *HostedControlPlaneReconciler) migrateEtcdStatefulSet(ctx context.Context, namespace string, target etcdStorageClassTarget, act, settling bool) (etcdStorageClassStep, bool, error) {
	sts := &appsv1.StatefulSet{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: target.statefulSet}, sts); err != nil {
		if !apierrors.IsNotFound(err) {
			return etcdStorageClassStep{}, false, fmt.Errorf("failed to get statefulset %s: %w", target.statefulSet, err)
		}
		return target.step(hyperv1.EtcdStorageClassMigratingReason, "StatefulSet not found, waiting for it to be created"), false, nil
	}
	members, err := r.etcdMembers(ctx, sts)
	if err != nil {
		return etcdStorageClassStep{}, false, err
	}
	moved, templateClass := etcdMigrationProgress(sts, members, target.storageClass)
	progress := fmt.Sprintf("%d of %d members on StorageClass %s", moved, len(members), target.storageClass)
	if moved == len(members) && templateClass == target.storageClass {
		if !settling || !slices.ContainsFunc(members, func(m etcdMember) bool { return !m.ready() }) {
			return etcdStorageClassStep{}, true, nil
		}
		// The last replaced member is still syncing.
		step, _ := nextEtcdMember(members, target, progress)
		return step, false, nil
	}
	if len(members) <= 1 {
		return target.step(hyperv1.EtcdStorageClassSingleMemberReason,
			"etcd has a single member, which cannot be moved to StorageClass %s without losing its data", target.storageClass), false, nil
	}

	switch {
	case !act:
		return target.step(hyperv1.EtcdStorageClassMigratingReason, "%s, waiting for another etcd StatefulSet to finish", progress), false, nil
	case !sts.DeletionTimestamp.IsZero():
		return target.step(hyperv1.EtcdStorageClassMigratingReason, "%s, waiting for the StatefulSet to be recreated", progress), false, nil
	case templateClass != target.storageClass:
		// recreateEtcdStatefulSets deletes it after the components are applied.
		return target.step(hyperv1.EtcdStorageClassMigratingReason, "%s, recreating the StatefulSet", progress), false, nil
	}

	step, candidate := nextEtcdMember(members, target, progress)
	if candidate == nil {
		return step, false, nil
	}
	step, err = r.replaceEtcdMember(ctx, namespace, *candidate, target, progress)
	return step, false, err
}

// etcdMigrationProgress returns how many members have a PVC on class that is not being deleted,
// and the StorageClass of the StatefulSet's data volumeClaimTemplate.
func etcdMigrationProgress(sts *appsv1.StatefulSet, members []etcdMember, class string) (moved int, templateClass string) {
	for _, m := range members {
		if m.on(class) {
			moved++
		}
	}
	return moved, etcdTemplateStorageClass(sts)
}

// etcdTemplateStorageClass returns the StorageClass of the StatefulSet's data volumeClaimTemplate.
func etcdTemplateStorageClass(sts *appsv1.StatefulSet) string {
	for _, claim := range sts.Spec.VolumeClaimTemplates {
		if claim.Name == "data" {
			return ptr.Deref(claim.Spec.StorageClassName, "")
		}
	}
	return ""
}

// recreateEtcdStatefulSets deletes, with orphan propagation, each etcd StatefulSet whose
// volumeClaimTemplates use another StorageClass than requested. volumeClaimTemplates are immutable,
// so its component creates it again with the new template in the next reconcile, and the new
// StatefulSet adopts the pods. The pods and PVCs keep running meanwhile. This runs after the
// components are applied, and only for a StatefulSet whose component was applied without error in
// this reconcile, so that a reconcile that stops before the components, or a component that cannot
// be applied, does not leave etcd without its StatefulSet. Recreating does not touch the members, so
// it is not limited to one StatefulSet at a time. Errors are only logged, as in reconcileEtcdVolumes.
// Reconcile only reaches the components when reconciliation is not paused and the configuration is valid.
func (r *HostedControlPlaneReconciler) recreateEtcdStatefulSets(ctx context.Context, hcp *hyperv1.HostedControlPlane, applied sets.Set[string]) {
	managed := hcp.Spec.Etcd.Managed
	if hcp.Spec.Etcd.ManagementType != hyperv1.Managed || managed == nil || !hcp.DeletionTimestamp.IsZero() {
		return
	}
	for _, target := range etcdStorageClassTargets(managed) {
		if !applied.Has(target.statefulSet) {
			continue
		}
		if err := r.recreateEtcdStatefulSet(ctx, hcp.Namespace, target); err != nil {
			r.Log.Error(err, "failed to recreate etcd StatefulSet for a StorageClass change", "statefulSet", target.statefulSet)
		}
	}
}

// recreateEtcdStatefulSet deletes the StatefulSet of target with orphan propagation when its
// template uses another StorageClass. A single-member StatefulSet is left alone, since it is not
// migrated.
func (r *HostedControlPlaneReconciler) recreateEtcdStatefulSet(ctx context.Context, namespace string, target etcdStorageClassTarget) error {
	sts := &appsv1.StatefulSet{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: target.statefulSet}, sts); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get statefulset %s: %w", target.statefulSet, err)
	}
	if !sts.DeletionTimestamp.IsZero() || ptr.Deref(sts.Spec.Replicas, 1) <= 1 || etcdTemplateStorageClass(sts) == target.storageClass {
		return nil
	}
	err := r.Delete(ctx, sts, client.PropagationPolicy(metav1.DeletePropagationOrphan),
		client.Preconditions{UID: ptr.To(sts.UID), ResourceVersion: ptr.To(sts.ResourceVersion)})
	switch {
	case apierrors.IsConflict(err), apierrors.IsNotFound(err):
		// It changed or is gone since it was read. The next reconcile checks it again.
		return nil
	case err != nil:
		return fmt.Errorf("failed to delete statefulset %s with orphan propagation: %w", sts.Name, err)
	}
	r.Log.Info("Recreating etcd StatefulSet for a StorageClass change", "statefulSet", sts.Name, "storageClass", target.storageClass)
	return nil
}

// nextEtcdMember returns the member to replace next, or nil and the reason why none is replaced
// now. It waits for a replaced member to become ready, picks a member that is not moved yet, the
// highest ordinal as a StatefulSet rolling update would unless a member is not ready, and replaces
// it only when every other member is ready.
func nextEtcdMember(members []etcdMember, target etcdStorageClassTarget, progress string) (etcdStorageClassStep, *etcdMember) {
	// A member that already uses the target StorageClass and is not ready was replaced and is syncing.
	// A member without a PVC is being created again by the StatefulSet.
	for _, m := range members {
		if (m.pvc == nil || m.on(target.storageClass)) && !m.ready() {
			if created := m.created(); !created.IsZero() && time.Since(created) > etcdMemberStallTimeout {
				return target.step(hyperv1.EtcdStorageClassMigrationStalledReason,
					"%s, member %s did not become ready within %s. Fix the StorageClass, or set the previous StorageClass to move it back",
					progress, m.name, etcdMemberStallTimeout), nil
			}
			return target.step(hyperv1.EtcdStorageClassMigratingReason, "%s, waiting for member %s to become ready", progress, m.name), nil
		}
	}

	// The candidate is the highest ordinal that is not moved, but a member that is not ready goes
	// first: replacing a member that is down does not reduce availability. This lets a stalled member
	// be moved back while the members moved before it are ready, and it finishes a replacement whose
	// pod deletion failed after its PVC was deleted, even when the StorageClass was set back since.
	var candidate *etcdMember
	for i := len(members) - 1; i >= 0; i-- {
		if members[i].on(target.storageClass) {
			continue
		}
		if candidate == nil || (candidate.ready() && !members[i].ready()) {
			candidate = &members[i]
		}
	}
	if candidate == nil {
		// Every member is moved. The callers only get here when a member is not ready, which the
		// loop above reports.
		return target.step(hyperv1.EtcdStorageClassMigratingReason, "%s, waiting for the members to settle", progress), nil
	}
	// A PVC being deleted is kept while a running pod uses it, so only wait when the pod is gone or
	// going too. Otherwise the replacement is retried, which deletes the pod.
	if candidate.pvc != nil && !candidate.pvc.DeletionTimestamp.IsZero() && (candidate.pod == nil || !candidate.pod.DeletionTimestamp.IsZero()) {
		return target.step(hyperv1.EtcdStorageClassMigratingReason, "%s, waiting for the volume of member %s to be deleted", progress, candidate.name), nil
	}
	for _, m := range members {
		if m.name != candidate.name && !m.ready() {
			return target.step(hyperv1.EtcdStorageClassMigrationBlockedReason, "%s, member %s is not ready, so no member is replaced", progress, m.name), nil
		}
	}
	return etcdStorageClassStep{}, candidate
}

// replaceEtcdMember deletes the PVC and pod of member unless etcd recovery is running. The PVC goes
// first, as etcd recovery does: it stays until the pod is gone, and the StatefulSet then creates
// both again, the PVC from the new template.
func (r *HostedControlPlaneReconciler) replaceEtcdMember(ctx context.Context, namespace string, member etcdMember, target etcdStorageClassTarget, progress string) (etcdStorageClassStep, error) {
	job := etcdrecoverymanifests.EtcdRecoveryJob(namespace)
	if err := r.Get(ctx, client.ObjectKeyFromObject(job), job); err == nil {
		return target.step(hyperv1.EtcdStorageClassMigrationBlockedReason, "%s, waiting for etcd recovery to finish", progress), nil
	} else if !apierrors.IsNotFound(err) {
		return etcdStorageClassStep{}, fmt.Errorf("failed to get the etcd recovery job: %w", err)
	}
	var objects []client.Object
	// A PVC already being deleted is left alone: an earlier replacement deleted it, and only the pod
	// is left to delete.
	if member.pvc != nil && member.pvc.DeletionTimestamp.IsZero() {
		objects = append(objects, member.pvc)
	}
	if member.pod != nil {
		objects = append(objects, member.pod)
	}
	for _, obj := range objects {
		if err := r.Delete(ctx, obj, client.Preconditions{UID: ptr.To(obj.GetUID())}); err != nil && !apierrors.IsNotFound(err) {
			return etcdStorageClassStep{}, fmt.Errorf("failed to delete %T %s: %w", obj, obj.GetName(), err)
		}
	}
	r.Log.Info("Replacing etcd member for a StorageClass change", "member", member.name, "storageClass", target.storageClass)
	return target.step(hyperv1.EtcdStorageClassMigratingReason, "%s, replacing member %s", progress, member.name), nil
}

// etcdMembers returns the members of an etcd StatefulSet by ordinal, with their data PVC and pod.
func (r *HostedControlPlaneReconciler) etcdMembers(ctx context.Context, sts *appsv1.StatefulSet) ([]etcdMember, error) {
	replicas := int(ptr.Deref(sts.Spec.Replicas, 1))
	members := make([]etcdMember, 0, replicas)
	for ordinal := range replicas {
		m := etcdMember{name: fmt.Sprintf("%s-%d", sts.Name, ordinal)}
		pvc := &corev1.PersistentVolumeClaim{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: sts.Namespace, Name: "data-" + m.name}, pvc); err == nil {
			m.pvc = pvc
		} else if !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("failed to get persistentvolumeclaim data-%s: %w", m.name, err)
		}
		pod := &corev1.Pod{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: sts.Namespace, Name: m.name}, pod); err == nil {
			m.pod = pod
		} else if !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("failed to get pod %s: %w", m.name, err)
		}
		members = append(members, m)
	}
	return members, nil
}
