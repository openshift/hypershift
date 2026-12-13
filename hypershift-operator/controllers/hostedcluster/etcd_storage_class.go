package hostedcluster

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	controlPlaneOperatorSupportsEtcdStorageClassMigrationLabel = "io.openshift.hypershift.control-plane-operator-supports-etcd-storageclass-migration"

	// StorageClasses are not watched, so a missing one is looked up again after this interval.
	etcdStorageClassRecheck = time.Minute

	// mainEtcdStorageKey identifies the main etcd StorageClass in etcdStorageClasses. Shard names
	// are DNS labels, so they cannot be empty.
	mainEtcdStorageKey = ""
)

// etcdStorageClasses returns the StorageClass requested for the main etcd volumes and the
// override of each PersistentVolume shard, keyed by shard name and mainEtcdStorageKey. An empty
// value means the default StorageClass for the main volumes, and the main StorageClass for a shard.
func etcdStorageClasses(managed *hyperv1.ManagedEtcdSpec) map[string]string {
	classes := map[string]string{mainEtcdStorageKey: ""}
	if pv := managed.Storage.PersistentVolume; pv != nil {
		classes[mainEtcdStorageKey] = ptr.Deref(pv.StorageClassName, "")
	}
	for _, shard := range managed.Shards {
		if shard.Storage.Type == hyperv1.EmptyDirEtcdShardStorage {
			continue
		}
		classes[shard.Name] = shard.Storage.PersistentVolume.StorageClassName
	}
	return classes
}

// pendingEtcdStorageClasses returns, sorted, the StorageClasses that the HostedCluster requests
// and the HostedControlPlane does not have yet. It is empty when no change is pending.
func pendingEtcdStorageClasses(hc *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane) []string {
	if hc.Spec.Etcd.ManagementType != hyperv1.Managed || hc.Spec.Etcd.Managed == nil || hcp == nil || hcp.Spec.Etcd.Managed == nil {
		return nil
	}
	requested, effective := etcdStorageClasses(hc.Spec.Etcd.Managed), etcdStorageClasses(hcp.Spec.Etcd.Managed)
	pending := sets.New[string]()
	for key, class := range requested {
		current, found := effective[key]
		// A new shard is not a migration, and an empty class cannot be requested on an existing one.
		if found && class != "" && class != current {
			pending.Insert(class)
		}
	}
	if pending.Len() == 0 {
		return nil
	}
	return sets.List(pending)
}

// preserveEtcdStorageClass adjusts desired so that writing it over existing never removes a
// StorageClass (rejected by the API), and only changes or adds one when allowed. Older control plane
// operators would fail on the immutable StatefulSet volumeClaimTemplates. A nil existing means the
// HostedControlPlane is new, so desired is left untouched.
func preserveEtcdStorageClass(existing, desired *hyperv1.ManagedEtcdSpec, allowed bool) {
	if existing == nil {
		return
	}
	if pv := desired.Storage.PersistentVolume; pv != nil {
		var current *string
		if existing.Storage.PersistentVolume != nil {
			current = existing.Storage.PersistentVolume.StorageClassName
		}
		if !allowed || (pv.StorageClassName == nil && current != nil) {
			pv.StorageClassName = current
		}
	}
	for i := range desired.Shards {
		shard := &desired.Shards[i]
		index := slices.IndexFunc(existing.Shards, func(s hyperv1.ManagedEtcdShardSpec) bool { return s.Name == shard.Name })
		if index < 0 || shard.Storage.Type == hyperv1.EmptyDirEtcdShardStorage {
			continue
		}
		current := existing.Shards[index].Storage.PersistentVolume.StorageClassName
		if !allowed || (shard.Storage.PersistentVolume.StorageClassName == "" && current != "") {
			shard.Storage.PersistentVolume.StorageClassName = current
		}
	}
}

// missingStorageClasses returns the StorageClasses in names that do not exist on the management cluster.
func (r *HostedClusterReconciler) missingStorageClasses(ctx context.Context, names []string) ([]string, error) {
	var missing []string
	for _, name := range names {
		// Uncached: a cache would watch every StorageClass for a check that is rarely needed.
		if err := r.APIReader.Get(ctx, client.ObjectKey{Name: name}, &storagev1.StorageClass{}); err != nil {
			if !apierrors.IsNotFound(err) {
				return nil, fmt.Errorf("failed to get StorageClass %s: %w", name, err)
			}
			missing = append(missing, name)
		}
	}
	return missing, nil
}

// etcdStorageClassChangeAllowed reports whether a StorageClass change requested on the HostedCluster
// can be written to the HostedControlPlane, and how long to wait before checking again when it cannot.
// A failed check also returns a recheck, because a caller that only logs the error would otherwise
// hold the change until an unrelated event. It also reports a pending change in the
// EtcdStorageClassUpToDate condition.
func (r *HostedClusterReconciler) etcdStorageClassChangeAllowed(ctx context.Context, hc *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane,
	namespace, cpoImage string, cpoSupportsMigration bool) (allowed bool, recheck *time.Duration, err error) {
	pending := pendingEtcdStorageClasses(hc, hcp)
	if len(pending) == 0 {
		return false, nil, nil
	}
	state := etcdStorageClassHoldState{gateEnabled: r.EnableEtcdStorageClassMigration, cpoSupports: cpoSupportsMigration}
	if state.gateEnabled && state.cpoSupports {
		if state.cpoRolledOut, err = r.controlPlaneOperatorRolledOut(ctx, namespace, cpoImage); err != nil {
			return false, ptr.To(etcdStorageClassRecheck), r.etcdStorageClassCheckFailed(ctx, hc, pending, err)
		}
		if !state.cpoRolledOut {
			recheck = ptr.To(controlPlaneOperatorRolloutRecheck)
		} else {
			if state.missing, err = r.missingStorageClasses(ctx, pending); err != nil {
				return false, ptr.To(etcdStorageClassRecheck), r.etcdStorageClassCheckFailed(ctx, hc, pending, err)
			}
			if len(state.missing) > 0 {
				recheck = ptr.To(etcdStorageClassRecheck)
			}
		}
	}
	allowed = state.gateEnabled && state.cpoSupports && state.cpoRolledOut && len(state.missing) == 0
	if allowed {
		// The change is written in this reconcile, and the control plane operator reports from then on.
		// Until it does, this replaces the reason of an earlier hold, such as a missing StorageClass.
		return true, nil, r.setHostedClusterCondition(ctx, hc, metav1.Condition{
			Type:               string(hyperv1.EtcdStorageClassUpToDate),
			Status:             metav1.ConditionFalse,
			Reason:             hyperv1.EtcdStorageClassMigratingReason,
			Message:            fmt.Sprintf("Requested etcd StorageClass %s is being applied to the control plane", strings.Join(pending, ", ")),
			ObservedGeneration: hc.Generation,
		})
	}
	err = r.setHostedClusterCondition(ctx, hc, state.condition(hc, pending))
	if err != nil && recheck == nil {
		recheck = ptr.To(etcdStorageClassRecheck)
	}
	return false, recheck, err
}

// etcdStorageClassCheckFailed reports a request whose checks failed as Unknown for the current
// generation, so that an earlier True does not stand for it, and returns err with any status error.
// The message is fixed because error text can differ on each retry, and every status write triggers
// a reconcile.
func (r *HostedClusterReconciler) etcdStorageClassCheckFailed(ctx context.Context, hc *hyperv1.HostedCluster, pending []string, err error) error {
	return errors.Join(err, r.setHostedClusterCondition(ctx, hc, metav1.Condition{
		Type:               string(hyperv1.EtcdStorageClassUpToDate),
		Status:             metav1.ConditionUnknown,
		Reason:             hyperv1.StatusUnknownReason,
		Message:            fmt.Sprintf("Requested etcd StorageClass %s could not be checked, see the HyperShift Operator logs", strings.Join(pending, ", ")),
		ObservedGeneration: hc.Generation,
	}))
}

// etcdStorageClassHoldState records why a requested StorageClass is held back.
type etcdStorageClassHoldState struct {
	gateEnabled, cpoSupports, cpoRolledOut bool
	missing                                []string
}

func (s etcdStorageClassHoldState) condition(hc *hyperv1.HostedCluster, pending []string) metav1.Condition {
	requested := strings.Join(pending, ", ")
	condition := metav1.Condition{
		Type:               string(hyperv1.EtcdStorageClassUpToDate),
		ObservedGeneration: hc.Generation,
		Status:             metav1.ConditionFalse,
		Reason:             hyperv1.EtcdStorageClassMigratingReason,
		Message:            fmt.Sprintf("Requested etcd StorageClass %s waits for the control plane operator rollout", requested),
	}
	switch {
	case !s.gateEnabled:
		condition.Reason = hyperv1.EtcdStorageClassMigrationDisabledReason
		condition.Message = fmt.Sprintf("Requested etcd StorageClass %s is not applied: the EtcdStorageClassMigration feature gate is not enabled on the HyperShift Operator", requested)
	case !s.cpoSupports:
		condition.Reason = hyperv1.UnsupportedControlPlaneOperatorReason
		condition.Message = fmt.Sprintf("Requested etcd StorageClass %s is not applied: the control plane operator image does not support etcd StorageClass migration or its labels could not be read", requested)
	case len(s.missing) > 0:
		condition.Reason = hyperv1.EtcdStorageClassMigrationBlockedReason
		condition.Message = fmt.Sprintf("Requested etcd StorageClass %s is not applied: StorageClass %s does not exist on the management cluster", requested, strings.Join(s.missing, ", "))
	}
	return condition
}

// setHostedClusterCondition writes condition to the HostedCluster status when it changed.
func (r *HostedClusterReconciler) setHostedClusterCondition(ctx context.Context, hc *hyperv1.HostedCluster, condition metav1.Condition) error {
	original := hc.DeepCopy()
	if !meta.SetStatusCondition(&hc.Status.Conditions, condition) {
		return nil
	}
	// Not statuspatching: its re-fetch leaves hc stale, failing later status writes in this
	// reconcile. Patch a copy so the response does not drop in-memory spec mutations.
	updated := hc.DeepCopy()
	if err := r.Client.Status().Patch(ctx, updated, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("failed to update %s condition: %w", condition.Type, err)
	}
	// The optimistic lock proves hc was current, so later writes can build on the new version.
	hc.ResourceVersion = updated.ResourceVersion
	return nil
}

// propagateEtcdStorageClassCondition copies EtcdStorageClassUpToDate from the HCP, removing it when
// the HCP does not report it. While a change is pending, or the HCP condition predates the current
// HCP spec, it describes an old StorageClass, so the HostedCluster one is left alone.
func propagateEtcdStorageClassCondition(hc *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane) {
	if len(pendingEtcdStorageClasses(hc, hcp)) > 0 {
		return
	}
	if hcp != nil {
		if condition := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.EtcdStorageClassUpToDate)); condition != nil {
			if condition.ObservedGeneration < hcp.Generation {
				return
			}
			propagated := *condition
			propagated.ObservedGeneration = hc.Generation
			meta.SetStatusCondition(&hc.Status.Conditions, propagated)
			return
		}
	}
	meta.RemoveStatusCondition(&hc.Status.Conditions, string(hyperv1.EtcdStorageClassUpToDate))
}
