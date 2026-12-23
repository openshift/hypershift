package nodepool

import (
	"context"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/controllers/manifests/ignitionserver"
	"github.com/openshift/hypershift/hypershift-operator/controllers/nodepool/ignitionconsumer"
	"github.com/openshift/hypershift/hypershift-operator/featuregate"
	ignserver "github.com/openshift/hypershift/ignition-server/controllers"
	"github.com/openshift/hypershift/pkg/manifests"
	"github.com/openshift/hypershift/support/netutil"
	"github.com/openshift/hypershift/support/reconcilerpolicy"
	"github.com/openshift/hypershift/support/releaseinfo"
	"github.com/openshift/hypershift/support/supportedversion"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/blang/semver"
)

const (
	reconciliationActiveConditionReason             = "ReconciliationActive"
	reconciliationPausedConditionReason             = "ReconciliationPaused"
	reconciliationInvalidPausedUntilConditionReason = "InvalidPausedUntilValue"

	// bootstrapStallThreshold is the minimum time a Machine must remain without a
	// healthy Node, or a token Secret without the ignition-reached annotation,
	// before appending platform networking troubleshooting hints, avoiding noisy
	// advice during normal initial scale-up.
	bootstrapStallThreshold = 10 * time.Minute
)

// These are copies pf metav1.Condition to accept hyperv1.NodePoolCondition
// We use different conditions struct to relax metav1 input validation.
// We want to relax validation to ease bubbling up from CAPI which uses their own type not honoring metav1 validations, particularly "Reason" accepts pretty much free string.
// TODO (alberto): work upstream towards consolidation and programmatic Reasons.

// SetStatusCondition sets the corresponding condition in conditions to newCondition.
// conditions must be non-nil.
//  1. if the condition of the specified type already exists (all fields of the existing condition are updated to
//     newCondition, LastTransitionTime is set to now if the new status differs from the old status)
//  2. if a condition of the specified type does not exist (LastTransitionTime is set to now() if unset, and newCondition is appended)
func SetStatusCondition(conditions *[]hyperv1.NodePoolCondition, newCondition hyperv1.NodePoolCondition) {
	if conditions == nil {
		return
	}
	existingCondition := FindStatusCondition(*conditions, newCondition.Type)
	if existingCondition == nil {
		if newCondition.LastTransitionTime.IsZero() {
			newCondition.LastTransitionTime = metav1.NewTime(time.Now())
		}
		*conditions = append(*conditions, newCondition)
		return
	}

	if existingCondition.Status != newCondition.Status {
		existingCondition.Status = newCondition.Status
		if !newCondition.LastTransitionTime.IsZero() {
			existingCondition.LastTransitionTime = newCondition.LastTransitionTime
		} else {
			existingCondition.LastTransitionTime = metav1.NewTime(time.Now())
		}
	}

	existingCondition.Reason = newCondition.Reason
	existingCondition.Message = newCondition.Message
	existingCondition.ObservedGeneration = newCondition.ObservedGeneration
}

// removeStatusCondition removes the corresponding conditionType from conditions.
// conditions must be non-nil.
func removeStatusCondition(conditions *[]hyperv1.NodePoolCondition, conditionType string) {
	if conditions == nil || len(*conditions) == 0 {
		return
	}

	newConditions := make([]hyperv1.NodePoolCondition, 0, len(*conditions)-1)
	for _, condition := range *conditions {
		if condition.Type != conditionType {
			newConditions = append(newConditions, condition)
		}
	}

	*conditions = newConditions
}

// FindStatusCondition finds the conditionType in conditions.
func FindStatusCondition(conditions []hyperv1.NodePoolCondition, conditionType string) *hyperv1.NodePoolCondition {
	for i := range conditions {
		if conditions[i].Type == conditionType {
			return &conditions[i]
		}
	}

	return nil
}

// machineConditionResult normalizes a CAPI Machine condition into a common struct.
type machineConditionResult struct {
	Status             metav1.ConditionStatus
	Reason             string
	Message            string
	LastTransitionTime metav1.Time
}

// findMachineStatusCondition looks up a condition on a CAPI Machine from
// Machine.Status.Conditions ([]metav1.Condition).
// Returns nil if the condition is not found.
func findMachineStatusCondition(machine *capiv1.Machine, conditionType string) *machineConditionResult {
	for i := range machine.Status.Conditions {
		if machine.Status.Conditions[i].Type == conditionType {
			return &machineConditionResult{
				Status:             machine.Status.Conditions[i].Status,
				Reason:             machine.Status.Conditions[i].Reason,
				Message:            machine.Status.Conditions[i].Message,
				LastTransitionTime: machine.Status.Conditions[i].LastTransitionTime,
			}
		}
	}

	return nil
}

// generateReconciliationActiveCondition will generate the resource condition that reflects the state of reconciliation
// on the resource.
// (copied from support/reconcilerpolicy/pausereconcile.go and adjusted to use NodePoolCondition)
func generateReconciliationActiveCondition(pausedUntilField *string, objectGeneration int64) hyperv1.NodePoolCondition {
	isPaused, _, err := reconcilerpolicy.ProcessPausedUntilField(pausedUntilField, time.Now())
	var msgString string
	if isPaused {
		if _, err := strconv.ParseBool(*pausedUntilField); err == nil {
			msgString = "Reconciliation paused until field removed"
		} else {
			msgString = fmt.Sprintf("Reconciliation paused until: %s", *pausedUntilField)
		}
		return hyperv1.NodePoolCondition{
			Type:               string(hyperv1.NodePoolReconciliationActiveConditionType),
			Status:             corev1.ConditionFalse,
			Reason:             reconciliationPausedConditionReason,
			Message:            msgString,
			ObservedGeneration: objectGeneration,
		}
	}
	msgString = "Reconciliation active on resource"
	reasonString := reconciliationActiveConditionReason
	if err != nil {
		reasonString = reconciliationInvalidPausedUntilConditionReason
		msgString = "Invalid value provided for PausedUntil field"
	}
	return hyperv1.NodePoolCondition{
		Type:               string(hyperv1.NodePoolReconciliationActiveConditionType),
		Status:             corev1.ConditionTrue,
		Reason:             reasonString,
		Message:            msgString,
		ObservedGeneration: objectGeneration,
	}
}

// setPlatformConditions is a hook for platforms to implement custom logic/conditions freely
// TODO: refactor signature to be inline with the rest of condition setters, and move common conditions like NodePoolValidPlatformImageType to a separate function.
func (r *NodePoolReconciler) setPlatformConditions(ctx context.Context, hcluster *hyperv1.HostedCluster, nodePool *hyperv1.NodePool, controlPlaneNamespace string, releaseImage *releaseinfo.ReleaseImage, resolvedRHELStream string) error {
	switch nodePool.Spec.Platform.Type {
	case hyperv1.KubevirtPlatform:
		return r.setKubevirtConditions(ctx, nodePool, hcluster, controlPlaneNamespace, releaseImage, resolvedRHELStream)
	case hyperv1.AWSPlatform:
		return r.setAWSConditions(ctx, nodePool, hcluster, controlPlaneNamespace, releaseImage, resolvedRHELStream)
	case hyperv1.PowerVSPlatform:
		return r.setPowerVSconditions(ctx, nodePool, hcluster, controlPlaneNamespace, releaseImage, resolvedRHELStream)
	case hyperv1.OpenStackPlatform:
		return r.setOpenStackConditions(ctx, nodePool, hcluster, controlPlaneNamespace, releaseImage, resolvedRHELStream)
	case hyperv1.GCPPlatform:
		return r.setGCPConditions(ctx, nodePool, hcluster, controlPlaneNamespace, releaseImage, resolvedRHELStream)
	default:
		return nil
	}
}

func (r *NodePoolReconciler) autoscalerEnabledCondition(_ context.Context, nodePool *hyperv1.NodePool, _ *hyperv1.HostedCluster) (*ctrl.Result, error) {
	if isAutoscalingEnabled(nodePool) {
		// Check if autoscaling from zero (min=0) is being used
		if nodePool.Spec.AutoScaling.Min != nil && *nodePool.Spec.AutoScaling.Min == 0 {
			// Check platform-specific support
			var supported bool
			switch nodePool.Spec.Platform.Type {
			case hyperv1.AWSPlatform, hyperv1.AzurePlatform:
				supported = true
			default:
				// Other platforms don't support autoscaling from zero yet
				supported = false
			}

			if !supported {
				SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
					Type:               hyperv1.NodePoolAutoscalingEnabledConditionType,
					Status:             corev1.ConditionFalse,
					Reason:             hyperv1.NodePoolValidationFailedReason,
					Message:            fmt.Sprintf("Autoscaling from zero (min=0) is not supported for %s platform", nodePool.Spec.Platform.Type),
					ObservedGeneration: nodePool.Generation,
				})
				return nil, nil
			}
		}

		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolAutoscalingEnabledConditionType,
			Status:             corev1.ConditionTrue,
			Reason:             hyperv1.AsExpectedReason,
			Message:            fmt.Sprintf("Maximum nodes: %v, Minimum nodes: %v", nodePool.Spec.AutoScaling.Max, ptr.Deref(nodePool.Spec.AutoScaling.Min, 0)),
			ObservedGeneration: nodePool.Generation,
		})
	} else {
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolAutoscalingEnabledConditionType,
			Status:             corev1.ConditionFalse,
			Reason:             hyperv1.AsExpectedReason,
			ObservedGeneration: nodePool.Generation,
		})
	}
	return nil, nil
}

func (r *NodePoolReconciler) updateManagementEnabledCondition(ctx context.Context, nodePool *hyperv1.NodePool, _ *hyperv1.HostedCluster) (*ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	if err := validateManagement(nodePool); err != nil {
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolUpdateManagementEnabledConditionType,
			Status:             corev1.ConditionFalse,
			Message:            err.Error(),
			Reason:             hyperv1.NodePoolValidationFailedReason,
			ObservedGeneration: nodePool.Generation,
		})
		// We don't return the error here as reconciling won't solve the input problem.
		// An update event will trigger reconciliation.
		log.Error(err, "validating management parameters failed")
		return &ctrl.Result{}, nil

	} else {
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolUpdateManagementEnabledConditionType,
			Status:             corev1.ConditionTrue,
			Reason:             hyperv1.AsExpectedReason,
			ObservedGeneration: nodePool.Generation,
		})
	}
	return nil, nil
}

func (r *NodePoolReconciler) releaseImageCondition(ctx context.Context, nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster) (*ctrl.Result, error) {
	_, err := r.getReleaseImage(ctx, hcluster, nodePool.Status.Version, nodePool.Spec.Release.Image)
	if err != nil {
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolValidReleaseImageConditionType,
			Status:             corev1.ConditionFalse,
			Reason:             hyperv1.NodePoolValidationFailedReason,
			Message:            fmt.Sprintf("Failed to get release image: %v", err.Error()),
			ObservedGeneration: nodePool.Generation,
		})
		return &ctrl.Result{}, fmt.Errorf("failed to look up release image metadata: %w", err)
	} else {
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolValidReleaseImageConditionType,
			Status:             corev1.ConditionTrue,
			Reason:             hyperv1.AsExpectedReason,
			Message:            fmt.Sprintf("Using release image: %s", nodePool.Spec.Release.Image),
			ObservedGeneration: nodePool.Generation,
		})
	}
	return nil, nil
}

func (r *NodePoolReconciler) ignitionEndpointAvailableCondition(ctx context.Context, nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster) (*ctrl.Result, error) {
	// Validate Ignition CA Secret.
	log := ctrl.LoggerFrom(ctx)
	controlPlaneNamespace := manifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name)

	if hcluster.Status.IgnitionEndpoint == "" {
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               string(hyperv1.IgnitionEndpointAvailable),
			Status:             corev1.ConditionFalse,
			Message:            "Ignition endpoint not available, waiting",
			Reason:             hyperv1.IgnitionEndpointMissingReason,
			ObservedGeneration: nodePool.Generation,
		})
		log.Info("Ignition endpoint not available, waiting")
		return &ctrl.Result{}, nil
	}
	// Gate on AzurePlatform (not just ARO HCP) because Azure DNS API throttling
	// (429s) can delay any Azure DNS zone, not only ARO-managed ones.
	// ServiceExternalDNSHostnameByHC already narrows this to public clusters with
	// an explicit external DNS hostname, so self-managed Azure without external
	// DNS is unaffected.
	if hcluster.Spec.Platform.Type == hyperv1.AzurePlatform {
		ignitionHostname := netutil.ServiceExternalDNSHostnameByHC(hcluster, hyperv1.Ignition)
		if ignitionHostname != "" {
			resolveDNSHostname := r.resolveDNSHostname
			if resolveDNSHostname == nil {
				resolveDNSHostname = netutil.ResolveDNSHostname
			}
			if err := resolveDNSHostname(ctx, ignitionHostname); err != nil {
				SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
					Type:               string(hyperv1.IgnitionEndpointAvailable),
					Status:             corev1.ConditionFalse,
					Reason:             hyperv1.ExternalDNSHostNotReachableReason,
					Message:            fmt.Sprintf("Ignition endpoint DNS hostname %q is not resolvable: %v", ignitionHostname, err),
					ObservedGeneration: nodePool.Generation,
				})
				log.Info("Ignition endpoint DNS hostname is not resolvable, waiting")
				return &ctrl.Result{RequeueAfter: 10 * time.Second}, nil
			}
		}
	}
	removeStatusCondition(&nodePool.Status.Conditions, string(hyperv1.IgnitionEndpointAvailable))

	caSecret := ignitionserver.IgnitionCACertSecret(controlPlaneNamespace)
	if err := r.Get(ctx, crclient.ObjectKeyFromObject(caSecret), caSecret); err != nil {
		if apierrors.IsNotFound(err) {
			SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
				Type:               string(hyperv1.IgnitionEndpointAvailable),
				Status:             corev1.ConditionFalse,
				Reason:             hyperv1.IgnitionCACertMissingReason,
				Message:            "still waiting for ignition CA cert Secret to exist",
				ObservedGeneration: nodePool.Generation,
			})
			log.Info("Ignition endpoint not available, waiting")
			return &ctrl.Result{}, nil
		} else {
			return &ctrl.Result{}, fmt.Errorf("failed to get ignition CA Secret: %w", err)
		}
	}
	removeStatusCondition(&nodePool.Status.Conditions, string(hyperv1.IgnitionEndpointAvailable))

	_, hasCACert := caSecret.Data[corev1.TLSCertKey]
	if !hasCACert {
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               string(hyperv1.IgnitionEndpointAvailable),
			Status:             corev1.ConditionFalse,
			Reason:             hyperv1.IgnitionCACertMissingReason,
			Message:            "CA Secret is missing tls.crt key",
			ObservedGeneration: nodePool.Generation,
		})
		log.Info("CA Secret is missing tls.crt key")
		return &ctrl.Result{}, nil

	}
	removeStatusCondition(&nodePool.Status.Conditions, string(hyperv1.IgnitionEndpointAvailable))
	return nil, nil
}

func (r *NodePoolReconciler) validArchPlatformCondition(ctx context.Context, nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster) (*ctrl.Result, error) {
	// Validate modifying CPU arch support for platform
	if !isArchAndPlatformSupported(nodePool) {
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolValidArchPlatform,
			Status:             corev1.ConditionFalse,
			Reason:             hyperv1.NodePoolInvalidArchPlatform,
			Message:            fmt.Sprintf("CPU arch %s is not supported for platform: %s, use 'amd64' instead", nodePool.Spec.Arch, nodePool.Spec.Platform.Type),
			ObservedGeneration: nodePool.Generation,
		})
	} else {
		if err := validateHCPayloadSupportsNodePoolCPUArch(hcluster, nodePool); err != nil {
			SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
				Type:               hyperv1.NodePoolValidArchPlatform,
				Status:             corev1.ConditionFalse,
				Reason:             hyperv1.NodePoolInvalidArchPlatform,
				Message:            err.Error(),
				ObservedGeneration: nodePool.Generation,
			})
			return &ctrl.Result{}, err
		} else {
			SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
				Type:               hyperv1.NodePoolValidArchPlatform,
				Status:             corev1.ConditionTrue,
				Reason:             hyperv1.AsExpectedReason,
				ObservedGeneration: nodePool.Generation,
			})
		}
	}
	return nil, nil
}

func (r *NodePoolReconciler) validMachineConfigCondition(ctx context.Context, nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster) (*ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	releaseImage, err := r.getReleaseImage(ctx, hcluster, nodePool.Status.Version, nodePool.Spec.Release.Image)
	if err != nil {
		return &ctrl.Result{}, fmt.Errorf("failed to look up release image metadata: %w", err)
	}

	// TODO (alberto): we should hide haproxy config generation within NewConfigGenerator and let the kubeconfig absence to be an error type.
	// The func consumer can then choose how to handle it.
	if hcluster.Status.KubeConfig == nil {
		log.Info("waiting on hostedCluster.status.kubeConfig to be set")
		return &ctrl.Result{}, nil
	}

	// Validate osImageStream before expensive config generation to fail fast.
	osStreamsEnabled := featuregate.Gate().Enabled(featuregate.OSStreams)
	if err := validateOSImageStream(ctx, r.Client, nodePool, releaseImage, osStreamsEnabled); err != nil {
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolValidMachineConfigConditionType,
			Status:             corev1.ConditionFalse,
			Reason:             hyperv1.NodePoolValidationFailedReason,
			Message:            err.Error(),
			ObservedGeneration: nodePool.Generation,
		})
		return &ctrl.Result{}, fmt.Errorf("failed to validate osImageStream: %w", err)
	}

	sharedIngressEndpoint, err := r.sharedIngressWorkerAPIEndpoint(ctx, hcluster)
	if err != nil {
		return &ctrl.Result{}, fmt.Errorf("failed to resolve shared ingress worker API endpoint: %w", err)
	}
	haproxyRawConfig, err := r.generateHAProxyRawConfig(ctx, nodePool, hcluster, releaseImage, sharedIngressEndpoint)
	if err != nil {
		return &ctrl.Result{}, fmt.Errorf("failed to generate HAProxy raw config: %w", err)
	}

	controlPlaneNamespace := manifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name)
	resolvedRHELStream, err := GetRHELStreamForBootImage(ctx, r.Client, nodePool, releaseImage, osStreamsEnabled)
	if err != nil {
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolValidPlatformImageType,
			Status:             corev1.ConditionFalse,
			Reason:             hyperv1.NodePoolValidationFailedReason,
			Message:            err.Error(),
			ObservedGeneration: nodePool.Generation,
		})
		return &ctrl.Result{}, fmt.Errorf("failed to resolve RHEL stream for boot image: %w", err)
	}
	_, err = NewConfigGenerator(ctx, r.Client, hcluster, nodePool, releaseImage, haproxyRawConfig, controlPlaneNamespace, sharedIngressEndpoint, resolvedRHELStream)
	if err != nil {
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolValidMachineConfigConditionType,
			Status:             corev1.ConditionFalse,
			Reason:             hyperv1.NodePoolValidationFailedReason,
			Message:            err.Error(),
			ObservedGeneration: nodePool.Generation,
		})
		return &ctrl.Result{}, fmt.Errorf("failed to generate config: %w", err)
	}

	SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
		Type:               hyperv1.NodePoolValidMachineConfigConditionType,
		Status:             corev1.ConditionTrue,
		Reason:             hyperv1.AsExpectedReason,
		ObservedGeneration: nodePool.Generation,
	})

	return nil, nil
}

// getIgnitionPayloadCR returns the NodePool's IgnitionPayload CR, or nil when it does not exist
// yet (or its kind is not installed — the CRD ships gated by the TechPreviewNoUpgrade feature set).
// The gate-ON conditions derive from the CR instead of the legacy token machinery.
func (r *NodePoolReconciler) getIgnitionPayloadCR(ctx context.Context, nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster) (*hyperv1.IgnitionPayload, error) {
	hcpNamespace := manifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name)
	cr := &hyperv1.IgnitionPayload{}
	if err := r.Get(ctx, crclient.ObjectKey{Namespace: hcpNamespace, Name: nodePool.GetName()}, cr); err != nil {
		if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, err
	}
	return cr, nil
}

// refineInPlaceUpgrade refines an in-progress update condition with the MachineSet annotations
// HCCO's in-place upgrader maintains: its progress text when an upgrade is in flight, or its
// failure reason and message when one failed. Both the legacy and the IgnitionPayload consumer
// paths key on the same annotations; a missing MachineSet or missing annotations leave the passed-in
// status, reason, and message untouched.
func (r *NodePoolReconciler) refineInPlaceUpgrade(ctx context.Context, nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster, status corev1.ConditionStatus, reason, message string) (corev1.ConditionStatus, string, string, error) {
	if nodePool.Spec.Management.UpgradeType != hyperv1.UpgradeTypeInPlace {
		return status, reason, message, nil
	}
	token, err := r.token(ctx, hcluster, nodePool)
	if err != nil {
		return status, reason, message, fmt.Errorf("error getting token: %w", err)
	}
	capi, err := newCAPI(token, hcluster.Spec.InfraID)
	if err != nil {
		return status, reason, message, fmt.Errorf("error getting capi client: %w", err)
	}
	machineSet := capi.machineSet()
	if err := r.Get(ctx, crclient.ObjectKeyFromObject(machineSet), machineSet); err != nil {
		if apierrors.IsNotFound(err) {
			return status, reason, message, nil
		}
		return status, reason, message, fmt.Errorf("failed to get MachineSet: %w", err)
	}
	if msg, ok := machineSet.Annotations[nodePoolAnnotationUpgradeInProgressTrue]; ok {
		return corev1.ConditionTrue, hyperv1.AsExpectedReason, msg, nil
	}
	if msg, ok := machineSet.Annotations[nodePoolAnnotationUpgradeInProgressFalse]; ok {
		return corev1.ConditionFalse, hyperv1.NodePoolInplaceUpgradeFailedReason, msg, nil
	}
	return status, reason, message, nil
}

func (r *NodePoolReconciler) updatingConfigCondition(ctx context.Context, nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster) (*ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)

	// Gate-ON: derive from the consumer's rollout state instead of the legacy rollout hashes, which
	// on this path are computed over a degraded input set (getCoreConfigs returns nil) and would
	// phantom-transition at adoption and on changes the consumer deliberately does not roll. A config
	// update is in progress while a decided rollout has not been accepted by the workload (the
	// pending-rollout marker), or while the generator has not published a payload for the latest
	// spec. A pool without a deployed-generation baseline (brand-new, or adoption still pending its
	// first publish) is not updating: its initial config application is not a change from a baseline,
	// matching the legacy semantics of an absent rollout annotation.
	if ignitionConsumerOwnsConfig(hcluster) {
		cr, err := r.getIgnitionPayloadCR(ctx, nodePool, hcluster)
		if err != nil {
			return &ctrl.Result{}, fmt.Errorf("failed to get IgnitionPayload for the updating-config condition: %w", err)
		}
		_, hasBaseline := nodePool.GetAnnotations()[ignitionconsumer.DeployedGenerationAnnotation]
		specPending := cr != nil && hasBaseline && !ignitionconsumer.SpecProcessed(cr)
		if !ignitionconsumer.RolloutPending(nodePool) && !specPending {
			SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
				Type:               hyperv1.NodePoolUpdatingConfigConditionType,
				Status:             corev1.ConditionFalse,
				Reason:             hyperv1.AsExpectedReason,
				ObservedGeneration: nodePool.Generation,
			})
			return nil, nil
		}
		status, reason := corev1.ConditionTrue, hyperv1.AsExpectedReason
		message := "Updating config in progress."
		if specPending {
			message = "Updating config in progress. Waiting for the IgnitionPayload generator to publish the updated config."
		} else if cr != nil {
			message = fmt.Sprintf("Updating config in progress. Target payload: generation %d (config %s)",
				cr.Status.Current.RolloutGeneration, cr.Status.Current.ConfigHash)
		}
		status, reason, message, err = r.refineInPlaceUpgrade(ctx, nodePool, hcluster, status, reason, message)
		if err != nil {
			return &ctrl.Result{}, err
		}
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolUpdatingConfigConditionType,
			Status:             status,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: nodePool.Generation,
		})
		log.Info("NodePool config is updating", "pendingRollout", ignitionconsumer.RolloutPending(nodePool), "specPending", specPending)
		return nil, nil
	}

	token, err := r.token(ctx, hcluster, nodePool)
	if err != nil {
		return &ctrl.Result{}, fmt.Errorf("error getting token: %w", err)
	}

	targetConfigHash := token.RolloutHashWithoutVersion()
	currentConfigHash := nodePool.GetAnnotations()[nodePoolAnnotationCurrentRolloutConfig]
	isUpdatingConfig := isUpdatingConfig(nodePool, targetConfigHash)
	if isUpdatingConfig {
		reason := hyperv1.AsExpectedReason
		message := fmt.Sprintf("Updating config in progress. Target config: %s", targetConfigHash)
		status := corev1.ConditionTrue

		status, reason, message, err = r.refineInPlaceUpgrade(ctx, nodePool, hcluster, status, reason, message)
		if err != nil {
			return &ctrl.Result{}, err
		}

		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolUpdatingConfigConditionType,
			Status:             status,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: nodePool.Generation,
		})
		log.Info("NodePool config is updating",
			"current", currentConfigHash,
			"target", targetConfigHash)
	} else {
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolUpdatingConfigConditionType,
			Status:             corev1.ConditionFalse,
			Reason:             hyperv1.AsExpectedReason,
			ObservedGeneration: nodePool.Generation,
		})
	}
	return nil, nil
}

func (r *NodePoolReconciler) configUpdatePendingCondition(ctx context.Context, nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster) (*ctrl.Result, error) {
	// Gate-ON: the drift signal this condition reports — management-side content changed without
	// triggering a rollout, so nodes retain the previous bytes until the next spec-driven rollout —
	// exists on the consumer path too (same-generation payload refreshes), but cannot be derived
	// from the legacy hash machinery, which is not computed there. Report not-tracked rather than a
	// fabricated value: the legacy comparison would compare hashes from different formulas over
	// different input sets and stick True forever.
	if ignitionConsumerOwnsConfig(hcluster) {
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolConfigUpdatePendingConditionType,
			Status:             corev1.ConditionFalse,
			Reason:             hyperv1.IgnitionPayloadNotTrackedReason,
			Message:            "Management-side config drift is not tracked on the IgnitionPayload path; refreshed payload bytes reach new and replacement machines, and existing nodes converge at the next spec-driven rollout.",
			ObservedGeneration: nodePool.Generation,
		})
		return nil, nil
	}

	token, err := r.token(ctx, hcluster, nodePool)
	if err != nil {
		return &ctrl.Result{}, fmt.Errorf("error getting token: %w", err)
	}

	// Config drift exists when the full payload hash differs from the last-applied
	// payload, but the rollout hash has not changed. This means management-side
	// content (e.g. HAProxy image) changed without triggering a rollout.
	currentRolloutConfig := nodePool.GetAnnotations()[nodePoolAnnotationCurrentRolloutConfig]
	targetRolloutConfig := token.RolloutHashWithoutVersion()
	targetFullHash := token.Hash()
	currentFullHash := nodePool.GetAnnotations()[nodePoolAnnotationCurrentConfigVersion]

	isUpdating := isUpdatingConfig(nodePool, targetRolloutConfig) || isUpdatingVersion(nodePool, token.Version())
	hasDrift := currentFullHash != "" && targetFullHash != currentFullHash && currentRolloutConfig == targetRolloutConfig

	if hasDrift && !isUpdating {
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolConfigUpdatePendingConditionType,
			Status:             corev1.ConditionTrue,
			Reason:             hyperv1.ManagementConfigDriftReason,
			Message:            "Management-side configuration has changed without triggering a rollout. Nodes retain the previous management-side configuration until the next spec-driven rollout (release upgrade or configuration change).",
			ObservedGeneration: nodePool.Generation,
		})
	} else {
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolConfigUpdatePendingConditionType,
			Status:             corev1.ConditionFalse,
			Reason:             hyperv1.AsExpectedReason,
			ObservedGeneration: nodePool.Generation,
		})
	}
	return nil, nil
}

func (r *NodePoolReconciler) updatingVersionCondition(ctx context.Context, nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster) (*ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	releaseImage, err := r.getReleaseImage(ctx, hcluster, nodePool.Status.Version, nodePool.Spec.Release.Image)
	if err != nil {
		return &ctrl.Result{}, fmt.Errorf("failed to look up release image metadata: %w", err)
	}

	targetVersion := releaseImage.Version()
	isUpdatingVersion := isUpdatingVersion(nodePool, targetVersion)
	if isUpdatingVersion {
		reason := hyperv1.AsExpectedReason
		message := fmt.Sprintf("Updating version in progress. Target version: %s", targetVersion)
		status := corev1.ConditionTrue

		status, reason, message, err = r.refineInPlaceUpgrade(ctx, nodePool, hcluster, status, reason, message)
		if err != nil {
			return &ctrl.Result{}, err
		}

		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolUpdatingVersionConditionType,
			Status:             status,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: nodePool.Generation,
		})
		log.Info("NodePool version is updating",
			"current", nodePool.Status.Version, "target", targetVersion)
	} else {
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolUpdatingVersionConditionType,
			Status:             corev1.ConditionFalse,
			Reason:             hyperv1.AsExpectedReason,
			ObservedGeneration: nodePool.Generation,
		})
	}

	return nil, nil
}

// validGeneratedPayloadFromCR maps the IgnitionPayload's generation state onto the NodePool's
// ValidGeneratedPayload condition on the consumer path, where the legacy token Secret the condition
// otherwise reads never exists.
func validGeneratedPayloadFromCR(cr *hyperv1.IgnitionPayload) (status corev1.ConditionStatus, reason, message string) {
	switch {
	case cr == nil:
		return corev1.ConditionFalse, hyperv1.NodePoolNotFoundReason, "the IgnitionPayload has not been created yet; the consumer authors it on the pool's next reconcile"
	case apimeta.FindStatusCondition(cr.Status.Conditions, hyperv1.IgnitionPayloadPayloadGeneratedCondition) == nil:
		return corev1.ConditionFalse, hyperv1.AsExpectedReason, "the IgnitionPayload generator has not reported a generation yet"
	case !ignitionconsumer.SpecProcessed(cr):
		return corev1.ConditionFalse, hyperv1.AsExpectedReason, "waiting for the IgnitionPayload generator to publish the payload for the latest config; machine replicas, autoscaling, and health checks keep reconciling, and version and config changes wait for the payload"
	case apimeta.IsStatusConditionTrue(cr.Status.Conditions, hyperv1.IgnitionPayloadPayloadGeneratedCondition):
		return corev1.ConditionTrue, hyperv1.AsExpectedReason, "the current payload was generated from the latest config"
	default:
		cond := apimeta.FindStatusCondition(cr.Status.Conditions, hyperv1.IgnitionPayloadPayloadGeneratedCondition)
		if cond.Reason == "" {
			cond.Reason = hyperv1.AsExpectedReason
		}
		return corev1.ConditionFalse, cond.Reason, cond.Message
	}
}

func (r NodePoolReconciler) validGeneratedPayloadCondition(ctx context.Context, nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster) (*ctrl.Result, error) {
	// Gate-ON: derive from the IgnitionPayload CR's PayloadGenerated condition instead of the legacy
	// token Secret, which the consumer path never creates. This is also the condition that explains
	// a pending payload: while it is False the pool's machines keep reconciling (replicas,
	// autoscaler bounds, MachineHealthChecks, status); only spec propagation waits
	// (CAPI.consumerHoldsSpecPropagation), and a pool with no workload waits for its first publish.
	if ignitionConsumerOwnsConfig(hcluster) {
		cr, err := r.getIgnitionPayloadCR(ctx, nodePool, hcluster)
		if err != nil {
			return &ctrl.Result{}, fmt.Errorf("failed to get IgnitionPayload for the valid-generated-payload condition: %w", err)
		}
		status, reason, message := validGeneratedPayloadFromCR(cr)
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolValidGeneratedPayloadConditionType,
			Status:             status,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: nodePool.Generation,
		})
		return nil, nil
	}

	// Signal ignition payload generation
	token, err := r.token(ctx, hcluster, nodePool)
	if err != nil {
		return &ctrl.Result{}, fmt.Errorf("error getting token: %w", err)
	}
	// Record the deployed bootstrap hash so effectiveSecrets resolves the
	// same secret the main reconcile maintains. r.token() does not set it,
	// and without it resolveEffectiveHash cannot see the deployed state:
	// during an in-flight rollout with management-side drift it falls through
	// to the current Hash() secret, which may not exist, and this condition
	// would report False (NotFound) for the whole rollout.
	if err := r.resolveDeployedBootstrapHash(ctx, token, nodePool, hcluster); err != nil {
		return &ctrl.Result{}, err
	}
	// Use effectiveSecrets to get the correct secret name during management-side drift.
	// When only management-side content changes (e.g., HAProxy image), the deployed
	// secret keeps its old hash, and Token.Reconcile maintains that secret rather than
	// creating a new one.
	tokenSecret, _ := token.effectiveSecrets(token.isOutdated())
	condition, err := r.createValidGeneratedPayloadCondition(ctx, tokenSecret, nodePool.Generation)
	if err != nil {
		return &ctrl.Result{}, fmt.Errorf("error setting ValidGeneratedPayload condition: %w", err)
	}
	SetStatusCondition(&nodePool.Status.Conditions, *condition)
	return nil, nil
}

func (r NodePoolReconciler) reachedIgnitionEndpointCondition(ctx context.Context, nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster) (*ctrl.Result, time.Duration, error) {
	// New ignition path: the legacy token Secret (and its ignition-reached annotation) does not exist,
	// so derive this condition from the IgnitionPayload CR's IgnitionReached condition — set True by the
	// serving tier once a node fetches the current payload. Without this the condition is stuck False on
	// the new path, which also blocks MachineHealthCheck creation on autoRepair pools. The CPO-capability
	// gate matches the main reconcile so this condition is derived from the same source the active path uses.
	cpoCapabilities, err := r.detectCPOCapabilities(ctx, hcluster)
	if err != nil {
		return &ctrl.Result{}, 0, fmt.Errorf("failed to detect CPO capabilities: %w", err)
	}
	if ignitionPayloadConsumerEnabled(hcluster, cpoCapabilities.SupportsIgnitionPayloadSystem) {
		// No-roll adoption (and the steady state that follows) never replaces a pool's Machines, and
		// adopted nodes booted against the legacy endpoint never re-fetch, so a previously True
		// condition must be preserved: the new payload's initial IgnitionReached=False would
		// otherwise stick — and, MachineHealthCheck creation being gated on this condition, silently
		// disable autoRepair until an unrelated Machine happens to boot. A genuine Replace rollout
		// resets it: once the generator has published a generation past the recorded baseline, the
		// incoming Machines must prove a fetch of the current payload before the condition is True
		// again. An InPlace rollout must not: its nodes upgrade in place and never fetch the
		// endpoint (the upgrader copies the payload bytes from the compat Secret), so the reset
		// could never be re-proven — a True condition stays True, mirroring the legacy path's
		// InPlace exception below.
		if old := FindStatusCondition(nodePool.Status.Conditions, hyperv1.NodePoolReachedIgnitionEndpoint); old != nil && old.Status == corev1.ConditionTrue &&
			(nodePool.Spec.Management.UpgradeType == hyperv1.UpgradeTypeInPlace || !r.ignitionConsumerRolledOut(ctx, nodePool, hcluster)) {
			return nil, 0, nil
		}
		SetStatusCondition(&nodePool.Status.Conditions, *r.ignitionPayloadReachedCondition(ctx, nodePool, hcluster))
		return nil, 0, nil
	}
	token, err := r.token(ctx, hcluster, nodePool)
	if err != nil {
		return &ctrl.Result{}, 0, fmt.Errorf("error getting token: %w", err)
	}
	// Record the deployed bootstrap hash so effectiveSecrets resolves the
	// same secret the main reconcile maintains (see
	// validGeneratedPayloadCondition for the rationale).
	if err := r.resolveDeployedBootstrapHash(ctx, token, nodePool, hcluster); err != nil {
		return &ctrl.Result{}, 0, err
	}
	// Use effectiveSecrets to get the correct secret name during management-side drift.
	// When only management-side content changes (e.g., HAProxy image), the deployed
	// secret keeps its old hash, and Token.Reconcile maintains that secret rather than
	// creating a new one.
	tokenSecret, _ := token.effectiveSecrets(token.isOutdated())
	oldReachedIgnitionEndpointCondition := FindStatusCondition(nodePool.Status.Conditions, hyperv1.NodePoolReachedIgnitionEndpoint)
	// when an InPlace upgrade occurs, a new token-secret is generated, but since nodes don't reboot and reignite,
	// the new token-secret wouldn't have the `hypershift.openshift.io/ignition-reached` annotation set.
	// this results in the NodePoolReachedIgnitionEndpoint condition to report False, although the ignition-server could have been already reached.
	//
	// if ignition is already reached and InPlace upgrade is used, skip recomputing the NodePoolReachedIgnitionEndpoint condition
	// to avoid resetting the condition to False because of the missing the annotation on the new generated token-secret.
	var requeueAfter time.Duration
	if oldReachedIgnitionEndpointCondition == nil || oldReachedIgnitionEndpointCondition.Status != corev1.ConditionTrue || nodePool.Spec.Management.UpgradeType != hyperv1.UpgradeTypeInPlace {
		reachedIgnitionEndpointCondition, requeue, err := r.createReachedIgnitionEndpointCondition(
			ctx,
			tokenSecret,
			nodePool.Generation,
			nodePoolExpectsWorkers(nodePool),
			oldReachedIgnitionEndpointCondition,
			hcluster,
		)
		if err != nil {
			return &ctrl.Result{}, 0, fmt.Errorf("error setting IgnitionReached condition: %w", err)
		}
		requeueAfter = requeue

		SetStatusCondition(&nodePool.Status.Conditions, *reachedIgnitionEndpointCondition)
	}
	return nil, requeueAfter, nil
}

func (r NodePoolReconciler) machineAndNodeConditions(ctx context.Context, nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster) (*ctrl.Result, time.Duration, error) {
	// Set AllMachinesReadyCondition.
	// Get all Machines for NodePool.
	requeueAfter, err := r.setMachineAndNodeConditions(ctx, nodePool, hcluster)
	if err != nil {
		return &ctrl.Result{}, 0, err
	}
	return nil, requeueAfter, nil
}

func (r NodePoolReconciler) reconciliationActiveCondition(ctx context.Context, nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster) (*ctrl.Result, error) {
	// Set ReconciliationActive condition
	SetStatusCondition(&nodePool.Status.Conditions, generateReconciliationActiveCondition(nodePool.Spec.PausedUntil, nodePool.Generation))
	return nil, nil
}

// setMachineAndNodeConditions sets the nodePool's AllMachinesReady and AllNodesHealthy conditions.
func (r *NodePoolReconciler) setMachineAndNodeConditions(ctx context.Context, nodePool *hyperv1.NodePool, hc *hyperv1.HostedCluster) (time.Duration, error) {
	// Get all Machines for NodePool.
	machines, err := r.getMachinesForNodePool(ctx, nodePool)
	if err != nil {
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolAllMachinesReadyConditionType,
			Status:             corev1.ConditionUnknown,
			Reason:             hyperv1.NodePoolFailedToGetReason,
			Message:            err.Error(),
			ObservedGeneration: nodePool.Generation,
		})
		return 0, fmt.Errorf("failed to get Machines: %w", err)
	}

	r.setAllMachinesReadyCondition(nodePool, machines)

	requeueAfter := r.setAllNodesHealthyCondition(nodePool, machines, hc)

	err = r.setCIDRConflictCondition(ctx, nodePool, machines, hc)
	if err != nil {
		return 0, err
	}

	if nodePool.Spec.Platform.Type == hyperv1.KubevirtPlatform {
		err = r.setAllMachinesLMCondition(ctx, nodePool, hc)
		if err != nil {
			return 0, err
		}
	}

	return requeueAfter, nil
}

func (r *NodePoolReconciler) setAllNodesHealthyCondition(nodePool *hyperv1.NodePool, machines []*capiv1.Machine, hc *hyperv1.HostedCluster) time.Duration {
	status := corev1.ConditionTrue
	reason := hyperv1.AsExpectedReason
	message := hyperv1.AllIsWellMessage
	var requeueAfter time.Duration

	if numMachines := len(machines); numMachines == 0 {
		status = corev1.ConditionFalse
		reason = hyperv1.NodePoolNotFoundReason
		message = "No Machines are created"
		if nodePool.Spec.Replicas != nil && *nodePool.Spec.Replicas == 0 {
			reason = hyperv1.AsExpectedReason
			message = "NodePool set to no replicas"
		}
	} else {
		numNotHealthy := 0
		hasStalledConnectivity := false
		var minRemaining time.Duration
		now := time.Now()
		messageMap := make(map[string][]string)

		recordMachineStall := func(machine *capiv1.Machine, condition *machineConditionResult) {
			if remaining, ok := machineStallRemaining(machine, condition, now); ok {
				if remaining == 0 {
					hasStalledConnectivity = true
				} else if minRemaining == 0 || remaining < minRemaining {
					minRemaining = remaining
				}
			}
		}

		for _, machine := range machines {
			condition := findMachineStatusCondition(machine, string(capiv1.MachineNodeHealthyCondition))
			if condition == nil {
				// NodeHealthy condition not yet reported; treat as not healthy.
				status = corev1.ConditionFalse
				numNotHealthy++
				mapReason := capiv1.WaitingForNodeRefV1Beta1Reason
				mapMessage := fmt.Sprintf("Machine %s: %s\n", machine.Name, mapReason)
				messageMap[mapReason] = append(messageMap[mapReason], mapMessage)
				recordMachineStall(machine, nil)
			} else if condition.Status != metav1.ConditionTrue {
				status = corev1.ConditionFalse
				numNotHealthy++
				mapReason := condition.Reason
				var mapMessage string
				if condition.Message != "" {
					mapMessage = fmt.Sprintf("Machine %s: %s: %s\n", machine.Name, condition.Reason, condition.Message)
				} else {
					mapMessage = fmt.Sprintf("Machine %s: %s\n", machine.Name, condition.Reason)
				}
				messageMap[mapReason] = append(messageMap[mapReason], mapMessage)
				if mapReason == capiv1.WaitingForNodeRefV1Beta1Reason || mapReason == capiv1.NodeInspectionFailedV1Beta1Reason {
					recordMachineStall(machine, condition)
				}
			}
		}
		if numNotHealthy > 0 {
			// Reserve space for the platform-specific connectivity hint before
			// aggregating per-machine messages so truncation on large NodePools
			// does not drop the actionable hint.
			hint := nodeConnectivityHint(hc)
			budget := maxGlobalMessageLength
			if hasStalledConnectivity && hint != "" {
				budget -= len(hint) + 1
			}
			reason, message = aggregateMachineReasonsAndMessagesWithMaxLength(messageMap, numMachines, numNotHealthy, aggregatorMachineStateHealthy, budget)
			if hasStalledConnectivity {
				if hint != "" && len(message)+1+len(hint) <= maxGlobalMessageLength {
					message = message + "\n" + hint
				}
			} else if minRemaining > 0 && hint != "" {
				requeueAfter = minRemaining
			}
		}
	}

	allMachinesHealthyCondition := &hyperv1.NodePoolCondition{
		Type:               hyperv1.NodePoolAllNodesHealthyConditionType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: nodePool.Generation,
	}
	SetStatusCondition(&nodePool.Status.Conditions, *allMachinesHealthyCondition)
	return requeueAfter
}

// machineStallRemaining returns how much time remains before a Machine reaches
// bootstrapStallThreshold, using the already-resolved NodeHealthy condition's
// LastTransitionTime when set, and falling back to machine.CreationTimestamp
// when the condition is absent or has a zero LastTransitionTime.
// When the threshold has already elapsed, it returns (0, true). When neither
// timestamp is set, it returns (0, false).
func machineStallRemaining(machine *capiv1.Machine, condition *machineConditionResult, now time.Time) (time.Duration, bool) {
	var since time.Time
	switch {
	case condition != nil && !condition.LastTransitionTime.IsZero():
		since = condition.LastTransitionTime.Time
	case !machine.CreationTimestamp.IsZero():
		since = machine.CreationTimestamp.Time
	default:
		return 0, false
	}

	if elapsed := now.Sub(since); elapsed >= bootstrapStallThreshold {
		return 0, true
	} else {
		return bootstrapStallThreshold - elapsed, true
	}
}

func azureUsesPrivateLink(hc *hyperv1.HostedCluster) bool {
	if hc == nil || hc.Spec.Platform.Type != hyperv1.AzurePlatform {
		return false
	}
	return !netutil.UseSwiftNetworkingHC(hc) && netutil.IsPrivateHC(hc)
}

// nodeConnectivityHint returns a platform-specific troubleshooting hint when
// nodes appear stalled waiting to register with the API server
// (WaitingForNodeRef or NodeInspectionFailed).
func nodeConnectivityHint(hc *hyperv1.HostedCluster) string {
	if hc == nil {
		return ""
	}
	switch hc.Spec.Platform.Type {
	case hyperv1.AWSPlatform:
		return "Nodes may be unable to reach the API server. Verify security group egress rules allow traffic to the configured API server endpoint, check NACLs and route table configuration."
	case hyperv1.AzurePlatform:
		if azureUsesPrivateLink(hc) {
			return "Nodes may be unable to reach the API server. Verify NSG rules and Private Link Service connectivity."
		}
		return "Nodes may be unable to reach the API server. Verify NSG rules and network connectivity."
	default:
		return ""
	}
}

func (r *NodePoolReconciler) setAllMachinesReadyCondition(nodePool *hyperv1.NodePool, machines []*capiv1.Machine) {
	status := corev1.ConditionTrue
	reason := hyperv1.AsExpectedReason
	message := hyperv1.AllIsWellMessage

	if numMachines := len(machines); numMachines == 0 {
		status = corev1.ConditionFalse
		reason = hyperv1.NodePoolNotFoundReason
		message = "No Machines are created"
		if nodePool.Spec.Replicas != nil && *nodePool.Spec.Replicas == 0 {
			reason = hyperv1.AsExpectedReason
			message = "NodePool set to no replicas"
		}
	} else {
		// Aggregate conditions.
		// This a rudimentary approach which aggregates every Machine, until
		// https://github.com/kubernetes-sigs/cluster-api/pull/6218 and
		// https://github.com/kubernetes-sigs/cluster-api/pull/6025
		// are solved.
		// Eventually we should solve this in CAPI to make it available in MachineDeployments / MachineSets
		// with a consumable "Reason" and an aggregated "Message".

		numNotReady := 0
		messageMap := make(map[string][]string)
		hasInfraFailure := false

		for _, machine := range machines {
			readyCond := findMachineStatusCondition(machine, string(capiv1.ReadyCondition))
			if readyCond == nil {
				// Ready condition not yet reported; treat as not ready.
				status = corev1.ConditionFalse
				numNotReady++
				mapReason := capiv1.WaitingForInfrastructureFallbackV1Beta1Reason
				mapMessage := fmt.Sprintf("Machine %s: %s\n", machine.Name, mapReason)
				messageMap[mapReason] = append(messageMap[mapReason], mapMessage)
			} else if readyCond.Status != metav1.ConditionTrue {
				status = corev1.ConditionFalse
				numNotReady++
				infraReadyCond := findMachineStatusCondition(machine, string(capiv1.InfrastructureReadyCondition))
				// We append the reason as part of the higher Message, since the message is meaningless.
				// This is how a CAPI condition looks like in AWS for an instance deleted out of band failure.
				//	- lastTransitionTime: "2022-11-28T15:14:28Z"
				//		message: 1 of 2 completed
				//		reason: InstanceTerminated
				//		severity: Error
				//		status: "False"
				//		type: Ready
				var mapReason, mapMessage string
				if infraReadyCond != nil && infraReadyCond.Status != metav1.ConditionTrue {
					// Always use InfrastructureReady reason for classification —
					// this is where provider-specific failure reasons live
					// (e.g. InstanceProvisionFailed). The Ready summary condition
					// often carries a generic reason that hides the actual
					// provider error, especially when CAPI uses SetSummary with
					// step-counter options.
					mapReason = infraReadyCond.Reason
					// For the display message, prefer InfrastructureReady's
					// message unless it's a step-counter; fall back to Ready's
					// message.
					if !isSetupCounterCondMessage.MatchString(infraReadyCond.Message) {
						mapMessage = fmt.Sprintf("Machine %s: %s: %s\n", machine.Name, infraReadyCond.Reason, infraReadyCond.Message)
					} else if readyCond.Message != "" && !isSetupCounterCondMessage.MatchString(readyCond.Message) {
						mapMessage = fmt.Sprintf("Machine %s: %s: %s\n", machine.Name, infraReadyCond.Reason, readyCond.Message)
					} else {
						mapMessage = fmt.Sprintf("Machine %s: %s\n", machine.Name, infraReadyCond.Reason)
					}
				} else {
					mapReason = readyCond.Reason
					if readyCond.Message != "" && !isSetupCounterCondMessage.MatchString(readyCond.Message) {
						mapMessage = fmt.Sprintf("Machine %s: %s: %s\n", machine.Name, readyCond.Reason, readyCond.Message)
					} else {
						mapMessage = fmt.Sprintf("Machine %s: %s\n", machine.Name, readyCond.Reason)
					}
				}

				if isTerminalInfraReason(nodePool.Spec.Platform.Type, mapReason) {
					hasInfraFailure = true
				}

				messageMap[mapReason] = append(messageMap[mapReason], mapMessage)
			}
		}
		if numNotReady > 0 {
			reason, message = aggregateMachineReasonsAndMessages(messageMap, numMachines, numNotReady, aggregatorMachineStateReady)
			if hasInfraFailure {
				reason = hyperv1.NodePoolInfrastructureFailureReason
				if nodePool.Spec.Management.AutoRepair {
					message += "\nAutoRepair is enabled; the MachineHealthCheck will attempt to replace unhealthy machines unless the number of unhealthy machines exceeds maxUnhealthy (default 2)."
				}
			}
		}
	}

	allMachinesReadyCondition := &hyperv1.NodePoolCondition{
		Type:               hyperv1.NodePoolAllMachinesReadyConditionType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: nodePool.Generation,
	}

	SetStatusCondition(&nodePool.Status.Conditions, *allMachinesReadyCondition)
}

// terminalInfraReasons maps each platform type to the set of
// ReadyCondition reasons that indicate a persistent infrastructure
// failure requiring manual intervention.
// Reasons are provider-owned; each provider emits its own set of
// reasons on the InfrastructureReady condition, which CAPI
// best-effort-converts into the Machine's v1beta2 ReadyCondition
// reason. We classify on reasons only — message text is not a
// stable contract and must not be used for classification.
var terminalInfraReasons = map[hyperv1.PlatformType]map[string]bool{
	hyperv1.AWSPlatform: {
		"InstanceTerminated":      true, // CAPA: instance reached terminal state
		"InstanceProvisionFailed": true, // CAPA: failed to provision instance
	},
	hyperv1.AzurePlatform: {
		"VMProvisionFailed": true, // CAPZ: failed to provision VM

		// TODO(CAPZ): Remove "Failed" once CAPZ surfaces "VMProvisionFailed"
		// on InfrastructureReady. Today CAPZ sets VMRunning to
		// "VMProvisionFailed" but the DisksReady condition also fails with
		// the generic "Failed" reason, and the CAPI summary picks that one
		// for InfrastructureReady. A follow-up to CAPZ#6737
		// (https://github.com/kubernetes-sigs/cluster-api-provider-azure/pull/6737)
		// needs to reorder the summary so VMRunning takes priority.
		// Until then, "Failed" is the only reason HyperShift can observe
		// on InfrastructureReady for Azure VM provisioning failures.
		"Failed": true, // CAPZ: generic failure reason (see TODO above)
	},
	hyperv1.IBMCloudPlatform: {
		"InstanceProvisionFailed": true, // CAPIBM: failed to provision instance
		"InstanceErrored":         true, // CAPIBM: instance in error state
	},
	hyperv1.PowerVSPlatform: {
		"InstanceProvisionFailed": true, // CAPIBM PowerVS: failed to provision
		"InstanceErrored":         true, // CAPIBM PowerVS: instance in error state
	},
	hyperv1.OpenStackPlatform: {
		"InstanceCreateFailed": true, // CAPO: failed to create instance
		"InstanceStateError":   true, // CAPO: instance in error state
	},
	hyperv1.KubevirtPlatform: {
		"VMCreateFailed": true, // CAPK: failed to create VM
	},
}

// isTerminalInfraReason returns true if the given ReadyCondition reason
// is a known terminal infrastructure failure for the specified platform.
func isTerminalInfraReason(platform hyperv1.PlatformType, reason string) bool {
	reasons, ok := terminalInfraReasons[platform]
	if !ok {
		return false
	}
	return reasons[reason]
}

type cidrConflictEntry struct {
	ip   string
	cidr string
}

func (r *NodePoolReconciler) setCIDRConflictCondition(ctx context.Context, nodePool *hyperv1.NodePool, machines []*capiv1.Machine, hc *hyperv1.HostedCluster) error {
	log := ctrl.LoggerFrom(ctx)
	maxMessageLength := 256

	if len(machines) < 1 || len(hc.Spec.Networking.ClusterNetwork) < 1 {
		removeStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolClusterNetworkCIDRConflictType)
		return nil
	}

	var clusterNetworks []netip.Prefix
	for _, cn := range hc.Spec.Networking.ClusterNetwork {
		prefix, err := netip.ParsePrefix(cn.CIDR.String())
		if err != nil {
			return err
		}
		clusterNetworks = append(clusterNetworks, prefix)
	}

	messages := []string{}
	for _, machine := range machines {
		seen := make(map[string]struct{})
		var conflicting []cidrConflictEntry
		hasAddressOutsideClusterNetwork := false

		for _, addr := range machine.Status.Addresses {
			if addr.Type != capiv1.MachineExternalIP && addr.Type != capiv1.MachineInternalIP {
				continue
			}

			ipaddr, err := netip.ParseAddr(addr.Address)
			if err != nil {
				return err
			}
			key := ipaddr.String()
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}

			if ipaddr.IsLinkLocalUnicast() || ipaddr.IsLinkLocalMulticast() {
				continue
			}

			matchedCIDR := ""
			for _, cn := range clusterNetworks {
				if cn.Contains(ipaddr) {
					matchedCIDR = cn.String()
					break
				}
			}
			if matchedCIDR != "" {
				conflicting = append(conflicting, cidrConflictEntry{ip: addr.Address, cidr: matchedCIDR})
			} else {
				hasAddressOutsideClusterNetwork = true
			}
		}

		// When a machine has addresses both inside and outside the cluster network,
		// the in-network addresses are typically CNI-internal (e.g. OVN-Kubernetes
		// management port IPs on KubeVirt VMs) and do not represent a real conflict.
		// Only report a conflict when ALL of a machine's addresses fall within the
		// cluster network, which indicates the machine's infrastructure IP genuinely
		// overlaps with the pod CIDR.
		if !hasAddressOutsideClusterNetwork {
			for _, entry := range conflicting {
				messages = append(messages, fmt.Sprintf("machine [%s] with ip [%s] collides with cluster-network cidr [%s]", machine.Name, entry.ip, entry.cidr))
			}
		} else if len(conflicting) > 0 {
			log.V(4).Info("Skipping CNI-internal addresses for CIDR conflict check",
				"machine", machine.Name,
				"suppressedCount", len(conflicting))
		}
	}

	if len(messages) > 0 {
		message := ""
		for _, entry := range messages {
			if len(message) == 0 {
				message = entry
			} else if len(entry)+len(message) < maxMessageLength {
				message = message + ", " + entry
			} else {
				message = message + ", too many similar errors..."
			}
		}

		cidrConflictCondition := &hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolClusterNetworkCIDRConflictType,
			Status:             corev1.ConditionTrue,
			Reason:             hyperv1.InvalidConfigurationReason,
			Message:            message,
			ObservedGeneration: nodePool.Generation,
		}
		SetStatusCondition(&nodePool.Status.Conditions, *cidrConflictCondition)
	} else {
		removeStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolClusterNetworkCIDRConflictType)
	}

	return nil
}

// createReachedIgnitionEndpointCondition creates a condition for the NodePool based on the tokenSecret data.
// When the NodePool expects workers, ignition has not been reached yet, and the platform
// provides a troubleshooting hint, it also returns the remaining duration until
// bootstrapStallThreshold so the controller can requeue at the threshold boundary.
// ignitionPayloadReachedCondition maps the IgnitionPayload CR's IgnitionReached condition onto the
// NodePool's NodePoolReachedIgnitionEndpoint condition for the gate-ON (new ignition) path. The
// serving tier sets the CR's IgnitionReached to True once a booting node fetches the current payload,
// which is the new-model equivalent of the legacy token Secret's ignition-reached annotation. The CR
// lives in the HCP namespace under the NodePool's name.
// ignitionConsumerRolledOut reports whether a genuine IgnitionPayload rollout is pending for this
// NodePool: the generator has published a generation past the deployed-generation baseline recorded
// at adoption. The baseline advances once the consumer decides the rollout, so this is true only
// between the generator's generation advance and the consumer's next decision — exactly the window
// in which the pool's Machines are about to be replaced and a previously True reached-ignition
// condition must be re-derived from fresh fetches. Read errors and a missing or malformed baseline
// count as "not rolled out": a transient failure must never reset an established True condition.
func (r NodePoolReconciler) ignitionConsumerRolledOut(ctx context.Context, nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster) bool {
	hcpNamespace := manifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name)
	cr := &hyperv1.IgnitionPayload{}
	if err := r.Get(ctx, crclient.ObjectKey{Namespace: hcpNamespace, Name: nodePool.GetName()}, cr); err != nil {
		return false
	}
	baseline, hasBaseline := nodePool.GetAnnotations()[ignitionconsumer.DeployedGenerationAnnotation]
	if !hasBaseline {
		return false
	}
	baselineGeneration, err := strconv.ParseInt(baseline, 10, 64)
	if err != nil {
		return false
	}
	return cr.Status.Current.RolloutGeneration > baselineGeneration
}

func (r NodePoolReconciler) ignitionPayloadReachedCondition(ctx context.Context, nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster) *hyperv1.NodePoolCondition {
	hcpNamespace := manifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name)
	cr := &hyperv1.IgnitionPayload{}
	if err := r.Get(ctx, crclient.ObjectKey{Namespace: hcpNamespace, Name: nodePool.GetName()}, cr); err != nil {
		reason := hyperv1.NodePoolNotFoundReason
		if !apierrors.IsNotFound(err) {
			reason = hyperv1.NodePoolFailedToGetReason
		}
		return &hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolReachedIgnitionEndpoint,
			Status:             corev1.ConditionFalse,
			Reason:             reason,
			Message:            err.Error(),
			ObservedGeneration: nodePool.Generation,
		}
	}
	if apimeta.IsStatusConditionTrue(cr.Status.Conditions, hyperv1.IgnitionPayloadIgnitionReachedCondition) {
		return &hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolReachedIgnitionEndpoint,
			Status:             corev1.ConditionTrue,
			Reason:             hyperv1.AsExpectedReason,
			ObservedGeneration: nodePool.Generation,
		}
	}
	return &hyperv1.NodePoolCondition{
		Type:               hyperv1.NodePoolReachedIgnitionEndpoint,
		Status:             corev1.ConditionFalse,
		Reason:             hyperv1.IgnitionNotReached,
		ObservedGeneration: nodePool.Generation,
	}
}

func (r NodePoolReconciler) createReachedIgnitionEndpointCondition(ctx context.Context, tokenSecret *corev1.Secret, generation int64, expectsWorkers bool, oldCondition *hyperv1.NodePoolCondition, hc *hyperv1.HostedCluster) (*hyperv1.NodePoolCondition, time.Duration, error) { //nolint:unparam // error return kept for API consistency
	var condition *hyperv1.NodePoolCondition
	if err := r.Get(ctx, crclient.ObjectKeyFromObject(tokenSecret), tokenSecret); err != nil {
		if !apierrors.IsNotFound(err) {
			condition = &hyperv1.NodePoolCondition{
				Type:               hyperv1.NodePoolReachedIgnitionEndpoint,
				Status:             corev1.ConditionFalse,
				Reason:             hyperv1.NodePoolFailedToGetReason,
				Message:            err.Error(),
				ObservedGeneration: generation,
			}
		} else {
			condition = &hyperv1.NodePoolCondition{
				Type:               hyperv1.NodePoolReachedIgnitionEndpoint,
				Status:             corev1.ConditionFalse,
				Reason:             hyperv1.NodePoolNotFoundReason,
				Message:            err.Error(),
				ObservedGeneration: generation,
			}
		}
		return condition, 0, nil
	}

	if _, ok := tokenSecret.Annotations[TokenSecretIgnitionReachedAnnotation]; !ok {
		var requeueAfter time.Duration
		includeHint := false
		if expectsWorkers {
			// Prefer the existing False condition's LastTransitionTime so token Secret
			// rotations during an ongoing stall do not reset the stall clock.
			// Fall back to tokenSecret.CreationTimestamp on the initial reconcile or
			// when transitioning from True to False (e.g., Replace upgrade).
			var since time.Time
			switch {
			case oldCondition != nil && oldCondition.Status == corev1.ConditionFalse && !oldCondition.LastTransitionTime.IsZero():
				since = oldCondition.LastTransitionTime.Time
			case !tokenSecret.CreationTimestamp.IsZero():
				since = tokenSecret.CreationTimestamp.Time
			}
			if !since.IsZero() {
				if elapsed := time.Since(since); elapsed >= bootstrapStallThreshold {
					includeHint = true
				} else if ignitionNotReachedMessage(hc, true) != ignitionNotReachedMessage(hc, false) {
					requeueAfter = bootstrapStallThreshold - elapsed
				}
			}
		}
		condition = &hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolReachedIgnitionEndpoint,
			Status:             corev1.ConditionFalse,
			Reason:             hyperv1.IgnitionNotReached,
			Message:            ignitionNotReachedMessage(hc, includeHint),
			ObservedGeneration: generation,
		}
		return condition, requeueAfter, nil
	}

	condition = &hyperv1.NodePoolCondition{
		Type:               hyperv1.NodePoolReachedIgnitionEndpoint,
		Status:             corev1.ConditionTrue,
		Reason:             hyperv1.AsExpectedReason,
		Message:            "",
		ObservedGeneration: generation,
	}

	return condition, 0, nil
}

func nodePoolExpectsWorkers(np *hyperv1.NodePool) bool {
	if np == nil {
		return false
	}
	if np.Spec.Replicas != nil && *np.Spec.Replicas > 0 {
		return true
	}
	if np.Spec.AutoScaling != nil && np.Spec.AutoScaling.Min != nil && *np.Spec.AutoScaling.Min > 0 {
		return true
	}
	return false
}

// ignitionNotReachedMessage returns a neutral message during normal startup or
// zero-replica pools, and appends platform-specific troubleshooting guidance
// once ignition bootstrap appears stalled.
func ignitionNotReachedMessage(hc *hyperv1.HostedCluster, includeHint bool) string {
	const base = "Nodes have not reached the ignition endpoint."
	if !includeHint || hc == nil {
		return base
	}
	switch hc.Spec.Platform.Type {
	case hyperv1.AWSPlatform:
		return base + " Verify security group rules allow worker nodes to reach the published ignition endpoint, check NACL rules, DNS resolution, and proxy configuration."
	case hyperv1.AzurePlatform:
		if azureUsesPrivateLink(hc) {
			return base + " Verify NSG rules and Private Link Service connectivity."
		}
		return base + " Verify NSG rules and network connectivity."
	default:
		return base
	}
}

// createValidGeneratedPayloadCondition creates a condition for the NodePool based on the tokenSecret data.
func (r NodePoolReconciler) createValidGeneratedPayloadCondition(ctx context.Context, tokenSecret *corev1.Secret, generation int64) (*hyperv1.NodePoolCondition, error) { //nolint:unparam // error return kept for API consistency
	var condition *hyperv1.NodePoolCondition
	if err := r.Get(ctx, crclient.ObjectKeyFromObject(tokenSecret), tokenSecret); err != nil {
		if !apierrors.IsNotFound(err) {
			condition = &hyperv1.NodePoolCondition{
				Type:               hyperv1.NodePoolValidGeneratedPayloadConditionType,
				Status:             corev1.ConditionFalse,
				Reason:             hyperv1.NodePoolFailedToGetReason,
				Message:            err.Error(),
				ObservedGeneration: generation,
			}
		} else {
			condition = &hyperv1.NodePoolCondition{
				Type:               hyperv1.NodePoolValidGeneratedPayloadConditionType,
				Status:             corev1.ConditionFalse,
				Reason:             hyperv1.NodePoolNotFoundReason,
				Message:            err.Error(),
				ObservedGeneration: generation,
			}
		}
		return condition, nil
	}

	if _, ok := tokenSecret.Data[ignserver.TokenSecretReasonKey]; !ok {
		condition = &hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolValidGeneratedPayloadConditionType,
			Status:             corev1.ConditionUnknown,
			Reason:             string(tokenSecret.Data[ignserver.TokenSecretReasonKey]),
			Message:            "Unable to get status data from token secret",
			ObservedGeneration: generation,
		}
		return condition, nil
	}

	var status corev1.ConditionStatus
	if string(tokenSecret.Data[ignserver.TokenSecretReasonKey]) == hyperv1.AsExpectedReason {
		status = corev1.ConditionTrue
	}
	condition = &hyperv1.NodePoolCondition{
		Type:               hyperv1.NodePoolValidGeneratedPayloadConditionType,
		Status:             status,
		Reason:             string(tokenSecret.Data[ignserver.TokenSecretReasonKey]),
		Message:            string(tokenSecret.Data[ignserver.TokenSecretMessageKey]),
		ObservedGeneration: generation,
	}

	return condition, nil
}

// validPlatformConfigCondition validates spec.platform config and sets 'ValidPlatformConfig' condition on the NodePool accordingly.
func (r NodePoolReconciler) validPlatformConfigCondition(ctx context.Context, nodePool *hyperv1.NodePool, hc *hyperv1.HostedCluster, awsNICCheck *awsNetworkInterfaceTypeCheck) (*ctrl.Result, error) {
	condition := &hyperv1.NodePoolCondition{
		Type:               hyperv1.NodePoolValidPlatformConfigConditionType,
		Status:             corev1.ConditionTrue,
		Reason:             hyperv1.AsExpectedReason,
		Message:            hyperv1.AllIsWellMessage,
		ObservedGeneration: nodePool.Generation,
	}
	oldCondition := FindStatusCondition(nodePool.Status.Conditions, hyperv1.NodePoolValidPlatformConfigConditionType)

	// TODO: add validation for other platforms
	switch nodePool.Spec.Platform.Type {
	case hyperv1.AWSPlatform:
		err := r.validateAWSPlatformConfigWithNetworkInterfaceTypeCheck(ctx, nodePool, hc, oldCondition, awsNICCheck)
		if err != nil {
			condition.Status = corev1.ConditionFalse
			condition.Reason = hyperv1.AWSErrorReason
			condition.Message = err.Error()
		}
	case hyperv1.KubevirtPlatform:
		if err := r.validateKubevirtAdditionalNetworkNamespaces(nodePool, hc); err != nil {
			condition.Status = corev1.ConditionFalse
			condition.Reason = hyperv1.NodePoolValidationFailedReason
			condition.Message = err.Error()
		}
	case hyperv1.GCPPlatform:
		if err := validateGCPPlatformConfig(nodePool, hc); err != nil {
			condition.Status = corev1.ConditionFalse
			condition.Reason = hyperv1.GCPErrorReason
			condition.Message = err.Error()
		}
	}

	SetStatusCondition(&nodePool.Status.Conditions, *condition)
	return nil, nil
}

// validateKubevirtAdditionalNetworkNamespaces checks that each additionalNetworks entry
// references a NAD in the namespace where virt-launcher pods will run, or in "default".
// With Multus namespace isolation enabled (OpenShift default), pods cannot reference NADs
// in other namespaces.
func (r NodePoolReconciler) validateKubevirtAdditionalNetworkNamespaces(nodePool *hyperv1.NodePool, hc *hyperv1.HostedCluster) error {
	kvPlatform := nodePool.Spec.Platform.Kubevirt
	if kvPlatform == nil || len(kvPlatform.AdditionalNetworks) == 0 {
		return nil
	}

	infraNS := manifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name)
	if hc.Spec.Platform.Kubevirt != nil &&
		hc.Spec.Platform.Kubevirt.Credentials != nil &&
		len(hc.Spec.Platform.Kubevirt.Credentials.InfraNamespace) > 0 {
		infraNS = hc.Spec.Platform.Kubevirt.Credentials.InfraNamespace
	}

	for _, network := range kvPlatform.AdditionalNetworks {
		parts := strings.SplitN(network.Name, "/", 2)
		// Bare names (no "/") are skipped because Multus resolves them in the pod's
		// own namespace, which is already the virt-launcher namespace.
		if len(parts) != 2 {
			continue
		}
		nadNamespace := parts[0]
		// "default" is always in Multus globalNamespaces on OCP.
		if nadNamespace != infraNS && nadNamespace != "default" {
			return fmt.Errorf(
				"additionalNetwork %q references namespace %q, but virt-launcher pods run in namespace %q; "+
					"with Multus namespace isolation (OpenShift default), this is likely to be rejected. "+
					"Create the NetworkAttachmentDefinition in namespace %q or %q",
				network.Name, nadNamespace, infraNS, infraNS, "default")
		}
	}
	return nil
}

func (r *NodePoolReconciler) supportedVersionSkewCondition(ctx context.Context, nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster) (*ctrl.Result, error) {
	if hcluster.Status.Version == nil {
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolSupportedVersionSkewConditionType,
			Status:             corev1.ConditionUnknown,
			Reason:             hyperv1.NodePoolValidationFailedReason,
			Message:            "HostedCluster version is not available yet, waiting for version information",
			ObservedGeneration: nodePool.Generation,
		})
		return nil, nil
	}

	// Get the control plane version string
	var controlPlaneVersionStr string
	if len(hcluster.Status.Version.History) == 0 {
		// If the cluster is in the process of installation, there is no history
		// Use the desired version as the control plane version
		controlPlaneVersionStr = hcluster.Status.Version.Desired.Version
	} else {
		// If the cluster is installed or upgrading
		// Start with the most recent version from history as the default
		controlPlaneVersionStr = hcluster.Status.Version.History[0].Version
		// Find the most recent Completed version
		for _, history := range hcluster.Status.Version.History {
			if history.State == "Completed" {
				controlPlaneVersionStr = history.Version
				break
			}
		}
	}
	// Parse control plane version
	controlPlaneVersion, err := semver.Parse(controlPlaneVersionStr)
	if err != nil {
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolSupportedVersionSkewConditionType,
			Status:             corev1.ConditionUnknown,
			Reason:             hyperv1.NodePoolValidationFailedReason,
			Message:            fmt.Sprintf("Failed to parse control plane version (%s): %v", controlPlaneVersionStr, err.Error()),
			ObservedGeneration: nodePool.Generation,
		})
		return nil, nil
	}

	releaseImage, err := r.getReleaseImage(ctx, hcluster, nodePool.Status.Version, nodePool.Spec.Release.Image)
	if err != nil {
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolSupportedVersionSkewConditionType,
			Status:             corev1.ConditionUnknown,
			Reason:             hyperv1.NodePoolValidationFailedReason,
			Message:            fmt.Sprintf("Failed to get release image: %v", err.Error()),
			ObservedGeneration: nodePool.Generation,
		})
		return nil, nil
	}

	// Parse NodePool version
	nodePoolVersion, err := semver.Parse(releaseImage.Version())
	if err != nil {
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolSupportedVersionSkewConditionType,
			Status:             corev1.ConditionUnknown,
			Reason:             hyperv1.NodePoolValidationFailedReason,
			Message:            fmt.Sprintf("Failed to parse NodePool version (%s): %v", releaseImage.Version(), err.Error()),
			ObservedGeneration: nodePool.Generation,
		})
		return nil, nil
	}

	// Validate version skew using the centralized validation logic
	if err := supportedversion.ValidateVersionSkew(&controlPlaneVersion, &nodePoolVersion); err != nil {
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolSupportedVersionSkewConditionType,
			Status:             corev1.ConditionFalse,
			Reason:             hyperv1.NodePoolUnsupportedSkewReason,
			Message:            err.Error(),
			ObservedGeneration: nodePool.Generation,
		})
		return nil, nil //nolint:nilerr // validation error is surfaced via status condition, not returned
	}
	SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
		Type:               hyperv1.NodePoolSupportedVersionSkewConditionType,
		Status:             corev1.ConditionTrue,
		Reason:             hyperv1.AsExpectedReason,
		Message:            "Release image version is valid",
		ObservedGeneration: nodePool.Generation,
	})
	return nil, nil
}
