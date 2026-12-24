package nodepool

import (
	"context"
	coreerrors "errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	haproxy "github.com/openshift/hypershift/hypershift-operator/controllers/nodepool/apiserver-haproxy"
	"github.com/openshift/hypershift/hypershift-operator/controllers/nodepool/ignitionconsumer"
	"github.com/openshift/hypershift/hypershift-operator/controllers/nodepool/instancetype"
	azureinstancetype "github.com/openshift/hypershift/hypershift-operator/controllers/nodepool/instancetype/azure"
	"github.com/openshift/hypershift/hypershift-operator/controllers/nodepool/kubevirt"
	"github.com/openshift/hypershift/hypershift-operator/controllers/sharedingress"
	"github.com/openshift/hypershift/hypershift-operator/featuregate"
	kvinfra "github.com/openshift/hypershift/kubevirtexternalinfra"
	"github.com/openshift/hypershift/pkg/manifests"
	npconstants "github.com/openshift/hypershift/pkg/nodepool"
	"github.com/openshift/hypershift/support/awsapi"
	"github.com/openshift/hypershift/support/capabilities"
	controlplanecomponent "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/imageregistry"
	"github.com/openshift/hypershift/support/images"
	"github.com/openshift/hypershift/support/k8sutil"
	"github.com/openshift/hypershift/support/netutil"
	"github.com/openshift/hypershift/support/pullsecret"
	"github.com/openshift/hypershift/support/reconcilerpolicy"
	"github.com/openshift/hypershift/support/releaseinfo"
	"github.com/openshift/hypershift/support/supportedversion"
	"github.com/openshift/hypershift/support/tracing"
	"github.com/openshift/hypershift/support/upsert"
	supportutil "github.com/openshift/hypershift/support/util"

	configv1 "github.com/openshift/api/config/v1"
	agentv1 "github.com/openshift/cluster-api-provider-agent/api/v1beta1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"

	capiaws "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	capiazure "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	capiopenstackv1beta2 "sigs.k8s.io/cluster-api-provider-openstack/api/v1beta2"
	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/patch"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/blang/semver"
	"github.com/pkg/errors"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const (
	finalizer                                 = "hypershift.openshift.io/finalizer"
	autoscalerMaxAnnotation                   = "cluster.x-k8s.io/cluster-api-autoscaler-node-group-max-size"
	autoscalerMinAnnotation                   = "cluster.x-k8s.io/cluster-api-autoscaler-node-group-min-size"
	nodePoolAnnotation                        = "hypershift.openshift.io/nodePool"
	nodePoolAnnotationCurrentConfig           = "hypershift.openshift.io/nodePoolCurrentConfig"
	nodePoolAnnotationCurrentConfigVersion    = "hypershift.openshift.io/nodePoolCurrentConfigVersion"
	nodePoolAnnotationTargetConfigVersion     = "hypershift.openshift.io/nodePoolTargetConfigVersion"
	nodePoolAnnotationCurrentRolloutConfig    = "hypershift.openshift.io/nodePoolCurrentRolloutConfig"
	nodePoolAnnotationInProgressRolloutConfig = "hypershift.openshift.io/nodePoolInProgressRolloutConfig"
	nodePoolAnnotationUpgradeInProgressTrue   = "hypershift.openshift.io/nodePoolUpgradeInProgressTrue"
	nodePoolAnnotationUpgradeInProgressFalse  = "hypershift.openshift.io/nodePoolUpgradeInProgressFalse"
	nodePoolAnnotationMaxUnavailable          = "hypershift.openshift.io/nodePoolMaxUnavailable"

	// Stored on the CAPI workload's metadata with its bootstrap reference, so
	// request identity survives a failed subsequent NodePool patch. Keeping it
	// off the machine template avoids triggering a rollout when it is seeded.
	nodePoolAnnotationTargetRolloutConfig = "hypershift.openshift.io/nodePoolTargetRolloutConfig"

	// ec2InstanceMetadataHTTPTokensAnnotation can be set to change the instance metadata options of the nodepool underlying EC2 instances
	// possible values are 'required' (i.e. IMDSv2) or 'optional' which is the default.
	ec2InstanceMetadataHTTPTokensAnnotation = "hypershift.openshift.io/ec2-instance-metadata-http-tokens"

	nodePoolAnnotationPlatformMachineTemplate = "hypershift.openshift.io/nodePoolPlatformMachineTemplate"
	nodePoolAnnotationTaints                  = "hypershift.openshift.io/nodePoolTaints"
	// nodePoolAnnotationCanonicalDataPlaneImages gates the use of canonical
	// (pre-override) image references for data plane static pods. Set automatically
	// on new NodePools and during version upgrades to avoid triggering rollouts on
	// existing stable NodePools.
	nodePoolAnnotationCanonicalDataPlaneImages = "hypershift.openshift.io/canonical-data-plane-images"
	nodePoolCoreIgnitionConfigLabel            = "hypershift.openshift.io/core-ignition-config"

	tuningConfigKey                                      = "tuning"
	tunedConfigMapLabel                                  = "hypershift.openshift.io/tuned-config"
	nodeTuningGeneratedConfigLabel                       = "hypershift.openshift.io/nto-generated-machine-config"
	ContainerRuntimeConfigConfigMapLabel                 = "hypershift.openshift.io/containerruntimeconfig-config"
	controlPlaneOperatorManagesDecompressAndDecodeConfig = "io.openshift.hypershift.control-plane-operator-manages.decompress-decode-config"

	controlPlaneOperatorCreatesDefaultAWSSecurityGroup = "io.openshift.hypershift.control-plane-operator-creates-aws-sg"
	// controlPlaneOperatorSupportsIgnitionPayloadSystemLabel marks a CPO image whose control plane stands
	// its ignition components down so the HO owns the re-architected (split) ignition system. The consumer
	// only takes the new path for a HostedCluster whose CPO advertises this, so enabling the gate on a
	// fleet with older control planes keeps those NodePools on the legacy ignition path.
	controlPlaneOperatorSupportsIgnitionPayloadSystemLabel = "io.openshift.hypershift.control-plane-operator-supports-ignition-payload-system"

	labelManagedPrefix = "managed.hypershift.openshift.io"
)

type NodePoolReconciler struct {
	client.Client
	// apiReader bypasses informer lag when proving which provider releases can act on a template edit.
	apiReader       client.Reader
	recorder        record.EventRecorder
	ReleaseProvider releaseinfo.Provider
	upsert.CreateOrUpdateProvider
	HypershiftOperatorImage string
	ImageMetadataProvider   imageregistry.ImageMetadataProvider
	KubevirtInfraClients    kvinfra.KubevirtInfraClientMap
	EC2Client               awsapi.EC2API
	InstanceTypeProvider    instancetype.Provider
	ScaleFromZeroPlatform   hyperv1.PlatformType
	resolveDNSHostname      func(context.Context, string) error
}

type NotReadyError struct {
	error
}

type CPOCapabilities struct {
	DecompressAndDecodeConfig     bool
	CreateDefaultAWSSecurityGroup bool
	SupportsIgnitionPayloadSystem bool
}

// when using the conditions.SetSummary, with the WithStepCounter or WithStepCounterIf(true) options,
// the result Ready condition message is something like "1 of 2 completed". If we want to use this kind
// of messages for our own condition message, this is not useful. This regexp finds these condition messages
var isSetupCounterCondMessage = regexp.MustCompile(`\d+ of \d+ completed`)

var capiRelatedNodePoolManagedResourcesToWatch = []client.Object{
	&capiaws.AWSMachineTemplate{},
	&capiazure.AzureMachineTemplate{},
	&agentv1.AgentMachineTemplate{},
	&capiopenstackv1beta2.OpenStackMachineTemplate{},
}

func (r *NodePoolReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.apiReader = mgr.GetAPIReader()
	bldr := ctrl.NewControllerManagedBy(mgr).
		For(&hyperv1.NodePool{}, builder.WithPredicates(reconcilerpolicy.PredicatesForHostedClusterAnnotationScoping(mgr.GetClient()))).
		// We want to reconcile when the HostedCluster IgnitionEndpoint is available.
		Watches(&hyperv1.HostedCluster{}, handler.EnqueueRequestsFromMapFunc(r.enqueueNodePoolsForHostedCluster), builder.WithPredicates(reconcilerpolicy.PredicatesForHostedClusterAnnotationScoping(mgr.GetClient()))).
		Watches(&capiv1.MachineDeployment{}, handler.EnqueueRequestsFromMapFunc(enqueueParentNodePool), builder.WithPredicates(reconcilerpolicy.PredicatesForHostedClusterAnnotationScoping(mgr.GetClient()))).
		Watches(&capiv1.MachineSet{}, handler.EnqueueRequestsFromMapFunc(enqueueParentNodePool), builder.WithPredicates(reconcilerpolicy.PredicatesForHostedClusterAnnotationScoping(mgr.GetClient()))).
		Watches(&capiv1.MachineHealthCheck{}, handler.EnqueueRequestsFromMapFunc(enqueueParentNodePool), builder.WithPredicates(predicate.And(mhcRemediationAllowedChangedPredicate(), reconcilerpolicy.PredicatesForHostedClusterAnnotationScoping(mgr.GetClient())))).
		// We want to reconcile when the user data Secret or the token Secret is unexpectedly changed out of band.
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(enqueueParentNodePool), builder.WithPredicates(reconcilerpolicy.PredicatesForHostedClusterAnnotationScoping(mgr.GetClient()))).
		// We want to reconcile when the ConfigMaps referenced by the spec.config and also the core ones change.
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.enqueueNodePoolsForConfig), builder.WithPredicates(reconcilerpolicy.PredicatesForHostedClusterAnnotationScoping(mgr.GetClient()))).
		// We want to reconcile when cloud provider config ConfigMaps change in the control plane namespace.
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.enqueueNodePoolsForCloudConfig), builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
			return obj.GetName() == "azure-cloud-config" || obj.GetName() == "openstack-cloud-config"
		}))).
		// We want to reconcile when the CAPI provider finishes rolling out a new version so fields
		// gated on a minimum CAPI provider version are applied promptly.
		Watches(&hyperv1.ControlPlaneComponent{}, handler.EnqueueRequestsFromMapFunc(r.enqueueNodePoolsForCloudConfig), builder.WithPredicates(capiProviderRolloutChangedPredicate(mgr.GetClient()))).
		WithOptions(controller.Options{
			RateLimiter:             workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](1*time.Second, 1*time.Minute),
			MaxConcurrentReconciles: 10,
		})
	// On the IgnitionPayloadSystem path, re-reconcile a NodePool when its IgnitionPayload CR changes
	// (e.g. the generator advanced status.current), so the consumer re-points CAPI promptly.
	// Registered only under the gate: the IgnitionPayload CRD ships gated by the same feature set
	// (release.openshift.io/feature-set: TechPreviewNoUpgrade), so on an install where the gate is
	// disabled the kind does not exist and controller-runtime's source would wait on its informer
	// forever — the controller would silently reconcile nothing. A gate-enabled install renders and
	// applies the CRD before the operator starts.
	if featuregate.Gate().Enabled(featuregate.IgnitionPayloadSystem) {
		bldr.Watches(&hyperv1.IgnitionPayload{}, handler.EnqueueRequestsFromMapFunc(ignitionconsumer.EnqueueNodePool),
			builder.WithPredicates(reconcilerpolicy.PredicatesForHostedClusterAnnotationScoping(mgr.GetClient())))
	}
	for _, managedResource := range r.managedResources() {
		bldr.Watches(managedResource, handler.EnqueueRequestsFromMapFunc(enqueueParentNodePool), builder.WithPredicates(reconcilerpolicy.PredicatesForHostedClusterAnnotationScoping(mgr.GetClient())))
	}
	if err := bldr.Complete(r); err != nil {
		return errors.Wrap(err, "failed setting up with a controller manager")
	}

	if err := ctrl.NewControllerManagedBy(mgr).
		For(&corev1.Secret{}, builder.WithPredicates(reconcilerpolicy.PredicatesForHostedClusterAnnotationScoping(mgr.GetClient()))).
		WithOptions(controller.Options{
			RateLimiter:             workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](1*time.Second, 10*time.Second),
			MaxConcurrentReconciles: 10,
		}).
		Complete(&secretJanitor{
			NodePoolReconciler: r,
		}); err != nil {
		return errors.Wrap(err, "failed setting up with a controller manager")
	}

	r.recorder = mgr.GetEventRecorderFor("nodepool-controller")

	return nil
}

// managedResources are all the resources that are managed as childresources for a HostedCluster
func (r *NodePoolReconciler) managedResources() []client.Object {
	var managedResources []client.Object

	if platformsInstalled := os.Getenv("PLATFORMS_INSTALLED"); len(platformsInstalled) > 0 {
		// Watch based on platforms installed
		managedResources = append(managedResources, k8sutil.GetNodePoolManagedResources(platformsInstalled)...)
	} else {
		// Watch all CAPI platform related resources
		managedResources = append(managedResources, capiRelatedNodePoolManagedResourcesToWatch...)
	}

	return managedResources
}

var nodePoolTracer = tracing.Tracer("nodepool")

func (r *NodePoolReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	log := ctrl.LoggerFrom(ctx)

	// Fetch the nodePool instance
	nodePool := &hyperv1.NodePool{}
	err = r.Client.Get(ctx, req.NamespacedName, nodePool)
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("not found", "request", req.String())
			return ctrl.Result{}, nil
		}
		log.Error(err, "error getting nodepool")
		return ctrl.Result{}, err
	}

	startOpts := []trace.SpanStartOption{
		trace.WithAttributes(
			tracing.AttrNodePoolName.String(nodePool.Name),
			tracing.AttrNodePoolNamespace.String(nodePool.Namespace),
			tracing.AttrNodePoolClusterName.String(nodePool.Spec.ClusterName),
		),
	}
	if link := tracing.SpanLinkFromAnnotations(nodePool.Annotations); link.SpanContext.IsValid() {
		startOpts = append(startOpts, trace.WithLinks(link))
	}
	ctx, span := nodePoolTracer.Start(ctx, tracing.SpanNodePoolReconcile, startOpts...)
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	if nodePool.Spec.Release.Image != "" {
		span.SetAttributes(tracing.AttrNodePoolReleaseImage.String(nodePool.Spec.Release.Image))
	}
	if !nodePool.DeletionTimestamp.IsZero() {
		span.SetAttributes(tracing.AttrNodePoolDeleting.Bool(true))
	}

	controlPlaneNamespace := manifests.HostedControlPlaneNamespace(nodePool.Namespace, nodePool.Spec.ClusterName)

	// If deleted, clean up and return early.
	if !nodePool.DeletionTimestamp.IsZero() {
		if err := r.delete(ctx, nodePool, controlPlaneNamespace); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to delete nodepool: %w", err)
		}

		// Now we can remove the finalizer.
		if controllerutil.ContainsFinalizer(nodePool, finalizer) {
			controllerutil.RemoveFinalizer(nodePool, finalizer)
			if err := r.Update(ctx, nodePool); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to remove finalizer from nodepool: %w", err)
			}
		}

		log.Info("Deleted nodepool", "name", req.NamespacedName)
		return ctrl.Result{}, nil
	}

	hcluster, err := GetHostedClusterByName(ctx, r.Client, nodePool.GetNamespace(), nodePool.Spec.ClusterName)
	if err != nil {
		return ctrl.Result{}, err
	}

	if hcluster.Spec.InfraID != "" {
		span.SetAttributes(tracing.CorrelationAttrs(hcluster.Spec.InfraID)...)
	}

	// Ensure the nodePool has a finalizer for cleanup
	if !controllerutil.ContainsFinalizer(nodePool, finalizer) {
		controllerutil.AddFinalizer(nodePool, finalizer)
		if err := r.Update(ctx, nodePool); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to add finalizer to nodepool: %w", err)
		}
	}

	// Initialize the patch helper
	patchHelper, err := patch.NewHelper(nodePool, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}

	result, err = r.reconcile(ctx, hcluster, nodePool)
	if err != nil {
		log.Error(err, "Failed to reconcile NodePool")
		r.recorder.Eventf(nodePool, corev1.EventTypeWarning, "ReconcileError", "%v", err)
		if err := patchHelper.Patch(ctx, nodePool); err != nil {
			log.Error(err, "failed to patch")
			return ctrl.Result{}, fmt.Errorf("failed to patch: %w", err)
		}
		return result, err
	}

	if err := patchHelper.Patch(ctx, nodePool); err != nil {
		log.Error(err, "failed to patch")
		return ctrl.Result{}, fmt.Errorf("failed to patch: %w", err)
	}

	log.Info("Successfully reconciled")
	return result, nil
}

//nolint:gocyclo
func (r *NodePoolReconciler) reconcile(ctx context.Context, hcluster *hyperv1.HostedCluster, nodePool *hyperv1.NodePool) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)

	// HostedCluster owns NodePools. This should ensure orphan NodePools are garbage collected when cascading deleting.
	nodePool.OwnerReferences = util.EnsureOwnerRef(nodePool.OwnerReferences, metav1.OwnerReference{
		APIVersion: hyperv1.GroupVersion.String(),
		Kind:       "HostedCluster",
		Name:       hcluster.Name,
		UID:        hcluster.UID,
	})

	// Initialize NodePool annotations
	if nodePool.Annotations == nil {
		nodePool.Annotations = make(map[string]string)
	}

	// Get HostedCluster deps.
	controlPlaneNamespace := manifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name)
	infraID := hcluster.Spec.InfraID

	// Fetch machines once for all status aggregations that need them.
	machines, err := r.getMachinesForNodePool(ctx, nodePool)
	if err != nil {
		log.Error(err, "Failed to get Machines for status aggregation")
	} else {
		// Aggregate node version and health information into NodesInfo status.
		// This is done before the conditions loop so that nodesInfo stays accurate
		// even when later validations (e.g. release image) short-circuit the reconcile.
		r.setNodesInfoStatus(nodePool, machines)

		// Infer the observed RHEL stream from Machine NodeInfo.OSImage and set
		// status.osImageStream when a majority of machines report a consistent stream.
		r.setOSImageStreamStatus(nodePool, machines)
	}

	var stallRequeueAfter time.Duration
	recordStallRequeue := func(d time.Duration) {
		if d > 0 && (stallRequeueAfter == 0 || d < stallRequeueAfter) {
			stallRequeueAfter = d
		}
	}

	// Compute AWS networkInterfaceType control plane version gating once per reconcile so
	// ValidPlatformConfig and AWSMachineTemplate rendering always see the same result.
	var awsNICCheck *awsNetworkInterfaceTypeCheck
	if nodePool.Spec.Platform.Type == hyperv1.AWSPlatform {
		check := r.resolveAWSNetworkInterfaceTypeCheck(ctx, nodePool, hcluster)
		awsNICCheck = &check
		if check.waitingForProvider {
			recordStallRequeue(time.Minute)
		}
	}

	// Loop over all conditions.
	// Order matter as conditions might choose to short circuit returning ctrl.Result or error.
	signalConditions := []func(ctx context.Context, nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster) (*ctrl.Result, error){
		r.autoscalerEnabledCondition,
		r.updateManagementEnabledCondition,
		r.releaseImageCondition,
		r.ignitionEndpointAvailableCondition,
		r.validArchPlatformCondition,
		r.reconciliationActiveCondition,
		// Conditition that depends on a valid release image.
		r.supportedVersionSkewCondition,
		r.validMachineConfigCondition,
		r.updatingConfigCondition,
		r.configUpdatePendingCondition,
		r.updatingVersionCondition,
		// Conditition that depends on a valid config/token.
		r.validGeneratedPayloadCondition,
		func(ctx context.Context, nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster) (*ctrl.Result, error) {
			res, requeueAfter, err := r.reachedIgnitionEndpointCondition(ctx, nodePool, hcluster)
			recordStallRequeue(requeueAfter)
			return res, err
		},
		func(ctx context.Context, nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster) (*ctrl.Result, error) {
			res, requeueAfter, err := r.machineAndNodeConditions(ctx, nodePool, hcluster)
			recordStallRequeue(requeueAfter)
			return res, err
		},
		func(ctx context.Context, nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster) (*ctrl.Result, error) {
			return r.validPlatformConfigCondition(ctx, nodePool, hcluster, awsNICCheck)
		},
		// TODO(alberto): consider moving here:
		// NodePoolUpdatingPlatformMachineTemplateConditionType,
		// NodePoolAutorepairEnabledConditionType.
	}
	for _, f := range signalConditions {
		result, err := f(ctx, nodePool, hcluster)
		if err != nil {
			if result == nil {
				return ctrl.Result{}, err
			}
			return *result, err
		}
		if result != nil {
			return *result, nil
		}
	}

	// Additional short circuiting validations:
	// TODO(alberto): capture these in conditions.
	// Consider having a condition "Degraded" with buckets for error types, e.g. INTERNAL_ERR, INFRA_ERR...
	if err := validateInfraID(infraID); err != nil {
		// We don't return the error here as reconciling won't solve the input problem.
		// An update event will trigger reconciliation.
		log.Error(err, "Invalid infraID, waiting.")
		return ctrl.Result{}, nil
	}
	// Retrieve pull secret name to check for changes when config is checked for updates
	_, err = r.getPullSecretName(ctx, hcluster)
	if err != nil {
		return ctrl.Result{}, err
	}
	if hcluster.Spec.AdditionalTrustBundle != nil {
		_, err = r.getAdditionalTrustBundle(ctx, hcluster)
		if err != nil {
			return ctrl.Result{}, err
		}
	}

	// Validate and get releaseImage.
	releaseImage, err := r.getReleaseImage(ctx, hcluster, nodePool.Status.Version, nodePool.Spec.Release.Image)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to look up release image metadata: %w", err)
	}

	osStreamsEnabled := featuregate.Gate().Enabled(featuregate.OSStreams)
	resolvedRHELStream, err := GetRHELStreamForBootImage(ctx, r.Client, nodePool, releaseImage, osStreamsEnabled)
	if err != nil {
		SetStatusCondition(&nodePool.Status.Conditions, hyperv1.NodePoolCondition{
			Type:               hyperv1.NodePoolValidPlatformImageType,
			Status:             corev1.ConditionFalse,
			Reason:             hyperv1.NodePoolValidationFailedReason,
			Message:            fmt.Sprintf("Couldn't resolve RHEL stream for release image: %s", err.Error()),
			ObservedGeneration: nodePool.Generation,
		})
		return ctrl.Result{}, fmt.Errorf("failed to resolve RHEL stream for boot image: %w", err)
	}
	if err := r.setPlatformConditions(ctx, hcluster, nodePool, controlPlaneNamespace, releaseImage, resolvedRHELStream); err != nil {
		return ctrl.Result{}, err
	}

	if hcluster.Status.KubeConfig == nil {
		log.Info("waiting on hostedCluster.status.kubeConfig to be set")
		return ctrl.Result{}, nil
	}

	sharedIngressEndpoint, err := r.sharedIngressWorkerAPIEndpoint(ctx, hcluster)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to resolve shared ingress worker API endpoint: %w", err)
	}
	haproxyRawConfig, err := r.generateHAProxyRawConfig(ctx, nodePool, hcluster, releaseImage, sharedIngressEndpoint)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to generate HAProxy raw config: %w", err)
	}
	configGenerator, err := NewConfigGenerator(ctx, r.Client, hcluster, nodePool, releaseImage, haproxyRawConfig, controlPlaneNamespace, sharedIngressEndpoint, resolvedRHELStream)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to generate config: %w", err)
	}

	cpoCapabilities, err := r.detectCPOCapabilities(ctx, hcluster)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to detect CPO capabilities: %w", err)
	}
	token, err := NewToken(ctx, configGenerator, cpoCapabilities)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to create token: %w", err)
	}

	// Only reconcile NTO if NodeTuning capability is enabled
	if capabilities.IsNodeTuningCapabilityEnabled(hcluster.Spec.Capabilities) {
		if err := r.ntoReconcile(ctx, nodePool, configGenerator, controlPlaneNamespace); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to reconcile NTO: %w", err)
		}
	}

	// If reconciliation is paused we return before modifying any state
	capi, err := newCAPI(token, infraID)
	if err != nil {
		return ctrl.Result{}, err
	}
	capi.scaleFromZeroPlatform = r.ScaleFromZeroPlatform
	if isPaused, duration := reconcilerpolicy.IsReconciliationPaused(log, nodePool.Spec.PausedUntil); isPaused {
		if err := capi.Pause(ctx); err != nil {
			return ctrl.Result{}, fmt.Errorf("error pausing CAPI: %w", err)
		}
		log.Info("Reconciliation paused", "pausedUntil", *nodePool.Spec.PausedUntil)
		return ctrl.Result{RequeueAfter: duration}, nil
	}
	if awsNICCheck != nil {
		// On a transient version lookup failure, preserve the existing template value and
		// continue token/CAPI reconciliation instead of aborting the whole loop; the lookup
		// error is already reported on ValidPlatformConfig and returned at the end to retry.
		capi.awsNICCheck = *awsNICCheck
	}

	// 2. - Reconcile towards expected state of the world.

	// On the IgnitionPayloadSystem (gate-ON) path the IgnitionPayload consumer — not the legacy
	// Token — owns userdata generation and CAPI naming for this NodePool. The gate-OFF path below is
	// unchanged.
	useIgnitionPayloadConsumer := ignitionPayloadConsumerEnabled(hcluster, cpoCapabilities.SupportsIgnitionPayloadSystem)
	if useIgnitionPayloadConsumer {
		if err := r.reconcileIgnitionPayloadConsumerForNodePool(ctx, capi, nodePool, hcluster,
			configGenerator, releaseImage, resolvedRHELStream, haproxyRawConfig, controlPlaneNamespace, sharedIngressEndpoint); err != nil {
			return ctrl.Result{}, err
		}
	} else {
		// Look up the CAPI workload's current bootstrap hash before token
		// reconciliation so effectiveSecrets() can maintain the in-progress
		// rollout target when management-side drift changes the calculated hash.
		if err := r.resolveDeployedBootstrapHash(ctx, token, nodePool, hcluster); err != nil {
			return ctrl.Result{}, err
		}

		if err := token.Reconcile(ctx); err != nil {
			return ctrl.Result{}, err
		}

		seedRolloutAnnotation(token)
	}

	// non automated infrastructure should not have any machine level cluster-api components
	if !isAutomatedMachineManagement(nodePool) {
		if useIgnitionPayloadConsumer {
			// The IgnitionPayload CR and its projected configs are authored above so the serving tier
			// can serve this pool; there are no Machines to manage or re-point.
			nodePool.Status.Version = releaseImage.Version()
			return ctrl.Result{}, nil
		}
		targetConfigHash := token.HashWithoutVersion()
		targetPayloadConfigHash := token.Hash()
		targetRolloutConfigHash := token.RolloutHashWithoutVersion()
		nodePool.Status.Version = releaseImage.Version()
		if nodePool.Annotations == nil {
			nodePool.Annotations = make(map[string]string)
		}
		if nodePool.Annotations[nodePoolAnnotationCurrentConfig] != targetConfigHash {
			log.Info("Config update complete",
				"previous", nodePool.Annotations[nodePoolAnnotationCurrentConfig], "new", targetConfigHash)
			nodePool.Annotations[nodePoolAnnotationCurrentConfig] = targetConfigHash
		}
		nodePool.Annotations[nodePoolAnnotationCurrentConfigVersion] = targetPayloadConfigHash
		nodePool.Annotations[nodePoolAnnotationCurrentRolloutConfig] = targetRolloutConfigHash
		return ctrl.Result{RequeueAfter: stallRequeueAfter}, nil
	}

	// Gate-ON: the IgnitionPayload generator publishes this pool's userdata asynchronously, so the
	// consumer leaves userDataSecretNameOverride empty until status.current is set. A pool with no
	// existing workload must wait for that first publish — reconciling CAPI now would create a
	// MachineDeployment/MachineSet with an empty bootstrap, which the CAPI webhook rejects
	// ("spec.template.spec.bootstrap: Required value"); born on the published userdata instead. A pool
	// with an existing workload does NOT wait: its replicas, autoscaler bounds, MachineHealthChecks,
	// and status keep reconciling while the payload is pending, and only spec propagation is held
	// back (CAPI.consumerHoldsSpecPropagation), so a version bump never reaches the workload template
	// before its payload exists. (The legacy Token path is synchronous, so it cannot hit this.)
	if useIgnitionPayloadConsumer && capi.userDataSecretNameOverride == "" && !capi.hasExistingWorkload {
		log.Info("Waiting for the IgnitionPayload to publish userdata before reconciling Machines", "nodePool", nodePool.Name)
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	if err := capi.Reconcile(ctx); err != nil {
		var notReadyErr *NotReadyError
		if coreerrors.As(err, &notReadyErr) {
			log.Info("Waiting to create machine template", "message", err.Error())
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		return ctrl.Result{}, err
	}

	// Labels and taints are required even when native capacity replaces the
	// optional instance-type provider's resource-capacity workarounds.
	if err = r.reconcileScaleFromZeroAnnotations(ctx, nodePool, capi); err != nil {
		// Distinguish permanent errors (VM size doesn't exist in this region)
		// from transient errors (API failure, cache load error) to avoid
		// retrying indefinitely for non-existent VM sizes.
		var vmNotFound *azureinstancetype.VMSizeNotFoundError
		if coreerrors.As(err, &vmNotFound) {
			log.Error(err, "Permanent error setting scale-from-zero annotations; verify the VM size exists in this region")
			return ctrl.Result{RequeueAfter: stallRequeueAfter}, nil
		}
		if apierrors.IsConflict(err) {
			return ctrl.Result{}, err
		}
		log.Error(err, "Failed to set scale-from-zero annotations, will retry")
		retryAfter := 30 * time.Second
		if stallRequeueAfter > 0 && stallRequeueAfter < retryAfter {
			retryAfter = stallRequeueAfter
		}
		return ctrl.Result{RequeueAfter: retryAfter}, nil
	}

	if awsNICCheck != nil && awsNICCheck.lookupErr != nil {
		return ctrl.Result{}, fmt.Errorf("failed to check minimum HostedCluster version for AWS NodePool fields: %w", awsNICCheck.lookupErr)
	}

	return ctrl.Result{RequeueAfter: stallRequeueAfter}, nil
}

func (r *NodePoolReconciler) token(ctx context.Context, hcluster *hyperv1.HostedCluster, nodePool *hyperv1.NodePool) (*Token, error) {
	// Validate and get releaseImage.
	releaseImage, err := r.getReleaseImage(ctx, hcluster, nodePool.Status.Version, nodePool.Spec.Release.Image)
	if err != nil {
		return nil, fmt.Errorf("failed to look up release image metadata: %w", err)
	}

	sharedIngressEndpoint, err := r.sharedIngressWorkerAPIEndpoint(ctx, hcluster)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve shared ingress worker API endpoint: %w", err)
	}
	haproxyRawConfig, err := r.generateHAProxyRawConfig(ctx, nodePool, hcluster, releaseImage, sharedIngressEndpoint)
	if err != nil {
		return nil, fmt.Errorf("failed to generate HAProxy raw config: %w", err)
	}
	controlPlaneNamespace := manifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name)
	osStreamsEnabled := featuregate.Gate().Enabled(featuregate.OSStreams)
	resolvedRHELStream, err := GetRHELStreamForBootImage(ctx, r.Client, nodePool, releaseImage, osStreamsEnabled)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve RHEL stream for boot image: %w", err)
	}
	configGenerator, err := NewConfigGenerator(ctx, r.Client, hcluster, nodePool, releaseImage, haproxyRawConfig, controlPlaneNamespace, sharedIngressEndpoint, resolvedRHELStream)
	if err != nil {
		return nil, fmt.Errorf("failed to generate config: %w", err)
	}

	cpoCapabilities, err := r.detectCPOCapabilities(ctx, hcluster)
	if err != nil {
		return nil, fmt.Errorf("failed to detect CPO capabilities: %w", err)
	}
	token, err := NewToken(ctx, configGenerator, cpoCapabilities)
	if err != nil {
		return nil, fmt.Errorf("failed to create token: %w", err)
	}
	return token, nil
}

// resolveDeployedBootstrapHash looks up the full hash currently referenced by
// the CAPI workload's bootstrap secret (MachineDeployment for Replace,
// MachineSet for InPlace) and records it on the token. resolveEffectiveHash()
// needs the deployed hash to maintain the in-flight rollout target when
// management-side drift changes the calculated hash. The workload version and
// target annotation distinguish the persisted request from a newer one, even
// when NodePool tracking was not saved. It is shared by the main
// reconcile and the payload conditions so both resolve effective secrets
// against the same deployed state.
// No hash is set when the workload does not exist yet, including when the
// HostedCluster has no InfraID: the conditions loop runs before the main
// reconcile's early returns, so that case is reachable here.
func (r *NodePoolReconciler) resolveDeployedBootstrapHash(ctx context.Context, token *Token, nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster) error {
	if hcluster.Spec.InfraID == "" {
		// No infra has been created yet: no CAPI workload can exist.
		return nil
	}
	capi, err := newCAPI(token, hcluster.Spec.InfraID)
	if err != nil {
		return fmt.Errorf("error getting capi client: %w", err)
	}
	var deployedBootstrapHash, deployedVersion, deployedRolloutConfig string
	switch nodePool.Spec.Management.UpgradeType {
	case hyperv1.UpgradeTypeReplace:
		md := capi.machineDeployment()
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(md), md); err != nil {
			if !apierrors.IsNotFound(err) {
				return fmt.Errorf("failed to get MachineDeployment for deployed bootstrap hash: %w", err)
			}
		} else if md.Spec.Template.Spec.Bootstrap.DataSecretName != nil {
			deployedBootstrapHash = extractHashFromSecretName(*md.Spec.Template.Spec.Bootstrap.DataSecretName)
			deployedVersion = md.Spec.Template.Spec.Version
			deployedRolloutConfig = md.Annotations[nodePoolAnnotationTargetRolloutConfig]
		}
	case hyperv1.UpgradeTypeInPlace:
		ms := capi.machineSet()
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(ms), ms); err != nil {
			if !apierrors.IsNotFound(err) {
				return fmt.Errorf("failed to get MachineSet for deployed bootstrap hash: %w", err)
			}
		} else if ms.Spec.Template.Spec.Bootstrap.DataSecretName != nil {
			deployedBootstrapHash = extractHashFromSecretName(*ms.Spec.Template.Spec.Bootstrap.DataSecretName)
			deployedVersion = ms.Spec.Template.Spec.Version
			deployedRolloutConfig = ms.Annotations[nodePoolAnnotationTargetRolloutConfig]
		}
	}
	token.SetDeployedBootstrapHash(deployedBootstrapHash)
	token.deployedVersion = deployedVersion
	token.deployedRolloutConfig = deployedRolloutConfig
	return nil
}

func isArchAndPlatformSupported(nodePool *hyperv1.NodePool) bool {
	supported := false

	switch nodePool.Spec.Platform.Type {
	case hyperv1.AWSPlatform:
		if nodePool.Spec.Arch == hyperv1.ArchitectureAMD64 || nodePool.Spec.Arch == hyperv1.ArchitectureARM64 {
			supported = true
		}
	case hyperv1.AzurePlatform:
		if nodePool.Spec.Arch == hyperv1.ArchitectureAMD64 || nodePool.Spec.Arch == hyperv1.ArchitectureARM64 {
			supported = true
		}
	case hyperv1.KubevirtPlatform:
		if nodePool.Spec.Arch == hyperv1.ArchitectureAMD64 || nodePool.Spec.Arch == hyperv1.ArchitectureS390X {
			supported = true
		}
	case hyperv1.OpenStackPlatform:
		if nodePool.Spec.Arch == hyperv1.ArchitectureAMD64 {
			supported = true
		}
	case hyperv1.AgentPlatform:
		if nodePool.Spec.Arch == hyperv1.ArchitectureAMD64 || nodePool.Spec.Arch == hyperv1.ArchitecturePPC64LE || nodePool.Spec.Arch == hyperv1.ArchitectureARM64 {
			supported = true
		}
	case hyperv1.PowerVSPlatform:
		if nodePool.Spec.Arch == hyperv1.ArchitecturePPC64LE {
			supported = true
		}
	case hyperv1.NonePlatform:
		if nodePool.Spec.Arch == hyperv1.ArchitectureAMD64 || nodePool.Spec.Arch == hyperv1.ArchitectureARM64 {
			supported = true
		}
	case hyperv1.GCPPlatform:
		if nodePool.Spec.Arch == hyperv1.ArchitectureAMD64 || nodePool.Spec.Arch == hyperv1.ArchitectureARM64 {
			supported = true
		}
	}

	return supported
}

func (r *NodePoolReconciler) delete(ctx context.Context, nodePool *hyperv1.NodePool, controlPlaneNamespace string) error {
	capi := &CAPI{
		Token: &Token{
			CreateOrUpdateProvider: r.CreateOrUpdateProvider,
			ConfigGenerator: &ConfigGenerator{
				Client:                r.Client,
				nodePool:              nodePool,
				controlplaneNamespace: controlPlaneNamespace,
				rolloutConfig:         &rolloutConfig{},
			},
		},
	}
	md := capi.machineDeployment()
	ms := capi.machineSet()
	mhc := capi.machineHealthCheck()
	machineTemplates, err := capi.listMachineTemplates()
	if err != nil {
		return fmt.Errorf("failed to list MachineTemplates: %w", err)
	}
	for k := range machineTemplates {
		if err := r.Delete(ctx, machineTemplates[k]); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete MachineTemplate: %w", err)
		}
	}

	if err := deleteMachineDeployment(ctx, r.Client, md); err != nil {
		return fmt.Errorf("failed to delete MachineDeployment: %w", err)
	}

	if err := deleteMachineHealthCheck(ctx, r.Client, mhc); err != nil {
		return fmt.Errorf("failed to delete MachineHealthCheck: %w", err)
	}

	if err := deleteMachineSet(ctx, r.Client, ms); err != nil {
		return fmt.Errorf("failed to delete MachineSet: %w", err)
	}

	// Delete any ConfigMap belonging to this NodePool i.e. TunedConfig ConfigMaps.
	// NOTE: HCCO's reconcileKubeletConfig infers NodePool liveness from the
	// presence of CMs in this namespace. This cleanup must complete before
	// the finalizer is removed.
	err = r.DeleteAllOf(ctx, &corev1.ConfigMap{},
		client.InNamespace(controlPlaneNamespace),
		client.MatchingLabels{nodePoolAnnotation: nodePool.GetName()},
	)
	if err != nil {
		return fmt.Errorf("failed to delete ConfigMaps with nodePool label: %w", err)
	}

	// Ensure all machines in NodePool are deleted
	if err = r.ensureMachineDeletion(ctx, nodePool); err != nil {
		return err
	}

	// Delete all secrets related to the NodePool
	if err = r.deleteNodePoolSecrets(ctx, nodePool); err != nil {
		return fmt.Errorf("failed to delete NodePool secrets: %w", err)
	}

	// Tear down this NodePool's IgnitionPayload CR (if any): delete it, then remove the consumer
	// finalizer so it can be reclaimed once the generator's store-cleanup finalizer also clears. A
	// no-op on clusters that never created one (gate-OFF, or the CR cannot live cross-namespace with the
	// NodePool so there is no owner-reference GC). Runs unconditionally so a CR left from a prior
	// gate-ON period is still cleaned up.
	ignitionPayloadCR := &hyperv1.IgnitionPayload{
		ObjectMeta: metav1.ObjectMeta{Namespace: controlPlaneNamespace, Name: nodePool.GetName()},
	}
	if err = r.Delete(ctx, ignitionPayloadCR); err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		// A no-match error means the IgnitionPayload kind is not installed (the CRD ships gated by
		// the TechPreviewNoUpgrade feature set), which a Default installation never has — the same
		// tolerance the hostedcluster controller applies. Without it the delete would fail on every
		// reconcile and the NodePool would never leave deletion.
		return fmt.Errorf("failed to delete IgnitionPayload: %w", err)
	}
	if err = ignitionconsumer.RemoveConsumerFinalizer(ctx, r.Client, controlPlaneNamespace, nodePool.GetName()); err != nil {
		return fmt.Errorf("failed to finalize IgnitionPayload consumer: %w", err)
	}

	err = r.deleteKubeVirtCache(ctx, nodePool, controlPlaneNamespace)
	if err != nil {
		return err
	}

	r.KubevirtInfraClients.Delete(string(nodePool.GetUID()))

	return nil
}

func (r *NodePoolReconciler) deleteKubeVirtCache(ctx context.Context, nodePool *hyperv1.NodePool, controlPlaneNamespace string) error {
	if nodePool.Status.Platform != nil {
		if nodePool.Status.Platform.KubeVirt != nil {
			if cacheName := nodePool.Status.Platform.KubeVirt.CacheName; len(cacheName) > 0 {
				uid := string(nodePool.GetUID())
				cl, err := r.KubevirtInfraClients.DiscoverKubevirtClusterClient(ctx, r.Client, uid, nodePool.Status.Platform.KubeVirt.Credentials, controlPlaneNamespace, nodePool.GetNamespace())
				if err != nil {
					return fmt.Errorf("failed to get KubeVirt external infra-cluster:  %w", err)
				}

				ns := controlPlaneNamespace
				if nodePool.Status.Platform.KubeVirt.Credentials != nil && len(nodePool.Status.Platform.KubeVirt.Credentials.InfraNamespace) > 0 {
					ns = nodePool.Status.Platform.KubeVirt.Credentials.InfraNamespace
				}

				err = kubevirt.DeleteCache(ctx, cl.GetInfraClient(), cacheName, ns)
				if err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// deleteNodePoolSecrets deletes any secret belonging to this NodePool (ex. token Secret and userdata Secret)
func (r *NodePoolReconciler) deleteNodePoolSecrets(ctx context.Context, nodePool *hyperv1.NodePool) error {
	secrets, err := r.listSecrets(ctx, nodePool)
	if err != nil {
		return fmt.Errorf("failed to list secrets: %w", err)
	}
	for k := range secrets {
		if err := r.Delete(ctx, &secrets[k]); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete secret: %w", err)
		}
	}
	return nil
}

// validateManagement does additional backend validation. API validation/default should
// prevent this from ever fail.
func validateManagement(nodePool *hyperv1.NodePool) error {
	// TODO actually validate the inplace upgrade type
	if nodePool.Spec.Management.UpgradeType == hyperv1.UpgradeTypeInPlace {
		return nil
	}

	// Only upgradeType "Replace" is supported atm.
	if nodePool.Spec.Management.UpgradeType != hyperv1.UpgradeTypeReplace ||
		nodePool.Spec.Management.Replace == nil {
		return fmt.Errorf("this is unsupported. %q upgrade type and a strategy: %q or %q are required",
			hyperv1.UpgradeTypeReplace, hyperv1.UpgradeStrategyRollingUpdate, hyperv1.UpgradeStrategyOnDelete)
	}

	if nodePool.Spec.Management.Replace.Strategy != hyperv1.UpgradeStrategyRollingUpdate &&
		nodePool.Spec.Management.Replace.Strategy != hyperv1.UpgradeStrategyOnDelete {
		return fmt.Errorf("this is unsupported. %q upgrade type only support strategies %q and %q",
			hyperv1.UpgradeTypeReplace, hyperv1.UpgradeStrategyOnDelete, hyperv1.UpgradeStrategyRollingUpdate)
	}

	// RollingUpdate strategy requires MaxUnavailable and MaxSurge
	if nodePool.Spec.Management.Replace.Strategy == hyperv1.UpgradeStrategyRollingUpdate &&
		nodePool.Spec.Management.Replace.RollingUpdate == nil {
		return fmt.Errorf("this is unsupported. %q upgrade type with strategy %q require a MaxUnavailable and MaxSurge",
			hyperv1.UpgradeTypeReplace, hyperv1.UpgradeStrategyRollingUpdate)
	}

	return nil
}

func (r *NodePoolReconciler) getReleaseImage(ctx context.Context, hostedCluster *hyperv1.HostedCluster, currentVersion string, releaseImage string) (*releaseinfo.ReleaseImage, error) {
	pullSecretBytes, err := r.getPullSecretBytes(ctx, hostedCluster)
	if err != nil {
		return nil, err
	}
	ReleaseImage, err := func(ctx context.Context) (*releaseinfo.ReleaseImage, error) {
		lookupCtx, lookupCancel := context.WithTimeout(ctx, 1*time.Minute)
		defer lookupCancel()
		img, err := r.ReleaseProvider.Lookup(lookupCtx, releaseImage, pullSecretBytes)
		if err != nil {
			return nil, fmt.Errorf("failed to look up release image metadata: %w", err)
		}
		return img, nil
	}(ctx)
	if err != nil {
		return nil, err
	}

	if _, exists := hostedCluster.Annotations[hyperv1.SkipReleaseImageValidation]; exists {
		return ReleaseImage, nil
	}

	wantedVersion, err := semver.Parse(ReleaseImage.Version())
	if err != nil {
		return nil, err
	}

	var currentVersionParsed *semver.Version
	if currentVersion != "" {
		parsed, err := semver.Parse(currentVersion)
		if err != nil {
			return nil, err
		}
		currentVersionParsed = &parsed
	}

	minSupportedVersion := supportedversion.GetMinSupportedVersion(hostedCluster)

	hostedClusterVersion, err := r.getHostedClusterVersion(ctx, hostedCluster, pullSecretBytes)
	if err != nil {
		return nil, err
	}

	return ReleaseImage, supportedversion.IsValidReleaseVersion(&wantedVersion, currentVersionParsed, hostedClusterVersion, &minSupportedVersion, hostedCluster.Spec.Networking.NetworkType, hostedCluster.Spec.Platform.Type)
}

func (r *NodePoolReconciler) getHostedClusterVersion(ctx context.Context, hostedCluster *hyperv1.HostedCluster, pullSecretBytes []byte) (*semver.Version, error) {
	if hostedCluster.Status.Version != nil && len(hostedCluster.Status.Version.History) > 0 {
		for _, version := range hostedCluster.Status.Version.History {
			// find first completed version
			if version.CompletionTime == nil {
				continue
			}

			hostedClusterVersion, err := semver.Parse(version.Version)
			if err != nil {
				return nil, err
			}
			return &hostedClusterVersion, nil
		}
	}

	// use Spec.Release.Image if there is no completed version yet. This could happen at the initial creation of the cluster.
	releaseInfo, err := r.ReleaseProvider.Lookup(ctx, hostedCluster.Spec.Release.Image, pullSecretBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to lookup release image: %w", err)
	}
	hostedClusterVersion, err := semver.Parse(releaseInfo.Version())
	if err != nil {
		return nil, err
	}
	return &hostedClusterVersion, nil
}

func isUpdatingVersion(nodePool *hyperv1.NodePool, targetVersion string) bool {
	return targetVersion != nodePool.Status.Version
}

// isUpdatingConfig reports whether a spec-driven config change is being
// rolled out: the target rollout config differs from the last completed
// rollout config. An absent rollout annotation deliberately means "not
// updating" rather than "differs from everything": seedRolloutAnnotation
// seeds the baseline from the current target on a NodePool's first reconcile,
// so absence means either a fresh NodePool — whose initial config application
// is not a change from a baseline and is surfaced by UpdatingVersion instead
// (Status.Version is only set at completion) — or a NodePool on its first
// reconcile after an operator upgrade, where pending config changes are
// absorbed into the baseline by the documented migration policy. A config
// mutation landing before the first reconcile is absorbed the same way: the
// initial rollout still delivers it, but UpdatingConfig never transitions to
// True.
func isUpdatingConfig(nodePool *hyperv1.NodePool, targetConfigHash string) bool {
	currentHash := nodePool.GetAnnotations()[nodePoolAnnotationCurrentRolloutConfig]
	if currentHash == "" {
		return false
	}
	return targetConfigHash != currentHash
}

func isUpdatingMachineTemplate(nodePool *hyperv1.NodePool, targetMachineTemplate string) bool {
	return targetMachineTemplate != nodePool.GetAnnotations()[nodePoolAnnotationPlatformMachineTemplate]
}

func isAutoscalingEnabled(nodePool *hyperv1.NodePool) bool {
	return nodePool.Spec.AutoScaling != nil
}

// defaultNodePoolAMI resolves the default AWS AMI for a NodePool from release image stream metadata.
func defaultNodePoolAMI(region string, specifiedArch string, rhelStream string, releaseImage *releaseinfo.ReleaseImage) (string, error) {
	if releaseImage == nil {
		return "", fmt.Errorf("release image is nil")
	}
	streamMeta, err := releaseImage.StreamForName(rhelStream)
	if err != nil {
		return "", fmt.Errorf("couldn't resolve stream metadata: %w", err)
	}
	arch, foundArch := streamMeta.Architectures[hyperv1.ArchAliases[specifiedArch]]
	if !foundArch {
		return "", fmt.Errorf("couldn't find OS metadata for architecture %q", specifiedArch)
	}

	if arch.Images.Aws == nil {
		return "", fmt.Errorf("release image metadata has no AWS images")
	}
	regionData, hasRegionData := arch.Images.Aws.Regions[region]
	if !hasRegionData {
		return "", fmt.Errorf("couldn't find AWS image for region %q", region)
	}
	if len(regionData.Image) == 0 {
		return "", fmt.Errorf("release image metadata has no image for region %q", region)
	}
	return regionData.Image, nil
}

// defaultNodePoolGCPImage returns the default GCP image for a given architecture from release metadata.
func defaultNodePoolGCPImage(specifiedArch string, releaseImage *releaseinfo.ReleaseImage, rhelStream string) (string, error) {
	if releaseImage == nil {
		return "", fmt.Errorf("release image is nil, cannot determine GCP image")
	}
	streamMeta, err := releaseImage.StreamForName(rhelStream)
	if err != nil {
		return "", fmt.Errorf("couldn't resolve stream metadata: %w", err)
	}

	arch, foundArch := streamMeta.Architectures[hyperv1.ArchAliases[specifiedArch]]
	if !foundArch {
		return "", fmt.Errorf("couldn't find OS metadata for architecture %q", specifiedArch)
	}

	if arch.Images.Gcp == nil || len(arch.Images.Gcp.Project) == 0 || len(arch.Images.Gcp.Name) == 0 {
		return "", fmt.Errorf("release image metadata has no GCP image for architecture %q", specifiedArch)
	}
	return fmt.Sprintf("projects/%s/global/images/%s", arch.Images.Gcp.Project, arch.Images.Gcp.Name), nil
}

// MachineDeploymentComplete considers a MachineDeployment to be complete once all of its desired replicas
// are available, the MachineSet holding the current template is fully rolled out, and no old machines are
// running.
//
// Rollout completion is derived from the MachineSets owned by the MachineDeployment, which guards against
// a race in CAPI where ObservedGeneration and status counters are set before downstream controllers
// (Machine, MachineSet) have reconciled the template change, causing the counters to be stale.
// See https://github.com/kubernetes-sigs/cluster-api/issues/13738.
//
// MachineDeployment.status.upToDateReplicas (and the Machine UpToDate condition behind it) is
// deliberately not consulted. Since upstream CAPI v1.14.0
// (https://github.com/kubernetes-sigs/cluster-api/pull/13876) that condition compares
// Node.status.nodeInfo.kubeletVersion (e.g. "v1.33.5+<hash>") as a raw string against
// Machine.spec.version, which HyperShift sets to the OCP release version (e.g. "4.20.3"). It can therefore
// never become true for Replace-strategy NodePools, which would leave upToDateReplicas at 0 forever and
// stall every NodePool version and config rollout. See
// https://github.com/kubernetes-sigs/cluster-api/issues/14086.
func MachineDeploymentComplete(deployment *capiv1.MachineDeployment, machineSets []capiv1.MachineSet) bool {
	desired := ptr.Deref(deployment.Spec.Replicas, 0)
	newStatus := &deployment.Status

	// differentiate the nil and 0 cases
	if newStatus.Replicas == nil || newStatus.AvailableReplicas == nil {
		return false
	}

	if *newStatus.AvailableReplicas != desired ||
		*newStatus.Replicas != desired ||
		newStatus.ObservedGeneration < deployment.Generation {
		return false
	}

	// Verify the rollout directly against the MachineSets. Old MachineSets must have no replicas left,
	// and the MachineSet at the current revision must be fully rolled out and available.
	// A revision match implies a template match: CAPI derives the revision from the MachineDeployment
	// template, so the MachineSet carrying the current revision is the one built from the current template.
	currentRevision := deployment.Annotations[capiv1.RevisionAnnotation]
	var currentMachineSet *capiv1.MachineSet
	for i := range machineSets {
		if machineSets[i].Annotations[capiv1.RevisionAnnotation] != currentRevision {
			if ptr.Deref(machineSets[i].Status.Replicas, 0) > 0 {
				return false
			}
			continue
		}
		currentMachineSet = &machineSets[i]
	}

	// Scaled to zero: there is no MachineSet to wait for, and the MachineDeployment counters above
	// already prove that no machine is running.
	if desired == 0 {
		return true
	}

	// The MachineDeployment revision may already be bumped while CAPI has not created the corresponding
	// MachineSet yet. The rollout is not complete until that MachineSet exists and is fully available.
	if currentMachineSet == nil {
		return false
	}

	return ptr.Deref(currentMachineSet.Status.Replicas, 0) == desired &&
		ptr.Deref(currentMachineSet.Status.AvailableReplicas, 0) == desired
}

// seedRolloutAnnotation seeds the rollout config annotation on the first
// reconcile a NodePool lacks it: either a freshly created NodePool or the
// first reconcile after an operator upgrade. Because the baseline is seeded
// from the current target, a fresh NodePool's initial config application is
// not reported by UpdatingConfig (UpdatingVersion covers it until
// completion), and pre-upgrade config changes are absorbed into the baseline
// as the documented migration policy. The completed hash is left for CAPI
// status reconciliation: a workload template can match the desired hash
// before its rollout completes. An existing rollout also needs an in-progress
// marker so subsequent requests can supersede the adopted target.
// On subsequent reconciles, recover missing or stale in-progress tracking from
// the request persisted with the workload's bootstrap reference.
func seedRolloutAnnotation(token *Token) {
	nodePool := token.nodePool
	if nodePool.Annotations == nil {
		nodePool.Annotations = make(map[string]string)
	}
	completedHash := nodePool.Annotations[nodePoolAnnotationCurrentConfigVersion]
	rolloutInProgress := token.deployedBootstrapHash != "" && token.deployedBootstrapHash != completedHash
	hasInProgressMarker := nodePool.Annotations[nodePoolAnnotationInProgressRolloutConfig] != ""
	if token.deployedRolloutConfig != "" && (rolloutInProgress || token.Version() != nodePool.Status.Version || hasInProgressMarker) {
		// Recover tracking from the workload if its write succeeded but the
		// NodePool patch failed. This also replaces a stale previous request.
		nodePool.Annotations[nodePoolAnnotationInProgressRolloutConfig] = token.deployedRolloutConfig
	}
	if _, ok := nodePool.Annotations[nodePoolAnnotationCurrentRolloutConfig]; ok {
		return
	}

	// Always seed immediately. Migration policy: pre-migration config changes
	// are absorbed into the baseline because an opaque full-hash comparison
	// cannot distinguish user config changes from management-only drift.
	// Once seeded, the standard rollout-hash comparison detects future changes.
	nodePool.Annotations[nodePoolAnnotationCurrentRolloutConfig] = token.RolloutHashWithoutVersion()

	versionMatches := token.deployedVersion == "" || token.deployedVersion == token.Version()
	if rolloutInProgress && nodePool.Annotations[nodePoolAnnotationInProgressRolloutConfig] == "" && versionMatches {
		// The deployed target predates this operator and has not completed.
		// Record the request we adopted now: without this marker, a later
		// spec change would be mistaken for another adoption of the old payload.
		nodePool.Annotations[nodePoolAnnotationInProgressRolloutConfig] = token.RolloutHash()
	}
}

// extractHashFromSecretName extracts the config hash from a user-data secret
// name. User-data secrets follow the pattern: user-data-{nodepool-name}-{hash}
// ("user-data" contributes two hyphen-separated segments, so valid names have
// at least 4 parts; nodepool names can contain hyphens and add more).
// Token secret names are NOT supported: they use the "token" prefix
// (token-{nodepool-name}-{hash}, see TokenSecretPrefix), which yields only 3
// parts for a hyphen-free nodepool name and silently returns "".
// Returns empty string if the name doesn't match the expected pattern.
// Keep in sync with the e2e copy in test/e2e/upgrade_hypershift_operator_test_helpers.go.
func extractHashFromSecretName(secretName string) string {
	parts := strings.Split(secretName, "-")
	// Minimum 4 parts: user-data prefix (2 segments), nodepool-name, hash
	if len(parts) < 4 {
		return ""
	}
	// The hash is the last component
	return parts[len(parts)-1]
}

// GetHostedClusterByName finds and return a HostedCluster object using the specified params.
func GetHostedClusterByName(ctx context.Context, c client.Client, namespace, name string) (*hyperv1.HostedCluster, error) {
	hcluster := &hyperv1.HostedCluster{}
	key := client.ObjectKey{
		Namespace: namespace,
		Name:      name,
	}

	if err := c.Get(ctx, key, hcluster); err != nil {
		return nil, err
	}

	return hcluster, nil
}

func (r *NodePoolReconciler) enqueueNodePoolsForHostedCluster(ctx context.Context, obj client.Object) []reconcile.Request {
	var result []reconcile.Request

	hc, ok := obj.(*hyperv1.HostedCluster)
	if !ok {
		panic(fmt.Sprintf("Expected a HostedCluster but got a %T", obj))
	}

	nodePoolList := &hyperv1.NodePoolList{}
	if err := r.List(ctx, nodePoolList, client.InNamespace(hc.Namespace)); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Failed to list nodePools")
		return result
	}

	// Requeue all NodePools matching the HostedCluster name.
	for key := range nodePoolList.Items {
		if nodePoolList.Items[key].Spec.ClusterName == hc.GetName() {
			result = append(result,
				reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&nodePoolList.Items[key])},
			)
		}
	}

	return result
}

func (r *NodePoolReconciler) enqueueNodePoolsForConfig(ctx context.Context, obj client.Object) []reconcile.Request {
	var result []reconcile.Request

	cm, ok := obj.(*corev1.ConfigMap)
	if !ok {
		panic(fmt.Sprintf("Expected a ConfigMap but got a %T", obj))
	}

	// Get all NodePools in the ConfigMap Namespace.
	nodePoolList := &hyperv1.NodePoolList{}
	if err := r.List(ctx, nodePoolList, client.InNamespace(cm.Namespace)); err != nil {
		return result
	}

	// If the ConfigMap is a core one reconcile all NodePools.
	if _, ok := obj.GetLabels()[nodePoolCoreIgnitionConfigLabel]; ok {
		for key := range nodePoolList.Items {
			result = append(result,
				reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&nodePoolList.Items[key])},
			)
		}
		return result
	}

	// If the ConfigMap is generated by the NodePool controller and contains Tuned manifests
	// return the ConfigMaps parent NodePool.
	if isNodePoolGeneratedTuningConfigMap(cm) {
		return enqueueParentNodePool(ctx, obj)
	}

	// Check if the ConfigMap is generated by an operator in the control plane namespace
	// corresponding to this nodepool.
	_, isNodeTuningGeneratedConfigLabel := obj.GetLabels()[nodeTuningGeneratedConfigLabel]
	_, isNodeTuningGeneratedPerformanceProfileStatusLabel := obj.GetLabels()[npconstants.NodeTuningGeneratedPerformanceProfileStatusLabel]
	if isNodeTuningGeneratedConfigLabel || isNodeTuningGeneratedPerformanceProfileStatusLabel {
		nodePoolName := obj.GetLabels()[hyperv1.NodePoolLabel]
		nodePoolNamespacedName, err := r.getNodePoolNamespacedName(nodePoolName, obj.GetNamespace())
		if err != nil {
			return result
		}
		obj.SetAnnotations(map[string]string{
			nodePoolAnnotation: nodePoolNamespacedName.String(),
		})
		return enqueueParentNodePool(ctx, obj)
	}

	// Otherwise reconcile NodePools which are referencing the given ConfigMap.
	for key := range nodePoolList.Items {
		reconcileNodePool := false
		for _, v := range nodePoolList.Items[key].Spec.Config {
			if v.Name == cm.Name {
				reconcileNodePool = true
				break
			}
		}

		// Check TuningConfig as well, unless ConfigMap was already found in .Spec.Config.
		if !reconcileNodePool {
			for _, v := range nodePoolList.Items[key].Spec.TuningConfig {
				if v.Name == cm.Name {
					reconcileNodePool = true
					break
				}
			}
		}
		if reconcileNodePool {
			result = append(result,
				reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&nodePoolList.Items[key])},
			)
		}

	}

	return result
}

// capiProviderRolloutChangedPredicate matches provider rollouts only for clusters in this operator's scope.
func capiProviderRolloutChangedPredicate(reader client.Reader) predicate.Predicate {
	isCAPIProvider := func(obj client.Object) bool {
		return obj != nil && obj.GetName() == "capi-provider"
	}
	rolloutChanged := predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return isCAPIProvider(e.Object)
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return isCAPIProvider(e.Object)
		},
		GenericFunc: func(e event.GenericEvent) bool {
			return isCAPIProvider(e.Object)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			if !isCAPIProvider(e.ObjectNew) {
				return false
			}
			oldCPC, okOld := e.ObjectOld.(*hyperv1.ControlPlaneComponent)
			newCPC, okNew := e.ObjectNew.(*hyperv1.ControlPlaneComponent)
			if !okOld || !okNew {
				return false
			}
			return oldCPC.Status.Version != newCPC.Status.Version ||
				controlplanecomponent.HasVerifiedProviderVersion(oldCPC) != controlplanecomponent.HasVerifiedProviderVersion(newCPC) ||
				meta.IsStatusConditionTrue(oldCPC.Status.Conditions, string(hyperv1.ControlPlaneComponentRolloutComplete)) !=
					meta.IsStatusConditionTrue(newCPC.Status.Conditions, string(hyperv1.ControlPlaneComponentRolloutComplete))
		},
	}
	return predicate.And(rolloutChanged, reconcilerpolicy.PredicatesForHostedClusterAnnotationScoping(reader))
}

func (r *NodePoolReconciler) enqueueNodePoolsForCloudConfig(ctx context.Context, obj client.Object) []reconcile.Request {
	hcpList := &hyperv1.HostedControlPlaneList{}
	if err := r.List(ctx, hcpList, client.InNamespace(obj.GetNamespace())); err != nil || len(hcpList.Items) == 0 {
		return nil
	}
	hcName, ok := hcpList.Items[0].Annotations[k8sutil.HostedClusterAnnotation]
	if !ok {
		return nil
	}
	hc := supportutil.ParseNamespacedName(hcName)

	nodePoolList := &hyperv1.NodePoolList{}
	if err := r.List(ctx, nodePoolList, client.InNamespace(hc.Namespace)); err != nil {
		return nil
	}

	var result []reconcile.Request
	for i := range nodePoolList.Items {
		if nodePoolList.Items[i].Spec.ClusterName == hc.Name {
			result = append(result, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(&nodePoolList.Items[i]),
			})
		}
	}
	return result
}

// getNodePoolNamespace returns the namespaced name of a NodePool, given the NodePools name
// and the control plane namespace name for the hosted cluster that this NodePool is a part of.
func (r *NodePoolReconciler) getNodePoolNamespacedName(nodePoolName string, controlPlaneNamespace string) (types.NamespacedName, error) {
	hcpList := &hyperv1.HostedControlPlaneList{}
	if err := r.List(context.Background(), hcpList, &client.ListOptions{
		Namespace: controlPlaneNamespace,
	}); err != nil || len(hcpList.Items) < 1 {
		return types.NamespacedName{Name: nodePoolName}, err
	}
	hostedCluster, ok := hcpList.Items[0].Annotations[k8sutil.HostedClusterAnnotation]
	if !ok {
		return types.NamespacedName{Name: nodePoolName}, fmt.Errorf("failed to get Hosted Cluster name for HostedControlPlane %s", hcpList.Items[0].Name)
	}
	nodePoolNamespace := supportutil.ParseNamespacedName(hostedCluster).Namespace

	return types.NamespacedName{Name: nodePoolName, Namespace: nodePoolNamespace}, nil
}

func isNodePoolGeneratedTuningConfigMap(cm *corev1.ConfigMap) bool {
	if _, ok := cm.GetLabels()[tunedConfigMapLabel]; ok {
		return true
	}
	_, ok := cm.GetLabels()[npconstants.PerformanceProfileConfigMapLabel]
	return ok
}

func enqueueParentNodePool(ctx context.Context, obj client.Object) []reconcile.Request {
	var nodePoolName string
	if obj.GetAnnotations() != nil {
		nodePoolName = obj.GetAnnotations()[nodePoolAnnotation]
	}
	if nodePoolName == "" {
		return []reconcile.Request{}
	}
	return []reconcile.Request{
		{NamespacedName: supportutil.ParseNamespacedName(nodePoolName)},
	}
}

func (r *NodePoolReconciler) listSecrets(ctx context.Context, nodePool *hyperv1.NodePool) ([]corev1.Secret, error) {
	secretList := &corev1.SecretList{}
	if err := r.List(ctx, secretList); err != nil {
		return nil, fmt.Errorf("failed to list secrets: %w", err)
	}
	filtered := []corev1.Secret{}
	for i, secret := range secretList.Items {
		if secret.GetAnnotations() != nil {
			if annotation, ok := secret.GetAnnotations()[nodePoolAnnotation]; ok &&
				annotation == client.ObjectKeyFromObject(nodePool).String() {
				filtered = append(filtered, secretList.Items[i])
			}
		}
	}
	return filtered, nil
}

func isAutomatedMachineManagement(nodePool *hyperv1.NodePool) bool {
	return !(isIBMUPI(nodePool) || isPlatformNone(nodePool))
}

func isIBMUPI(nodePool *hyperv1.NodePool) bool {
	return nodePool.Spec.Platform.IBMCloud != nil && nodePool.Spec.Platform.IBMCloud.ProviderType == configv1.IBMCloudProviderTypeUPI
}

func isPlatformNone(nodePool *hyperv1.NodePool) bool {
	return nodePool.Spec.Platform.Type == hyperv1.NonePlatform
}

func validateInfraID(infraID string) error {
	if infraID == "" {
		return fmt.Errorf("infraID can't be empty")
	}
	return nil
}

func (r *NodePoolReconciler) detectCPOCapabilities(ctx context.Context, hostedCluster *hyperv1.HostedCluster) (*CPOCapabilities, error) {
	pullSecretBytes, err := r.getPullSecretBytes(ctx, hostedCluster)
	if err != nil {
		return nil, err
	}
	// The CPO image is usually resolved out of the control plane release payload,
	// which may live in a private registry the cluster pull secret does not cover.
	// These bytes are only used for the CPO image lookups below, never for data
	// plane content.
	cpPullSecretBytes, err := pullsecret.ForHostedClusterInNamespace(ctx, r.Client, hostedCluster, manifests.HostedControlPlaneNamespace(hostedCluster.Namespace, hostedCluster.Name), pullSecretBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve control plane release pull secret: %w", err)
	}
	// TODO(OCPSTRAT-3877): registry overrides are not applied to the CPO image here;
	// metadata lookups may reach the original registry in mirrored environments.
	controlPlaneOperatorImage, cpoImagePullSecret, err := imageregistry.ResolveControlPlaneOperatorImage(ctx, hostedCluster, r.ReleaseProvider, r.HypershiftOperatorImage, pullSecretBytes, cpPullSecretBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to get controlPlaneOperatorImage: %w", err)
	}

	controlPlaneOperatorImageMetadata, err := r.ImageMetadataProvider.ImageMetadata(ctx, controlPlaneOperatorImage, cpoImagePullSecret)
	if err != nil {
		return nil, fmt.Errorf("failed to look up image metadata for %s: %w", controlPlaneOperatorImage, err)
	}

	imageLabels := imageregistry.ImageLabels(controlPlaneOperatorImageMetadata)
	result := &CPOCapabilities{}
	_, result.DecompressAndDecodeConfig = imageLabels[controlPlaneOperatorManagesDecompressAndDecodeConfig]
	_, result.CreateDefaultAWSSecurityGroup = imageLabels[controlPlaneOperatorCreatesDefaultAWSSecurityGroup]
	_, result.SupportsIgnitionPayloadSystem = imageLabels[controlPlaneOperatorSupportsIgnitionPayloadSystemLabel]

	return result, nil
}

// getPullSecretBytes retrieves the pull secret bytes from the hosted cluster
func (r *NodePoolReconciler) getPullSecretBytes(ctx context.Context, hostedCluster *hyperv1.HostedCluster) ([]byte, error) {
	pullSecret := &corev1.Secret{}
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: hostedCluster.Namespace, Name: hostedCluster.Spec.PullSecret.Name}, pullSecret); err != nil {
		return nil, fmt.Errorf("cannot get pull secret %s/%s: %w", hostedCluster.Namespace, hostedCluster.Spec.PullSecret.Name, err)
	}
	if _, hasKey := pullSecret.Data[corev1.DockerConfigJsonKey]; !hasKey {
		return nil, fmt.Errorf("pull secret %s/%s missing %q key", pullSecret.Namespace, pullSecret.Name, corev1.DockerConfigJsonKey)
	}
	return pullSecret.Data[corev1.DockerConfigJsonKey], nil
}

// getPullSecretName retrieves the name of the pull secret in the hosted cluster spec
func (r *NodePoolReconciler) getPullSecretName(ctx context.Context, hostedCluster *hyperv1.HostedCluster) (string, error) {
	return getPullSecretName(ctx, r.Client, hostedCluster)
}

func getPullSecretName(ctx context.Context, crclient client.Client, hostedCluster *hyperv1.HostedCluster) (string, error) {
	pullSecret := &corev1.Secret{}
	if err := crclient.Get(ctx, client.ObjectKey{Namespace: hostedCluster.Namespace, Name: hostedCluster.Spec.PullSecret.Name}, pullSecret); err != nil {
		return "", fmt.Errorf("cannot get pull secret %s/%s: %w", hostedCluster.Namespace, hostedCluster.Spec.PullSecret.Name, err)
	}
	if _, hasKey := pullSecret.Data[corev1.DockerConfigJsonKey]; !hasKey {
		return "", fmt.Errorf("pull secret %s/%s missing %q key when retrieving pull secret name", pullSecret.Namespace, pullSecret.Name, corev1.DockerConfigJsonKey)
	}
	return pullSecret.Name, nil
}

func (r *NodePoolReconciler) getAdditionalTrustBundle(ctx context.Context, hostedCluster *hyperv1.HostedCluster) (*corev1.ConfigMap, error) {
	additionalTrustBundle := &corev1.ConfigMap{}
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: hostedCluster.Namespace, Name: hostedCluster.Spec.AdditionalTrustBundle.Name}, additionalTrustBundle); err != nil {
		return additionalTrustBundle, fmt.Errorf("cannot get additionalTrustBundle %s/%s: %w", hostedCluster.Namespace, hostedCluster.Spec.AdditionalTrustBundle.Name, err)
	}
	if _, hasKey := additionalTrustBundle.Data["ca-bundle.crt"]; !hasKey {
		return additionalTrustBundle, fmt.Errorf(" additionalTrustBundle %s/%s missing %q key", additionalTrustBundle.Namespace, additionalTrustBundle.Name, "ca-bundle.crt")
	}
	return additionalTrustBundle, nil
}

// ResolveHAProxyImage determines which HAProxy image to use based on priority:
// 1. NodePool annotation (highest priority)
// 2. Shared ingress image (when cluster uses shared ingress for public endpoints)
// 3. Release payload (default)
//
// When useCanonicalImages is true and the image comes from the release payload,
// canonical (pre-override) component images are used. The HAProxy image is
// embedded in a static pod manifest that runs on data plane nodes, where CRI-O
// handles mirroring natively via IDMS/ICSP — so the canonical (non-overridden)
// image reference must be used.
func ResolveHAProxyImage(nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster, releaseImage *releaseinfo.ReleaseImage, useCanonicalImages bool) (string, error) {
	if annotationImage := strings.TrimSpace(nodePool.Annotations[hyperv1.NodePoolHAProxyImageAnnotation]); annotationImage != "" {
		return annotationImage, nil
	}

	if netutil.UseSharedIngressHC(hcluster) {
		return images.GetSharedIngressHAProxyImage(), nil
	}

	componentImages := releaseImage.ComponentImages()
	if useCanonicalImages {
		componentImages = releaseImage.CanonicalComponentImages()
	}

	return haproxy.ResolveHAProxyImage(componentImages)
}

// ResolveNodePoolCPOImage returns the control-plane-operator image from the
// NodePool's release payload, or an empty string when the payload has none.
//
// Like the HAProxy image, it ends up in a static pod manifest that runs on data
// plane nodes, so useCanonicalImages selects the non-overridden image reference.
func ResolveNodePoolCPOImage(releaseImage *releaseinfo.ReleaseImage, useCanonicalImages bool) string {
	componentImages := releaseImage.ComponentImages()
	if useCanonicalImages {
		componentImages = releaseImage.CanonicalComponentImages()
	}
	return componentImages["hypershift"]
}

// sharedIngressWorkerAPIEndpoint returns the address workers use to reach the API
// through the shared ingress router, or the zero value when the HostedCluster does not use
// shared ingress.
func (r *NodePoolReconciler) sharedIngressWorkerAPIEndpoint(ctx context.Context, hcluster *hyperv1.HostedCluster) (hyperv1.APIEndpoint, error) {
	if !netutil.UseSharedIngressHC(hcluster) || netutil.IsPrivateHC(hcluster) {
		return hyperv1.APIEndpoint{}, nil
	}
	router := sharedingress.RouterPublicService()
	if err := r.Get(ctx, client.ObjectKeyFromObject(router), router); err != nil {
		return hyperv1.APIEndpoint{}, fmt.Errorf("failed to get shared ingress router service: %w", err)
	}
	endpoint := sharedingress.WorkerAPIEndpoint(router)
	if endpoint.Host == "" {
		return hyperv1.APIEndpoint{}, fmt.Errorf("waiting on sharedIngress route service to report .Status.LoadBalancer.Ingress")
	}
	return endpoint, nil
}

func (r *NodePoolReconciler) generateHAProxyRawConfig(ctx context.Context, nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster, releaseImage *releaseinfo.ReleaseImage, sharedIngressEndpoint hyperv1.APIEndpoint) (string, error) {
	useCanonicalImages := nodePool.Annotations[nodePoolAnnotationCanonicalDataPlaneImages] == "true"
	if !useCanonicalImages {
		isNewOrUpgrading := nodePool.Status.Version == "" || nodePool.Status.Version != releaseImage.Version()
		if isNewOrUpgrading {
			useCanonicalImages = true
			if nodePool.Annotations == nil {
				nodePool.Annotations = make(map[string]string)
			}
			nodePool.Annotations[nodePoolAnnotationCanonicalDataPlaneImages] = "true"
		}
	}

	haProxyImage, err := ResolveHAProxyImage(nodePool, hcluster, releaseImage, useCanonicalImages)
	if err != nil {
		return "", err
	}

	haProxy := haproxy.HAProxy{
		Client:                  r.Client,
		HAProxyImage:            haProxyImage,
		HypershiftOperatorImage: r.HypershiftOperatorImage,
		NodePoolCPOImage:        ResolveNodePoolCPOImage(releaseImage, useCanonicalImages),
		ReleaseProvider:         r.ReleaseProvider,
		ImageMetadataProvider:   r.ImageMetadataProvider,

		SharedIngressWorkerAPIEndpoint: sharedIngressEndpoint,
	}
	controlPlaneNamespace := manifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name)
	return haProxy.GenerateHAProxyRawConfig(ctx, hcluster, controlPlaneNamespace)
}

// machinesByCreationTimestamp sorts a list of Machine by creation timestamp, using their names as a tie breaker.
type machinesByCreationTimestamp []*capiv1.Machine

func (o machinesByCreationTimestamp) Len() int      { return len(o) }
func (o machinesByCreationTimestamp) Swap(i, j int) { o[i], o[j] = o[j], o[i] }
func (o machinesByCreationTimestamp) Less(i, j int) bool {
	if o[i].CreationTimestamp.Equal(&o[j].CreationTimestamp) {
		return o[i].Name < o[j].Name
	}
	return o[i].CreationTimestamp.Before(&o[j].CreationTimestamp)
}

// SortedByCreationTimestamp returns the machines sorted by creation timestamp.
func sortedByCreationTimestamp(machines []*capiv1.Machine) []*capiv1.Machine {
	sort.Sort(machinesByCreationTimestamp(machines))
	return machines
}

const (
	endOfMessage                         = "... too many similar errors\n"
	endOfGlobalMessage                   = "... message truncated\n"
	endOfReasons                         = ",ReasonsTruncated"
	maxMessageLength                     = 1000
	maxGlobalMessageLength               = 3000
	maxReasonLength                      = 1024 // +kubebuilder:validation:MaxLength on NodePoolCondition.Reason
	aggregatorMachineStateReady          = "ready"
	aggregatorMachineStateHealthy        = "healthy"
	aggregatorMachineStateLiveMigratable = "live migratable"
)

func aggregateMachineReasonsAndMessages(messageMap map[string][]string, numMachines, numNotReady int, state string) (string, string) {
	return aggregateMachineReasonsAndMessagesWithMaxLength(messageMap, numMachines, numNotReady, state, maxGlobalMessageLength)
}

func aggregateMachineReasonsAndMessagesWithMaxLength(messageMap map[string][]string, numMachines, numNotReady int, state string, maxLength int) (string, string) {
	msgBuilder := &strings.Builder{}
	reasons := make([]string, len(messageMap))

	fmt.Fprintf(msgBuilder, "%d of %d machines are not %s\n", numNotReady, numMachines, state)

	// as map order is not deterministic, we must sort the reasons in order to get deterministic reason and message, so
	// we won't need to update the nodepool condition just because we've got different order from the map, the machine
	// conditions weren't actually changed.
	i := 0
	for reason := range messageMap {
		reasons[i] = reason
		i++
	}
	sort.Strings(reasons)

	for _, reason := range reasons {
		// Sort messages within each reason bucket to ensure deterministic output
		// regardless of Kubernetes list order, avoiding unnecessary status updates.
		sort.Strings(messageMap[reason])
		reasonBlock := aggregateMachineMessages(messageMap[reason])
		if msgBuilder.Len()+len(reasonBlock)+len(endOfGlobalMessage) > maxLength {
			msgBuilder.WriteString(endOfGlobalMessage)
			break
		}
		msgBuilder.WriteString(reasonBlock)
	}

	return truncateReasons(reasons), msgBuilder.String()
}

// truncateReasons joins reasons with commas and truncates the result to fit
// within the NodePoolCondition.Reason MaxLength=1024 validation limit.
// When truncation occurs, the suffix ",ReasonsTruncated" is appended.
func truncateReasons(reasons []string) string {
	joined := strings.Join(reasons, ",")
	if len(joined) <= maxReasonLength {
		return joined
	}

	// Build the truncated reason string by adding reasons one at a time,
	// reserving space for the endOfReasons suffix.
	builder := strings.Builder{}
	for i, reason := range reasons {
		separator := ""
		if i > 0 {
			separator = ","
		}
		if builder.Len()+len(separator)+len(reason)+len(endOfReasons) > maxReasonLength {
			builder.WriteString(endOfReasons)
			break
		}
		builder.WriteString(separator)
		builder.WriteString(reason)
	}

	return builder.String()
}

func aggregateMachineMessages(msgs []string) string {
	builder := strings.Builder{}
	for _, msg := range msgs {
		if builder.Len()+len(msg) > maxMessageLength {
			// If nothing has been written yet, truncate the oversized message
			// rather than dropping it entirely.
			if builder.Len() == 0 {
				remaining := maxMessageLength - len(endOfGlobalMessage)
				builder.WriteString(msg[:remaining])
				builder.WriteString(endOfGlobalMessage)
				break
			}
			builder.WriteString(endOfMessage)
			break
		}

		builder.WriteString(msg)
	}

	return builder.String()
}

func deleteConfigByLabel(ctx context.Context, c client.Client, lbl map[string]string, controlPlaneNamespace string) error {
	cmList := &corev1.ConfigMapList{}
	if err := c.List(ctx, cmList, &client.ListOptions{
		LabelSelector: labels.SelectorFromSet(lbl),
		Namespace:     controlPlaneNamespace,
	}); err != nil {
		return err
	}
	for i := range cmList.Items {
		cm := &cmList.Items[i]
		if _, err := k8sutil.DeleteIfNeeded(ctx, c, cm); err != nil {
			return err
		}
	}
	return nil
}

// reconcileScaleFromZeroAnnotations sets scale-from-zero annotations on MachineDeployment/MachineSet.
// It supports multiple platforms by switching on the NodePool's platform type.
func (r *NodePoolReconciler) reconcileScaleFromZeroAnnotations(ctx context.Context, nodePool *hyperv1.NodePool, capi *CAPI) error {
	if !isAutoscalingEnabled(nodePool) {
		return nil
	}
	// Get the platform-specific machine template
	var machineTemplate interface{}
	switch nodePool.Spec.Platform.Type {
	case hyperv1.AWSPlatform:
		awsMachineTemplate := &capiaws.AWSMachineTemplate{}
		if err := capi.getExistingMachineTemplate(ctx, awsMachineTemplate); err != nil {
			if apierrors.IsNotFound(err) {
				// Machine template doesn't exist yet, skip annotation (it will be reconciled later)
				return nil
			}
			return fmt.Errorf("failed to get AWSMachineTemplate: %w", err)
		}
		machineTemplate = awsMachineTemplate

	case hyperv1.AzurePlatform:
		azureTemplate := &capiazure.AzureMachineTemplate{}
		if err := capi.getExistingMachineTemplate(ctx, azureTemplate); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("failed to get AzureMachineTemplate: %w", err)
		}
		machineTemplate = azureTemplate

	default:
		return nil
	}

	// Get the appropriate CAPI object (MachineSet for InPlace, MachineDeployment for Replace)
	var obj client.Object
	if nodePool.Spec.Management.UpgradeType == hyperv1.UpgradeTypeInPlace {
		// InPlace mode uses MachineSet
		ms := capi.machineSet()
		if err := capi.Get(ctx, client.ObjectKeyFromObject(ms), ms); err != nil {
			if apierrors.IsNotFound(err) {
				// MachineSet doesn't exist yet, skip annotation
				return nil
			}
			return fmt.Errorf("failed to get MachineSet: %w", err)
		}
		obj = ms
	} else {
		// Replace mode uses MachineDeployment
		md := capi.machineDeployment()
		if err := capi.Get(ctx, client.ObjectKeyFromObject(md), md); err != nil {
			if apierrors.IsNotFound(err) {
				// MachineDeployment doesn't exist yet, skip annotation
				return nil
			}
			return fmt.Errorf("failed to get MachineDeployment: %w", err)
		}
		obj = md
	}

	// Create a patch base before modifying the object
	patch := client.MergeFromWithOptions(obj.DeepCopyObject().(client.Object), client.MergeFromWithOptimisticLock{})
	originalAnnotations := maps.Clone(obj.GetAnnotations())
	provider := r.InstanceTypeProvider
	if r.ScaleFromZeroPlatform != nodePool.Spec.Platform.Type {
		provider = nil
	}

	// Set scale-from-zero annotations on the object
	if err := setScaleFromZeroAnnotationsOnObject(ctx, provider, nodePool, obj, machineTemplate); err != nil {
		return fmt.Errorf("failed to set scale-from-zero annotations: %w", err)
	}
	if maps.Equal(originalAnnotations, obj.GetAnnotations()) {
		return nil
	}

	// Patch only sends the diff, avoiding unnecessary API updates when annotations haven't changed
	if err := capi.Patch(ctx, obj, patch); err != nil {
		return fmt.Errorf("failed to patch with scale-from-zero annotations: %w", err)
	}

	return nil
}

// validateHCPayloadSupportsNodePoolCPUArch validates the HostedCluster payload can support the NodePool's CPU arch
func validateHCPayloadSupportsNodePoolCPUArch(hc *hyperv1.HostedCluster, np *hyperv1.NodePool) error {
	if hc.Status.PayloadArch == hyperv1.Multi {
		return nil
	}

	if hc.Status.PayloadArch == hyperv1.ToPayloadArch(np.Spec.Arch) {
		return nil
	}

	return fmt.Errorf("NodePool CPU arch, %s, is not supported by the HostedCluster payload type, %s; either change the NodePool CPU arch or use a multi-arch release image", np.Spec.Arch, hc.Status.PayloadArch)
}
