package nodepool

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/upsert"
	supportutil "github.com/openshift/hypershift/support/util"

	agentv1 "github.com/openshift/cluster-api-provider-agent/api/v1beta1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"

	capiaws "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	capiazure "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	capigcp "sigs.k8s.io/cluster-api-provider-gcp/api/v1beta1"
	capikubevirt "sigs.k8s.io/cluster-api-provider-kubevirt/api/v1alpha1"
	capiopenstackv1beta2 "sigs.k8s.io/cluster-api-provider-openstack/api/v1beta2"
	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/go-logr/logr"
)

const (
	interruptibleInstanceLabel = "hypershift.openshift.io/interruptible-instance"
	// globalPSNodeLabel is the label applied to Nodes to indicate they are eligible for
	// the GlobalPullSecret DaemonSet. Only Replace (MachineDeployment) nodes get this label;
	// InPlace (MachineSet) nodes are excluded to avoid conflicts with Machine Config Daemon.
	globalPSNodeLabel = "hypershift.openshift.io/nodepool-globalps-enabled"
)

// CAPI Knows how to reconcile all the CAPI resources for a unique token.
// TODO(alberto): consider stronger decoupling from Token by making it an interface
// and let nodepool, hostedcluster, and client be fields of CAPI / interface methods.
type CAPI struct {
	*Token
	capiClusterName       string
	scaleFromZeroPlatform hyperv1.PlatformType
	awsNICCheck           awsNetworkInterfaceTypeCheck
	upsert.ApplyProvider

	// ignitionPayloadConsumerActive is true on the IgnitionPayloadSystem (gate-ON) path, where the
	// IgnitionPayload consumer — not the legacy Token — owns userdata generation and naming for the
	// NodePool. When true, CAPI bypasses the legacy hash-driven bootstrap re-point entirely and
	// instead points Machines at userDataSecretNameOverride (the name the consumer decided via
	// adoption). When false (gate-OFF) every consumer branch is skipped, so the legacy path is
	// byte-for-byte unchanged. These fields live on CAPI — their only producer is the consumer and
	// their only consumer is CAPI; the legacy Token is not involved on this path.
	ignitionPayloadConsumerActive bool
	// userDataSecretNameOverride is the userdata Secret name the consumer decided for this NodePool
	// (the adopted legacy name, or the canonical <ignitionpayload-name>-<rolloutGeneration>). An empty
	// value on the gate-ON path means no payload is published yet, so CAPI leaves the existing
	// DataSecretName untouched and the reconcile requeues. Ignored when ignitionPayloadConsumerActive
	// is false.
	userDataSecretNameOverride string
	// inPlaceConfigVersionOverride is the config version HCCO's in-place upgrader keys on
	// (token-<machineSet>-<configVersion>), set on the gate-ON path to status.current.configHash for a
	// genuine InPlace rollout. It is deliberately empty during adoption so CAPI does NOT re-stamp the
	// MachineSet targetConfigVersion annotation (which would reboot the pool's already-joined nodes).
	// Ignored when ignitionPayloadConsumerActive is false.
	inPlaceConfigVersionOverride string
	// hasExistingWorkload reports whether the pool's live CAPI workload (and its bootstrap reference)
	// already exists. While the consumer has not yet published a payload for the current spec, a
	// brand-new pool must wait for its first publish (the CAPI webhook rejects an empty bootstrap
	// reference), but an existing workload keeps reconciling: only spec propagation is held back (see
	// consumerHoldsSpecPropagation), so replicas, autoscaler bounds, MachineHealthChecks, and status
	// keep working while the payload is pending.
	hasExistingWorkload bool
}

// consumerHoldsSpecPropagation reports whether the IgnitionPayload consumer is between write passes:
// the payload for the NodePool's current spec is not published yet (the userdata override is empty),
// so a version or config change must not reach the workload's template — machines created from it
// would run the new version against the old payload's config. Existing machines' bootstrap name is
// left untouched either way (the gate-ON branches in the propagate functions), and everything else
// reconciles normally; the hold lifts once the consumer's decision publishes the new payload.
func (c *CAPI) consumerHoldsSpecPropagation() bool {
	return c.ignitionPayloadConsumerActive && c.userDataSecretNameOverride == ""
}

// hasStatusCapacity checks if a machine template has Status.Capacity populated
// by the infrastructure provider (native scale-from-zero support).
func hasStatusCapacity(template client.Object) bool {
	switch t := template.(type) {
	case *capiaws.AWSMachineTemplate:
		return len(t.Status.Capacity) > 0
	case *capiazure.AzureMachineTemplate:
		return len(t.Status.Capacity) > 0
	}
	return false
}

func newCAPI(token *Token, capiClusterName string) (*CAPI, error) {
	if token == nil {
		return nil, fmt.Errorf("token can not be nil")
	}

	if capiClusterName == "" {
		return nil, fmt.Errorf("capiClusterName can not be empty")
	}

	return &CAPI{
		Token:           token,
		capiClusterName: capiClusterName,
		ApplyProvider:   upsert.NewApplyProvider(false),
	}, nil
}

func (c *CAPI) Reconcile(ctx context.Context) error {
	log := ctrl.LoggerFrom(ctx)

	nodePool := c.nodePool
	// A cached MachineSet list can lag a parent reference change. In the guarded
	// AWS path, never prune a competing template before checking the parent.
	if c.awsNICCheck.guard == nil && c.awsNICCheck.lookupErr == nil {
		if err := c.cleanupMachineTemplates(ctx, log, nodePool, c.controlplaneNamespace, ""); err != nil {
			return err
		}
	}

	if c.nodePool.Spec.Platform.Type == hyperv1.AWSPlatform {
		if err := c.reconcileAWSMachines(ctx); err != nil {
			return err
		}
	}

	//  Reconcile (Platform)MachineTemplate.
	template, err := c.machineTemplateBuilders(ctx)
	if err != nil {
		return err
	}

	if result, err := c.ApplyManifest(ctx, c.Client, template); err != nil {
		return err
	} else {
		log.Info("Reconciled Machine template", "result", result)
	}

	// Check if platform machine template needs to be updated.
	targetMachineTemplate := template.GetName()
	if isUpdatingMachineTemplate(nodePool, targetMachineTemplate) {
		// TODO (alberto): deocuple all conditions handling from this file into nodepool_controller.go dedicated function.
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolUpdatingPlatformMachineTemplateConditionType,
			Status:             corev1.ConditionTrue,
			Reason:             hyperv1.AsExpectedReason,
			Message:            fmt.Sprintf("platform machine template update in progress. Target template: %s", targetMachineTemplate),
			ObservedGeneration: nodePool.Generation,
		})
		log.Info("NodePool machine template is updating",
			"current", nodePool.GetAnnotations()[nodePoolAnnotationPlatformMachineTemplate],
			"target", targetMachineTemplate)
	} else {
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolUpdatingPlatformMachineTemplateConditionType,
			Status:             corev1.ConditionFalse,
			Reason:             hyperv1.AsExpectedReason,
			ObservedGeneration: nodePool.Generation,
		})
	}

	if err := c.reconcileMachineTemplateParent(ctx, log, template); err != nil {
		return err
	}

	mhc := c.machineHealthCheck()
	if nodePool.Spec.Management.AutoRepair {
		if c := FindStatusCondition(nodePool.Status.Conditions, hyperv1.NodePoolReachedIgnitionEndpoint); c == nil || c.Status != corev1.ConditionTrue {
			log.Info("ReachedIgnitionEndpoint is false, MachineHealthCheck won't be created until this is true")
			return nil
		}

		if result, err := ctrl.CreateOrUpdate(ctx, c.Client, mhc, func() error {
			return c.reconcileMachineHealthCheck(ctx, mhc)
		}); err != nil {
			return fmt.Errorf("failed to reconcile MachineHealthCheck %q: %w",
				client.ObjectKeyFromObject(mhc).String(), err)
		} else {
			log.Info("Reconciled MachineHealthCheck", "result", result)
		}
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolAutorepairEnabledConditionType,
			Status:             corev1.ConditionTrue,
			Reason:             hyperv1.AsExpectedReason,
			ObservedGeneration: nodePool.Generation,
		})

		// When MHC RemediationAllowed is False, override the Ready condition to signal
		// that auto-repair is blocked because too many machines are unhealthy.
		if remediationAllowed := findMHCRemediationAllowedCondition(mhc.Status.Conditions); remediationAllowed != nil {
			if remediationAllowed.Status == metav1.ConditionFalse {
				SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
					Type:               hyperv1.NodePoolReadyConditionType,
					Status:             corev1.ConditionFalse,
					Reason:             remediationAllowed.Reason,
					Message:            remediationAllowed.Message,
					ObservedGeneration: nodePool.Generation,
				})
			}
		}
	} else {
		err := c.Get(ctx, client.ObjectKeyFromObject(mhc), mhc)
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		if err == nil {
			if err := c.Delete(ctx, mhc); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolAutorepairEnabledConditionType,
			Status:             corev1.ConditionFalse,
			Reason:             hyperv1.AsExpectedReason,
			ObservedGeneration: nodePool.Generation,
		})
	}

	// Reconcile spot-specific MachineHealthCheck when spot instances are enabled
	spotMHC := c.spotMachineHealthCheck()
	if isSpotEnabled(nodePool) {
		if result, err := ctrl.CreateOrUpdate(ctx, c.Client, spotMHC, func() error {
			return c.reconcileSpotMachineHealthCheck(ctx, spotMHC)
		}); err != nil {
			return fmt.Errorf("failed to reconcile spot MachineHealthCheck %q: %w",
				client.ObjectKeyFromObject(spotMHC).String(), err)
		} else {
			log.Info("Reconciled spot MachineHealthCheck", "result", result)
		}
	} else {
		// Delete spot MHC if spot is not enabled
		err := c.Get(ctx, client.ObjectKeyFromObject(spotMHC), spotMHC)
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		if err == nil {
			if err := c.Delete(ctx, spotMHC); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
	}

	return nil
}

func (c *CAPI) reconcileMachineTemplateParent(ctx context.Context, log logr.Logger, template client.Object) error {
	if c.nodePool.Spec.Management.UpgradeType == hyperv1.UpgradeTypeInPlace {
		ms := c.machineSet()
		if result, err := c.reconcileWorkload(ctx, ms, func() error {
			return c.reconcileMachineSet(
				ctx,
				ms,
				template)
		}); err != nil {
			return fmt.Errorf("failed to reconcile MachineSet %q: %w",
				client.ObjectKeyFromObject(ms).String(), err)
		} else {
			log.Info("Reconciled MachineSet", "result", result)
		}
	}

	if c.nodePool.Spec.Management.UpgradeType == hyperv1.UpgradeTypeReplace {
		md := c.machineDeployment()
		if result, err := c.reconcileWorkload(ctx, md, func() error {
			return c.reconcileMachineDeployment(
				ctx,
				log,
				md,
				template)
		}); err != nil {
			return fmt.Errorf("failed to reconcile MachineDeployment %q: %w",
				client.ObjectKeyFromObject(md).String(), err)
		} else {
			log.Info("Reconciled MachineDeployment", "result", result)
		}
	}

	if c.awsNICCheck.guard != nil {
		return c.cleanupMachineTemplates(ctx, log, c.nodePool, c.controlplaneNamespace, template.GetName())
	}
	return nil
}

// reconcileWorkload keeps NodePool rollout tracking consistent with the workload
// write. The mutation can advance or clear rollout annotations and status, and
// the main reconciler patches the NodePool even when CAPI reconciliation fails.
// Restore those mutations on failure so a retry cannot treat an unpropagated
// target as an active or completed rollout.
func (c *CAPI) reconcileWorkload(ctx context.Context, workload client.Object, mutate controllerutil.MutateFn) (controllerutil.OperationResult, error) {
	originalNodePool := c.nodePool.DeepCopy()
	var result controllerutil.OperationResult
	var err error
	if guard := c.awsNICCheck.guard; guard != nil {
		result, err = c.reconcileGuardedAWSWorkload(ctx, guard, workload, mutate)
	} else {
		result, err = controllerutil.CreateOrPatch(ctx, c.Client, workload, mutate)
	}
	if err != nil {
		*c.nodePool = *originalNodePool
	}
	return result, err
}

// Reconcile from a fresh copy so unrelated concurrent fields are preserved. A change
// to the parent identity or reference invalidates the template used to render this pass.
func (c *CAPI) reconcileGuardedAWSWorkload(ctx context.Context, guard *awsTemplateWriteGuard, workload client.Object, mutate controllerutil.MutateFn) (controllerutil.OperationResult, error) {
	key := client.ObjectKeyFromObject(workload)
	current, err := readAWSTemplateParent(ctx, guard.reader, key, workload)
	if err != nil {
		return controllerutil.OperationResultNone, err
	}
	if current != guard.parent {
		return controllerutil.OperationResultNone, fmt.Errorf("AWS machine template parent %s changed since the network interface check", key)
	}
	before := workload.DeepCopyObject().(client.Object)
	if err := mutate(); err != nil {
		return controllerutil.OperationResultNone, err
	}
	if current.exists && equality.Semantic.DeepEqual(before, workload) {
		return controllerutil.OperationResultNone, nil
	}
	// An authoritative NotFound permits repairing a dangling reference, but a
	// template restored in the meantime may carry an interface value to preserve.
	if guard.template == nil && current.ref.Name != "" {
		restored, err := guard.readReferencedTemplate(ctx, key.Namespace)
		if err != nil {
			return controllerutil.OperationResultNone, err
		}
		if restored != nil {
			return controllerutil.OperationResultNone, fmt.Errorf("referenced AWSMachineTemplate %s appeared since the network interface check", restored.Name)
		}
	}
	if guard.target != nil {
		// This is a last look, not a cross-object transaction: the HC can still
		// change after this GET. Do not repeat the release or provider lookups.
		hc := &hyperv1.HostedCluster{}
		if err := guard.reader.Get(ctx, client.ObjectKeyFromObject(c.hostedCluster), hc); err != nil {
			return controllerutil.OperationResultNone, fmt.Errorf("rechecking desired control plane release: %w", err)
		}
		if controlPlaneTarget(hc) != *guard.target {
			return controllerutil.OperationResultNone, fmt.Errorf("HostedCluster %s target changed since the network interface check", client.ObjectKeyFromObject(hc))
		}
	}
	// Create cannot overwrite a parent that appeared after NotFound. A patch
	// must match the resourceVersion of the exact parent checked above.
	if !current.exists {
		if err := c.Create(ctx, workload); err != nil {
			return controllerutil.OperationResultNone, err
		}
		return controllerutil.OperationResultCreated, nil
	}
	if err := c.Patch(ctx, workload, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return controllerutil.OperationResultNone, err
	}
	return controllerutil.OperationResultUpdated, nil
}

func (c *CAPI) cleanupMachineTemplates(ctx context.Context, log logr.Logger, nodePool *hyperv1.NodePool, controlPlaneNamespace, activeTemplate string) error {
	// list machineSets
	machineSets := &capiv1.MachineSetList{}
	if err := c.Client.List(ctx, machineSets, client.InNamespace(controlPlaneNamespace)); err != nil {
		return fmt.Errorf("failed to list machineSets: %w", err)
	}

	// filter machineSets owned by this nodePool.
	nodePoolKey := client.ObjectKeyFromObject(nodePool).String()
	filtered := make([]*capiv1.MachineSet, 0, len(machineSets.Items))
	for idx := range machineSets.Items {
		ms := &machineSets.Items[idx]
		// skip if machineSet doesn't belong to the nodePool
		if ms.Annotations[nodePoolAnnotation] != nodePoolKey {
			continue
		}

		filtered = append(filtered, ms)
	}

	if len(filtered) == 0 {
		// initial machineSet has not been created.
		log.Info("initial machineSet has not been created.")
		return nil
	}

	ref := filtered[0].Spec.Template.Spec.InfrastructureRef
	machineTemplates := new(unstructured.UnstructuredList)
	// v1beta2 ContractVersionedObjectReference has no APIVersion; reconstruct from scheme.
	versions := api.Scheme.VersionsForGroupKind(schema.GroupKind{Group: ref.APIGroup, Kind: ref.Kind})
	if len(versions) == 0 {
		return fmt.Errorf("no versions registered for GroupKind %s/%s", ref.APIGroup, ref.Kind)
	}
	apiVersion := schema.GroupVersion{Group: ref.APIGroup, Version: versions[0].Version}.String()
	machineTemplates.SetAPIVersion(apiVersion)
	machineTemplates.SetKind(ref.Kind)
	if err := c.List(ctx, machineTemplates, client.InNamespace(controlPlaneNamespace)); err != nil {
		return fmt.Errorf("failed to list MachineTemplates: %w", err)
	}

	// delete old machine templates not currently referenced by any machineSet.
	for _, mt := range machineTemplates.Items {
		if mt.GetName() == activeTemplate {
			continue
		}
		// skip if MachineTempalte doesn't belong to the nodePool.
		if mt.GetAnnotations()[nodePoolAnnotation] != nodePoolKey {
			continue
		}

		shouldDelete := true
		for _, ms := range filtered {
			if mt.GetName() == ms.Spec.Template.Spec.InfrastructureRef.Name {
				shouldDelete = false
				break
			}
		}

		if shouldDelete {
			log.Info("deleting machineTemplate", "name", mt.GetName())
			if err := c.Client.Delete(ctx, &mt); err != nil {
				return fmt.Errorf("failed to delete MachineTemplate %s: %w", mt.GetName(), err)
			}
		}
	}

	return nil
}

func deleteMachineDeployment(ctx context.Context, c client.Client, md *capiv1.MachineDeployment) error {
	// TODO(alberto): why do we need to fetch the object and check the DeletionTimestamp first?
	// isn't Delete a no-op if the object is already deleting?
	// This is kept like this for now to contain the scope of the refactor and avoid backward compatibility issues.
	err := c.Get(ctx, client.ObjectKeyFromObject(md), md)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("error getting MachineDeployment: %w", err)
	}
	if md.DeletionTimestamp != nil {
		return nil
	}
	err = c.Delete(ctx, md)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("error deleting MachineDeployment: %w", err)
	}
	return nil
}

func (c *CAPI) pauseMachineDeployment(ctx context.Context) error {
	md := c.machineDeployment()
	err := c.Get(ctx, client.ObjectKeyFromObject(md), md)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("error getting MachineDeployment: %w", err)
	}
	if md.Annotations == nil {
		md.Annotations = make(map[string]string)
	}
	// FIXME: In future we may want to use the spec field instead
	// https://github.com/kubernetes-sigs/cluster-api/issues/6966
	md.Annotations[capiv1.PausedAnnotation] = "true"
	return c.Update(ctx, md)
}

func deleteMachineSet(ctx context.Context, c client.Client, ms *capiv1.MachineSet) error {
	// TODO(alberto): why do we need to fetch the object and check the DeletionTimestamp first?
	// isn't Delete a no-op if the object is already deleting?
	// This is kept like this for now to contain the scope of the refactor and avoid backward compatibility issues.
	err := c.Get(ctx, client.ObjectKeyFromObject(ms), ms)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("error getting MachineSet: %w", err)
	}
	if ms.DeletionTimestamp != nil {
		return nil
	}
	err = c.Delete(ctx, ms)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("error deleting MachineSet: %w", err)
	}
	return nil
}

func (c *CAPI) Pause(ctx context.Context) error {
	// Pause MachineSet
	if err := c.pauseMachineSet(ctx); err != nil {
		return fmt.Errorf("error pausing MachineSet: %w", err)
	}

	// Pause MachineDeployment
	if err := c.pauseMachineDeployment(ctx); err != nil {
		return fmt.Errorf("error pausing MachineDeployment: %w", err)
	}

	return nil
}

func (c *CAPI) pauseMachineSet(ctx context.Context) error {
	ms := c.machineSet()
	err := c.Get(ctx, client.ObjectKeyFromObject(ms), ms)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("error getting MachineSet: %w", err)
	}
	if ms.Annotations == nil {
		ms.Annotations = make(map[string]string)
	}
	// FIXME: In future we may want to use the spec field instead
	// https://github.com/kubernetes-sigs/cluster-api/issues/6966
	// TODO: Also for paused to be complete we will need to pause all MHC if autorepair
	// is enabled and remove the autoscaling labels from the MachineDeployment / Machineset
	ms.Annotations[capiv1.PausedAnnotation] = "true"
	return c.Update(ctx, ms)
}

func deleteMachineHealthCheck(ctx context.Context, c client.Client, mhc *capiv1.MachineHealthCheck) error {
	// TODO(alberto): why do we need to fetch the object and check the DeletionTimestamp first?
	// isn't Delete a no-op if the object is already deleting?
	// This is kept like this for now to contain the scope of the refactor and avoid backward compatibility issues.
	err := c.Get(ctx, client.ObjectKeyFromObject(mhc), mhc)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("error getting MachineHealthCheck: %w", err)
	}
	if mhc.DeletionTimestamp != nil {
		return nil
	}
	err = c.Delete(ctx, mhc)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("error deleting MachineHealthCheck: %w", err)
	}
	return nil
}

func (c *CAPI) reconcileMachineDeployment(ctx context.Context, log logr.Logger,
	machineDeployment *capiv1.MachineDeployment,
	machineTemplateCR client.Object,
) error {
	nodePool := c.nodePool
	capiClusterName := c.capiClusterName

	c.setMachineDeploymentMetadata(machineDeployment, capiClusterName)

	machineDeployment.Spec.ClusterName = capiClusterName
	resourcesName := generateName(capiClusterName, nodePool.Spec.ClusterName, nodePool.GetName())
	// Rebuild the selector deterministically on every reconcile instead of mutating it in place.
	// The template labels below are always reassigned from scratch, so appending to the selector
	// map would let a stale key linger: if resourcesName ever changes (e.g. after an infraID
	// change), the old key stays in the selector while the template only carries the new one. The
	// selector then matches zero Machines, which drives the MachineSet controller to create
	// Machines without bound. Assigning a fresh map keeps the selector a strict subset of the
	// template labels on every reconcile.
	machineDeployment.Spec.Selector.MatchLabels = map[string]string{
		capiv1.ClusterNameLabel: capiClusterName,
		resourcesName:           resourcesName,
	}

	gvk, err := apiutil.GVKForObject(machineTemplateCR, api.Scheme)
	if err != nil {
		return err
	}
	machineDeployment.Spec.Template = capiv1.MachineTemplateSpec{
		ObjectMeta: capiv1.ObjectMeta{
			Labels: map[string]string{
				resourcesName:           resourcesName,
				capiv1.ClusterNameLabel: capiClusterName,
			},
			// Annotations here propagate down to Machines
			// https://cluster-api.sigs.k8s.io/developer/architecture/controllers/metadata-propagation.html#machinedeployment.
			Annotations: map[string]string{
				nodePoolAnnotation:                       client.ObjectKeyFromObject(nodePool).String(),
				hyperv1.NodePoolReleaseVersionAnnotation: c.Version(),
			},
		},
		Spec: capiv1.MachineSpec{
			ClusterName: capiClusterName,
			Bootstrap: capiv1.Bootstrap{
				DataSecretName: machineDeployment.Spec.Template.Spec.Bootstrap.DataSecretName,
			},
			InfrastructureRef: capiv1.ContractVersionedObjectReference{
				Kind:     gvk.Kind,
				APIGroup: gvk.Group,
				Name:     machineDeployment.Spec.Template.Spec.InfrastructureRef.Name,
			},
			Version: machineDeployment.Spec.Template.Spec.Version,
			Deletion: capiv1.MachineDeletionSpec{
				NodeDrainTimeoutSeconds:        durationToSeconds(nodePool.Spec.NodeDrainTimeout),
				NodeVolumeDetachTimeoutSeconds: durationToSeconds(nodePool.Spec.NodeVolumeDetachTimeout),
			},
		},
	}

	// This label must be on the MachineDeployment template so the spot MHC can select machines
	if isSpotEnabled(nodePool) {
		machineDeployment.Spec.Template.Labels[interruptibleInstanceLabel] = ""
	}

	setMachineDeploymentFailureDomain(c.nodePool, machineDeployment)

	if err := c.propagateLabelsAndTaintsToMachines(ctx, log, machineDeployment); err != nil {
		return err
	}

	machineDeployment.Spec.Rollout.Strategy.Type = capiv1.MachineDeploymentRolloutStrategyType(nodePool.Spec.Management.Replace.Strategy)
	if nodePool.Spec.Management.Replace.RollingUpdate != nil {
		machineDeployment.Spec.Rollout.Strategy.RollingUpdate = capiv1.MachineDeploymentRolloutStrategyRollingUpdate{
			MaxUnavailable: nodePool.Spec.Management.Replace.RollingUpdate.MaxUnavailable,
			MaxSurge:       nodePool.Spec.Management.Replace.RollingUpdate.MaxSurge,
		}
	}

	scaleFromZeroSupported := hasStatusCapacity(machineTemplateCR) || nodePool.Spec.Platform.Type == c.scaleFromZeroPlatform
	setMachineDeploymentReplicas(nodePool, machineDeployment, scaleFromZeroSupported)

	if updated := c.propagateVersionAndTemplate(log, machineDeployment, machineTemplateCR); updated {
		return nil
	}

	c.reconcileMachineDeploymentStatus(ctx, log, machineDeployment, machineTemplateCR)

	return nil
}

func (c *CAPI) setMachineDeploymentMetadata(machineDeployment *capiv1.MachineDeployment, capiClusterName string) {
	if machineDeployment.GetAnnotations() == nil {
		machineDeployment.Annotations = map[string]string{}
	}
	machineDeployment.Annotations[nodePoolAnnotation] = client.ObjectKeyFromObject(c.nodePool).String()
	delete(machineDeployment.Annotations, capiv1.PausedAnnotation)
	if machineDeployment.GetLabels() == nil {
		machineDeployment.Labels = map[string]string{}
	}
	machineDeployment.Labels[capiv1.ClusterNameLabel] = capiClusterName
}

func setMachineDeploymentFailureDomain(nodePool *hyperv1.NodePool, machineDeployment *capiv1.MachineDeployment) {
	// The CAPI provider for OpenStack uses the FailureDomain field to set the availability zone.
	if nodePool.Spec.Platform.Type == hyperv1.OpenStackPlatform && nodePool.Spec.Platform.OpenStack != nil {
		if nodePool.Spec.Platform.OpenStack.AvailabilityZone != "" {
			machineDeployment.Spec.Template.Spec.FailureDomain = nodePool.Spec.Platform.OpenStack.AvailabilityZone
		}
	}
	// The CAPI provider for GCP uses the FailureDomain field to set the zone.
	if nodePool.Spec.Platform.Type == hyperv1.GCPPlatform && nodePool.Spec.Platform.GCP != nil {
		if nodePool.Spec.Platform.GCP.Zone != "" {
			machineDeployment.Spec.Template.Spec.FailureDomain = nodePool.Spec.Platform.GCP.Zone
		}
	}
}

// propagateLabelsAndTaintsToMachines propagates label/taints directly into Machines
// to avoid a NodePool label/taints change triggering a rolling upgrade.
// It only patches Machines returned by the List: a Machine that is deleted before
// it is patched is skipped, and it is never created. Machines that are already up
// to date are not patched. Failures for individual Machines do not stop the loop;
// they are returned together once every Machine has been processed.
// TODO(Alberto): drop this and rely on core in-place propagation once CAPI 1.4.0
// https://github.com/kubernetes-sigs/cluster-api/releases comes through the payload.
// https://issues.redhat.com/browse/HOSTEDCP-971
func (c *CAPI) propagateLabelsAndTaintsToMachines(ctx context.Context, log logr.Logger, machineDeployment *capiv1.MachineDeployment) error {
	nodePool := c.nodePool
	machineList := &capiv1.MachineList{}
	if err := c.List(ctx, machineList, client.InNamespace(machineDeployment.Namespace)); err != nil {
		return err
	}
	nodePoolKey := client.ObjectKeyFromObject(nodePool).String()
	taintsInJSON, err := taintsToJSON(nodePool.Spec.Taints)
	if err != nil {
		return fmt.Errorf("failed to serialize NodePool taints: %w", err)
	}
	var errs []error
	for _, machine := range machineList.Items {
		if nodePoolName := machine.GetAnnotations()[nodePoolAnnotation]; nodePoolName != nodePoolKey {
			continue
		}
		machineKey := client.ObjectKeyFromObject(&machine).String()

		original := machine.DeepCopy()
		if machine.Labels == nil {
			machine.Labels = make(map[string]string)
		}
		if machine.Annotations == nil {
			machine.Annotations = make(map[string]string)
		}

		for k, v := range nodePool.Spec.NodeLabels {
			labelKey := fmt.Sprintf("%s.%s", labelManagedPrefix, k)
			machine.Labels[labelKey] = v
		}

		// Propagate globalPS managed label to Machines so the HCCO Node controller
		// applies it to Nodes. This enables the GlobalPullSecret DaemonSet to
		// schedule on Replace nodes. Only AWS and Azure platforms support this.
		if nodePool.Spec.Platform.Type == hyperv1.AWSPlatform || nodePool.Spec.Platform.Type == hyperv1.AzurePlatform {
			globalPSLabelKey := fmt.Sprintf("%s.%s", labelManagedPrefix, globalPSNodeLabel)
			machine.Labels[globalPSLabelKey] = "true"
		}

		machine.Annotations[nodePoolAnnotationTaints] = taintsInJSON

		if equality.Semantic.DeepEqual(original, &machine) {
			log.Info("Reconciled Machine", "result", controllerutil.OperationResultNone)
			continue
		}

		// Patch instead of CreateOrPatch: a JSON merge patch never creates the
		// Machine if it was deleted after the List.
		if err := c.Patch(ctx, &machine, client.MergeFrom(original)); err != nil {
			if apierrors.IsNotFound(err) {
				log.Info("Machine no longer exists, skipping label and taint propagation", "machine", machineKey)
				continue
			}
			errs = append(errs, fmt.Errorf("failed to reconcile Machine %q: %w", machineKey, err))
			continue
		}
		log.Info("Reconciled Machine", "result", controllerutil.OperationResultUpdated)
	}
	return utilerrors.NewAggregate(errs)
}

// propagateVersionAndTemplate updates the MachineDeployment spec to match the
// desired version, bootstrap secret, and infrastructure template. It returns
// true when any spec field was changed, which signals the caller to skip status
// reconciliation for this cycle (the MachineDeployment needs to roll out before
// status can reflect the new state).
func (c *CAPI) propagateVersionAndTemplate(log logr.Logger, machineDeployment *capiv1.MachineDeployment, machineTemplateCR client.Object) bool {
	specUpdated := false

	// Version: compared against the MachineDeployment's current spec version.
	// A mismatch means a release upgrade is in progress. Held back while the consumer's payload for
	// the current spec is pending (consumerHoldsSpecPropagation): the template must not move to the
	// new version before its payload exists, or machines roll onto a version whose config they
	// cannot fetch.
	targetVersion := c.Version()
	if !c.consumerHoldsSpecPropagation() && targetVersion != machineDeployment.Spec.Template.Spec.Version {
		log.Info("Starting version update: Propagating new version to the MachineDeployment",
			"releaseImage", c.nodePool.Spec.Release.Image, "target", targetVersion)
		machineDeployment.Spec.Template.Spec.Version = targetVersion
		specUpdated = true
	}

	// Bootstrap secret. On the gate-ON IgnitionPayload path the consumer owns userdata naming
	// (adoption / canonical re-point), so bypass the legacy hash-driven state machine entirely and
	// point the MachineDeployment at the name the consumer decided. An empty override means no payload
	// is published yet — leave the existing DataSecretName untouched and let the reconcile requeue.
	if c.ignitionPayloadConsumerActive {
		if c.userDataSecretNameOverride != "" &&
			c.userDataSecretNameOverride != ptr.Deref(machineDeployment.Spec.Template.Spec.Bootstrap.DataSecretName, "") {
			log.Info("Re-pointing MachineDeployment at the IgnitionPayload userdata Secret",
				"current", machineDeployment.Spec.Template.Spec.Bootstrap.DataSecretName,
				"target", c.userDataSecretNameOverride)
			machineDeployment.Spec.Template.Spec.Bootstrap.DataSecretName = ptr.To(c.userDataSecretNameOverride)
			specUpdated = true
		}
	} else {
		// The secret name encodes the full config Hash() including
		// management-side content, so UserDataSecret().Name changes on any input
		// change — even management-side-only ones like HAProxy image bumps. We must
		// only propagate a new secret name when a spec-driven change occurred (version
		// upgrade or rollout config change), otherwise we'd point the MachineDeployment
		// at a secret that was never created (Token.isOutdated() skips creation for
		// management-side-only changes).
		versionChanged := specUpdated // at this point, specUpdated is true only if version changed
		currentRolloutConfigHash := c.nodePool.Annotations[nodePoolAnnotationCurrentRolloutConfig]
		rolloutConfigChanged := currentRolloutConfigHash != "" && c.RolloutHashWithoutVersion() != currentRolloutConfigHash
		inProgressRollout := c.rolloutTargetHash()
		revertPending := inProgressRollout != "" && c.RolloutHash() != inProgressRollout
		if versionChanged || rolloutConfigChanged || revertPending {
			_, effectiveUserData := c.secretsForHash(c.EffectiveHash())
			targetDataSecretName := effectiveUserData.Name
			if targetDataSecretName != ptr.Deref(machineDeployment.Spec.Template.Spec.Bootstrap.DataSecretName, "") {
				log.Info("New user data Secret has been generated",
					"current", machineDeployment.Spec.Template.Spec.Bootstrap.DataSecretName,
					"target", targetDataSecretName)
				machineDeployment.Spec.Template.Spec.Bootstrap.DataSecretName = ptr.To(targetDataSecretName)
				specUpdated = true
			}
			if c.nodePool.Annotations == nil {
				c.nodePool.Annotations = make(map[string]string)
			}
			c.nodePool.Annotations[nodePoolAnnotationInProgressRolloutConfig] = c.RolloutHash()
		}
		// Persist request identity with the bootstrap reference, including when
		// adopting an existing workload. This is metadata, not template content.
		if machineDeployment.Annotations == nil {
			machineDeployment.Annotations = make(map[string]string)
		}
		machineDeployment.Annotations[nodePoolAnnotationTargetRolloutConfig] = c.RolloutHash()
	}

	// Infrastructure template: compared against the MachineDeployment's current
	// infrastructure ref. A mismatch means a platform-level change (e.g. AMI,
	// instance type) requires new machines. Held back together with the version while the
	// consumer's payload is pending (consumerHoldsSpecPropagation), so a spec-driven roll never
	// reaches the workload before the payload it belongs to exists.
	if !c.consumerHoldsSpecPropagation() && machineTemplateCR.GetName() != machineDeployment.Spec.Template.Spec.InfrastructureRef.Name {
		log.Info("New machine template has been generated",
			"current", machineDeployment.Spec.Template.Spec.InfrastructureRef.Name,
			"target", machineTemplateCR.GetName())
		machineDeployment.Spec.Template.Spec.InfrastructureRef.Name = machineTemplateCR.GetName()
		specUpdated = true
	}

	return specUpdated
}

// propagateVersionAndTemplateToMachineSet is the MachineSet analog of
// propagateVersionAndTemplate. It follows the same structure — version check,
// bootstrap secret gated on spec-driven change, infrastructure template — and
// additionally sets in-place upgrade annotations on the MachineSet to signal
// the in-place upgrader. It returns true when any spec field was changed.
func (c *CAPI) propagateVersionAndTemplateToMachineSet(log logr.Logger, machineSet *capiv1.MachineSet, machineTemplateCR client.Object) bool {
	specUpdated := false

	// Version: compared against the MachineSet's current spec version. Held back while the
	// consumer's payload for the current spec is pending (consumerHoldsSpecPropagation): the
	// template must not move to the new version before its payload exists, or new machines boot a
	// version whose config they cannot fetch.
	targetVersion := c.Version()
	if !c.consumerHoldsSpecPropagation() && targetVersion != machineSet.Spec.Template.Spec.Version {
		log.Info("Starting version upgrade: Propagating new version to the MachineSet",
			"releaseImage", c.nodePool.Spec.Release.Image, "target", targetVersion)
		machineSet.Spec.Template.Spec.Version = targetVersion
		specUpdated = true
	}

	if c.ignitionPayloadConsumerActive {
		// Gate-ON: the consumer owns userdata naming. Re-point at the override when set (empty = no
		// payload yet, leave untouched). For InPlace, HCCO keys on the targetConfigVersion annotation
		// (token-<machineSet>-<configVersion>); stamp it only for a genuine rollout
		// (inPlaceConfigVersionOverride set) — during adoption it stays empty so already-joined nodes
		// are not rebooted. A brand-new MachineSet still gets its currentConfigVersion initialized so
		// the first in-place evaluation is a no-op.
		if machineSet.Annotations == nil {
			machineSet.Annotations = make(map[string]string)
		}
		if c.userDataSecretNameOverride != "" &&
			c.userDataSecretNameOverride != ptr.Deref(machineSet.Spec.Template.Spec.Bootstrap.DataSecretName, "") {
			log.Info("Re-pointing MachineSet at the IgnitionPayload userdata Secret",
				"current", machineSet.Spec.Template.Spec.Bootstrap.DataSecretName,
				"target", c.userDataSecretNameOverride)
			machineSet.Spec.Template.Spec.Bootstrap.DataSecretName = ptr.To(c.userDataSecretNameOverride)
			specUpdated = true
		}
		if c.inPlaceConfigVersionOverride != "" {
			machineSet.Annotations[nodePoolAnnotationTargetConfigVersion] = c.inPlaceConfigVersionOverride
			if _, ok := machineSet.Annotations[nodePoolAnnotationCurrentConfigVersion]; !ok {
				machineSet.Annotations[nodePoolAnnotationCurrentConfigVersion] = c.inPlaceConfigVersionOverride
			}
		}
	} else {
		// Bootstrap secret: same gate as propagateVersionAndTemplate — only propagate
		// when a spec-driven change occurred. See propagateVersionAndTemplate for
		// full rationale.
		versionChanged := specUpdated
		currentRolloutConfigHash := c.nodePool.Annotations[nodePoolAnnotationCurrentRolloutConfig]
		rolloutConfigChanged := currentRolloutConfigHash != "" && c.RolloutHashWithoutVersion() != currentRolloutConfigHash
		inProgressRollout := c.rolloutTargetHash()
		revertPending := inProgressRollout != "" && c.RolloutHash() != inProgressRollout
		if versionChanged || rolloutConfigChanged || revertPending {
			_, effectiveUserData := c.secretsForHash(c.EffectiveHash())
			targetDataSecretName := effectiveUserData.Name
			if targetDataSecretName != ptr.Deref(machineSet.Spec.Template.Spec.Bootstrap.DataSecretName, "") {
				if rolloutConfigChanged {
					log.Info("Starting config upgrade: Propagating new config to the MachineSet",
						"current", currentRolloutConfigHash, "target", c.RolloutHashWithoutVersion())
				}
				log.Info("New user data Secret has been generated",
					"current", machineSet.Spec.Template.Spec.Bootstrap.DataSecretName,
					"target", targetDataSecretName)
				machineSet.Spec.Template.Spec.Bootstrap.DataSecretName = ptr.To(targetDataSecretName)
				specUpdated = true
			}

			// In-place upgrade annotations (MachineSet-specific): signal the in-place
			// upgrader when a version or config change is detected. For brand-new
			// MachineSets, also initialize the current config version so the upgrade
			// is a no-op.
			targetConfigVersionHash := c.EffectiveHash()
			machineSet.Annotations[nodePoolAnnotationTargetConfigVersion] = targetConfigVersionHash
			if _, ok := machineSet.Annotations[nodePoolAnnotationCurrentConfigVersion]; !ok {
				machineSet.Annotations[nodePoolAnnotationCurrentConfigVersion] = targetConfigVersionHash
			}
			if c.nodePool.Annotations == nil {
				c.nodePool.Annotations = make(map[string]string)
			}
			c.nodePool.Annotations[nodePoolAnnotationInProgressRolloutConfig] = c.RolloutHash()
		}
		if machineSet.Annotations == nil {
			machineSet.Annotations = make(map[string]string)
		}
		machineSet.Annotations[nodePoolAnnotationTargetRolloutConfig] = c.RolloutHash()
	}

	// Infrastructure template: compared against the MachineSet's current
	// infrastructure ref. Held back together with the version while the consumer's payload is
	// pending (consumerHoldsSpecPropagation), so a spec-driven roll never reaches the workload
	// before the payload it belongs to exists.
	if !c.consumerHoldsSpecPropagation() && machineTemplateCR.GetName() != machineSet.Spec.Template.Spec.InfrastructureRef.Name {
		log.Info("New machine template has been generated",
			"current", machineSet.Spec.Template.Spec.InfrastructureRef.Name,
			"target", machineTemplateCR.GetName())
		machineSet.Spec.Template.Spec.InfrastructureRef.Name = machineTemplateCR.GetName()
		specUpdated = true
	}

	return specUpdated
}

func (c *CAPI) reconcileMachineDeploymentStatus(ctx context.Context, log logr.Logger, machineDeployment *capiv1.MachineDeployment, machineTemplateCR client.Object) {
	nodePool := c.nodePool
	targetVersion := c.Version()
	targetConfigHash := c.HashWithoutVersion()
	targetConfigVersionHash := c.Hash()
	targetRolloutConfigHash := c.RolloutHashWithoutVersion()

	// List MachineSets owned by this MachineDeployment to verify rollout completion.
	// MachineDeployment status counters can be stale after a template change because
	// ObservedGeneration is set before downstream controllers (Machine, MachineSet)
	// propagate the UpToDate conditions. Checking MachineSets directly guards against this.
	// See https://github.com/kubernetes-sigs/cluster-api/issues/13738.
	machineSets := &capiv1.MachineSetList{}
	if err := c.List(ctx, machineSets,
		client.InNamespace(machineDeployment.Namespace),
		client.MatchingLabels{capiv1.MachineDeploymentNameLabel: machineDeployment.Name},
	); err != nil {
		log.Error(err, "failed to list MachineSets for MachineDeployment completion check")
		return
	}

	// If the MachineDeployment is now processing we know
	// is at the expected version (spec.version) and config (userData Secret) so we reconcile status and annotation.
	if MachineDeploymentComplete(machineDeployment, machineSets.Items) {
		if nodePool.Annotations == nil {
			nodePool.Annotations = make(map[string]string)
		}

		// Gate-ON: the legacy rollout-hash annotations below are computed from a degraded input set
		// on the consumer path (getCoreConfigs returns nil), and their deployed-hash extraction is
		// meaningless for adopted legacy names and canonical <name>-<generation> secrets, so they
		// are neither consumed nor maintained there — the conditions derive from the IgnitionPayload
		// instead. Status.Version stays: it is version-based, and is reported only once the
		// propagation hold has lifted and the rollout actually completed — while the hold is active
		// the template still runs the old version, and reporting the target would be a lie
		// (UpdatingVersion carries the wait instead).
		versionUpdated := false
		if !c.consumerHoldsSpecPropagation() && nodePool.Status.Version != targetVersion {
			log.Info("Version update complete",
				"previous", nodePool.Status.Version, "new", targetVersion)
			nodePool.Status.Version = targetVersion
			versionUpdated = true
		}

		rolloutConfigUpdated := false
		previousRolloutConfig := nodePool.Annotations[nodePoolAnnotationCurrentRolloutConfig]
		if !c.ignitionPayloadConsumerActive && previousRolloutConfig != targetRolloutConfigHash {
			log.Info("Rollout config update complete",
				"previous", previousRolloutConfig, "new", targetRolloutConfigHash)
			nodePool.Annotations[nodePoolAnnotationCurrentRolloutConfig] = targetRolloutConfigHash
			// seedRolloutAnnotation guarantees the rollout annotation is
			// present by the time this runs (it is seeded in the main reconcile
			// before CAPI reconciliation), so a change here is always a
			// completed rollout, never a first-time initialization.
			rolloutConfigUpdated = true
		}

		if !c.ignitionPayloadConsumerActive && (rolloutConfigUpdated || versionUpdated) {
			if nodePool.Annotations[nodePoolAnnotationCurrentConfig] != targetConfigHash {
				log.Info("Config update complete",
					"previous", nodePool.Annotations[nodePoolAnnotationCurrentConfig], "new", targetConfigHash)
				nodePool.Annotations[nodePoolAnnotationCurrentConfig] = targetConfigHash
			}
			// Fallback for workloads without a bootstrap secret reference to
			// extract a hash from: record the calculated target as the
			// completed payload. The block below corrects it to the
			// actually-deployed hash whenever one can be extracted.
			nodePool.Annotations[nodePoolAnnotationCurrentConfigVersion] = targetConfigVersionHash
		}
		// Always record the payload that actually completed before clearing the
		// active request. A reversion or a rollout adopted during migration can
		// finish with a different full hash while version and rollout config
		// already match the completed baseline.
		if !c.ignitionPayloadConsumerActive {
			if deployedHash := extractHashFromSecretName(ptr.Deref(machineDeployment.Spec.Template.Spec.Bootstrap.DataSecretName, "")); deployedHash != "" {
				nodePool.Annotations[nodePoolAnnotationCurrentConfigVersion] = deployedHash
			}
			delete(nodePool.Annotations, nodePoolAnnotationInProgressRolloutConfig)
		}

		if nodePool.Annotations[nodePoolAnnotationPlatformMachineTemplate] != machineTemplateCR.GetName() {
			log.Info("Rolling upgrade complete",
				"previous", nodePool.Annotations[nodePoolAnnotationPlatformMachineTemplate], "new", machineTemplateCR.GetName())
			nodePool.Annotations[nodePoolAnnotationPlatformMachineTemplate] = machineTemplateCR.GetName()
		}
	}

	nodePool.Status.Replicas = ptr.Deref(machineDeployment.Status.AvailableReplicas, 0)
	for _, c := range machineDeployment.Status.Conditions {
		// In CAPI v1beta2 "Ready" was replaced by "MachinesReady" (True when all machines are ready).
		// https://github.com/kubernetes-sigs/cluster-api/issues/3486.
		if c.Type == capiv1.MachinesReadyCondition {
			reason := hyperv1.AsExpectedReason
			if c.Reason != "" {
				reason = c.Reason
			}

			SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
				Type:               hyperv1.NodePoolReadyConditionType,
				Status:             corev1.ConditionStatus(c.Status),
				ObservedGeneration: nodePool.Generation,
				Message:            c.Message,
				Reason:             reason,
			})
			break
		}
	}
}

func taintsToJSON(taints []hyperv1.Taint) (string, error) {
	taintsInJSON, err := json.Marshal(taints)
	if err != nil {
		return "", err
	}

	return string(taintsInJSON), nil
}

// durationToSeconds converts a *metav1.Duration to *int32 seconds.
// CAPI v1beta2 uses integer seconds for timeouts instead of metav1.Duration.
// Negative values are clamped to 0 and values exceeding math.MaxInt32 are capped.
func durationToSeconds(d *metav1.Duration) *int32 {
	if d == nil {
		return nil
	}
	return ptr.To(supportutil.ClampToInt32(d.Seconds()))
}

func (c *CAPI) reconcileMachineHealthCheck(ctx context.Context,
	mhc *capiv1.MachineHealthCheck,
) error {
	log := ctrl.LoggerFrom(ctx)
	nodePool := c.nodePool
	hc := c.hostedCluster
	capiClusterName := c.capiClusterName

	// Opinionated spec based on
	// https://github.com/openshift/managed-cluster-config/blob/14d4255ec75dc263ffd3d897dfccc725cb2b7072/deploy/osd-machine-api/011-machine-api.srep-worker-healthcheck.MachineHealthCheck.yaml
	// TODO (alberto): possibly expose this config at the nodePool API.
	maxUnhealthy := intstr.FromInt(2)
	var timeOut time.Duration
	nodeStartupTimeout := 20 * time.Minute

	switch nodePool.Spec.Platform.Type {
	case hyperv1.AgentPlatform, hyperv1.NonePlatform:
		timeOut = 16 * time.Minute
	default:
		timeOut = 8 * time.Minute
	}

	maxUnhealthyOverride := nodePool.Annotations[hyperv1.MachineHealthCheckMaxUnhealthyAnnotation]
	if maxUnhealthyOverride == "" {
		maxUnhealthyOverride = hc.Annotations[hyperv1.MachineHealthCheckMaxUnhealthyAnnotation]
	}
	if maxUnhealthyOverride != "" {
		maxUnhealthyValue := intstr.Parse(maxUnhealthyOverride)
		// validate that this is a valid value by getting a scaled value
		if _, err := intstr.GetScaledValueFromIntOrPercent(&maxUnhealthyValue, 100, true); err != nil {
			log.Error(err, "Cannot parse max unhealthy override duration", "value", maxUnhealthyOverride)
		} else {
			maxUnhealthy = maxUnhealthyValue
		}
	}

	timeOutOverride := nodePool.Annotations[hyperv1.MachineHealthCheckTimeoutAnnotation]
	if timeOutOverride == "" {
		timeOutOverride = hc.Annotations[hyperv1.MachineHealthCheckTimeoutAnnotation]
	}
	if timeOutOverride != "" {
		timeOutOverrideTime, err := time.ParseDuration(timeOutOverride)
		if err != nil {
			log.Error(err, "Cannot parse timeout override duration", "value", timeOutOverride)
		} else {
			timeOut = timeOutOverrideTime
		}
	}

	nodeStartupTimeoutOverride := nodePool.Annotations[hyperv1.MachineHealthCheckNodeStartupTimeoutAnnotation]
	if nodeStartupTimeoutOverride == "" {
		nodeStartupTimeoutOverride = hc.Annotations[hyperv1.MachineHealthCheckNodeStartupTimeoutAnnotation]
	}
	if nodeStartupTimeoutOverride != "" {
		nodeStartupTimeoutOverrideTime, err := time.ParseDuration(nodeStartupTimeoutOverride)
		if err != nil {
			log.Error(err, "Cannot parse node startup timeout override duration", "value", nodeStartupTimeoutOverrideTime)
		} else {
			nodeStartupTimeout = nodeStartupTimeoutOverrideTime
		}
	}

	// Set the nodePoolAnnotation so the enqueueParentNodePool watch handler
	// can map MHC changes back to the parent NodePool.
	if mhc.Annotations == nil {
		mhc.Annotations = map[string]string{}
	}
	mhc.Annotations[nodePoolAnnotation] = client.ObjectKeyFromObject(nodePool).String()

	resourcesName := generateName(capiClusterName, nodePool.Spec.ClusterName, nodePool.GetName())
	timeoutSec := supportutil.ClampToInt32(timeOut.Seconds())
	startupSec := supportutil.ClampToInt32(nodeStartupTimeout.Seconds())
	mhc.Spec = capiv1.MachineHealthCheckSpec{
		ClusterName: capiClusterName,
		Selector: metav1.LabelSelector{
			MatchLabels: map[string]string{
				resourcesName: resourcesName,
			},
		},
		Checks: capiv1.MachineHealthCheckChecks{
			NodeStartupTimeoutSeconds: &startupSec,
			UnhealthyNodeConditions: []capiv1.UnhealthyNodeCondition{
				{
					Type:           corev1.NodeReady,
					Status:         corev1.ConditionFalse,
					TimeoutSeconds: &timeoutSec,
				},
				{
					Type:           corev1.NodeReady,
					Status:         corev1.ConditionUnknown,
					TimeoutSeconds: &timeoutSec,
				},
			},
		},
		Remediation: capiv1.MachineHealthCheckRemediation{
			TriggerIf: capiv1.MachineHealthCheckRemediationTriggerIf{
				UnhealthyLessThanOrEqualTo: &maxUnhealthy,
			},
		},
	}
	return nil
}

// setMachineDeploymentReplicas sets wanted replicas:
// If autoscaling is enabled we reconcile min/max annotations and leave replicas untouched.
func setMachineDeploymentReplicas(nodePool *hyperv1.NodePool, machineDeployment *capiv1.MachineDeployment, scaleFromZeroSupported bool) {
	if machineDeployment.Annotations == nil {
		machineDeployment.Annotations = make(map[string]string)
	}

	if isAutoscalingEnabled(nodePool) {
		// The MachineDeployment replicas field should default to a value inside the (min size, max size) range based on the autoscaler annotations
		// so the autoscaler can take control of the replicas field.
		//
		// 1. if it's a new MachineDeployment, or the replicas field of the old MachineDeployment is <= min size, use min size
		// 2. if the replicas field of the old MachineDeployment is > max size, use max size
		//
		// Guard: Enforce min=1 when scale-from-zero is not supported to prevent
		// NodePools from being permanently stuck at 0 replicas without the
		// capacity metadata the autoscaler needs to scale back up.
		effectiveMin := ptr.Deref(nodePool.Spec.AutoScaling.Min, 0)
		if effectiveMin == 0 && !scaleFromZeroSupported {
			effectiveMin = 1
		}

		mdReplicas := ptr.Deref(machineDeployment.Spec.Replicas, 0)
		if mdReplicas <= effectiveMin {
			machineDeployment.Spec.Replicas = &effectiveMin
		} else if mdReplicas > nodePool.Spec.AutoScaling.Max {
			machineDeployment.Spec.Replicas = &nodePool.Spec.AutoScaling.Max
		}

		machineDeployment.Annotations[autoscalerMaxAnnotation] = strconv.Itoa(int(nodePool.Spec.AutoScaling.Max))
		machineDeployment.Annotations[autoscalerMinAnnotation] = strconv.Itoa(int(effectiveMin))
	}

	// If autoscaling is NOT enabled we reset min/max annotations and reconcile replicas.
	if !isAutoscalingEnabled(nodePool) {
		machineDeployment.Annotations[autoscalerMaxAnnotation] = "0"
		machineDeployment.Annotations[autoscalerMinAnnotation] = "0"
		machineDeployment.Spec.Replicas = ptr.To(ptr.Deref(nodePool.Spec.Replicas, 0))
	}
}

// machineTemplateBuilders returns a client.Object with a particular (platform)MachineTemplate type.
// a func to mutate the (platform)MachineTemplate.spec, a json string representation for (platform)MachineTemplate.spec
// and an error.
func (c *CAPI) machineTemplateBuilders(ctx context.Context) (client.Object, error) {
	templateNameGenerator := func(spec any) (string, error) {
		specJSON, err := json.Marshal(spec)
		if err != nil {
			return "", err
		}
		// using HashStruct(specJSON) ensures a rolling upgrade is triggered
		// by creating a new template with a different name if any field changes.
		return getName(c.nodePool.GetName(), supportutil.HashSimple(specJSON),
			validation.DNS1123SubdomainMaxLength), nil
	}

	var template client.Object
	var err error

	switch c.nodePool.Spec.Platform.Type {
	// Define the desired template type and mutateTemplate function.
	case hyperv1.AWSPlatform:
		template, err = c.awsMachineTemplate(ctx, templateNameGenerator)
	case hyperv1.AgentPlatform:
		template, err = c.agentMachineTemplate(templateNameGenerator)
	case hyperv1.KubevirtPlatform:
		template, err = c.kubevirtMachineTemplate(templateNameGenerator)
	case hyperv1.AzurePlatform:
		template, err = c.azureMachineTemplate(ctx, templateNameGenerator)
	case hyperv1.PowerVSPlatform:
		template, err = c.ibmPowerVSMachineTemplate(templateNameGenerator)
	case hyperv1.OpenStackPlatform:
		template, err = c.openstackMachineTemplate(templateNameGenerator)
	case hyperv1.GCPPlatform:
		template, err = c.gcpMachineTemplate(ctx, templateNameGenerator)
	default:
		// TODO(alberto): Consider signal in a condition.
		err = fmt.Errorf("unsupported platform type: %s", c.nodePool.Spec.Platform.Type)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to create machine template: %w", err)
	}

	annotations := template.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[nodePoolAnnotation] = client.ObjectKeyFromObject(c.nodePool).String()

	template.SetAnnotations(annotations)
	template.SetNamespace(c.controlplaneNamespace)
	return template, nil
}

// nolint:U1000 // used in tests
func generateMachineTemplateName(nodePool *hyperv1.NodePool, machineTemplateSpecJSON []byte) string {
	// using HashStruct(machineTemplateSpecJSON) ensures a rolling upgrade is triggered
	// by creating a new template with a different name if any field changes.
	return getName(nodePool.GetName(), supportutil.HashSimple(machineTemplateSpecJSON),
		validation.DNS1123SubdomainMaxLength)
}

func (c *CAPI) reconcileMachineSet(ctx context.Context,
	machineSet *capiv1.MachineSet,
	machineTemplateCR client.Object,
) error {
	nodePool := c.nodePool
	capiClusterName := c.capiClusterName

	log := ctrl.LoggerFrom(ctx)
	// Set annotations and labels
	if machineSet.GetAnnotations() == nil {
		machineSet.Annotations = map[string]string{}
	}
	machineSet.Annotations[nodePoolAnnotation] = client.ObjectKeyFromObject(nodePool).String()
	// Delete any paused annotation
	delete(machineSet.Annotations, capiv1.PausedAnnotation)
	if machineSet.GetLabels() == nil {
		machineSet.Labels = map[string]string{}
	}
	machineSet.Labels[capiv1.ClusterNameLabel] = capiClusterName

	resourcesName := generateName(capiClusterName, nodePool.Spec.ClusterName, nodePool.GetName())

	gvk, err := apiutil.GVKForObject(machineTemplateCR, api.Scheme)
	if err != nil {
		return err
	}

	// Set MaxUnavailable for the inplace upgrader to use
	maxUnavailable, err := getInPlaceMaxUnavailable(nodePool)
	if err != nil {
		return err
	}
	machineSet.Annotations[nodePoolAnnotationMaxUnavailable] = strconv.Itoa(maxUnavailable)

	// Set selector and template
	machineSet.Spec.ClusterName = capiClusterName
	// Rebuild the selector deterministically on every reconcile instead of mutating it in place,
	// so a stale key can never linger if resourcesName changes (see reconcileMachineDeployment for
	// the full rationale). The template labels below are always reassigned from scratch.
	// The cluster name label must be part of the rebuilt selector: the CAPI MachineSet controller
	// sets it to spec.clusterName on every reconcile, so dropping it here would make both
	// controllers rewrite the MachineSet on every reconcile and it would never settle.
	machineSet.Spec.Selector.MatchLabels = map[string]string{
		capiv1.ClusterNameLabel: capiClusterName,
		resourcesName:           resourcesName,
	}
	machineSet.Spec.Template = capiv1.MachineTemplateSpec{
		ObjectMeta: capiv1.ObjectMeta{
			Labels: map[string]string{
				resourcesName:           resourcesName,
				capiv1.ClusterNameLabel: capiClusterName,
			},
			// Annotations here propagate down to Machines.
			// NodePoolReleaseVersionAnnotation is NOT set on the MachineSet template
			// to avoid conflicting with the in-place upgrader, which sets it per-Machine
			// after each node completes its upgrade. Machines without the annotation
			// fall back to nodePool.Status.Version in nodeVersionsFromMachines.
			Annotations: map[string]string{
				nodePoolAnnotation: client.ObjectKeyFromObject(nodePool).String(),
			},
		},

		Spec: capiv1.MachineSpec{
			ClusterName: capiClusterName,
			Bootstrap: capiv1.Bootstrap{
				// Keep current user data for later check.
				DataSecretName: machineSet.Spec.Template.Spec.Bootstrap.DataSecretName,
			},
			InfrastructureRef: capiv1.ContractVersionedObjectReference{
				Kind:     gvk.Kind,
				APIGroup: gvk.Group,
				// Keep current template name for later check.
				Name: machineSet.Spec.Template.Spec.InfrastructureRef.Name,
			},
			// Keep current version for later check.
			Version: machineSet.Spec.Template.Spec.Version,
			Deletion: capiv1.MachineDeletionSpec{
				NodeDrainTimeoutSeconds:        durationToSeconds(nodePool.Spec.NodeDrainTimeout),
				NodeVolumeDetachTimeoutSeconds: durationToSeconds(nodePool.Spec.NodeVolumeDetachTimeout),
			},
		},
	}

	// Add interruptible-instance label for spot instances
	if isSpotEnabled(nodePool) {
		machineSet.Spec.Template.Labels[interruptibleInstanceLabel] = ""
	}

	// Propagate labels.
	for k, v := range nodePool.Spec.NodeLabels {
		// Propagated managed labels down to Machines with a known hardcoded prefix
		// so the CPO HCCO Node controller can recognize them and apply them to Nodes.
		labelKey := fmt.Sprintf("%s.%s", labelManagedPrefix, k)
		machineSet.Spec.Template.Labels[labelKey] = v
	}

	// Propagate taints.
	taintsInJSON, err := taintsToJSON(nodePool.Spec.Taints)
	if err != nil {
		return err
	}
	machineSet.Spec.Template.Annotations[nodePoolAnnotationTaints] = taintsInJSON

	scaleFromZeroSupported := hasStatusCapacity(machineTemplateCR) || nodePool.Spec.Platform.Type == c.scaleFromZeroPlatform
	setMachineSetReplicas(nodePool, machineSet, scaleFromZeroSupported)

	if c.propagateVersionAndTemplateToMachineSet(log, machineSet, machineTemplateCR) {
		// Return early during a version/config/MachineTemplate update to persist
		// the resource, so the next reconcile loop sees a new Generation.
		return nil
	}

	if machineSetInPlaceRolloutIsComplete(machineSet) {
		c.reconcileMachineSetStatus(log, machineSet, machineTemplateCR)
	}

	// Bubble up AvailableReplicas and Ready condition from MachineSet.
	nodePool.Status.Replicas = ptr.Deref(machineSet.Status.AvailableReplicas, 0)
	for _, cond := range machineSet.Status.Conditions {
		// In CAPI v1beta2 "Ready" was replaced by "MachinesReady" (True when all machines are ready).
		// https://github.com/kubernetes-sigs/cluster-api/issues/3486.
		if cond.Type == capiv1.MachinesReadyCondition {
			// this is so api server does not complain
			// invalid value: \"\": status.conditions.reason in body should be at least 1 chars long"
			reason := hyperv1.AsExpectedReason
			if cond.Reason != "" {
				reason = cond.Reason
			}

			SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
				Type:               hyperv1.NodePoolReadyConditionType,
				Status:             corev1.ConditionStatus(cond.Status),
				ObservedGeneration: nodePool.Generation,
				Message:            cond.Message,
				Reason:             reason,
			})
			break
		}
	}

	return nil
}

func (c *CAPI) reconcileMachineSetStatus(log logr.Logger, machineSet *capiv1.MachineSet, machineTemplateCR client.Object) {
	nodePool := c.nodePool
	targetVersion := c.Version()
	targetConfigHash := c.HashWithoutVersion()
	targetConfigVersionHash := c.Hash()
	targetRolloutConfigHash := c.RolloutHashWithoutVersion()

	if nodePool.Annotations == nil {
		nodePool.Annotations = make(map[string]string)
	}

	// Gate-ON: as in reconcileMachineDeploymentStatus, the legacy rollout-hash annotations below are
	// not maintained on the consumer path (degraded input set, deployed-hash extraction meaningless
	// for adopted and canonical secret names); the conditions derive from the IgnitionPayload
	// instead. Status.Version is reported only once the propagation hold has lifted and the in-place
	// rollout completed (machineSetInPlaceRolloutIsComplete gates this function on the MachineSet's
	// config-version annotations, which the consumer path stamps only for a decided rollout).
	versionUpdated := false
	if !c.consumerHoldsSpecPropagation() && nodePool.Status.Version != targetVersion {
		log.Info("Version upgrade complete",
			"previous", nodePool.Status.Version, "new", targetVersion)
		nodePool.Status.Version = targetVersion
		versionUpdated = true
	}

	rolloutConfigUpdated := false
	previousRolloutConfig := nodePool.Annotations[nodePoolAnnotationCurrentRolloutConfig]
	if !c.ignitionPayloadConsumerActive && previousRolloutConfig != targetRolloutConfigHash {
		log.Info("Rollout config upgrade complete",
			"previous", previousRolloutConfig, "new", targetRolloutConfigHash)
		nodePool.Annotations[nodePoolAnnotationCurrentRolloutConfig] = targetRolloutConfigHash
		// seedRolloutAnnotation guarantees the rollout annotation is present
		// by the time this runs (it is seeded in the main reconcile before
		// CAPI reconciliation), so a change here is always a completed
		// rollout, never a first-time initialization.
		rolloutConfigUpdated = true
	}

	if !c.ignitionPayloadConsumerActive && (rolloutConfigUpdated || versionUpdated) {
		if nodePool.Annotations[nodePoolAnnotationCurrentConfig] != targetConfigHash {
			log.Info("Config upgrade complete",
				"previous", nodePool.Annotations[nodePoolAnnotationCurrentConfig], "new", targetConfigHash)
			nodePool.Annotations[nodePoolAnnotationCurrentConfig] = targetConfigHash
		}
		// Fallback for workloads without a bootstrap secret reference to
		// extract a hash from: record the calculated target as the completed
		// payload. The block below corrects it to the actually-deployed hash
		// whenever one can be extracted.
		nodePool.Annotations[nodePoolAnnotationCurrentConfigVersion] = targetConfigVersionHash
	}
	// As with MachineDeployment completion, version/config equality does not
	// imply that the completed bootstrap hash is unchanged (for example after
	// reverting a rollout while management content has changed).
	if !c.ignitionPayloadConsumerActive {
		if deployedHash := extractHashFromSecretName(ptr.Deref(machineSet.Spec.Template.Spec.Bootstrap.DataSecretName, "")); deployedHash != "" {
			nodePool.Annotations[nodePoolAnnotationCurrentConfigVersion] = deployedHash
		}
		delete(nodePool.Annotations, nodePoolAnnotationInProgressRolloutConfig)
	}

	if nodePool.Annotations[nodePoolAnnotationPlatformMachineTemplate] != machineTemplateCR.GetName() {
		log.Info("Rolling upgrade complete",
			"previous", nodePool.Annotations[nodePoolAnnotationPlatformMachineTemplate], "new", machineTemplateCR.GetName())
		nodePool.Annotations[nodePoolAnnotationPlatformMachineTemplate] = machineTemplateCR.GetName()
	}
}

func machineSetInPlaceRolloutIsComplete(machineSet *capiv1.MachineSet) bool {
	return machineSet.Annotations[nodePoolAnnotationCurrentConfigVersion] == machineSet.Annotations[nodePoolAnnotationTargetConfigVersion]
}

// setMachineSetReplicas sets wanted replicas:
// If autoscaling is enabled we reconcile min/max annotations and leave replicas untouched.
func setMachineSetReplicas(nodePool *hyperv1.NodePool, machineSet *capiv1.MachineSet, scaleFromZeroSupported bool) {
	if machineSet.Annotations == nil {
		machineSet.Annotations = make(map[string]string)
	}

	if isAutoscalingEnabled(nodePool) {
		// The MachineSet replicas field should default to a value inside the (min size, max size) range based on the autoscaler annotations
		// so the autoscaler can take control of the replicas field.
		//
		// 1. if it's a new MachineSet, or the replicas field of the old MachineSet is <= min size, use min size
		// 2. if the replicas field of the old MachineSet is > max size, use max size
		//
		// Guard: Enforce min=1 when scale-from-zero is not supported to prevent
		// NodePools from being permanently stuck at 0 replicas without the
		// capacity metadata the autoscaler needs to scale back up.
		effectiveMin := ptr.Deref(nodePool.Spec.AutoScaling.Min, 0)
		if effectiveMin == 0 && !scaleFromZeroSupported {
			effectiveMin = 1
		}

		msReplicas := ptr.Deref(machineSet.Spec.Replicas, 0)
		if msReplicas <= effectiveMin {
			machineSet.Spec.Replicas = &effectiveMin
		} else if msReplicas > nodePool.Spec.AutoScaling.Max {
			machineSet.Spec.Replicas = &nodePool.Spec.AutoScaling.Max
		}

		machineSet.Annotations[autoscalerMaxAnnotation] = strconv.Itoa(int(nodePool.Spec.AutoScaling.Max))
		machineSet.Annotations[autoscalerMinAnnotation] = strconv.Itoa(int(effectiveMin))
	}

	// If autoscaling is NOT enabled we reset min/max annotations and reconcile replicas.
	if !isAutoscalingEnabled(nodePool) {
		machineSet.Annotations[autoscalerMaxAnnotation] = "0"
		machineSet.Annotations[autoscalerMinAnnotation] = "0"
		machineSet.Spec.Replicas = ptr.To(ptr.Deref(nodePool.Spec.Replicas, 0))
	}
}

func getInPlaceMaxUnavailable(nodePool *hyperv1.NodePool) (int, error) {
	intOrPercent := intstr.FromInt(1)
	if nodePool.Spec.Management.InPlace != nil {
		if nodePool.Spec.Management.InPlace.MaxUnavailable != nil {
			intOrPercent = *nodePool.Spec.Management.InPlace.MaxUnavailable
		}
	}
	replicas := int(ptr.Deref(nodePool.Spec.Replicas, 0))
	maxUnavailable, err := intstr.GetScaledValueFromIntOrPercent(&intOrPercent, replicas, false)
	if err != nil {
		return 0, err
	}
	if maxUnavailable == 0 {
		maxUnavailable = 1
	}
	return maxUnavailable, nil
}

func (c *CAPI) machineDeployment() *capiv1.MachineDeployment {
	return &capiv1.MachineDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      c.nodePool.GetName(),
			Namespace: c.controlplaneNamespace,
		},
	}
}

func (c *CAPI) machineSet() *capiv1.MachineSet {
	return &capiv1.MachineSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      c.nodePool.GetName(),
			Namespace: c.controlplaneNamespace,
		},
	}
}

// currentUserDataSecretName returns the pool's live CAPI Bootstrap.DataSecretName, read from the
// MachineDeployment (Replace) or MachineSet (InPlace), or "" when the workload or its bootstrap ref
// does not exist yet. The IgnitionPayload consumer adopts off this live name so an already-provisioned
// pool keeps its exact userdata name across gate enablement (no roll).
func (c *CAPI) currentUserDataSecretName(ctx context.Context) (string, error) {
	if c.nodePool.Spec.Management.UpgradeType == hyperv1.UpgradeTypeInPlace {
		ms := c.machineSet()
		if err := c.Get(ctx, client.ObjectKeyFromObject(ms), ms); err != nil {
			if apierrors.IsNotFound(err) {
				return "", nil
			}
			return "", err
		}
		return ptr.Deref(ms.Spec.Template.Spec.Bootstrap.DataSecretName, ""), nil
	}
	md := c.machineDeployment()
	if err := c.Get(ctx, client.ObjectKeyFromObject(md), md); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", err
	}
	return ptr.Deref(md.Spec.Template.Spec.Bootstrap.DataSecretName, ""), nil
}

// currentInPlaceConfigVersion returns the config version stamped on the pool's InPlace MachineSet's
// targetConfigVersion annotation, or "" when the pool is not InPlace or no version is stamped. The
// IgnitionPayload consumer compares it with a decided InPlace rollout to tell an accepted rollout
// from one that a preparation or apply failure left unaccepted.
func (c *CAPI) currentInPlaceConfigVersion(ctx context.Context) (string, error) {
	if c.nodePool.Spec.Management.UpgradeType != hyperv1.UpgradeTypeInPlace {
		return "", nil
	}
	ms := c.machineSet()
	if err := c.Get(ctx, client.ObjectKeyFromObject(ms), ms); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", err
	}
	return ms.Annotations[nodePoolAnnotationTargetConfigVersion], nil
}

// currentWorkloadVersion returns the version the pool's live CAPI workload template declares
// (MachineSet for InPlace, MachineDeployment for Replace), or "" when the workload does not exist
// yet. The adoption decision compares it with the payload's release version: a workload behind the
// payload means a version upgrade was requested before the gate latched and never propagated (the
// legacy path was blocked, e.g. by MissingCoreConfigError during the standdown→latch window), and
// must not be absorbed into the deployed-generation baseline — nodes would keep running the old
// release while the pool reports the new one.
func (c *CAPI) currentWorkloadVersion(ctx context.Context) (string, error) {
	if c.nodePool.Spec.Management.UpgradeType == hyperv1.UpgradeTypeInPlace {
		ms := c.machineSet()
		if err := c.Get(ctx, client.ObjectKeyFromObject(ms), ms); err != nil {
			if apierrors.IsNotFound(err) {
				return "", nil
			}
			return "", err
		}
		return ms.Spec.Template.Spec.Version, nil
	}
	md := c.machineDeployment()
	if err := c.Get(ctx, client.ObjectKeyFromObject(md), md); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", err
	}
	return md.Spec.Template.Spec.Version, nil
}

// sweepInFlightMachines deletes not-yet-joined Machines whose baked-in userdata predates the adoption
// refresh, so CAPI recreates them off the refreshed content. It runs on the first adoption reconcile
// and is retried until it succeeds (the consumer's pending-sweep marker carries the stable cutoff,
// enhancement §"In-flight Machines"): the candidate set — Machines of this pool with no NodeRef AND
// creationTimestamp before cutoff — is fixed at cutoff and only shrinks, so a Machine created afterward
// (already carrying the new userdata) is never a candidate and the sweep cannot loop. Already-joined
// Machines consumed their userdata at first boot and never re-fetch, so they are left alone — also
// when they join mid-sweep: each delete carries the listed resourceVersion as a precondition, and a
// conflict re-reads the Machine and skips it once it has a NodeRef. Machines are listed and
// re-read through the uncached reader: the manager's informer cache can lag a Machine created just
// before the sweep by more than one reconcile, and the sweep's completion clears the pending
// marker — a Machine missing from a cached list would never be swept. Deletes go through the cached
// write client.
func (c *CAPI) sweepInFlightMachines(ctx context.Context, reader client.Reader, cutoff time.Time) error {
	log := ctrl.LoggerFrom(ctx)
	machineList := &capiv1.MachineList{}
	if err := reader.List(ctx, machineList, client.InNamespace(c.controlplaneNamespace)); err != nil {
		return err
	}
	nodePoolKey := client.ObjectKeyFromObject(c.nodePool).String()
	for i := range machineList.Items {
		machine := &machineList.Items[i]
		if machine.GetAnnotations()[nodePoolAnnotation] != nodePoolKey {
			continue
		}
		if machine.Status.NodeRef.IsDefined() {
			continue
		}
		if !machine.CreationTimestamp.Time.Before(cutoff) {
			continue
		}
		log.Info("Deleting in-flight Machine with stale userdata so CAPI recreates it off the refreshed content",
			"machine", machine.Name, "nodePool", nodePoolKey)
		if err := c.Delete(ctx, machine, client.Preconditions{ResourceVersion: ptr.To(machine.ResourceVersion)}); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			if apierrors.IsConflict(err) {
				// The Machine changed after the list — most importantly it may have gained a
				// NodeRef and joined, which must never be deleted. Re-read it: a joined Machine
				// is skipped, a still-unjoined one is left for the retried sweep (the pending
				// marker keeps the cutoff stable) instead of being deleted on stale evidence.
				fresh := &capiv1.Machine{}
				if getErr := reader.Get(ctx, client.ObjectKeyFromObject(machine), fresh); getErr != nil {
					if apierrors.IsNotFound(getErr) {
						continue
					}
					return getErr
				}
				if fresh.Status.NodeRef.IsDefined() {
					log.Info("Skipping in-flight Machine that joined while the sweep was running",
						"machine", fresh.Name, "nodePool", nodePoolKey)
					continue
				}
				return fmt.Errorf("failed to delete in-flight Machine %s: %w", machine.Name, err)
			}
			return err
		}
	}
	return nil
}

func (c *CAPI) machineHealthCheck() *capiv1.MachineHealthCheck {
	return &capiv1.MachineHealthCheck{
		TypeMeta: metav1.TypeMeta{},
		ObjectMeta: metav1.ObjectMeta{
			Name:      c.nodePool.GetName(),
			Namespace: c.controlplaneNamespace,
		},
	}
}

// spotMachineHealthCheck returns a MachineHealthCheck for spot instances.
// This MHC uses the interruptible-instance label selector to target only spot instances.
func (c *CAPI) spotMachineHealthCheck() *capiv1.MachineHealthCheck {
	return &capiv1.MachineHealthCheck{
		TypeMeta: metav1.TypeMeta{},
		ObjectMeta: metav1.ObjectMeta{
			Name:      c.nodePool.GetName() + "-spot",
			Namespace: c.controlplaneNamespace,
		},
	}
}

// reconcileSpotMachineHealthCheck reconciles a MachineHealthCheck specifically for spot instances.
// This MHC selects machines with the interruptibleInstanceLabel.
func (c *CAPI) reconcileSpotMachineHealthCheck(_ context.Context, mhc *capiv1.MachineHealthCheck) error {
	nodePool := c.nodePool

	// Set the nodePoolAnnotation so the enqueueParentNodePool watch handler
	// can map MHC changes back to the parent NodePool.
	if mhc.Annotations == nil {
		mhc.Annotations = map[string]string{}
	}
	mhc.Annotations[nodePoolAnnotation] = client.ObjectKeyFromObject(nodePool).String()

	// Spot instances need shorter timeouts for faster response to interruption
	maxUnhealthy := intstr.FromString("100%")
	timeOut := 8 * time.Minute
	nodeStartupTimeout := 20 * time.Minute

	timeoutSec := supportutil.ClampToInt32(timeOut.Seconds())
	startupSec := supportutil.ClampToInt32(nodeStartupTimeout.Seconds())
	mhc.Spec = capiv1.MachineHealthCheckSpec{
		ClusterName: c.capiClusterName,
		Selector: metav1.LabelSelector{
			MatchLabels: map[string]string{
				interruptibleInstanceLabel: "",
			},
		},
		Checks: capiv1.MachineHealthCheckChecks{
			NodeStartupTimeoutSeconds: &startupSec,
			UnhealthyNodeConditions: []capiv1.UnhealthyNodeCondition{
				{
					Type:           corev1.NodeReady,
					Status:         corev1.ConditionFalse,
					TimeoutSeconds: &timeoutSec,
				},
				{
					Type:           corev1.NodeReady,
					Status:         corev1.ConditionUnknown,
					TimeoutSeconds: &timeoutSec,
				},
			},
		},
		Remediation: capiv1.MachineHealthCheckRemediation{
			TriggerIf: capiv1.MachineHealthCheckRemediationTriggerIf{
				UnhealthyLessThanOrEqualTo: &maxUnhealthy,
			},
		},
	}

	return nil
}

// TODO (alberto) drop this deterministic naming logic and get the name for child MachineDeployment from the status/annotation/label?
func generateName(infraName, clusterName, suffix string) string {
	return getName(fmt.Sprintf("%s-%s", infraName, clusterName), suffix, 43)
}

// getName returns a name given a base ("deployment-5") and a suffix ("deploy")
// It will first attempt to join them with a dash. If the resulting name is longer
// than maxLength: if the suffix is too long, it will truncate the base name and add
// an 8-character hash of the [base]-[suffix] string.  If the suffix is not too long,
// it will truncate the base, add the hash of the base and return [base]-[hash]-[suffix]
func getName(base, suffix string, maxLength int) string {
	if maxLength <= 0 {
		return ""
	}
	name := fmt.Sprintf("%s-%s", base, suffix)
	if len(name) <= maxLength {
		return name
	}

	// length of -hash-
	baseLength := maxLength - 10 - len(suffix)

	// if the suffix is too long, ignore it
	if baseLength < 1 {
		prefix := base[0:min(len(base), max(0, maxLength-9))]
		// Calculate hash on initial base-suffix string
		shortName := fmt.Sprintf("%s-%s", prefix, supportutil.HashSimple(name))
		return shortName[:min(maxLength, len(shortName))]
	}

	prefix := base[0:baseLength]
	// Calculate hash on initial base-suffix string
	return fmt.Sprintf("%s-%s-%s", prefix, supportutil.HashSimple(base), suffix)
}

// max returns the greater of its 2 inputs
func max(a, b int) int {
	if b > a {
		return b
	}
	return a
}

// min returns the lesser of its 2 inputs
func min(a, b int) int {
	if b < a {
		return b
	}
	return a
}

func (c *CAPI) listMachineTemplates() ([]client.Object, error) {
	machineTemplateList := &unstructured.UnstructuredList{}
	nodePool := c.nodePool
	var gvk schema.GroupVersionKind
	var err error
	switch nodePool.Spec.Platform.Type {
	// Define the desired template type and mutateTemplate function.
	case hyperv1.AWSPlatform:
		gvk, err = apiutil.GVKForObject(&capiaws.AWSMachineTemplate{}, api.Scheme)
		if err != nil {
			return nil, err
		}
	case hyperv1.KubevirtPlatform:
		gvk, err = apiutil.GVKForObject(&capikubevirt.KubevirtMachineTemplate{}, api.Scheme)
		if err != nil {
			return nil, err
		}
	case hyperv1.AgentPlatform:
		gvk, err = apiutil.GVKForObject(&agentv1.AgentMachine{}, api.Scheme)
		if err != nil {
			return nil, err
		}
	case hyperv1.AzurePlatform:
		gvk, err = apiutil.GVKForObject(&capiazure.AzureMachineTemplate{}, api.Scheme)
		if err != nil {
			return nil, err
		}
	case hyperv1.OpenStackPlatform:
		gvk, err = apiutil.GVKForObject(&capiopenstackv1beta2.OpenStackMachineTemplate{}, api.Scheme)
		if err != nil {
			return nil, err
		}
	case hyperv1.GCPPlatform:
		gvk, err = apiutil.GVKForObject(&capigcp.GCPMachineTemplate{}, api.Scheme)
		if err != nil {
			return nil, err
		}
	default:
		// need a default path that returns a value that does not cause the hypershift operator to crash
		// if no explicit machineTemplate is defined safe to assume none exist
		return nil, nil
	}

	machineTemplateList.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   gvk.Group,
		Kind:    gvk.Kind,
		Version: gvk.Version,
	})
	if err := c.List(context.Background(), machineTemplateList); err != nil {
		return nil, fmt.Errorf("failed to list MachineTemplates: %w", err)
	}
	var filtered []client.Object
	for i, machineTemplate := range machineTemplateList.Items {
		if machineTemplate.GetAnnotations() != nil {
			if annotation, ok := machineTemplate.GetAnnotations()[nodePoolAnnotation]; ok &&
				annotation == client.ObjectKeyFromObject(nodePool).String() {
				filtered = append(filtered, &machineTemplateList.Items[i])
			}
		}
	}

	return filtered, nil
}

func (c *CAPI) getExistingMachineTemplate(ctx context.Context, template client.Object) error {
	templateName := ""

	if c.nodePool.Spec.Management.UpgradeType == hyperv1.UpgradeTypeReplace {
		md := c.machineDeployment()
		if err := c.Get(ctx, client.ObjectKeyFromObject(md), md); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return fmt.Errorf("failed to get MachineDeployment %s: %w", md.Name, err)
			}
			// MachineDeployment does not exist, return NotFoundError.
			return err
		}
		templateName = md.Spec.Template.Spec.InfrastructureRef.Name
	} else {
		ms := c.machineSet()
		if err := c.Get(ctx, client.ObjectKeyFromObject(ms), ms); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return fmt.Errorf("failed to get MachineSet %s: %w", ms.Name, err)
			}
			// MachineSet does not exist, return NotFoundError.
			return err
		}
		templateName = ms.Spec.Template.Spec.InfrastructureRef.Name
	}

	template.SetName(templateName)
	template.SetNamespace(c.controlplaneNamespace)
	if err := c.Get(ctx, client.ObjectKeyFromObject(template), template); err != nil {
		return fmt.Errorf("failed to get existing %T %s: %w", template, templateName, err)
	}

	return nil
}

// TODO (alberto): Let the all the deletion logic be a capi func.
// This is kept like this for now to contain the scope of the refactor and avoid backward compatibility issues.

// ensureMachineDeletion ensures all the machines belonging to the NodePool's MachineSet are fully deleted.
// This function can be deleted once the upstream PR (https://github.com/kubernetes-sigs/cluster-api-provider-aws/pull/3805) is merged and pulled into https://github.com/openshift/cluster-api-provider-aws.
// This function is necessary to ensure AWSMachines are fully deleted prior to deleting the NodePull secrets being deleted due to a bug introduced by https://github.com/kubernetes-sigs/cluster-api-provider-aws/pull/2271
// See https://github.com/openshift/hypershift/pull/1826#discussion_r1007349564 for more details.
func (r *NodePoolReconciler) ensureMachineDeletion(ctx context.Context, nodePool *hyperv1.NodePool) error {
	machines, err := r.getMachinesForNodePool(ctx, nodePool)
	if err != nil {
		return fmt.Errorf("error getting Machines: %w", err)
	}

	if len(machines) > 0 {
		return fmt.Errorf("there are still Machines in for NodePool %q", nodePool.Name)
	}

	return nil
}

// getMachinesForNodePool get all Machines listed with the nodePoolAnnotation
// within the control plane Namespace for that NodePool.
func (r *NodePoolReconciler) getMachinesForNodePool(ctx context.Context, nodePool *hyperv1.NodePool) ([]*capiv1.Machine, error) {
	npAnnotation := client.ObjectKeyFromObject(nodePool).String()
	machines := capiv1.MachineList{}
	controlPlaneNamespace := fmt.Sprintf("%s-%s", nodePool.Namespace, strings.ReplaceAll(nodePool.Spec.ClusterName, ".", "-"))

	if err := r.List(ctx, &machines, &client.ListOptions{Namespace: controlPlaneNamespace}); err != nil {
		return nil, fmt.Errorf("failed to list Machines: %w", err)
	}

	// Filter out only machines belonging to deleted NodePool
	var machinesForNodePool []*capiv1.Machine
	for i, machine := range machines.Items {
		if machine.Annotations[nodePoolAnnotation] == npAnnotation {
			machinesForNodePool = append(machinesForNodePool, &machines.Items[i])
		}
	}

	return sortedByCreationTimestamp(machinesForNodePool), nil
}

// findMHCRemediationAllowedCondition finds the RemediationAllowed condition in the MachineHealthCheck status conditions.
func findMHCRemediationAllowedCondition(conditions []metav1.Condition) *metav1.Condition {
	for i := range conditions {
		if conditions[i].Type == capiv1.MachineHealthCheckRemediationAllowedCondition {
			return &conditions[i]
		}
	}
	return nil
}

// mhcRemediationAllowedChangedPredicate returns a predicate that filters MHC events
// to only pass through when the RemediationAllowed condition has changed. Create and
// Delete events always pass through; Update events are filtered to avoid unnecessary
// NodePool reconciliations from unrelated MHC status field changes (e.g. CurrentHealthy,
// Targets) that are already covered by MachineDeployment/MachineSet/Machine watches.
func mhcRemediationAllowedChangedPredicate() predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldMHC, ok := e.ObjectOld.(*capiv1.MachineHealthCheck)
			if !ok {
				return true
			}
			newMHC, ok := e.ObjectNew.(*capiv1.MachineHealthCheck)
			if !ok {
				return true
			}
			oldCond := findMHCRemediationAllowedCondition(oldMHC.Status.Conditions)
			newCond := findMHCRemediationAllowedCondition(newMHC.Status.Conditions)
			if oldCond == nil && newCond == nil {
				return false
			}
			if oldCond == nil || newCond == nil {
				return true
			}
			return oldCond.Status != newCond.Status ||
				oldCond.Reason != newCond.Reason ||
				oldCond.Message != newCond.Message
		},
	}
}
