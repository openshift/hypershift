package hostedcontrolplane

import (
	"bufio"
	"context"
	crand "crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	awsutil "github.com/openshift/hypershift/cmd/infra/aws/util"
	cloudgcp "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/cloud/gcp"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/common"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/ignition"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/imageprovider"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/infra"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/kas"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/mcs"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/oauth"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/pki"
	autoscalerv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/autoscaler"
	awsnodeterminationhandlerv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/awsnodeterminationhandler"
	awsccmv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/cloud_controller_manager/aws"
	azureccmv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/cloud_controller_manager/azure"
	gcpccmv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/cloud_controller_manager/gcp"
	kubevirtccmv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/cloud_controller_manager/kubevirt"
	openstackccmv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/cloud_controller_manager/openstack"
	powervsccmv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/cloud_controller_manager/powervs"
	ccov2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/cloud_credential_operator"
	clusterpolicyv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/clusterpolicy"
	cnov2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/cno"
	configoperatorv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/configoperator"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/controlplaneoperator"
	kubevirtcsiv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/csi/kubevirt"
	cvov2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/cvo"
	dnsoperatorv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/dnsoperator"
	endpointresolverv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/endpoint_resolver"
	etcdv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/etcd"
	extoidcv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/external_oidc_webhook"
	fgv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/fg"
	ignitionserverv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/ignitionserver"
	ignitionproxyv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/ignitionserver_proxy"
	ingressoperatorv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/ingressoperator"
	kasv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/kas"
	kcmv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/kcm"
	konnectivityv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/konnectivity_agent"
	schedulerv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/kube_scheduler"
	kubestorageversionmigratorv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/kube_storage_version_migrator"
	machineapproverv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/machine_approver"
	metricsproxyv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/metrics_proxy"
	ntov2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/nto"
	oapiv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/oapi"
	oauthv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/oauth"
	oauthapiv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/oauth_apiserver"
	ocmv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/ocm"
	olmv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/olm"
	pkioperatorv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/pkioperator"
	registryoperatorv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/registryoperator"
	routecmv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/routecm"
	routerv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/router"
	routerutil "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/router/util"
	snapshotcontrollerv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/snapshotcontroller"
	storagev2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/storage"
	"github.com/openshift/hypershift/control-plane-operator/featuregates"
	pkimanifests "github.com/openshift/hypershift/control-plane-pki-operator/manifests"
	ignitionmanifests "github.com/openshift/hypershift/hypershift-operator/controllers/manifests/ignitionserver"
	cpomanifests "github.com/openshift/hypershift/pkg/manifests/cpo"
	"github.com/openshift/hypershift/support/awsapi"
	supportawsutil "github.com/openshift/hypershift/support/awsutil"
	hyperazureutil "github.com/openshift/hypershift/support/azureutil"
	"github.com/openshift/hypershift/support/capabilities"
	"github.com/openshift/hypershift/support/certs"
	"github.com/openshift/hypershift/support/conditions"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/events"
	"github.com/openshift/hypershift/support/globalconfig"
	"github.com/openshift/hypershift/support/imageregistry"
	"github.com/openshift/hypershift/support/k8sutil"
	karpenterutil "github.com/openshift/hypershift/support/karpenter"
	"github.com/openshift/hypershift/support/metrics"
	"github.com/openshift/hypershift/support/netutil"
	"github.com/openshift/hypershift/support/podspec"
	"github.com/openshift/hypershift/support/pullsecret"
	"github.com/openshift/hypershift/support/reconcilerpolicy"
	"github.com/openshift/hypershift/support/releaseinfo"
	"github.com/openshift/hypershift/support/statuspatching"
	"github.com/openshift/hypershift/support/upsert"
	"github.com/openshift/hypershift/support/util"
	"github.com/openshift/hypershift/support/validations"

	routev1 "github.com/openshift/api/route/v1"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/route53"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/security/keyvault/azkeys"
	"github.com/Azure/msi-dataplane/pkg/dataplane"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/duration"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/go-logr/logr"
	prometheusoperatorv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
)

const (
	// LastAppliedSecurityGroupTagsAnnotation is an annotation that stores the last applied security group tags for the hosted cluster.
	// This is used to track changes to security group tags and ensure that tags changes are applied to the default security group.
	// The value is a JSON string containing the tags.
	// Example: {"Name": "my-cluster", "Environment": "production"}
	LastAppliedSecurityGroupTagsAnnotation = "hypershift.openshift.io/last-applied-security-group-tags"

	finalizer                              = "hypershift.openshift.io/finalizer"
	DefaultAdminKubeconfigKey              = "kubeconfig"
	ImageStreamAutoscalerImage             = "cluster-autoscaler"
	ImageStreamClusterMachineApproverImage = "cluster-machine-approver"

	resourceDeletionTimeout = 10 * time.Minute

	// awsEndpointServiceCPOFinalizer is the finalizer the awsprivatelink controller adds to
	// AWSEndpointServices; it is removed once the VPC endpoint in the guest VPC is deleted.
	awsEndpointServiceCPOFinalizer = "hypershift.openshift.io/control-plane-operator-finalizer"

	// awsEndpointServiceDeletionTimeout bounds how long HCP deletion waits for VPC
	// endpoint cleanup. It matches the hypershift-operator's awsEndpointDeletionGracePeriod,
	// whose fallback removes the finalizer once it elapses.
	awsEndpointServiceDeletionTimeout = 10 * time.Minute

	awsEndpointServiceDeletionRequeueInterval = 10 * time.Second

	hcpReadyRequeueInterval      = 1 * time.Minute
	hcpNotReadyRequeueInterval   = 5 * time.Second
	infraNotReadyRequeueInterval = 3 * time.Second

	cpoAzureCredentials = "CPOAzureCredentials"
	kmsAzureCredentials = "KMSAzureCredentials"

	azureKMSValidationTimeout = 30 * time.Second
	// azureKMSRouterLookupTimeout bounds the cached reads that resolve the
	// private router relay. These normally return from the informer cache
	// immediately; the timeout only caps the first-sync case.
	azureKMSRouterLookupTimeout = 10 * time.Second
)

type HostedControlPlaneReconciler struct {
	client.Client

	GVKAccessChecker component.GVKAccessChecker

	components []component.ControlPlaneComponent

	// ManagementClusterCapabilities can be asked for support of optional management cluster capabilities
	ManagementClusterCapabilities capabilities.CapabiltyChecker

	// SetDefaultSecurityContext is used to configure Security Context for containers
	SetDefaultSecurityContext bool
	// DefaultSecurityContextUID is the UID to use for the default security context
	DefaultSecurityContextUID int64

	// CertRotationScale determines how quickly we rotate certificates - should only be set faster in testing
	CertRotationScale time.Duration

	Log                                     logr.Logger
	ReleaseProvider                         releaseinfo.ProviderWithOpenShiftImageRegistryOverrides
	UserReleaseProvider                     releaseinfo.Provider
	createOrUpdate                          func(hcp *hyperv1.HostedControlPlane) upsert.CreateOrUpdateFN
	EnableCIDebugOutput                     bool
	OperateOnReleaseImage                   string
	DefaultIngressDomain                    string
	MetricsSet                              metrics.MetricsSet
	EnableGMPMonitoring                     bool
	KASHealthMetrics                        *kas.KASHealthMetrics
	SREConfigHash                           string
	ec2Client                               awsapi.EC2API
	awsSession                              *aws.Config
	reconcileInfrastructureStatus           func(ctx context.Context, hcp *hyperv1.HostedControlPlane) (infra.InfrastructureStatus, error)
	newKMSClient                            func(cfg aws.Config, optFns ...func(*kms.Options)) awsapi.KMSAPI
	newRoute53Client                        func(cfg aws.Config, optFns ...func(*route53.Options)) awsapi.ROUTE53API
	assumeRoleWithWebIdentity               func(ctx context.Context, cfg *aws.Config, roleSessionName, roleArn, token string) (*aws.Credentials, error)
	getGuestToken                           func(ctx context.Context, hcp *hyperv1.HostedControlPlane) (string, error)
	EnableCVOManagementClusterMetricsAccess bool
	ImageMetadataProvider                   imageregistry.ImageMetadataProvider
	cpoAzureCredentialsLoaded               sync.Map
	kmsAzureCredentialsLoaded               sync.Map
	newAzureKMSCredential                   func(context.Context, string, ...dataplane.Option) (azcore.TokenCredential, error)
	clock                                   clock.Clock
	lastDNSReconcile                        sync.Map
}

func (r *HostedControlPlaneReconciler) SetupWithManager(mgr ctrl.Manager, createOrUpdate upsert.CreateOrUpdateFN, hcp *hyperv1.HostedControlPlane) error {
	if r.clock == nil {
		r.clock = clock.RealClock{}
	}
	r.setup(createOrUpdate)
	b := ctrl.NewControllerManagedBy(mgr).
		For(&hyperv1.HostedControlPlane{}).
		WithOptions(controller.Options{
			RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](1*time.Second, 10*time.Second),
		})
	for _, handler := range r.eventHandlers(mgr.GetScheme(), mgr.GetRESTMapper()) {
		b.Watches(handler.obj, handler.handler, handler.opts...)
	}
	if _, err := b.Build(r); err != nil {
		return fmt.Errorf("failed setting up with a controller manager %w", err)
	}

	// Set based on SCC capability
	// When SCC is available (OpenShift), the container's security context and UID range is automatically set
	// When SCC is not available (Kubernetes), we want to explicitly set a default (non-root) security context
	r.SetDefaultSecurityContext = !r.ManagementClusterCapabilities.Has(capabilities.CapabilitySecurityContextConstraint)

	r.reconcileInfrastructureStatus = r.defaultReconcileInfrastructureStatus
	r.newKMSClient = func(cfg aws.Config, optFns ...func(*kms.Options)) awsapi.KMSAPI {
		return kms.NewFromConfig(cfg, optFns...)
	}
	r.newRoute53Client = defaultRoute53Client
	r.assumeRoleWithWebIdentity = supportawsutil.AssumeRoleWithWebIdentity
	r.getGuestToken = r.defaultGetGuestToken

	r.ec2Client, r.awsSession = GetEC2Client(context.Background())

	r.registerComponents(hcp)

	uidInput := os.Getenv(controlplaneoperator.DefaultSecurityContextUIDEnvVar)
	if uidInput == "" {
		r.Log.Info("DEFAULT_SECURITY_CONTEXT_UID is not set. This should never happen, unless you are running a HO which doesn't support this CPO")
		r.DefaultSecurityContextUID = component.DefaultSecurityContextUID
		return nil
	}

	uid, err := strconv.ParseInt(uidInput, 10, 64)
	if err != nil {
		return fmt.Errorf("failed to parse %q: %w", controlplaneoperator.DefaultSecurityContextUIDEnvVar, err)
	}
	r.DefaultSecurityContextUID = uid

	return nil
}

func (r *HostedControlPlaneReconciler) registerComponents(hcp *hyperv1.HostedControlPlane) {
	r.components = append(r.components,
		pkioperatorv2.NewComponent(r.CertRotationScale),
		fgv2.NewComponent(),
		etcdv2.NewComponent(),
	)

	// Register additional etcd shard components conditionally
	if hcp.Spec.Etcd.ManagementType == hyperv1.Managed && hcp.Spec.Etcd.Managed != nil {
		for _, shard := range hcp.Spec.Etcd.Managed.Shards {
			r.components = append(r.components, etcdv2.NewShardComponent(shard))
		}
	}

	r.components = append(r.components,
		kasv2.NewComponent(),
		kcmv2.NewComponent(),
		schedulerv2.NewComponent(),
		oapiv2.NewComponent(),
		oauthapiv2.NewComponent(),
		extoidcv2.NewComponent(),
		autoscalerv2.NewComponent(),
		cvov2.NewComponent(r.EnableCVOManagementClusterMetricsAccess),
		ocmv2.NewComponent(),
		oauthv2.NewComponent(),
		routecmv2.NewComponent(),
		clusterpolicyv2.NewComponent(),
		configoperatorv2.NewComponent(r.ReleaseProvider.GetRegistryOverrides(), r.ReleaseProvider.GetOpenShiftImageRegistryOverrides(), hcp.Spec.Capabilities),
		awsccmv2.NewComponent(),
		azureccmv2.NewComponent(),
		kubevirtccmv2.NewComponent(),
		openstackccmv2.NewComponent(),
		powervsccmv2.NewComponent(),
		gcpccmv2.NewComponent(),
		ccov2.NewComponent(),
		storagev2.NewComponent(),
		kubevirtcsiv2.NewComponent(),
		cnov2.NewComponent(),
		ntov2.NewComponent(),
		dnsoperatorv2.NewComponent(),
		machineapproverv2.NewComponent(),
		awsnodeterminationhandlerv2.NewComponent(),
		ingressoperatorv2.NewComponent(),
		snapshotcontrollerv2.NewComponent(),
		registryoperatorv2.NewComponent(),
		konnectivityv2.NewComponent(),
	)

	// The ignition serving components are reconciled by the CPO only in the legacy model. When the
	// IgnitionPayloadSystem feature set is active (propagated to the CPO via HYPERSHIFT_FEATURESET) the
	// HyperShift Operator owns the re-architected, same-named ignition components, so the CPO stands them
	// down — feature-set mutual exclusion, one owner at a time, never a cross-owner delete. They are
	// registered before the router so the router's HAProxy config includes ignition-server's route on the
	// first reconcile pass.
	if !featuregates.Gate().Enabled(featuregates.IgnitionPayloadSystem) {
		r.components = append(r.components,
			ignitionserverv2.NewComponent(r.ReleaseProvider, r.DefaultIngressDomain),
			ignitionproxyv2.NewComponent(r.DefaultIngressDomain),
		)
	}

	r.components = append(r.components,
		endpointresolverv2.NewComponent(),
		metricsproxyv2.NewComponent(r.DefaultIngressDomain),
		routerv2.NewComponent(),
		kubestorageversionmigratorv2.NewComponent(),
	)

	r.components = append(r.components,
		olmv2.NewComponents(r.ManagementClusterCapabilities.Has(capabilities.CapabilityImageStream))...,
	)
}

// defaultRoute53Client builds a Route53 client from the given AWS config.
func defaultRoute53Client(cfg aws.Config, optFns ...func(*route53.Options)) awsapi.ROUTE53API {
	return route53.NewFromConfig(cfg, optFns...)
}

func GetEC2Client(ctx context.Context) (awsapi.EC2API, *aws.Config) {
	// AWS_SHARED_CREDENTIALS_FILE and AWS_REGION envvar should be set in operator deployment
	// when reconciling an AWS hosted control plane
	if os.Getenv("AWS_SHARED_CREDENTIALS_FILE") != "" {
		// v2
		awsSession := awsutil.NewSession(ctx, "control-plane-operator", "", "", "", "")
		awsConfig := awsutil.NewConfig()
		ec2Client := ec2.NewFromConfig(*awsSession, func(o *ec2.Options) {
			o.Retryer = awsConfig()
		})
		return ec2Client, awsSession
	}
	return nil, nil
}

func isScrapeConfig(obj client.Object) bool {
	switch obj.(type) {
	case *prometheusoperatorv1.ServiceMonitor:
		return true
	case *prometheusoperatorv1.PodMonitor:
		return true
	}

	return false
}

func isClusterVersionAvailable(hcp *hyperv1.HostedControlPlane) bool {
	condition := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ClusterVersionAvailable))

	return condition != nil && condition.Status == metav1.ConditionTrue
}

func createOrUpdateWithDelayForScrapeConfigs(hcp *hyperv1.HostedControlPlane, upstreamCreateOrUpdate upsert.CreateOrUpdateFN) upsert.CreateOrUpdateFN {
	return func(ctx context.Context, c client.Client, obj client.Object, f controllerutil.MutateFn) (controllerutil.OperationResult, error) {
		// Skipping creation / update of scrape configs (servicemonitor and podmonitor resources) till condition ClusterVersionAvailable is met.
		// Meeting this condition is equivalent to reach 'Complete' progress on the corresponding hosted cluster
		if isScrapeConfig(obj) && !isClusterVersionAvailable(hcp) {
			log := ctrl.LoggerFrom(ctx)
			log.Info("Skipping creation/update of scrape config as "+string(hyperv1.ClusterVersionAvailable)+" condition is not yet met", "scrapeConfig", obj)

			return controllerutil.OperationResultNone, nil
		}

		return upstreamCreateOrUpdate(ctx, c, obj, f)
	}
}

func (r *HostedControlPlaneReconciler) setup(upstreamCreateOrUpdate upsert.CreateOrUpdateFN) {
	createOrUpdateFactory := createOrUpdateWithOwnerRefFactory(upstreamCreateOrUpdate)

	r.createOrUpdate = func(hcp *hyperv1.HostedControlPlane) upsert.CreateOrUpdateFN {
		return createOrUpdateWithDelayForScrapeConfigs(hcp, createOrUpdateFactory(hcp))
	}
}

type eventHandler struct {
	obj     client.Object
	handler handler.EventHandler
	opts    []builder.WatchesOption
}

// controlPlaneComponentStatusPredicate triggers HCP reconciliation only when a
// ControlPlaneComponent transitions its Available, RolloutComplete, or Version
// state. This eliminates multi-second stalls when the informer cache catches up
// after a dependency component becomes ready without causing self-reconcile
// hot loops on unchanged or message-only status updates.
func controlPlaneComponentStatusPredicate() predicate.Predicate {
	conditionStatus := func(cpc *hyperv1.ControlPlaneComponent, condType hyperv1.ConditionType) metav1.ConditionStatus {
		if c := meta.FindStatusCondition(cpc.Status.Conditions, string(condType)); c != nil {
			return c.Status
		}
		return ""
	}
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			cpc, ok := e.Object.(*hyperv1.ControlPlaneComponent)
			if !ok {
				return false
			}
			return cpc.Status.Version != "" ||
				conditionStatus(cpc, hyperv1.ControlPlaneComponentAvailable) == metav1.ConditionTrue ||
				conditionStatus(cpc, hyperv1.ControlPlaneComponentRolloutComplete) == metav1.ConditionTrue
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldCPC, okOld := e.ObjectOld.(*hyperv1.ControlPlaneComponent)
			newCPC, okNew := e.ObjectNew.(*hyperv1.ControlPlaneComponent)
			if !okOld || !okNew {
				return false
			}
			// Only trigger immediate HCP reconciliation on upward readiness transitions
			// or non-empty version updates. Downward transitions (e.g. True -> False
			// during transient faults or failure injection) are already reconciled via
			// Deployment/StatefulSet watches and periodic requeues without triggering
			// immediate extra CPOv2 reconcile passes.
			availableBecameTrue := conditionStatus(oldCPC, hyperv1.ControlPlaneComponentAvailable) != metav1.ConditionTrue &&
				conditionStatus(newCPC, hyperv1.ControlPlaneComponentAvailable) == metav1.ConditionTrue
			rolloutBecameTrue := conditionStatus(oldCPC, hyperv1.ControlPlaneComponentRolloutComplete) != metav1.ConditionTrue &&
				conditionStatus(newCPC, hyperv1.ControlPlaneComponentRolloutComplete) == metav1.ConditionTrue
			versionUpdated := newCPC.Status.Version != "" && oldCPC.Status.Version != newCPC.Status.Version
			return versionUpdated || availableBecameTrue || rolloutBecameTrue
		},
		DeleteFunc: func(event.DeleteEvent) bool {
			return true
		},
		GenericFunc: func(event.GenericEvent) bool {
			return false
		},
	}
}

func (r *HostedControlPlaneReconciler) eventHandlers(scheme *runtime.Scheme, restMapper meta.RESTMapper) []eventHandler {
	handlers := []eventHandler{
		{obj: &corev1.Event{}, handler: handler.EnqueueRequestsFromMapFunc(r.hostedControlPlaneInNamespace)},
		{obj: &corev1.ConfigMap{}, handler: handler.EnqueueRequestsFromMapFunc(r.hostedControlPlaneInNamespace)},
		{
			obj:     &hyperv1.ControlPlaneComponent{},
			handler: handler.EnqueueRequestsFromMapFunc(r.hostedControlPlaneInNamespace),
			opts:    []builder.WatchesOption{builder.WithPredicates(controlPlaneComponentStatusPredicate())},
		},
		{obj: &corev1.Service{}, handler: handler.EnqueueRequestForOwner(scheme, restMapper, &hyperv1.HostedControlPlane{})},
		{obj: &appsv1.Deployment{}, handler: handler.EnqueueRequestForOwner(scheme, restMapper, &hyperv1.HostedControlPlane{})},
		{obj: &appsv1.StatefulSet{}, handler: handler.EnqueueRequestForOwner(scheme, restMapper, &hyperv1.HostedControlPlane{})},
		{obj: &corev1.Secret{}, handler: handler.EnqueueRequestForOwner(scheme, restMapper, &hyperv1.HostedControlPlane{})},
		{obj: &corev1.ServiceAccount{}, handler: handler.EnqueueRequestForOwner(scheme, restMapper, &hyperv1.HostedControlPlane{})},
		{obj: &policyv1.PodDisruptionBudget{}, handler: handler.EnqueueRequestForOwner(scheme, restMapper, &hyperv1.HostedControlPlane{})},
		{obj: &prometheusoperatorv1.PodMonitor{}, handler: handler.EnqueueRequestForOwner(scheme, restMapper, &hyperv1.HostedControlPlane{})},
		{obj: &prometheusoperatorv1.ServiceMonitor{}, handler: handler.EnqueueRequestForOwner(scheme, restMapper, &hyperv1.HostedControlPlane{})},
		{obj: &prometheusoperatorv1.PrometheusRule{}, handler: handler.EnqueueRequestForOwner(scheme, restMapper, &hyperv1.HostedControlPlane{})},
		{obj: &rbacv1.Role{}, handler: handler.EnqueueRequestForOwner(scheme, restMapper, &hyperv1.HostedControlPlane{})},
		{obj: &rbacv1.RoleBinding{}, handler: handler.EnqueueRequestForOwner(scheme, restMapper, &hyperv1.HostedControlPlane{})},
		{obj: &batchv1.CronJob{}, handler: handler.EnqueueRequestForOwner(scheme, restMapper, &hyperv1.HostedControlPlane{})},
		{obj: &batchv1.Job{}, handler: handler.EnqueueRequestForOwner(scheme, restMapper, &hyperv1.HostedControlPlane{})},
	}
	if r.ManagementClusterCapabilities.Has(capabilities.CapabilityRoute) {
		handlers = append(handlers, eventHandler{obj: &routev1.Route{}, handler: handler.EnqueueRequestForOwner(scheme, restMapper, &hyperv1.HostedControlPlane{})})
	}

	return handlers
}

func (r *HostedControlPlaneReconciler) reconcileDeletion(ctx context.Context, hostedControlPlane *hyperv1.HostedControlPlane) (ctrl.Result, error) {
	condition := metav1.Condition{
		Type: string(hyperv1.AWSDefaultSecurityGroupDeleted),
	}
	if shouldCleanupCloudResources(r.Log, hostedControlPlane) {
		if code, destroyErr := r.destroyAWSDefaultSecurityGroup(ctx, hostedControlPlane); destroyErr != nil {
			condition.Message = "failed to delete AWS default security group"
			if code == supportawsutil.DependencyViolation {
				condition.Message = destroyErr.Error()
			}
			condition.Reason = hyperv1.AWSErrorReason
			condition.Status = metav1.ConditionFalse
			if err := statuspatching.PatchStatusCondition(ctx, r.Client, hostedControlPlane, &hostedControlPlane.Status.Conditions, condition); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to update status on hcp for security group deletion: %w. Condition error message: %v", err, condition.Message)
			}

			switch code {
			case supportawsutil.UnauthorizedOperation:
				r.Log.Error(destroyErr, "Skipping AWS default security group deletion because of unauthorized operation.")
			case supportawsutil.InvalidIdentityToken:
				r.Log.Error(destroyErr, "Skipping AWS default security group deletion because of invalid identity token (OIDC provider may be missing).")
			case supportawsutil.DependencyViolation:
				r.Log.Error(destroyErr, "Skipping AWS default security group deletion because of dependency violation.")
			default:
				return ctrl.Result{}, fmt.Errorf("failed to delete AWS default security group: %w", destroyErr)
			}
		} else {
			condition.Message = hyperv1.AllIsWellMessage
			condition.Reason = hyperv1.AsExpectedReason
			condition.Status = metav1.ConditionTrue
			if err := statuspatching.PatchStatusCondition(ctx, r.Client, hostedControlPlane, &hostedControlPlane.Status.Conditions, condition); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to update status on hcp for security group deletion: %w. Condition message: %v", err, condition.Message)
			}
		}

		done, err := r.removeCloudResources(ctx, hostedControlPlane)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to ensure cloud resources are removed: %w", err)
		}
		if !done {
			return ctrl.Result{RequeueAfter: time.Minute}, nil
		}

		if err := r.destroyAWSManagedIngressDNSZones(ctx, hostedControlPlane); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to cleanup ingress DNS zones: %w", err)
		}

		// Guest cloud-resource cleanup has reached its terminal outcome. Tear down
		// the managed GCP worker firewall rule before removing the finalizer, so it
		// is gone before the CLI deletes the VPC network. Recoverable failures
		// (including WIF not yet available) retain the finalizer and retry; an
		// ownership conflict is a terminal skip so finalization is not blocked.
		if err := r.destroyGCPWorkerFirewallRules(ctx, hostedControlPlane); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to delete GCP worker firewall rules: %w", err)
		}
	}

	if hostedControlPlane.Spec.Platform.Type == hyperv1.AWSPlatform {
		done, err := r.deleteAWSEndpointServices(ctx, hostedControlPlane)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to delete AWSEndpointServices: %w", err)
		}
		if !done {
			return ctrl.Result{RequeueAfter: awsEndpointServiceDeletionRequeueInterval}, nil
		}
	}

	if controllerutil.ContainsFinalizer(hostedControlPlane, finalizer) {
		originalHCP := hostedControlPlane.DeepCopy()
		controllerutil.RemoveFinalizer(hostedControlPlane, finalizer)
		if err := r.Patch(ctx, hostedControlPlane, client.MergeFromWithOptions(originalHCP, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to remove finalizer from cluster: %w", err)
		}
	}
	return ctrl.Result{}, nil
}

func (r *HostedControlPlaneReconciler) reconcileEtcdStatus(ctx context.Context, hostedControlPlane *hyperv1.HostedControlPlane) error {
	newCondition := metav1.Condition{
		Type:   string(hyperv1.EtcdAvailable),
		Status: metav1.ConditionUnknown,
		Reason: hyperv1.StatusUnknownReason,
	}
	switch hostedControlPlane.Spec.Etcd.ManagementType {
	case hyperv1.Managed:
		r.Log.Info("Reconciling etcd cluster status for managed strategy")
		sts := cpomanifests.EtcdStatefulSet(hostedControlPlane.Namespace)
		if err := r.Get(ctx, client.ObjectKeyFromObject(sts), sts); err != nil {
			if apierrors.IsNotFound(err) {
				newCondition = metav1.Condition{
					Type:   string(hyperv1.EtcdAvailable),
					Status: metav1.ConditionFalse,
					Reason: hyperv1.EtcdStatefulSetNotFoundReason,
				}
			} else {
				return fmt.Errorf("failed to fetch etcd statefulset %s/%s: %w", sts.Namespace, sts.Name, err)
			}
		} else {
			conditionPtr, err := r.etcdStatefulSetCondition(ctx, sts)
			if err != nil {
				return fmt.Errorf("failed to get etcd statefulset status: %w", err)
			}
			newCondition = *conditionPtr
		}
	case hyperv1.Unmanaged:
		r.Log.Info("Assuming Etcd cluster is running in unmanaged etcd strategy")
		newCondition = metav1.Condition{
			Type:    string(hyperv1.EtcdAvailable),
			Status:  metav1.ConditionTrue,
			Reason:  "EtcdRunning",
			Message: "Etcd cluster is assumed to be running in unmanaged state",
		}
	}
	newCondition.ObservedGeneration = hostedControlPlane.Generation
	meta.SetStatusCondition(&hostedControlPlane.Status.Conditions, newCondition)

	if hostedControlPlane.Spec.Etcd.ManagementType == hyperv1.Managed &&
		hostedControlPlane.Spec.Etcd.Managed != nil && len(hostedControlPlane.Spec.Etcd.Managed.Storage.RestoreSnapshotURL) > 0 {
		restoreCondition := meta.FindStatusCondition(hostedControlPlane.Status.Conditions, string(hyperv1.EtcdSnapshotRestored))
		if restoreCondition == nil {
			r.Log.Info("Reconciling etcd cluster restore status")
			sts := cpomanifests.EtcdStatefulSet(hostedControlPlane.Namespace)
			if err := r.Get(ctx, client.ObjectKeyFromObject(sts), sts); err == nil {
				rc := metav1.Condition{}
				conditionPtr := r.etcdRestoredCondition(ctx, sts)
				if conditionPtr != nil {
					rc = *conditionPtr
					rc.ObservedGeneration = hostedControlPlane.Generation
					meta.SetStatusCondition(&hostedControlPlane.Status.Conditions, rc)
				}
			}
		}
	}

	return nil
}

func (r *HostedControlPlaneReconciler) reconcileKASStatus(ctx context.Context, hostedControlPlane *hyperv1.HostedControlPlane) error {
	newCondition := metav1.Condition{
		Type:   string(hyperv1.KubeAPIServerAvailable),
		Status: metav1.ConditionUnknown,
		Reason: hyperv1.StatusUnknownReason,
	}
	deployment := manifests.KASDeployment(hostedControlPlane.Namespace)
	if err := r.Get(ctx, client.ObjectKeyFromObject(deployment), deployment); err != nil {
		if apierrors.IsNotFound(err) {
			newCondition = metav1.Condition{
				Type:    string(hyperv1.KubeAPIServerAvailable),
				Status:  metav1.ConditionFalse,
				Reason:  hyperv1.NotFoundReason,
				Message: "Kube APIServer deployment not found",
			}
		} else {
			return fmt.Errorf("failed to fetch Kube APIServer deployment %s/%s: %w", deployment.Namespace, deployment.Name, err)
		}
	} else {
		// Assume the deployment is unavailable until proven otherwise.
		newCondition = metav1.Condition{
			Type:   string(hyperv1.KubeAPIServerAvailable),
			Status: metav1.ConditionFalse,
			Reason: hyperv1.StatusUnknownReason,
		}
		for _, cond := range deployment.Status.Conditions {
			if cond.Type == appsv1.DeploymentAvailable {
				if cond.Status == corev1.ConditionTrue {
					newCondition = metav1.Condition{
						Type:    string(hyperv1.KubeAPIServerAvailable),
						Status:  metav1.ConditionTrue,
						Reason:  hyperv1.AsExpectedReason,
						Message: "Kube APIServer deployment is available",
					}
				} else {
					newCondition = metav1.Condition{
						Type:    string(hyperv1.KubeAPIServerAvailable),
						Status:  metav1.ConditionFalse,
						Reason:  hyperv1.WaitingForAvailableReason,
						Message: "Waiting for Kube APIServer deployment to become available",
					}
				}
				break
			}
		}
	}
	newCondition.ObservedGeneration = hostedControlPlane.Generation
	meta.SetStatusCondition(&hostedControlPlane.Status.Conditions, newCondition)
	return nil
}

// Deprecation messages surfaced on the HostedClusterConfigurationDeprecated condition by
// reconcileDeprecatedConfigurationStatus. They are declared here, where they are produced, so
// that the controller and its tests (including the HostedCluster controller test that exercises
// how these messages are folded into the HostedCluster condition) share a single source of truth
// for the text. The *Fmt constants take a single %q argument identifying the deprecated element.
const (
	deprecatedVerbosityAnnotationMessageFmt = "The deprecated %q annotation is set; migrate to spec.operatorConfiguration.kubeAPIServer.logLevel and remove the annotation"
	// DeprecatedServiceEntryMessageFmt is exported so the HostedCluster controller test can
	// reconstruct the exact message without duplicating the text.
	DeprecatedServiceEntryMessageFmt = "The deprecated spec.services entry %q is present; remove this entry because the service is no longer used"
	// DeprecatedMultiArchMessage and the Deprecated*BackupKeyMessage constants are exported for
	// the same reason.
	DeprecatedMultiArchMessage         = "The deprecated spec.platform.aws.multiArch field is set to true; remove it because it is no longer used"
	DeprecatedAESCBCBackupKeyMessage   = "The deprecated spec.secretEncryption.aescbc.backupKey field is present; it may still be required to decrypt existing secrets until re-encryption completes, so remove it only after the EtcdDataEncryptionUpToDate condition is True"
	DeprecatedAWSKMSBackupKeyMessage   = "The deprecated spec.secretEncryption.kms.aws.backupKey field is present; it may still be required to decrypt existing secrets until re-encryption completes, so remove it only after the EtcdDataEncryptionUpToDate condition is True"
	DeprecatedAzureKMSBackupKeyMessage = "The deprecated spec.secretEncryption.kms.azure.backupKey field is present; it may still be required to decrypt existing secrets until re-encryption completes, so remove it only after the EtcdDataEncryptionUpToDate condition is True"
)

// reconcileDeprecatedConfigurationStatus surfaces a generic warning condition whenever a
// deprecated mechanism is used to configure the hosted control plane. Each deprecation
// check appends a message to the collected list; if any fire, the condition is set to True
// with the messages joined together, otherwise it is set to False. This makes it easy to
// add new deprecation checks over time. Today the mechanisms are the
// hypershift.openshift.io/kube-apiserver-verbosity-level annotation, the legacy OVNSbDb
// and OIDC service entries, spec.platform.aws.multiArch, and
// spec.secretEncryption.aescbc.backupKey, spec.secretEncryption.kms.aws.backupKey, and
// spec.secretEncryption.kms.azure.backupKey. The annotation fires whenever it is present, even
// if spec.operatorConfiguration.kubeAPIServer.logLevel is also set and taking precedence; the
// service entries fire whenever they are present because those services are no longer used,
// multiArch fires when true because it is no longer used, and backupKey fields fire whenever
// they are present. A backupKey may still be required to decrypt existing secrets until
// re-encryption with the active key completes, which is signaled by the EtcdDataEncryptionUpToDate
// condition becoming True, so the messages advise removal only after that point.
// The condition is message-only: it does not affect configuration resolution, config hashes,
// or rollouts.
func (r *HostedControlPlaneReconciler) reconcileDeprecatedConfigurationStatus(hostedControlPlane *hyperv1.HostedControlPlane) {
	var deprecationMessages []string

	if _, hasVerbosityAnnotation := hostedControlPlane.Annotations[hyperv1.KubeAPIServerVerbosityLevelAnnotation]; hasVerbosityAnnotation {
		deprecationMessages = append(deprecationMessages, fmt.Sprintf(deprecatedVerbosityAnnotationMessageFmt, hyperv1.KubeAPIServerVerbosityLevelAnnotation))
	}
	for _, service := range hostedControlPlane.Spec.Services {
		if service.Service == hyperv1.OVNSbDb || service.Service == hyperv1.OIDC {
			deprecationMessages = append(deprecationMessages, fmt.Sprintf(DeprecatedServiceEntryMessageFmt, service.Service))
		}
	}
	if hostedControlPlane.Spec.Platform.AWS != nil && hostedControlPlane.Spec.Platform.AWS.MultiArch {
		deprecationMessages = append(deprecationMessages, DeprecatedMultiArchMessage)
	}
	if hostedControlPlane.Spec.SecretEncryption != nil &&
		hostedControlPlane.Spec.SecretEncryption.AESCBC != nil &&
		hostedControlPlane.Spec.SecretEncryption.AESCBC.BackupKey != nil { //nolint:staticcheck
		deprecationMessages = append(deprecationMessages, DeprecatedAESCBCBackupKeyMessage)
	}
	if hostedControlPlane.Spec.SecretEncryption != nil &&
		hostedControlPlane.Spec.SecretEncryption.KMS != nil &&
		hostedControlPlane.Spec.SecretEncryption.KMS.AWS != nil &&
		hostedControlPlane.Spec.SecretEncryption.KMS.AWS.BackupKey != nil { //nolint:staticcheck
		deprecationMessages = append(deprecationMessages, DeprecatedAWSKMSBackupKeyMessage)
	}
	if hostedControlPlane.Spec.SecretEncryption != nil &&
		hostedControlPlane.Spec.SecretEncryption.KMS != nil &&
		hostedControlPlane.Spec.SecretEncryption.KMS.Azure != nil &&
		hostedControlPlane.Spec.SecretEncryption.KMS.Azure.BackupKey != nil { //nolint:staticcheck
		deprecationMessages = append(deprecationMessages, DeprecatedAzureKMSBackupKeyMessage)
	}

	newCondition := metav1.Condition{
		Type:    string(hyperv1.HostedClusterConfigurationDeprecated),
		Status:  metav1.ConditionFalse,
		Reason:  hyperv1.AsExpectedReason,
		Message: "No deprecated configuration is in use",
	}
	if len(deprecationMessages) > 0 {
		newCondition.Status = metav1.ConditionTrue
		newCondition.Reason = hyperv1.DeprecatedConfigurationInUseReason
		newCondition.Message = strings.Join(deprecationMessages, "; ")
	}

	newCondition.ObservedGeneration = hostedControlPlane.Generation
	meta.SetStatusCondition(&hostedControlPlane.Status.Conditions, newCondition)
}

func (r *HostedControlPlaneReconciler) reconcileDegradedStatus(ctx context.Context, hostedControlPlane *hyperv1.HostedControlPlane) error {
	condition := metav1.Condition{
		Type:               string(hyperv1.HostedControlPlaneDegraded),
		Status:             metav1.ConditionFalse,
		Reason:             hyperv1.AsExpectedReason,
		ObservedGeneration: hostedControlPlane.Generation,
	}
	cpoManagedDeploymentList := &appsv1.DeploymentList{}
	if err := r.List(ctx, cpoManagedDeploymentList, client.MatchingLabels{
		component.ManagedByLabel: "control-plane-operator",
	}, client.InNamespace(hostedControlPlane.Namespace)); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to list managed deployments in namespace %s: %w", hostedControlPlane.Namespace, err)
		}
	}
	var errs []error
	sort.SliceStable(cpoManagedDeploymentList.Items, func(i, j int) bool {
		return cpoManagedDeploymentList.Items[i].Name < cpoManagedDeploymentList.Items[j].Name
	})
	for _, deployment := range cpoManagedDeploymentList.Items {
		if deployment.Status.UnavailableReplicas > 0 {
			errs = append(errs, fmt.Errorf("%s deployment has %d unavailable replicas", deployment.Name, deployment.Status.UnavailableReplicas))
		}
	}
	err := utilerrors.NewAggregate(errs)
	if err != nil {
		condition.Status = metav1.ConditionTrue
		condition.Reason = "UnavailableReplicas"
		condition.Message = err.Error()
	}
	meta.SetStatusCondition(&hostedControlPlane.Status.Conditions, condition)
	return nil
}

func (r *HostedControlPlaneReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	r.Log = ctrl.LoggerFrom(ctx)
	r.Log.Info("Reconciling")

	hostedControlPlane := &hyperv1.HostedControlPlane{}
	err := r.Client.Get(ctx, req.NamespacedName, hostedControlPlane)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	originalHostedControlPlane := hostedControlPlane.DeepCopy()

	if !hostedControlPlane.DeletionTimestamp.IsZero() {
		return r.reconcileDeletion(ctx, hostedControlPlane)
	}

	if !controllerutil.ContainsFinalizer(hostedControlPlane, finalizer) {
		originalHCP := hostedControlPlane.DeepCopy()
		controllerutil.AddFinalizer(hostedControlPlane, finalizer)
		if err := r.Patch(ctx, hostedControlPlane, client.MergeFromWithOptions(originalHCP, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to add finalizer to hostedControlPlane: %w", err)
		}
	}

	if r.OperateOnReleaseImage != "" && r.OperateOnReleaseImage != imageregistry.HCPControlPlaneReleaseImage(hostedControlPlane) {
		r.Log.Info("releaseImage is " + imageregistry.HCPControlPlaneReleaseImage(hostedControlPlane) + ", but this operator is configured for " + r.OperateOnReleaseImage + ", skipping reconciliation")
		return ctrl.Result{}, nil
	}

	{
		condition := metav1.Condition{
			Type:               string(hyperv1.ValidHostedControlPlaneConfiguration),
			ObservedGeneration: hostedControlPlane.Generation,
		}
		if err := r.validateConfigAndClusterCapabilities(ctx, hostedControlPlane); err != nil {
			condition.Status = metav1.ConditionFalse
			condition.Message = err.Error()
			condition.Reason = hyperv1.InsufficientClusterCapabilitiesReason
		} else {
			condition.Status = metav1.ConditionTrue
			condition.Message = "Configuration passes validation"
			condition.Reason = hyperv1.AsExpectedReason
		}
		meta.SetStatusCondition(&hostedControlPlane.Status.Conditions, condition)
	}

	if err := r.reconcileEtcdStatus(ctx, hostedControlPlane); err != nil {
		return ctrl.Result{}, err
	}

	switch hostedControlPlane.Spec.Platform.Type {
	case hyperv1.AWSPlatform:
		r.validateAWSKMSConfig(ctx, hostedControlPlane)
		if err := r.reconcileAWSManagedIngressDNSZones(ctx, hostedControlPlane); err != nil {
			r.Log.Error(err, "failed to reconcile ingress DNS zones")
		}
	case hyperv1.AzurePlatform:
		r.validateAzureKMSConfig(ctx, hostedControlPlane)
	}

	if err := r.reconcileKASStatus(ctx, hostedControlPlane); err != nil {
		return ctrl.Result{}, err
	}

	r.reconcileDeprecatedConfigurationStatus(hostedControlPlane)

	if err := r.reconcileDegradedStatus(ctx, hostedControlPlane); err != nil {
		return ctrl.Result{}, err
	}

	r.reconcileInfrastructureStatusCondition(ctx, hostedControlPlane)
	r.reconcileExternalDNSStatusCondition(ctx, hostedControlPlane)
	r.reconcileAvailabilityAndReadyStatus(ctx, hostedControlPlane)

	// Admin Kubeconfig
	kubeconfig := manifests.KASAdminKubeconfigSecret(hostedControlPlane.Namespace, hostedControlPlane.Spec.KubeConfig)
	if err := r.Get(ctx, client.ObjectKeyFromObject(kubeconfig), kubeconfig); err != nil {
		if !apierrors.IsNotFound(err) {
			return reconcile.Result{}, err
		}
	} else {
		hostedControlPlane.Status.KubeConfig = &hyperv1.KubeconfigSecretRef{
			Name: kubeconfig.Name,
			Key:  DefaultAdminKubeconfigKey,
		}

		if hostedControlPlane.Spec.KubeConfig != nil {
			hostedControlPlane.Status.KubeConfig.Key = hostedControlPlane.Spec.KubeConfig.Key
		}
	}

	if err := setKASCustomKubeconfigStatus(ctx, hostedControlPlane, r.Client); err != nil {
		return reconcile.Result{}, err
	}

	if err := r.reconcileKubeadminPasswordStatus(ctx, hostedControlPlane); err != nil {
		return reconcile.Result{}, err
	}

	// Reconcile valid release info status
	releaseImage, err := r.LookupReleaseImage(ctx, hostedControlPlane)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to look up release image metadata: %w", err)
	}

	// This runs after LookupReleaseImage so we can use the version and resolved
	// digest from the release image metadata.
	if err := r.reconcileControlPlaneVersionStatus(ctx, hostedControlPlane, originalHostedControlPlane, releaseImage); err != nil {
		return reconcile.Result{}, err
	}

	hostedControlPlane.Status.Initialized = true

	// Set status.initialization.controlPlaneInitialized for CAPI 1.11 v1beta2 contract.
	// CAPI reads this field from the ControlPlane provider object to determine if the
	// control plane is initialized (ControlPlaneInitialized condition on the CAPI Cluster).
	hostedControlPlane.Status.Initialization.ControlPlaneInitialized = ptr.To(true)

	meta.SetStatusCondition(&hostedControlPlane.Status.Conditions, reconcilerpolicy.GenerateReconciliationActiveCondition(hostedControlPlane.Spec.PausedUntil, hostedControlPlane.Generation))
	// Always update status based on the current state of the world.
	if err := r.Client.Status().Patch(ctx, hostedControlPlane, client.MergeFromWithOptions(originalHostedControlPlane, client.MergeFromWithOptimisticLock{})); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to update status: %w", err)
	}
	if isPaused, duration := reconcilerpolicy.IsReconciliationPaused(r.Log, hostedControlPlane.Spec.PausedUntil); isPaused {
		r.Log.Info("Reconciliation paused", "pausedUntil", *hostedControlPlane.Spec.PausedUntil)
		return ctrl.Result{
			RequeueAfter: duration,
		}, nil
	}

	// Block here if the cluster configuration does not pass validation
	{
		validConfig := meta.FindStatusCondition(hostedControlPlane.Status.Conditions, string(hyperv1.ValidHostedControlPlaneConfiguration))
		if validConfig != nil && validConfig.Status == metav1.ConditionFalse {
			r.Log.Info("Configuration is invalid, reconciliation is blocked")
			return reconcile.Result{}, nil
		}
	}

	// Perform the hosted control plane reconciliation
	result, err := r.update(ctx, hostedControlPlane, releaseImage)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to update control plane: %w", err)
	}

	r.Log.Info("Successfully reconciled")

	if !result.IsZero() {
		return result, nil
	}

	if !hostedControlPlane.Status.Ready {
		return ctrl.Result{RequeueAfter: hcpNotReadyRequeueInterval}, nil
	}

	return ctrl.Result{RequeueAfter: hcpReadyRequeueInterval}, nil
}

func (r *HostedControlPlaneReconciler) reconcileInfrastructureStatusCondition(ctx context.Context, hostedControlPlane *hyperv1.HostedControlPlane) {
	r.Log.Info("Reconciling infrastructure status")
	newCondition := metav1.Condition{
		Type:   string(hyperv1.InfrastructureReady),
		Status: metav1.ConditionUnknown,
		Reason: hyperv1.StatusUnknownReason,
	}
	infraStatus, err := r.reconcileInfrastructureStatus(ctx, hostedControlPlane)
	if err != nil {
		newCondition = metav1.Condition{
			Type:    string(hyperv1.InfrastructureReady),
			Status:  metav1.ConditionUnknown,
			Reason:  hyperv1.InfraStatusFailureReason,
			Message: err.Error(),
		}
		r.Log.Error(err, "failed to determine infrastructure status")
	} else if infraStatus.IsReady() {
		hostedControlPlane.Status.ControlPlaneEndpoint = hyperv1.APIEndpoint{
			Host: infraStatus.APIHost,
			Port: infraStatus.APIPort,
		}
		newCondition = metav1.Condition{
			Type:    string(hyperv1.InfrastructureReady),
			Status:  metav1.ConditionTrue,
			Message: hyperv1.AllIsWellMessage,
			Reason:  hyperv1.AsExpectedReason,
		}
		if reconcilerpolicy.HCPOAuthEnabled(hostedControlPlane) {
			// JoinHostPort brackets IPv6 literals so url.Parse accepts the callback template.
			hostedControlPlane.Status.OAuthCallbackURLTemplate = fmt.Sprintf("https://%s/oauth2callback/[identity-provider-name]",
				net.JoinHostPort(infraStatus.OAuthHost, strconv.Itoa(int(infraStatus.OAuthPort))))
		}
	} else {
		message := "Cluster infrastructure is still provisioning"
		if len(infraStatus.Message) > 0 {
			message = infraStatus.Message
		}
		reason := hyperv1.WaitingOnInfrastructureReadyReason
		if infraStatus.RouteNotAdmitted {
			reason = hyperv1.RouteNotAdmittedReason
			if infraStatus.RouteNotAdmittedMsg != "" {
				if len(message) > 0 {
					message = message + "; " + infraStatus.RouteNotAdmittedMsg
				} else {
					message = infraStatus.RouteNotAdmittedMsg
				}
			}
		}
		newCondition = metav1.Condition{
			Type:    string(hyperv1.InfrastructureReady),
			Status:  metav1.ConditionFalse,
			Reason:  reason,
			Message: message,
		}
		r.Log.Info("Infrastructure is not yet ready")
	}
	newCondition.ObservedGeneration = hostedControlPlane.Generation
	meta.SetStatusCondition(&hostedControlPlane.Status.Conditions, newCondition)
}

func (r *HostedControlPlaneReconciler) reconcileExternalDNSStatusCondition(ctx context.Context, hostedControlPlane *hyperv1.HostedControlPlane) {
	newCondition := metav1.Condition{
		Type:   string(hyperv1.ExternalDNSReachable),
		Status: metav1.ConditionUnknown,
		Reason: hyperv1.StatusUnknownReason,
	}

	kasExternalHostname := netutil.ServiceExternalDNSHostname(hostedControlPlane, hyperv1.APIServer)
	if kasExternalHostname != "" {
		if err := netutil.ResolveDNSHostname(ctx, kasExternalHostname); err != nil {
			newCondition = metav1.Condition{
				Type:    string(hyperv1.ExternalDNSReachable),
				Status:  metav1.ConditionFalse,
				Reason:  hyperv1.ExternalDNSHostNotReachableReason,
				Message: err.Error(),
			}
		} else {
			newCondition = metav1.Condition{
				Type:    string(hyperv1.ExternalDNSReachable),
				Status:  metav1.ConditionTrue,
				Message: hyperv1.AllIsWellMessage,
				Reason:  hyperv1.AsExpectedReason,
			}
		}
	} else {
		newCondition.Message = "External DNS is not configured"
	}

	newCondition.ObservedGeneration = hostedControlPlane.Generation
	meta.SetStatusCondition(&hostedControlPlane.Status.Conditions, newCondition)
}

func (r *HostedControlPlaneReconciler) reconcileAvailabilityAndReadyStatus(ctx context.Context, hostedControlPlane *hyperv1.HostedControlPlane) {
	healthCheckErr := r.healthCheckKASLoadBalancers(ctx, hostedControlPlane)

	var componentsNotAvailableMsg string
	var componentsErr error
	availableCondition := meta.FindStatusCondition(hostedControlPlane.Status.Conditions, string(hyperv1.HostedControlPlaneAvailable))
	alreadyAvailable := availableCondition != nil && availableCondition.Status == metav1.ConditionTrue
	if !alreadyAvailable || healthCheckErr != nil {
		componentsNotAvailableMsg, componentsErr = r.controlPlaneComponentsAvailable(ctx, hostedControlPlane)
	}

	ready, condition := reconcileAvailabilityStatus(
		hostedControlPlane.Status.Conditions,
		hostedControlPlane.Status.KubeConfig != nil,
		healthCheckErr,
		componentsNotAvailableMsg,
		componentsErr,
		hostedControlPlane.Generation,
	)
	hostedControlPlane.Status.Ready = ready
	meta.SetStatusCondition(&hostedControlPlane.Status.Conditions, condition)
}

func (r *HostedControlPlaneReconciler) reconcileKubeadminPasswordStatus(ctx context.Context, hostedControlPlane *hyperv1.HostedControlPlane) error {
	explicitOauthConfig := hostedControlPlane.Spec.Configuration != nil && hostedControlPlane.Spec.Configuration.OAuth != nil
	if explicitOauthConfig {
		hostedControlPlane.Status.KubeadminPassword = nil
		return nil
	}
	kubeadminPassword := common.KubeadminPasswordSecret(hostedControlPlane.Namespace)
	if err := r.Get(ctx, client.ObjectKeyFromObject(kubeadminPassword), kubeadminPassword); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get kubeadmin password: %w", err)
		}
		hostedControlPlane.Status.KubeadminPassword = nil
	} else {
		hostedControlPlane.Status.KubeadminPassword = &corev1.LocalObjectReference{
			Name: kubeadminPassword.Name,
		}
	}
	return nil
}

func (r *HostedControlPlaneReconciler) reconcileControlPlaneVersionStatus(ctx context.Context, hostedControlPlane *hyperv1.HostedControlPlane, originalHostedControlPlane *hyperv1.HostedControlPlane, releaseImage *releaseinfo.ReleaseImage) error {
	clk := r.clock
	if clk == nil {
		clk = clock.RealClock{}
	}
	pullSecret := common.PullSecret(hostedControlPlane.Namespace)
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(pullSecret), pullSecret); err != nil {
		return fmt.Errorf("failed to get pull secret for version reconciliation: %w", err)
	}
	pullSecretBytes, err := pullsecret.ForHostedControlPlane(ctx, r.Client, hostedControlPlane, pullSecret.Data[corev1.DockerConfigJsonKey])
	if err != nil {
		return fmt.Errorf("failed to resolve control plane release pull secret: %w", err)
	}
	// Resolve the release image to its digest so controlPlaneVersion records
	// the immutable image reference, consistent with how CVO records images.
	_, resolvedRef, err := r.ImageMetadataProvider.GetDigest(ctx, imageregistry.HCPControlPlaneReleaseImage(hostedControlPlane), pullSecretBytes)
	if err != nil {
		return fmt.Errorf("failed to resolve control plane release image digest: %w", err)
	}
	resolvedImage := resolvedRef.String()

	componentsList := &hyperv1.ControlPlaneComponentList{}
	if listErr := r.Client.List(ctx, componentsList, client.InNamespace(hostedControlPlane.Namespace)); listErr != nil {
		// On list failure, ensure a Partial entry exists so consumers
		// know an upgrade was attempted. Preserve observedGeneration.
		// Persist the Partial entry before returning the error.
		hostedControlPlane.Status.ControlPlaneVersion = ensureControlPlaneVersionPartial(hostedControlPlane, clk, releaseImage.Version(), resolvedImage)
		if patchErr := r.Client.Status().Patch(ctx, hostedControlPlane, client.MergeFromWithOptions(originalHostedControlPlane, client.MergeFromWithOptimisticLock{})); patchErr != nil {
			return fmt.Errorf("failed to patch status after component list failure: %w (list error: %w)", patchErr, listErr)
		}
		return fmt.Errorf("failed to list control plane components for version reconciliation: %w", listErr)
	}
	hostedControlPlane.Status.ControlPlaneVersion = reconcileControlPlaneVersion(hostedControlPlane, componentsList.Items, clk, releaseImage.Version(), resolvedImage)
	return nil
}

// reconcileAvailabilityStatus determines the HostedControlPlane availability condition
// and Ready flag based on the current state of all prerequisite conditions.
// It evaluates conditions in priority order: infrastructure, kubeconfig, etcd, KAS,
// health check, and control plane components.
func reconcileAvailabilityStatus(
	conditions []metav1.Condition,
	kubeConfigAvailable bool,
	healthCheckErr error,
	componentsNotAvailableMsg string,
	componentsErr error,
	generation int64,
) (bool, metav1.Condition) {
	infrastructureCondition := meta.FindStatusCondition(conditions, string(hyperv1.InfrastructureReady))
	etcdCondition := meta.FindStatusCondition(conditions, string(hyperv1.EtcdAvailable))
	kubeAPIServerCondition := meta.FindStatusCondition(conditions, string(hyperv1.KubeAPIServerAvailable))

	status := metav1.ConditionFalse
	var reason, message string
	switch {
	case infrastructureCondition == nil && etcdCondition == nil && kubeAPIServerCondition == nil:
		reason = hyperv1.StatusUnknownReason
		message = ""
	case infrastructureCondition != nil && infrastructureCondition.Status == metav1.ConditionFalse:
		reason = infrastructureCondition.Reason
		message = infrastructureCondition.Message
	case !kubeConfigAvailable:
		reason = hyperv1.KubeconfigWaitingForCreateReason
		message = "Waiting for hosted control plane kubeconfig to be created"
	case etcdCondition != nil && etcdCondition.Status == metav1.ConditionFalse:
		reason = etcdCondition.Reason
		message = etcdCondition.Message
	case kubeAPIServerCondition != nil && kubeAPIServerCondition.Status == metav1.ConditionFalse:
		reason = kubeAPIServerCondition.Reason
		message = kubeAPIServerCondition.Message
	case healthCheckErr != nil:
		reason = hyperv1.KASLoadBalancerNotReachableReason
		message = healthCheckErr.Error()
		if componentsNotAvailableMsg != "" {
			message += "; " + componentsNotAvailableMsg
		}
	case componentsErr != nil:
		reason = hyperv1.ControlPlaneComponentsNotAvailable
		message = fmt.Sprintf("Failed to check control plane component availability: %v", componentsErr)
	case componentsNotAvailableMsg != "":
		reason = hyperv1.ControlPlaneComponentsNotAvailable
		message = componentsNotAvailableMsg
	default:
		reason = hyperv1.AsExpectedReason
		message = ""
		status = metav1.ConditionTrue
	}

	return status == metav1.ConditionTrue, metav1.Condition{
		Type:               string(hyperv1.HostedControlPlaneAvailable),
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: generation,
	}
}

// healthCheckKASLoadBalancers performs a health check on the KubeAPI server /healthz endpoint using the public and private load balancers hostnames directly
// This will detect if load balancers are down or deleted out of band
func (r *HostedControlPlaneReconciler) healthCheckKASLoadBalancers(ctx context.Context, hcp *hyperv1.HostedControlPlane) error {
	serviceStrategy := netutil.ServicePublishingStrategyByTypeForHCP(hcp, hyperv1.APIServer)
	if serviceStrategy == nil {
		return fmt.Errorf("APIServer service strategy not specified")
	}

	switch {
	case !netutil.IsPublicHCP(hcp):
		// When the cluster is private, checking the load balancers will depend on whether the load balancer is
		// using the right subnets. To avoid uncertainty, we'll limit the check to the service endpoint.
		if hcp.Spec.Platform.Type == hyperv1.IBMCloudPlatform {
			return healthCheckKASEndpoint(ctx, cpomanifests.KubeAPIServerService("").Name, config.KASSVCIBMCloudPort, r.KASHealthMetrics)
		}
		return healthCheckKASEndpoint(ctx, cpomanifests.KubeAPIServerService("").Name, config.KASSVCPort, r.KASHealthMetrics)
	case serviceStrategy.Type == hyperv1.Route:
		if hcp.Spec.Platform.Type != hyperv1.IBMCloudPlatform {
			externalRoute := cpomanifests.KubeAPIServerExternalPublicRoute(hcp.Namespace)
			if err := r.Get(ctx, client.ObjectKeyFromObject(externalRoute), externalRoute); err != nil {
				return fmt.Errorf("failed to get kube apiserver external route: %w", err)
			}

			endpoint, port, err := kas.GetHealthcheckEndpointForRoute(externalRoute, hcp)
			if err != nil {
				return err
			}
			return healthCheckKASEndpoint(ctx, endpoint, port, r.KASHealthMetrics)
		}
	case serviceStrategy.Type == hyperv1.LoadBalancer:
		svc := cpomanifests.KubeAPIServerService(hcp.Namespace)
		port := config.KASSVCPort
		if hcp.Spec.Platform.Type == hyperv1.IBMCloudPlatform {
			port = config.KASSVCIBMCloudPort
		}
		if hcp.Spec.Platform.Type == hyperv1.AzurePlatform ||
			hcp.Annotations[hyperv1.ManagementPlatformAnnotation] == string(hyperv1.AzurePlatform) {
			// If Azure or Kubevirt on Azure we get the SVC handling the LB.
			// TODO(alberto): remove this hack when having proper traffic management for Azure.
			svc = cpomanifests.KubeAPIServerServiceAzureLB(hcp.Namespace)
			port = config.KASSVCLBAzurePort
		}
		if err := r.Get(ctx, client.ObjectKeyFromObject(svc), svc); err != nil {
			return fmt.Errorf("failed to get kube apiserver service: %w", err)
		}
		if len(svc.Status.LoadBalancer.Ingress) == 0 {
			msg, err := k8sutil.CollectLBMessageIfNotProvisioned(svc, events.NewMessageCollector(ctx, r.Client))
			if err != nil {
				return fmt.Errorf("%s; additionally: %w", msg, err)
			}
			return fmt.Errorf("%s", msg)
		}
		if svc.Status.LoadBalancer.Ingress[0].Hostname == "" && svc.Status.LoadBalancer.Ingress[0].IP == "" {
			return fmt.Errorf("APIServer load balancer %s/%s has ingress entry with no hostname or IP",
				svc.Namespace, svc.Name)
		}
		LBIngress := svc.Status.LoadBalancer.Ingress[0]
		ingressPoint := ""
		if LBIngress.Hostname != "" {
			ingressPoint = LBIngress.Hostname
		} else if LBIngress.IP != "" {
			ingressPoint = LBIngress.IP
		}
		return healthCheckKASEndpoint(ctx, ingressPoint, port, r.KASHealthMetrics)
	}
	return nil
}

func kasHealthCheckURL(ingressPoint string, port int) string {
	return fmt.Sprintf("https://%s/healthz?verbose", net.JoinHostPort(ingressPoint, strconv.Itoa(port)))
}

func healthCheckKASEndpoint(ctx context.Context, ingressPoint string, port int, metrics *kas.KASHealthMetrics) error {
	healthEndpoint := kasHealthCheckURL(ingressPoint, port)

	httpClient := util.InsecureHTTPClient()
	httpClient.Timeout = 10 * time.Second

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthEndpoint, nil)
	if err != nil {
		return err
	}

	start := time.Now()
	resp, err := httpClient.Do(req)
	duration := time.Since(start).Seconds()
	if resp != nil {
		defer resp.Body.Close()
	}

	if metrics != nil {
		metrics.RequestDuration.Observe(duration)
		if err == nil && resp != nil && resp.StatusCode == http.StatusOK {
			metrics.Available.Set(1)
		} else {
			metrics.Available.Set(0)
		}
	}

	if err != nil {
		return fmt.Errorf("health check to APIServer endpoint %s failed: %w", ingressPoint, err)
	}

	if resp.StatusCode != http.StatusOK {
		failingChecks := parseFailingHealthChecks(resp.Body)
		if len(failingChecks) > 0 {
			return fmt.Errorf("APIServer endpoint %s is not healthy (status %d): failing health checks: %s",
				ingressPoint, resp.StatusCode, strings.Join(failingChecks, ", "))
		}
		return fmt.Errorf("APIServer endpoint %s is not healthy (status %d)", ingressPoint, resp.StatusCode)
	}
	return nil
}

// parseFailingHealthChecks reads a verbose /healthz response body and returns
// the names of checks that are marked as failing (lines starting with "[-]").
func parseFailingHealthChecks(body io.Reader) []string {
	var failing []string
	scanner := bufio.NewScanner(body)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "[-]") {
			// Format: "[-]<name> failed: reason withheld"
			name := strings.TrimPrefix(line, "[-]")
			if idx := strings.Index(name, " failed:"); idx > 0 {
				name = name[:idx]
			}
			failing = append(failing, name)
		}
	}
	if err := scanner.Err(); err != nil {
		failing = append(failing, fmt.Sprintf("(error reading response: %v)", err))
	}
	return failing
}

// controlPlaneComponentsAvailable checks that all ControlPlaneComponents in the namespace
// have their Available condition set to True.
// Returns an empty string if all components are available, otherwise returns a message describing
// which components are not yet available.
func (r *HostedControlPlaneReconciler) controlPlaneComponentsAvailable(ctx context.Context, hcp *hyperv1.HostedControlPlane) (string, error) {
	componentsList := &hyperv1.ControlPlaneComponentList{}
	if err := r.Client.List(ctx, componentsList, client.InNamespace(hcp.Namespace)); err != nil {
		return "", fmt.Errorf("failed to list control plane components: %w", err)
	}

	// If there are no components yet, return a message indicating they haven't been created
	if len(componentsList.Items) == 0 {
		return "Control plane components have not been created yet", nil
	}

	var notAvailable []string
	var firstFailureName, firstFailureReason, firstFailureMessage string
	sort.Slice(componentsList.Items, func(i, j int) bool {
		return componentsList.Items[i].Name < componentsList.Items[j].Name
	})
	for _, component := range componentsList.Items {
		availableCondition := meta.FindStatusCondition(component.Status.Conditions, string(hyperv1.ControlPlaneComponentAvailable))
		if availableCondition == nil || availableCondition.Status != metav1.ConditionTrue {
			notAvailable = append(notAvailable, component.Name)
			if firstFailureName == "" && availableCondition != nil {
				firstFailureName = component.Name
				firstFailureReason = availableCondition.Reason
				firstFailureMessage = availableCondition.Message
			}
		}
	}

	if len(notAvailable) > 0 {
		noun := "components"
		if len(notAvailable) == 1 {
			noun = "component"
		}
		msg := fmt.Sprintf("%d %s unavailable: %s", len(notAvailable), noun, strings.Join(notAvailable, ", "))
		if firstFailureName != "" {
			detail := firstFailureReason
			if firstFailureMessage != "" {
				detail += ": " + firstFailureMessage
			}
			msg += fmt.Sprintf(". First failure: %s — %s", firstFailureName, detail)
		}
		return msg, nil
	}

	return "", nil
}

func (r *HostedControlPlaneReconciler) validateConfigAndClusterCapabilities(ctx context.Context, hcp *hyperv1.HostedControlPlane) error {
	for _, svc := range hcp.Spec.Services {
		if svc.Type == hyperv1.Route && !r.ManagementClusterCapabilities.Has(capabilities.CapabilityRoute) {
			return fmt.Errorf("cluster does not support Routes, but service %q is exposed via a Route", svc.Service)
		}
	}

	if hcp.Spec.Platform.Type == hyperv1.AzurePlatform && hyperazureutil.IsAroHCP() {
		if err := r.verifyResourceGroupLocationsMatch(ctx, hcp); err != nil {
			return err
		}
	}

	if hcp.Spec.Configuration != nil && hcp.Spec.Configuration.Authentication != nil {
		if err := validations.ValidateAuthenticationSpec(ctx, r.Client, hcp.Spec.Configuration.Authentication, hcp.Namespace, hcp.Spec.IssuerURL); err != nil {
			return err
		}
	}

	return nil
}

func (r *HostedControlPlaneReconciler) LookupReleaseImage(ctx context.Context, hcp *hyperv1.HostedControlPlane) (*releaseinfo.ReleaseImage, error) {
	pullSecret := common.PullSecret(hcp.Namespace)
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(pullSecret), pullSecret); err != nil {
		return nil, err
	}
	// The control plane may run a release image held in a private registry that the
	// cluster pull secret does not cover. Only the control plane release lookup gets
	// the additional credential; the data plane release is resolved elsewhere with
	// the unmodified pull secret.
	pullSecretBytes, err := pullsecret.ForHostedControlPlane(ctx, r.Client, hcp, pullSecret.Data[corev1.DockerConfigJsonKey])
	if err != nil {
		return nil, err
	}
	lookupCtx, lookupCancel := context.WithTimeout(ctx, 2*time.Minute)
	defer lookupCancel()
	return r.ReleaseProvider.Lookup(lookupCtx, imageregistry.HCPControlPlaneReleaseImage(hcp), pullSecretBytes)
}

func (r *HostedControlPlaneReconciler) update(ctx context.Context, hostedControlPlane *hyperv1.HostedControlPlane, releaseImage *releaseinfo.ReleaseImage) (reconcile.Result, error) {
	createOrUpdate := r.createOrUpdate(hostedControlPlane)

	r.Log.Info("Reconciling infrastructure services")
	if err := r.reconcileInfrastructure(ctx, hostedControlPlane, createOrUpdate); err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to ensure infrastructure: %w", err)
	}

	infraStatus, err := r.reconcileInfrastructureStatus(ctx, hostedControlPlane)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to look up infra status: %w", err)
	}

	// releaseImage might be overridden by spec.controlPlaneReleaseImage
	// User facing components should reflect the version from spec.releaseImage
	pullSecret := common.PullSecret(hostedControlPlane.Namespace)
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(pullSecret), pullSecret); err != nil {
		return ctrl.Result{}, err
	}
	// UserReleaseProvider doesn't include registry overrides as they should not get propagated to the data plane.
	userReleaseImage, err := r.UserReleaseProvider.Lookup(ctx, hostedControlPlane.Spec.ReleaseImage, pullSecret.Data[corev1.DockerConfigJsonKey])
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get lookup release image: %w", err)
	}

	userReleaseImageProvider := imageprovider.New(userReleaseImage)
	releaseImageProvider := imageprovider.NewWithRegistryOverrides(releaseImage, r.ReleaseProvider.GetRegistryOverrides())

	if err := r.reconcileOVNImagePrePullJob(ctx, hostedControlPlane, releaseImageProvider); err != nil {
		r.Log.Error(err, "Failed to reconcile OVN image pre-pull job")
	}

	if !infraStatus.IsReady() {
		r.Log.Info("Infrastructure not ready yet; bootstrapping infrastructure-independent components")
		r.reconcilePreInfraBootstrap(ctx, hostedControlPlane, infraStatus, releaseImageProvider, userReleaseImageProvider, createOrUpdate)
		return reconcile.Result{RequeueAfter: infraNotReadyRequeueInterval}, nil
	}

	// Ensure the in-memory ControlPlaneEndpoint reflects the ready infraStatus
	// before reconcileCPOV2 runs (for example, if reconcileInfrastructureStatus
	// just transitioned to ready in this reconcile pass after status sync).
	hostedControlPlane.Status.ControlPlaneEndpoint = hyperv1.APIEndpoint{
		Host: infraStatus.APIHost,
		Port: infraStatus.APIPort,
	}

	var errs []error
	if err := r.reconcileCPOV2(ctx, hostedControlPlane, infraStatus, releaseImageProvider, userReleaseImageProvider); err != nil {
		errs = append(errs, err)
	}

	// Reconcile the managed GCP worker firewall rule after CPOv2. Only genuine
	// hard errors are appended to the aggregate; expected recoverable states
	// (missing WIF creds, missing IAM role, unresolvable infra, conflicts) are
	// reported via the GCPFirewallRulesReady condition and converge on the next
	// periodic reconcile without failing the overall HCP reconcile.
	if err := r.reconcileGCPWorkerFirewallRules(ctx, hostedControlPlane); err != nil {
		errs = append(errs, err)
	}

	missingImages := sets.New(releaseImageProvider.GetMissingImages()...).Insert(userReleaseImageProvider.GetMissingImages()...)
	if err := statuspatching.PatchStatus(ctx, r.Client, hostedControlPlane, func() error {
		if missingImages.Len() == 0 {
			meta.SetStatusCondition(&hostedControlPlane.Status.Conditions, metav1.Condition{
				Type:               string(hyperv1.ValidReleaseInfo),
				Status:             metav1.ConditionTrue,
				Reason:             hyperv1.AsExpectedReason,
				Message:            hyperv1.AllIsWellMessage,
				ObservedGeneration: hostedControlPlane.Generation,
			})
		} else {
			meta.SetStatusCondition(&hostedControlPlane.Status.Conditions, metav1.Condition{
				Type:               string(hyperv1.ValidReleaseInfo),
				Status:             metav1.ConditionFalse,
				Reason:             hyperv1.MissingReleaseImagesReason,
				Message:            strings.Join(sets.List(missingImages), ", "),
				ObservedGeneration: hostedControlPlane.Generation,
			})
		}
		return nil
	}); err != nil {
		errs = append(errs, fmt.Errorf("failed to update status: %w", err))
	}

	return ctrl.Result{}, utilerrors.NewAggregate(errs)
}

// isPreInfraComponent returns true for CPOv2 components that do not depend on
// external InfrastructureStatus (LB hostnames/ports) and can therefore start
// bootstrapping immediately while cloud load balancers are still provisioning.
func isPreInfraComponent(name string) bool {
	return name == etcdv2.ComponentName ||
		strings.HasPrefix(name, etcdv2.ComponentName+"-") ||
		name == fgv2.ComponentName ||
		name == ignitionserverv2.ComponentName
}

// reconcilePreInfraBootstrap starts infrastructure-independent control plane
// prerequisites (default SA, internal PKI subset, combined pull secret,
// ignition configs, AWS default security group, etcd, featuregate-generator,
// and ignition-server) while waiting for InfrastructureStatus to become ready.
// Errors are logged rather than returned so the normal 10s infra-readiness
// requeue continues unimpeded and the authoritative reconcileCPOV2 pass runs as
// soon as infrastructure reports ready.
func (r *HostedControlPlaneReconciler) reconcilePreInfraBootstrap(
	ctx context.Context,
	hcp *hyperv1.HostedControlPlane,
	infraStatus infra.InfrastructureStatus,
	releaseImageProvider, userReleaseImageProvider imageprovider.ReleaseImageProvider,
	createOrUpdate upsert.CreateOrUpdateFN,
) {
	if err := r.reconcileDefaultServiceAccount(ctx, hcp, createOrUpdate); err != nil {
		r.Log.Error(err, "Pre-infra bootstrap: failed to reconcile default service account")
	}

	// The generator runs as a Job. Give it the PKI and infrastructure setup
	// interval to publish the feature-gate ConfigMap consumed by etcd.
	cpContext := r.buildControlPlaneContext(ctx, hcp, infraStatus, releaseImageProvider, userReleaseImageProvider)
	reconcile := func(c component.ControlPlaneComponent) {
		r.Log.Info("Pre-infra bootstrap: reconciling component", "component_name", c.Name())
		if err := c.Reconcile(cpContext); err != nil {
			r.Log.Error(err, "Pre-infra bootstrap: failed to reconcile component", "component_name", c.Name())
		}
	}
	for _, c := range r.components {
		if c.Name() == fgv2.ComponentName {
			reconcile(c)
			break
		}
	}

	if _, exists := hcp.Annotations[hyperv1.DisablePKIReconciliationAnnotation]; !exists {
		if err := r.reconcilePreInfraPKI(ctx, hcp, createOrUpdate); err != nil {
			r.Log.Error(err, "Pre-infra bootstrap: failed to reconcile internal PKI")
		}
	}

	if hcp.Spec.Etcd.ManagementType == hyperv1.Unmanaged {
		if err := r.reconcileUnmanagedEtcd(ctx, hcp, createOrUpdate); err != nil {
			r.Log.Error(err, "Pre-infra bootstrap: failed to reconcile unmanaged etcd")
		}
	}

	if _, exists := hcp.Annotations[hyperv1.DisableIgnitionServerAnnotation]; !exists {
		if err := r.reconcileCoreIgnitionConfig(ctx, hcp, createOrUpdate); err != nil {
			r.Log.Error(err, "Pre-infra bootstrap: failed to reconcile core ignition config")
		}
	}

	if err := r.reconcileDefaultSecurityGroup(ctx, hcp); err != nil {
		r.Log.Error(err, "Pre-infra bootstrap: failed to reconcile default security group")
	}

	if err := r.reconcileCombinedPullSecret(ctx, hcp, createOrUpdate); err != nil {
		r.Log.Error(err, "Pre-infra bootstrap: failed to reconcile combined pull secret")
	}

	for _, c := range r.components {
		if isPreInfraComponent(c.Name()) && c.Name() != fgv2.ComponentName {
			reconcile(c)
		}
	}
}

const (
	ovnImagePrePullJobName       = "ovn-image-prepull"
	ovnKubeControlPlaneName      = "ovnkube-control-plane"
	ovnPrePullColocationLabelKey = "hypershift.openshift.io/hosted-control-plane"
)

// reconcileOVNImagePrePullJob launches a non-blocking, colocation-affine Job
// during initial control plane bootstrap to pull the large ovn-kubernetes
// control-plane image onto the HCP's colocated node while etcd, KAS, and CNO
// are still starting. It runs regardless of whether InfrastructureStatus is
// already ready, and becomes a fast no-op once the control plane is available
// or CNO has already created the ovnkube-control-plane Deployment so TTL
// cleanup never recreates the Job on steady-state clusters.
func (r *HostedControlPlaneReconciler) reconcileOVNImagePrePullJob(
	ctx context.Context,
	hcp *hyperv1.HostedControlPlane,
	releaseImageProvider imageprovider.ReleaseImageProvider,
) error {
	if !hcp.DeletionTimestamp.IsZero() {
		return nil
	}
	if meta.IsStatusConditionTrue(hcp.Status.Conditions, string(hyperv1.HostedControlPlaneAvailable)) {
		return nil
	}
	if hcp.Spec.Networking.NetworkType != "" && hcp.Spec.Networking.NetworkType != hyperv1.OVNKubernetes {
		return nil
	}
	ovnImage := releaseImageProvider.GetImage("ovn-kubernetes")
	if ovnImage == "" {
		return nil
	}

	// Skip once CNO has already deployed ovnkube-control-plane so we never
	// recreate the pre-pull Job after TTL expiry.
	ovnDeployment := &appsv1.Deployment{}
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: hcp.Namespace, Name: ovnKubeControlPlaneName}, ovnDeployment); err == nil {
		return nil
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get %s deployment: %w", ovnKubeControlPlaneName, err)
	}

	existing := &batchv1.Job{}
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: hcp.Namespace, Name: ovnImagePrePullJobName}, existing); err == nil {
		return nil
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get %s job: %w", ovnImagePrePullJobName, err)
	}

	job := r.buildOVNImagePrePullJob(hcp, ovnImage)
	if err := r.Client.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("failed to create %s job: %w", ovnImagePrePullJobName, err)
	}
	return nil
}

func (r *HostedControlPlaneReconciler) buildOVNImagePrePullJob(hcp *hyperv1.HostedControlPlane, ovnImage string) *batchv1.Job {
	priorityClass := config.DefaultPriorityClass
	if override := hcp.Annotations[hyperv1.ControlPlanePriorityClass]; override != "" {
		priorityClass = override
	}

	podLabels := map[string]string{
		"app":                              ovnImagePrePullJobName,
		hyperv1.ControlPlaneComponentLabel: ovnImagePrePullJobName,
		ovnPrePullColocationLabelKey:       hcp.Namespace,
	}
	maps.Copy(podLabels, hcp.Spec.Labels)

	tolerations := component.ControlPlaneIsolationTolerations(hcp.Namespace)
	if len(hcp.Spec.Tolerations) > 0 {
		tolerations = append(tolerations, hcp.Spec.Tolerations...)
	}

	podSpec := corev1.PodSpec{
		RestartPolicy:                corev1.RestartPolicyNever,
		AutomountServiceAccountToken: ptr.To(false),
		PriorityClassName:            priorityClass,
		NodeSelector:                 hcp.Spec.NodeSelector,
		Tolerations:                  tolerations,
		ImagePullSecrets: []corev1.LocalObjectReference{
			{Name: common.PullSecret(hcp.Namespace).Name},
		},
		Affinity: &corev1.Affinity{
			NodeAffinity: &corev1.NodeAffinity{
				PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{
					{
						Weight: 50,
						Preference: corev1.NodeSelectorTerm{
							MatchExpressions: []corev1.NodeSelectorRequirement{
								{
									Key:      "hypershift.openshift.io/control-plane",
									Operator: corev1.NodeSelectorOpIn,
									Values:   []string{"true"},
								},
							},
						},
					},
					{
						Weight: 100,
						Preference: corev1.NodeSelectorTerm{
							MatchExpressions: []corev1.NodeSelectorRequirement{
								{
									Key:      hyperv1.HostedClusterLabel,
									Operator: corev1.NodeSelectorOpIn,
									Values:   []string{hcp.Namespace},
								},
							},
						},
					},
				},
			},
			PodAffinity: &corev1.PodAffinity{
				PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{
					{
						Weight: 100,
						PodAffinityTerm: corev1.PodAffinityTerm{
							LabelSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									ovnPrePullColocationLabelKey: hcp.Namespace,
								},
							},
							TopologyKey: corev1.LabelHostname,
						},
					},
				},
			},
		},
		Containers: []corev1.Container{
			{
				Name:                     "prepull",
				Image:                    ovnImage,
				ImagePullPolicy:          corev1.PullIfNotPresent,
				Command:                  []string{"/bin/sh", "-c", "exit 0"},
				TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
				SecurityContext: &corev1.SecurityContext{
					ReadOnlyRootFilesystem: ptr.To(true),
				},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("10m"),
						corev1.ResourceMemory: resource.MustParse("16Mi"),
					},
				},
				VolumeMounts: []corev1.VolumeMount{
					{
						Name:      podspec.PodTmpDirMountName,
						MountPath: podspec.PodTmpDirMountPath,
					},
				},
			},
		},
		Volumes: []corev1.Volume{
			{
				Name: podspec.PodTmpDirMountName,
				VolumeSource: corev1.VolumeSource{
					EmptyDir: &corev1.EmptyDirVolumeSource{},
				},
			},
		},
	}

	if r.SetDefaultSecurityContext {
		podSpec.SecurityContext = &corev1.PodSecurityContext{
			RunAsUser: ptr.To(r.DefaultSecurityContextUID),
		}
	}
	if hcp.Spec.Platform.Type == hyperv1.GCPPlatform {
		_ = podspec.EnforceRestrictedSecurityContextToContainers(&podSpec)
	}

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ovnImagePrePullJobName,
			Namespace: hcp.Namespace,
			Labels: map[string]string{
				component.ManagedByLabel: "control-plane-operator",
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr.To(int32(1)),
			ActiveDeadlineSeconds:   ptr.To(int64(600)),
			TTLSecondsAfterFinished: ptr.To(int32(1800)),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: podLabels,
					Annotations: map[string]string{
						config.PodSafeToEvictLocalVolumesKey: podspec.PodTmpDirMountName,
					},
				},
				Spec: podSpec,
			},
		},
	}
	config.OwnerRefFrom(hcp).ApplyTo(job)
	return job
}

func (r *HostedControlPlaneReconciler) buildControlPlaneContext(
	ctx context.Context,
	hcp *hyperv1.HostedControlPlane,
	infraStatus infra.InfrastructureStatus,
	releaseImageProvider, userReleaseImageProvider imageprovider.ReleaseImageProvider,
) component.ControlPlaneContext {
	return component.ControlPlaneContext{
		Context:                        ctx,
		Client:                         r.Client,
		GVKAccessChecker:               r.GVKAccessChecker,
		HCP:                            hcp,
		ApplyProvider:                  upsert.NewApplyProvider(r.EnableCIDebugOutput),
		InfraStatus:                    infraStatus,
		ReleaseImageProvider:           releaseImageProvider,
		UserReleaseImageProvider:       userReleaseImageProvider,
		SetDefaultSecurityContext:      r.SetDefaultSecurityContext,
		DefaultSecurityContextUID:      r.DefaultSecurityContextUID,
		MetricsSet:                     r.MetricsSet,
		EnableGMPMonitoring:            r.EnableGMPMonitoring,
		EnableCIDebugOutput:            r.EnableCIDebugOutput,
		ImageMetadataProvider:          r.ImageMetadataProvider,
		NativeSidecarContainersEnabled: r.ManagementClusterCapabilities.Has(capabilities.CapabilityNativeSidecarContainers),
		SharedReconciledSecrets:        &sync.Map{},
		SharedReconciledConfigMaps:     &sync.Map{},
	}
}

func (r *HostedControlPlaneReconciler) reconcileCPOV2(ctx context.Context, hcp *hyperv1.HostedControlPlane, infraStatus infra.InfrastructureStatus, releaseImageProvider, userReleaseImageProvider imageprovider.ReleaseImageProvider) error {
	if err := r.cleanupOldKonnectivityServerDeployment(ctx, hcp); err != nil {
		return err
	}

	if err := r.cleanupOldPKIOperatorDeployment(ctx, hcp); err != nil {
		return err
	}

	if err := r.cleanupOldRedHatMarketplaceCatalogResources(ctx, hcp); err != nil {
		return err
	}

	if hcp.Spec.Platform.Type != hyperv1.IBMCloudPlatform {
		role := ignitionmanifests.ProxyRole(hcp.Namespace)
		sa := ignitionmanifests.ProxyServiceAccount(hcp.Namespace)
		roleBinding := ignitionmanifests.ProxyRoleBinding(hcp.Namespace)

		for _, resource := range []client.Object{role, sa, roleBinding} {
			if _, err := k8sutil.DeleteIfNeeded(ctx, r.Client, resource); err != nil {
				r.Log.Error(err, "Failed to delete deprecated resource", "resource", client.ObjectKeyFromObject(resource).String())
			}
		}
	}

	createOrUpdate := r.createOrUpdate(hcp)
	// Reconcile default service account
	r.Log.Info("Reconciling default service account")
	if err := r.reconcileDefaultServiceAccount(ctx, hcp, createOrUpdate); err != nil {
		return fmt.Errorf("failed to reconcile default service account: %w", err)
	}

	// Reconcile PKI
	if _, exists := hcp.Annotations[hyperv1.DisablePKIReconciliationAnnotation]; !exists {
		r.Log.Info("Reconciling PKI")
		if err := r.reconcilePKI(ctx, hcp, infraStatus, createOrUpdate); err != nil {
			return fmt.Errorf("failed to reconcile PKI: %w", err)
		}
	}

	// Reconcile unmanaged etcd
	if hcp.Spec.Etcd.ManagementType == hyperv1.Unmanaged {
		r.Log.Info("Reconciling unmanaged Etcd")
		if err := r.reconcileUnmanagedEtcd(ctx, hcp, createOrUpdate); err != nil {
			return fmt.Errorf("failed to reconcile etcd: %w", err)
		}
	}

	if err := r.reconcileSREMetricsConfig(ctx, hcp.Namespace); err != nil {
		return fmt.Errorf("failed to reconcile metrics config: %w", err)
	}

	if routerutil.UseHCPRouter(hcp) {
		if err := infra.NewReconciler(r.Client, r.DefaultIngressDomain).
			AdmitHCPManagedRoutes(ctx, hcp, infraStatus.InternalHCPRouterHost, infraStatus.ExternalHCPRouterHost); err != nil {
			return fmt.Errorf("failed to admit HCP managed routes: %w", err)
		}
		if err := r.cleanupOldRouterResources(ctx, hcp); err != nil {
			return fmt.Errorf("failed to cleanup old router resources: %w", err)
		}
	} else {
		if err := r.removeHCPIngressFromRoutes(ctx, hcp); err != nil {
			return fmt.Errorf("failed to remove HCP ingress from routes: %w", err)
		}
	}

	if _, exists := hcp.Annotations[hyperv1.DisableIgnitionServerAnnotation]; !exists {
		// Reconcile Ignition-server configs
		r.Log.Info("Reconciling ignition-server configs")
		if err := r.reconcileIgnitionServerConfigs(ctx, hcp, createOrUpdate); err != nil {
			return fmt.Errorf("failed to reconcile ignition-server configs: %w", err)
		}
	}

	if reconcilerpolicy.HCPOAuthEnabled(hcp) {
		// Reconcile kubeadmin password
		r.Log.Info("Reconciling kubeadmin password secret")
		explicitOauthConfig := hcp.Spec.Configuration != nil && hcp.Spec.Configuration.OAuth != nil
		if err := r.reconcileKubeadminPassword(ctx, hcp, explicitOauthConfig, createOrUpdate); err != nil {
			return fmt.Errorf("failed to ensure control plane: %w", err)
		}

		// TODO: move this up with the rest of conditions reconciliation logic?
		if err := r.reconcileValidIDPConfigurationCondition(ctx, hcp, releaseImageProvider, infraStatus.OAuthHost, infraStatus.OAuthPort); err != nil {
			return fmt.Errorf("failed to reconcile ValidIDPConfiguration condition: %w", err)
		}
	}

	if err := r.cleanupClusterNetworkOperatorResources(ctx, hcp, r.ManagementClusterCapabilities.Has(capabilities.CapabilityRoute)); err != nil {
		return fmt.Errorf("failed to reconcile cluster network operator operands: %w", err)
	}

	r.Log.Info("Reconciling default security group")
	if err := r.reconcileDefaultSecurityGroup(ctx, hcp); err != nil {
		return fmt.Errorf("failed to reconcile default security group: %w", err)
	}

	// Ensure combined-pull-secret exists before CPOv2 components (e.g. OAPI) reconcile.
	r.Log.Info("Reconciling combined pull secret")
	if err := r.reconcileCombinedPullSecret(ctx, hcp, createOrUpdate); err != nil {
		return fmt.Errorf("failed to reconcile combined pull secret: %w", err)
	}

	cpContext := r.buildControlPlaneContext(ctx, hcp, infraStatus, releaseImageProvider, userReleaseImageProvider)

	if _, exists := hcp.Annotations[hyperv1.DisableIgnitionServerAnnotation]; !exists {
		r.reconcileEarlyIgnitionBootstrapResources(cpContext)
	}

	return r.reconcileControlPlaneComponents(hcp, cpContext)
}

func (r *HostedControlPlaneReconciler) reconcileControlPlaneComponents(hcp *hyperv1.HostedControlPlane, cpContext component.ControlPlaneContext) error {
	// Reconcile CPOv2 components in three ordered waves:
	// - Wave 1 (sequential): foundation components and shared-secret/route
	//   producers (PKI, etcd + shards, featuregate-generator, kube-apiserver,
	//   ignition-server, endpoint-resolver, metrics-proxy). Running kas here
	//   populates SharedReconciledSecrets (e.g. service-network-admin-kubeconfig,
	//   hcco-kubeconfig) before KAS-parallel consumers reconcile in Wave 2.
	// - Wave 2 (bounded concurrency): all remaining components except router.
	//   Each goroutine receives an isolated ControlPlaneContext copy with its own
	//   deep-copied HCP and ApplyProvider while sharing SharedReconciledSecrets
	//   and SharedReconciledConfigMaps.
	// - Wave 3 (sequential): router, so its HAProxy config includes all routes
	//   reconciled in Waves 1 and 2 on the first pass.
	const maxConcurrentWave2Components = 8
	var wave1, wave2, wave3 []component.ControlPlaneComponent
	for _, c := range r.components {
		switch {
		case isWave1Component(c.Name()):
			wave1 = append(wave1, c)
		case c.Name() == routerv2.ComponentName:
			wave3 = append(wave3, c)
		default:
			wave2 = append(wave2, c)
		}
	}

	var errs []error
	for _, c := range wave1 {
		r.Log.Info("Reconciling component", "component_name", c.Name())
		if err := c.Reconcile(cpContext); err != nil {
			errs = append(errs, err)
		}
	}

	if len(wave2) > 0 {
		wave2Errs := make([]error, len(wave2))
		sem := make(chan struct{}, maxConcurrentWave2Components)
		var wg sync.WaitGroup
		for i, c := range wave2 {
			wg.Add(1)
			go func(idx int, comp component.ControlPlaneComponent) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()

				r.Log.Info("Reconciling component", "component_name", comp.Name())
				waveCtx := cpContext
				waveCtx.HCP = hcp.DeepCopy()
				waveCtx.ApplyProvider = upsert.NewApplyProvider(r.EnableCIDebugOutput)
				wave2Errs[idx] = comp.Reconcile(waveCtx)
			}(i, c)
		}
		wg.Wait()
		for _, err := range wave2Errs {
			if err != nil {
				errs = append(errs, err)
			}
		}
	}

	for _, c := range wave3 {
		r.Log.Info("Reconciling component", "component_name", c.Name())
		if err := c.Reconcile(cpContext); err != nil {
			errs = append(errs, err)
		}
	}

	return utilerrors.NewAggregate(errs)
}

func isWave1Component(name string) bool {
	if name == etcdv2.ComponentName || strings.HasPrefix(name, etcdv2.ComponentName+"-") {
		return true
	}
	switch name {
	case pkioperatorv2.ComponentName,
		fgv2.ComponentName,
		kasv2.ComponentName,
		ignitionserverv2.ComponentName,
		endpointresolverv2.ComponentName,
		metricsproxyv2.ComponentName:
		return true
	default:
		return false
	}
}

func IsStorageAndCSIManaged(hostedControlPlane *hyperv1.HostedControlPlane) bool {
	if hostedControlPlane.Spec.Platform.Type == hyperv1.IBMCloudPlatform || hostedControlPlane.Spec.Platform.Type == hyperv1.PowerVSPlatform {
		return false
	}
	return true
}

func (r *HostedControlPlaneReconciler) reconcileDefaultServiceAccount(ctx context.Context, hcp *hyperv1.HostedControlPlane, createOrUpdate upsert.CreateOrUpdateFN) error {
	defaultSA := common.DefaultServiceAccount(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r.Client, defaultSA, func() error {
		k8sutil.EnsurePullSecret(defaultSA, common.PullSecret(hcp.Namespace).Name)
		return nil
	}); err != nil {
		return err
	}
	return nil
}

func (r *HostedControlPlaneReconciler) reconcileInfrastructure(ctx context.Context, hcp *hyperv1.HostedControlPlane, createOrUpdate upsert.CreateOrUpdateFN) error {
	return infra.NewReconciler(r.Client, r.DefaultIngressDomain).
		ReconcileInfrastructure(ctx, hcp, createOrUpdate)
}

func (r *HostedControlPlaneReconciler) defaultReconcileInfrastructureStatus(ctx context.Context, hcp *hyperv1.HostedControlPlane) (infra.InfrastructureStatus, error) {
	return infra.NewReconciler(r.Client, r.DefaultIngressDomain).
		ReconcileInfrastructureStatus(ctx, hcp)
}

func (r *HostedControlPlaneReconciler) reconcileKubeadminPassword(ctx context.Context, hcp *hyperv1.HostedControlPlane, explicitOauthConfig bool, createOrUpdate upsert.CreateOrUpdateFN) error {
	kubeadminPasswordSecret := common.KubeadminPasswordSecret(hcp.Namespace)
	if explicitOauthConfig {
		// delete kubeadminPasswordSecret if it exist
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(kubeadminPasswordSecret), kubeadminPasswordSecret); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}

		return r.Client.Delete(ctx, kubeadminPasswordSecret)
	}

	var kubeadminPassword string
	if _, err := createOrUpdate(ctx, r, kubeadminPasswordSecret, func() error {
		return reconcileKubeadminPasswordSecret(kubeadminPasswordSecret, hcp, &kubeadminPassword)
	}); err != nil {
		return fmt.Errorf("failed to reconcile kubeadminPasswordSecret: %w", err)
	}
	return nil
}

// reconcileCombinedPullSecret ensures combined-pull-secret exists in the HCP
// namespace before CPOv2 components reconcile. It seeds the secret from
// pull-secret only when the secret is missing or has no data, so HCCO-merged
// credentials are never overwritten. This handles upgrade skew where an older
// HyperShift Operator has not created the secret; HCCO takes ownership for
// ongoing updates (merging additional registry credentials).
func (r *HostedControlPlaneReconciler) reconcileCombinedPullSecret(ctx context.Context, hcp *hyperv1.HostedControlPlane, createOrUpdate upsert.CreateOrUpdateFN) error {
	pullSecret := common.PullSecret(hcp.Namespace)
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(pullSecret), pullSecret); err != nil {
		return fmt.Errorf("failed to get pull-secret for combined-pull-secret bootstrap: %w", err)
	}
	pullSecretData, ok := pullSecret.Data[corev1.DockerConfigJsonKey]
	if !ok {
		return fmt.Errorf("pull-secret %q is missing .dockerconfigjson key", pullSecret.Name)
	}

	combinedSecret := common.CombinedPullSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, combinedSecret, func() error {
		if len(combinedSecret.Data[corev1.DockerConfigJsonKey]) > 0 {
			return nil
		}
		combinedSecret.Type = corev1.SecretTypeDockerConfigJson
		combinedSecret.Data = map[string][]byte{
			corev1.DockerConfigJsonKey: pullSecretData,
		}
		return nil
	}); err != nil {
		return fmt.Errorf("failed to reconcile combined-pull-secret: %w", err)
	}
	return nil
}

func (r *HostedControlPlaneReconciler) reconcileEtcdCerts(ctx context.Context, hcp *hyperv1.HostedControlPlane, p *pki.PKIParams, createOrUpdate upsert.CreateOrUpdateFN) error {
	if hcp.Spec.Etcd.ManagementType != hyperv1.Managed {
		return nil
	}

	etcdSignerSecret := manifests.EtcdSignerSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, etcdSignerSecret, func() error {
		return pki.ReconcileEtcdSignerSecret(etcdSignerSecret, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile etcd signer CA secret: %w", err)
	}

	etcdSignerCM := manifests.EtcdSignerCAConfigMap(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, etcdSignerCM, func() error {
		return pki.ReconcileEtcdSignerConfigMap(etcdSignerCM, p.OwnerRef, etcdSignerSecret)
	}); err != nil {
		return fmt.Errorf("failed to reconcile etcd signer CA configmap: %w", err)
	}

	etcdClientSecret := manifests.EtcdClientSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, etcdClientSecret, func() error {
		return pki.ReconcileEtcdClientSecret(etcdClientSecret, etcdSignerSecret, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile etcd client secret: %w", err)
	}

	etcdServerSecret := manifests.EtcdServerSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, etcdServerSecret, func() error {
		return pki.ReconcileEtcdServerSecret(etcdServerSecret, etcdSignerSecret, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile etcd server secret: %w", err)
	}

	etcdPeerSecret := manifests.EtcdPeerSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, etcdPeerSecret, func() error {
		return pki.ReconcileEtcdPeerSecret(etcdPeerSecret, etcdSignerSecret, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile etcd peer secret: %w", err)
	}

	etcdMetricsSignerSecret := manifests.EtcdMetricsSignerSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, etcdMetricsSignerSecret, func() error {
		return pki.ReconcileEtcdMetricsSignerSecret(etcdMetricsSignerSecret, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile etcd signer CA secret: %w", err)
	}

	etcdMetricsSignerCM := manifests.EtcdMetricsSignerCAConfigMap(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, etcdMetricsSignerCM, func() error {
		return pki.ReconcileEtcdMetricsSignerConfigMap(etcdMetricsSignerCM, p.OwnerRef, etcdMetricsSignerSecret)
	}); err != nil {
		return fmt.Errorf("failed to reconcile etcd signer CA configmap: %w", err)
	}

	etcdMetricsClientSecret := manifests.EtcdMetricsClientSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, etcdMetricsClientSecret, func() error {
		return pki.ReconcileEtcdMetricsClientSecret(etcdMetricsClientSecret, etcdMetricsSignerSecret, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile etcd client secret: %w", err)
	}

	// Reconcile per-shard server and peer TLS secrets.
	// Shards reuse the default etcd-client-tls secret for client auth (same CA),
	// but need their own server/peer certs with shard-specific DNS SANs.
	if hcp.Spec.Etcd.Managed != nil {
		for _, shard := range hcp.Spec.Etcd.Managed.Shards {
			shardName := fmt.Sprintf("etcd-%s", shard.Name)

			shardServerSecret := manifests.EtcdShardServerSecret(hcp.Namespace, shardName)
			if _, err := createOrUpdate(ctx, r, shardServerSecret, func() error {
				return pki.ReconcileEtcdShardServerSecret(shardServerSecret, etcdSignerSecret, p.OwnerRef, shardName)
			}); err != nil {
				return fmt.Errorf("failed to reconcile etcd shard %s server secret: %w", shardName, err)
			}

			shardPeerSecret := manifests.EtcdShardPeerSecret(hcp.Namespace, shardName)
			if _, err := createOrUpdate(ctx, r, shardPeerSecret, func() error {
				return pki.ReconcileEtcdShardPeerSecret(shardPeerSecret, etcdSignerSecret, p.OwnerRef, shardName)
			}); err != nil {
				return fmt.Errorf("failed to reconcile etcd shard %s peer secret: %w", shardName, err)
			}
		}
	}

	return nil
}

func (r *HostedControlPlaneReconciler) reconcileKASCerts(ctx context.Context, hcp *hyperv1.HostedControlPlane, p *pki.PKIParams, createOrUpdate upsert.CreateOrUpdateFN, rootCASecret *corev1.Secret) error {
	kasServerSecret := manifests.KASServerCertSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, kasServerSecret, func() error {
		return pki.ReconcileKASServerCertSecret(kasServerSecret, rootCASecret, p.OwnerRef, p.ExternalAPIAddress, p.InternalAPIAddress, p.ServiceCIDR, p.NodeInternalAPIServerIP)
	}); err != nil {
		return fmt.Errorf("failed to reconcile kas server secret: %w", err)
	}

	kasServerPrivateSecret := manifests.KASServerPrivateCertSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, kasServerPrivateSecret, func() error {
		return pki.ReconcileKASServerPrivateCertSecret(kasServerPrivateSecret, rootCASecret, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile kas server private secret: %w", err)
	}

	totalKASClientCABundle := pkimanifests.TotalKASClientCABundle(hcp.Namespace)
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(totalKASClientCABundle), totalKASClientCABundle); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to fetch KAS total client CA bundle: %w", err)
	}

	if err := r.setupKASClientSigners(ctx, hcp, p, createOrUpdate, rootCASecret, totalKASClientCABundle); err != nil {
		return err
	}

	serviceAccountSigningKeySecret := manifests.ServiceAccountSigningKeySecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, serviceAccountSigningKeySecret, func() error {
		return pki.ReconcileServiceAccountSigningKeySecret(serviceAccountSigningKeySecret, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile api server service account key secret: %w", err)
	}

	return nil
}

func (r *HostedControlPlaneReconciler) reconcileOpenshiftCerts(ctx context.Context, hcp *hyperv1.HostedControlPlane, p *pki.PKIParams, createOrUpdate upsert.CreateOrUpdateFN, rootCASecret *corev1.Secret) error {
	openshiftAPIServerCertSecret := manifests.OpenShiftAPIServerCertSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, openshiftAPIServerCertSecret, func() error {
		return pki.ReconcileOpenShiftAPIServerCertSecret(openshiftAPIServerCertSecret, rootCASecret, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile kas admin client secret: %w", err)
	}

	if reconcilerpolicy.HCPOAuthEnabled(hcp) {
		openshiftOAuthAPIServerCertSecret := manifests.OpenShiftOAuthAPIServerCertSecret(hcp.Namespace)
		if _, err := createOrUpdate(ctx, r, openshiftOAuthAPIServerCertSecret, func() error {
			return pki.ReconcileOpenShiftOAuthAPIServerCertSecret(openshiftOAuthAPIServerCertSecret, rootCASecret, p.OwnerRef)
		}); err != nil {
			return fmt.Errorf("failed to reconcile openshift oauth apiserver cert: %w", err)
		}
	}

	openshiftControllerManagerCertSecret := manifests.OpenShiftControllerManagerCertSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, openshiftControllerManagerCertSecret, func() error {
		return pki.ReconcileOpenShiftControllerManagerCertSecret(openshiftControllerManagerCertSecret, rootCASecret, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile openshift controller manager cert: %w", err)
	}

	openshiftRouteControllerManagerCertSecret := manifests.OpenShiftRouteControllerManagerCertSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, openshiftRouteControllerManagerCertSecret, func() error {
		return pki.ReconcileOpenShiftControllerManagerCertSecret(openshiftRouteControllerManagerCertSecret, rootCASecret, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile openshift route controller manager cert: %w", err)
	}

	clusterPolicyControllerCertSecret := manifests.ClusterPolicyControllerCertSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, clusterPolicyControllerCertSecret, func() error {
		return pki.ReconcileOpenShiftControllerManagerCertSecret(clusterPolicyControllerCertSecret, rootCASecret, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile cluster policy controller cert: %w", err)
	}

	return nil
}

func (r *HostedControlPlaneReconciler) reconcileKonnectivityCerts(ctx context.Context, hcp *hyperv1.HostedControlPlane, p *pki.PKIParams, createOrUpdate upsert.CreateOrUpdateFN) error {
	// Legacy signer preserved for backward compatibility during cert rotation.
	konnectivitySigner := manifests.KonnectivitySignerSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, konnectivitySigner, func() error {
		return pki.ReconcileKonnectivitySignerSecret(konnectivitySigner, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile konnectivity signer secret: %w", err)
	}

	// Dedicated signers — one per cert type for independent rotation/revocation.
	serverServingSigner := manifests.KonnectivityServerServingSignerSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, serverServingSigner, func() error {
		return pki.ReconcileKonnectivityServerServingSignerSecret(serverServingSigner, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile konnectivity server serving signer secret: %w", err)
	}

	clusterServingSigner := manifests.KonnectivityClusterServingSignerSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, clusterServingSigner, func() error {
		return pki.ReconcileKonnectivityClusterServingSignerSecret(clusterServingSigner, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile konnectivity cluster serving signer secret: %w", err)
	}

	serverAuthSigner := manifests.KonnectivityServerAuthSignerSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, serverAuthSigner, func() error {
		return pki.ReconcileKonnectivityServerAuthSignerSecret(serverAuthSigner, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile konnectivity server auth signer secret: %w", err)
	}

	clientAuthSigner := manifests.KonnectivityClientAuthSignerSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, clientAuthSigner, func() error {
		return pki.ReconcileKonnectivityClientAuthSignerSecret(clientAuthSigner, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile konnectivity client auth signer secret: %w", err)
	}

	// Aggregate CA bundle includes legacy signer (for certs not yet rotated) plus all dedicated signers.
	konnectivityCACM := manifests.KonnectivityCAConfigMap(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, konnectivityCACM, func() error {
		return pki.ReconcileKonnectivityConfigMap(konnectivityCACM, p.OwnerRef,
			konnectivitySigner, serverServingSigner, clusterServingSigner, serverAuthSigner, clientAuthSigner)
	}); err != nil {
		return fmt.Errorf("failed to reconcile konnectivity CA config map: %w", err)
	}

	konnectivityServerSecret := manifests.KonnectivityServerSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, konnectivityServerSecret, func() error {
		return pki.ReconcileKonnectivityServerSecret(konnectivityServerSecret, serverServingSigner, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile konnectivity server cert: %w", err)
	}

	konnectivityClusterSecret := manifests.KonnectivityClusterSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, konnectivityClusterSecret, func() error {
		return pki.ReconcileKonnectivityClusterSecret(konnectivityClusterSecret, clusterServingSigner, p.OwnerRef, p.ExternalKconnectivityAddress)
	}); err != nil {
		return fmt.Errorf("failed to reconcile konnectivity cluster cert: %w", err)
	}

	konnectivityClientSecret := manifests.KonnectivityClientSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, konnectivityClientSecret, func() error {
		return pki.ReconcileKonnectivityClientSecret(konnectivityClientSecret, serverAuthSigner, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile konnectivity client cert: %w", err)
	}

	konnectivityAgentSecret := manifests.KonnectivityAgentSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, konnectivityAgentSecret, func() error {
		return pki.ReconcileKonnectivityAgentSecret(konnectivityAgentSecret, clientAuthSigner, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile konnectivity agent cert: %w", err)
	}

	return nil
}

func (r *HostedControlPlaneReconciler) reconcileOAuthCerts(ctx context.Context, hcp *hyperv1.HostedControlPlane, p *pki.PKIParams, createOrUpdate upsert.CreateOrUpdateFN, rootCASecret *corev1.Secret, trustedCABundle *corev1.ConfigMap) error {
	oauthServerCert := manifests.OpenShiftOAuthServerCert(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, oauthServerCert, func() error {
		return pki.ReconcileOAuthServerCert(oauthServerCert, rootCASecret, p.OwnerRef, p.ExternalOauthAddress)
	}); err != nil {
		return fmt.Errorf("failed to reconcile oauth cert secret: %w", err)
	}

	bundleSources := []*corev1.Secret{oauthServerCert}
	if hcp.Spec.Configuration != nil && hcp.Spec.Configuration.APIServer != nil {
		for _, namedCert := range hcp.Spec.Configuration.APIServer.ServingCerts.NamedCertificates {
			if namedCert.ServingCertificate.Name == "" {
				continue
			}
			certSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: namedCert.ServingCertificate.Name, Namespace: hcp.Namespace}}
			if err := r.Get(ctx, client.ObjectKeyFromObject(certSecret), certSecret); err != nil {
				return fmt.Errorf("failed to get named certificate %s: %w", certSecret.Name, err)
			}
			bundleSources = append(bundleSources, certSecret)
		}
	}

	if trustedCABundle.Data[certs.UserCABundleMapKey] != "" {
		bundleSources = append(bundleSources, &corev1.Secret{
			Data: map[string][]byte{
				certs.CASignerCertMapKey: []byte(trustedCABundle.Data[certs.UserCABundleMapKey]),
			},
		})
	}

	oauthMasterCABundle := manifests.OpenShiftOAuthMasterCABundle(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, oauthMasterCABundle, func() error {
		return pki.ReconcileOAuthMasterCABundle(oauthMasterCABundle, p.OwnerRef, bundleSources)
	}); err != nil {
		return fmt.Errorf("failed to reconcile oauth cert secret: %w", err)
	}

	return nil
}

func (r *HostedControlPlaneReconciler) reconcileOLMAndMiscCerts(ctx context.Context, hcp *hyperv1.HostedControlPlane, p *pki.PKIParams, createOrUpdate upsert.CreateOrUpdateFN, rootCASecret *corev1.Secret) error {
	if capabilities.IsNodeTuningCapabilityEnabled(hcp.Spec.Capabilities) {
		NodeTuningOperatorServingCert := manifests.ClusterNodeTuningOperatorServingCertSecret(hcp.Namespace)
		NodeTuningOperatorService := manifests.ClusterNodeTuningOperatorMetricsService(hcp.Namespace)
		err := removeServiceCAAnnotationAndSecret(ctx, r.Client, NodeTuningOperatorService, NodeTuningOperatorServingCert)
		if err != nil {
			r.Log.Error(err, "failed to remove service ca annotation and secret: %w")
		}
		if _, err = createOrUpdate(ctx, r, NodeTuningOperatorServingCert, func() error {
			return pki.ReconcileNodeTuningOperatorServingCertSecret(NodeTuningOperatorServingCert, rootCASecret, p.OwnerRef)
		}); err != nil {
			return fmt.Errorf("failed to reconcile node tuning operator serving cert: %w", err)
		}
	}

	packageServerCertSecret := manifests.OLMPackageServerCertSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, packageServerCertSecret, func() error {
		return pki.ReconcileOLMPackageServerCertSecret(packageServerCertSecret, rootCASecret, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile packageserver cert: %w", err)
	}

	catalogOperatorServingCert := manifests.OLMCatalogOperatorServingCertSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, catalogOperatorServingCert, func() error {
		return pki.ReconcileOLMCatalogOperatorServingCertSecret(catalogOperatorServingCert, rootCASecret, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile olm catalog operator serving cert: %w", err)
	}

	olmOperatorServingCert := manifests.OLMOperatorServingCertSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, olmOperatorServingCert, func() error {
		return pki.ReconcileOLMOperatorServingCertSecret(olmOperatorServingCert, rootCASecret, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile olm operator serving cert: %w", err)
	}

	if capabilities.IsImageRegistryCapabilityEnabled(hcp.Spec.Capabilities) {
		imageRegistryOperatorServingCert := manifests.ImageRegistryOperatorServingCert(hcp.Namespace)
		if _, err := createOrUpdate(ctx, r, imageRegistryOperatorServingCert, func() error {
			return pki.ReconcileRegistryOperatorServingCert(imageRegistryOperatorServingCert, rootCASecret, p.OwnerRef)
		}); err != nil {
			return fmt.Errorf("failed to reconcile image registry operator serving cert: %w", err)
		}
	}

	if component.IsStorageAndCSIManaged(hcp.Spec.Platform.Type) {
		clusterStorageOperatorServingCert := manifests.ClusterStorageOperatorServingCert(hcp.Namespace)
		if _, err := createOrUpdate(ctx, r, clusterStorageOperatorServingCert, func() error {
			return pki.ReconcileClusterStorageOperatorServingCert(clusterStorageOperatorServingCert, rootCASecret, p.OwnerRef)
		}); err != nil {
			return fmt.Errorf("failed to reconcile cluster storage operator serving cert: %w", err)
		}

		csiSnapshotControllerOperatorServingCert := manifests.CSISnapshotControllerOperatorServingCert(hcp.Namespace)
		if _, err := createOrUpdate(ctx, r, csiSnapshotControllerOperatorServingCert, func() error {
			return pki.ReconcileCSISnapshotControllerOperatorServingCert(csiSnapshotControllerOperatorServingCert, rootCASecret, p.OwnerRef)
		}); err != nil {
			return fmt.Errorf("failed to reconcile CSI snapshot controller operator serving cert: %w", err)
		}
	}

	kcmServerSecret := manifests.KCMServerCertSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, kcmServerSecret, func() error {
		return pki.ReconcileKCMServerSecret(kcmServerSecret, rootCASecret, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile olm operator serving cert: %w", err)
	}

	schedulerServerSecret := manifests.SchedulerServerCertSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, schedulerServerSecret, func() error {
		return pki.ReconcileSchedulerServerSecret(schedulerServerSecret, rootCASecret, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile scheduler serving cert: %w", err)
	}

	cvoServerCert := manifests.ClusterVersionOperatorServerCertSecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, cvoServerCert, func() error {
		return pki.ReconcileCVOServerSecret(cvoServerCert, rootCASecret, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile cvo serving cert: %w", err)
	}

	return nil
}

func (r *HostedControlPlaneReconciler) reconcileNetworkServingCerts(ctx context.Context, hcp *hyperv1.HostedControlPlane, p *pki.PKIParams, createOrUpdate upsert.CreateOrUpdateFN, rootCASecret *corev1.Secret) error {
	// For the Multus Admission Controller, Network Node Identity, and OVN Control Plane Metrics Serving Certs:
	//   We want to remove the secret if there was an existing one created by service-ca; otherwise, it will cause
	//   issues in cases where you are upgrading an older CPO prior to us adding the feature to reconcile the serving
	//   cert secret ourselves.
	if !netutil.IsDisableMultiNetwork(hcp) {
		multusAdmissionControllerService := manifests.MultusAdmissionControllerService(hcp.Namespace)
		if err := r.Get(ctx, client.ObjectKeyFromObject(multusAdmissionControllerService), multusAdmissionControllerService); err != nil {
			if !apierrors.IsNotFound(err) {
				return fmt.Errorf("failed to retrieve multus-admission-controller service: %w", err)
			}
		}

		// If the service doesn't have the service ca annotation, delete any previous secret with the annotation and
		// reconcile the secret with our own rootCA; otherwise, skip reconciling the secret with our own rootCA.
		if hasServiceCAAnnotation := doesServiceHaveServiceCAAnnotation(multusAdmissionControllerService); !hasServiceCAAnnotation {
			multusAdmissionControllerServingCertSecret := manifests.MultusAdmissionControllerServingCert(hcp.Namespace)

			if err := removeServiceCASecret(ctx, r.Client, multusAdmissionControllerServingCertSecret); err != nil {
				return err
			}

			if _, err := createOrUpdate(ctx, r, multusAdmissionControllerServingCertSecret, func() error {
				return pki.ReconcileMultusAdmissionControllerServingCertSecret(multusAdmissionControllerServingCertSecret, rootCASecret, p.OwnerRef)
			}); err != nil {
				return fmt.Errorf("failed to reconcile multus admission controller serving cert: %w", err)
			}
		}
	}

	networkNodeIdentityService := manifests.NetworkNodeIdentityService(hcp.Namespace)
	if err := r.Get(ctx, client.ObjectKeyFromObject(networkNodeIdentityService), networkNodeIdentityService); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to retrieve network-node-identity service: %w", err)
		}
	}

	// If the service doesn't have the service ca annotation, delete any previous secret with the annotation and
	// reconcile the secret with our own rootCA; otherwise, skip reconciling the secret with our own rootCA.
	if hasServiceCAAnnotation := doesServiceHaveServiceCAAnnotation(networkNodeIdentityService); !hasServiceCAAnnotation {
		networkNodeIdentityServingCertSecret := manifests.NetworkNodeIdentityControllerServingCert(hcp.Namespace)

		if err := removeServiceCASecret(ctx, r.Client, networkNodeIdentityServingCertSecret); err != nil {
			return err
		}

		if _, err := createOrUpdate(ctx, r, networkNodeIdentityServingCertSecret, func() error {
			return pki.ReconcileNetworkNodeIdentityServingCertSecret(networkNodeIdentityServingCertSecret, rootCASecret, p.OwnerRef)
		}); err != nil {
			return fmt.Errorf("failed to reconcile network node identity serving cert: %w", err)
		}
	}

	ovnControlPlaneService := manifests.OVNKubernetesControlPlaneService(hcp.Namespace)
	if err := r.Get(ctx, client.ObjectKeyFromObject(ovnControlPlaneService), ovnControlPlaneService); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to retrieve ovn-kubernetes-control-plane service: %w", err)
		}
	}

	// If the service doesn't have the service ca annotation, delete any previous secret with the annotation and
	// reconcile the secret with our own rootCA; otherwise, skip reconciling the secret with our own rootCA.
	if hasServiceCAAnnotation := doesServiceHaveServiceCAAnnotation(ovnControlPlaneService); !hasServiceCAAnnotation {
		ovnControlPlaneMetricsServingCertSecret := manifests.OVNControlPlaneMetricsServingCert(hcp.Namespace)

		if err := removeServiceCASecret(ctx, r.Client, ovnControlPlaneMetricsServingCertSecret); err != nil {
			return err
		}

		if _, err := createOrUpdate(ctx, r, ovnControlPlaneMetricsServingCertSecret, func() error {
			return pki.ReconcileOVNControlPlaneMetricsServingCertSecret(ovnControlPlaneMetricsServingCertSecret, rootCASecret, p.OwnerRef)
		}); err != nil {
			return fmt.Errorf("failed to reconcile OVN control plane serving cert: %w", err)
		}
	}

	return nil
}

func (r *HostedControlPlaneReconciler) reconcileAWSPlatformCerts(ctx context.Context, hcp *hyperv1.HostedControlPlane, p *pki.PKIParams, createOrUpdate upsert.CreateOrUpdateFN, rootCASecret *corev1.Secret) error {
	awsPodIdentityWebhookServingCert := manifests.AWSPodIdentityWebhookServingCert(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, awsPodIdentityWebhookServingCert, func() error {
		return pki.ReconcileAWSPodIdentityWebhookServingCert(awsPodIdentityWebhookServingCert, rootCASecret, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile %s secret: %w", awsPodIdentityWebhookServingCert.Name, err)
	}

	awsEBSCsiDriverOperatorMetricsService := manifests.AWSEBSCsiDriverOperatorMetricsService(hcp.Namespace)
	if err := r.Get(ctx, client.ObjectKeyFromObject(awsEBSCsiDriverOperatorMetricsService), awsEBSCsiDriverOperatorMetricsService); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to retrieve aws-ebs-csi-driver-operator-metrics service: %w", err)
		}
	}

	if hasServiceCAAnnotation := doesServiceHaveServiceCAAnnotation(awsEBSCsiDriverOperatorMetricsService); !hasServiceCAAnnotation {
		awsEBSCsiDriverOperatorServingCert := manifests.AWSEBSCsiDriverOperatorServingCert(hcp.Namespace)

		if err := removeServiceCASecret(ctx, r.Client, awsEBSCsiDriverOperatorServingCert); err != nil {
			return fmt.Errorf("failed to remove service CA secret for aws-ebs-csi-driver-operator: %w", err)
		}

		if _, err := createOrUpdate(ctx, r, awsEBSCsiDriverOperatorServingCert, func() error {
			return pki.ReconcileAWSEBSCsiDriverOperatorMetricsServingCertSecret(awsEBSCsiDriverOperatorServingCert, rootCASecret, p.OwnerRef)
		}); err != nil {
			return fmt.Errorf("failed to reconcile aws ebs csi driver operator serving cert: %w", err)
		}
	}

	awsEBSCsiDriverControllerMetricsService := manifests.AWSEBSCsiDriverControllerMetricsService(hcp.Namespace)
	if err := r.Get(ctx, client.ObjectKeyFromObject(awsEBSCsiDriverControllerMetricsService), awsEBSCsiDriverControllerMetricsService); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to retrieve aws-ebs-csi-driver-controller-metrics service: %w", err)
		}
	}

	if hasServiceCAAnnotation := doesServiceHaveServiceCAAnnotation(awsEBSCsiDriverControllerMetricsService); !hasServiceCAAnnotation {
		awsEBSCsiDriverControllerMetricsServingCert := manifests.AWSEBSCsiDriverControllerMetricsServingCert(hcp.Namespace)

		if err := removeServiceCASecret(ctx, r.Client, awsEBSCsiDriverControllerMetricsServingCert); err != nil {
			return err
		}

		if _, err := createOrUpdate(ctx, r, awsEBSCsiDriverControllerMetricsServingCert, func() error {
			return pki.ReconcileAWSEBSCsiDriverControllerMetricsServingCertSecret(awsEBSCsiDriverControllerMetricsServingCert, rootCASecret, p.OwnerRef)
		}); err != nil {
			return fmt.Errorf("failed to reconcile aws ebs csi driver controller metrics serving cert: %w", err)
		}
	}

	return nil
}

// reconcileGCPPlatformCerts reconciles the metrics serving-cert secrets for the GCP PD CSI
// driver operator and controller.
//
// csi-operator stamps the service.beta.openshift.io/serving-cert-secret-name annotation on the
// GCP PD CSI metrics Services unconditionally. On a GKE management cluster there is no
// service-ca-operator to honor that annotation, so self-sign unconditionally.
func (r *HostedControlPlaneReconciler) reconcileGCPPlatformCerts(ctx context.Context, hcp *hyperv1.HostedControlPlane, p *pki.PKIParams, createOrUpdate upsert.CreateOrUpdateFN, rootCASecret *corev1.Secret) error {
	gcpWorkloadIdentityFederationWebhookServingCert := manifests.GCPWorkloadIdentityFederationWebhookServingCert(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, gcpWorkloadIdentityFederationWebhookServingCert, func() error {
		return pki.ReconcileGCPWorkloadIdentityFederationWebhookServingCert(gcpWorkloadIdentityFederationWebhookServingCert, rootCASecret, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile %s secret: %w", gcpWorkloadIdentityFederationWebhookServingCert.Name, err)
	}

	gcpPDCsiDriverOperatorServingCert := manifests.GCPPDCsiDriverOperatorServingCert(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, gcpPDCsiDriverOperatorServingCert, func() error {
		return pki.ReconcileGCPPDCsiDriverOperatorMetricsServingCertSecret(gcpPDCsiDriverOperatorServingCert, rootCASecret, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile gcp pd csi driver operator serving cert: %w", err)
	}

	gcpPDCsiDriverControllerMetricsServingCert := manifests.GCPPDCsiDriverControllerMetricsServingCert(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, gcpPDCsiDriverControllerMetricsServingCert, func() error {
		return pki.ReconcileGCPPDCsiDriverControllerMetricsServingCertSecret(gcpPDCsiDriverControllerMetricsServingCert, rootCASecret, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile gcp pd csi driver controller metrics serving cert: %w", err)
	}

	return nil
}

func (r *HostedControlPlaneReconciler) reconcileAzurePlatformCerts(ctx context.Context, hcp *hyperv1.HostedControlPlane, p *pki.PKIParams, createOrUpdate upsert.CreateOrUpdateFN, rootCASecret *corev1.Secret) error {
	azureWorkloadIdentityWebhookServingCert := manifests.AzureWorkloadIdentityWebhookServingCert(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, azureWorkloadIdentityWebhookServingCert, func() error {
		return pki.ReconcileAzureWorkloadIdentityWebhookServingCert(azureWorkloadIdentityWebhookServingCert, rootCASecret, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile %s secret: %w", azureWorkloadIdentityWebhookServingCert.Name, err)
	}

	AzureDiskCsiDriverOperatorServingCert := manifests.AzureDiskCSIDriverOperatorServingCertSecret(hcp.Namespace)
	AzureDiskCsiDriverOperatorService := manifests.AzureDiskCSIDriverOperatorMetricsService(hcp.Namespace)
	if err := removeServiceCAAnnotationAndSecret(ctx, r.Client, AzureDiskCsiDriverOperatorService, AzureDiskCsiDriverOperatorServingCert); err != nil {
		r.Log.Error(err, "failed to remove service ca annotation and secret: %w")
	}
	if _, err := createOrUpdate(ctx, r, AzureDiskCsiDriverOperatorServingCert, func() error {
		z := pki.ReconcileAzureDiskCsiDriverOperatorMetricsServingCertSecret(AzureDiskCsiDriverOperatorServingCert, rootCASecret, p.OwnerRef)
		return z
	}); err != nil {
		return fmt.Errorf("failed to reconcile azure-disk csi driver operator serving cert: %w", err)
	}

	azureDiskCsiDriverControllerMetricsService := manifests.AzureDiskCsiDriverControllerMetricsService(hcp.Namespace)
	if err := r.Get(ctx, client.ObjectKeyFromObject(azureDiskCsiDriverControllerMetricsService), azureDiskCsiDriverControllerMetricsService); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to retrieve azure-disk-csi-driver-controller-metrics service: %w", err)
		}
	}

	if hasServiceCAAnnotation := doesServiceHaveServiceCAAnnotation(azureDiskCsiDriverControllerMetricsService); !hasServiceCAAnnotation {
		azureDiskCsiDriverControllerMetricsServingCert := manifests.AzureDiskCsiDriverControllerMetricsServingCert(hcp.Namespace)

		if err := removeServiceCASecret(ctx, r.Client, azureDiskCsiDriverControllerMetricsServingCert); err != nil {
			return err
		}

		if _, err := createOrUpdate(ctx, r, azureDiskCsiDriverControllerMetricsServingCert, func() error {
			return pki.ReconcileAzureDiskCsiDriverControllerMetricsServingCertSecret(azureDiskCsiDriverControllerMetricsServingCert, rootCASecret, p.OwnerRef)
		}); err != nil {
			return fmt.Errorf("failed to reconcile azure disk csi driver controller metrics serving cert: %w", err)
		}
	}

	AzureFileCsiDriverOperatorServingCert := manifests.AzureFileCSIDriverOperatorServingCertSecret(hcp.Namespace)
	AzureFileCsiDriverOperatorService := manifests.AzureFileCSIDriverOperatorMetricsService(hcp.Namespace)
	if err := removeServiceCAAnnotationAndSecret(ctx, r.Client, AzureFileCsiDriverOperatorService, AzureFileCsiDriverOperatorServingCert); err != nil {
		r.Log.Error(err, "failed to remove service ca annotation and secret: %w")
	}
	if _, err := createOrUpdate(ctx, r, AzureFileCsiDriverOperatorServingCert, func() error {
		z := pki.ReconcileAzureFileCsiDriverOperatorMetricsServingCertSecret(AzureFileCsiDriverOperatorServingCert, rootCASecret, p.OwnerRef)
		return z
	}); err != nil {
		return fmt.Errorf("failed to reconcile azure-file csi driver operator serving cert: %w", err)
	}

	azureFileCsiDriverControllerMetricsService := manifests.AzureFileCsiDriverControllerMetricsService(hcp.Namespace)
	if err := r.Get(ctx, client.ObjectKeyFromObject(azureFileCsiDriverControllerMetricsService), azureFileCsiDriverControllerMetricsService); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to retrieve azure-file-csi-driver-controller-metrics service: %w", err)
		}
	}

	if hasServiceCAAnnotation := doesServiceHaveServiceCAAnnotation(azureFileCsiDriverControllerMetricsService); !hasServiceCAAnnotation {
		azureFileCsiDriverControllerMetricsServingCert := manifests.AzureFileCsiDriverControllerMetricsServingCert(hcp.Namespace)

		if err := removeServiceCASecret(ctx, r.Client, azureFileCsiDriverControllerMetricsServingCert); err != nil {
			return err
		}

		if _, err := createOrUpdate(ctx, r, azureFileCsiDriverControllerMetricsServingCert, func() error {
			return pki.ReconcileAzureFileCsiDriverControllerMetricsServingCertSecret(azureFileCsiDriverControllerMetricsServingCert, rootCASecret, p.OwnerRef)
		}); err != nil {
			return fmt.Errorf("failed to reconcile azure file csi driver controller metrics serving cert: %w", err)
		}
	}

	return nil
}

func (r *HostedControlPlaneReconciler) reconcileRootCAAndConfigMap(ctx context.Context, hcp *hyperv1.HostedControlPlane, p *pki.PKIParams, createOrUpdate upsert.CreateOrUpdateFN) (*corev1.Secret, error) {
	rootCASecret := manifests.RootCASecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, rootCASecret, func() error {
		return pki.ReconcileRootCA(rootCASecret, p.OwnerRef)
	}); err != nil {
		return nil, fmt.Errorf("failed to reconcile root CA: %w", err)
	}

	var observedDefaultIngressCert *corev1.ConfigMap
	if capabilities.IsIngressCapabilityEnabled(hcp.Spec.Capabilities) {
		observedDefaultIngressCert = manifests.IngressObservedDefaultIngressCertCA(hcp.Namespace)
		if err := r.Get(ctx, client.ObjectKeyFromObject(observedDefaultIngressCert), observedDefaultIngressCert); err != nil {
			if !apierrors.IsNotFound(err) {
				return nil, fmt.Errorf("failed to get observed default ingress cert: %w", err)
			}
			observedDefaultIngressCert = nil
		}
	}
	namedCertCAs, err := r.getNamedCertificateCAs(ctx, hcp)
	if err != nil {
		return nil, fmt.Errorf("failed to get named certificate CAs: %w", err)
	}

	rootCAConfigMap := manifests.RootCAConfigMap(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, rootCAConfigMap, func() error {
		return pki.ReconcileRootCAConfigMap(rootCAConfigMap, p.OwnerRef, rootCASecret, observedDefaultIngressCert, namedCertCAs...)
	}); err != nil {
		return nil, fmt.Errorf("failed to reconcile root CA configmap: %w", err)
	}

	return rootCASecret, nil
}

func (r *HostedControlPlaneReconciler) reconcileTrustedCABundle(ctx context.Context, hcp *hyperv1.HostedControlPlane, createOrUpdate upsert.CreateOrUpdateFN) (*corev1.ConfigMap, error) {
	var userCABundles []client.ObjectKey
	if hcp.Spec.AdditionalTrustBundle != nil {
		userCABundles = append(userCABundles, client.ObjectKey{Namespace: hcp.Namespace, Name: hcp.Spec.AdditionalTrustBundle.Name})
	}
	if hcp.Spec.Configuration != nil && hcp.Spec.Configuration.Proxy != nil && hcp.Spec.Configuration.Proxy.TrustedCA.Name != "" {
		userCABundles = append(userCABundles, client.ObjectKey{Namespace: hcp.Namespace, Name: hcp.Spec.Configuration.Proxy.TrustedCA.Name})
	}

	trustedCABundle := manifests.TrustedCABundleConfigMap(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, trustedCABundle, func() error {
		return r.reconcileManagedTrustedCABundle(ctx, trustedCABundle, userCABundles)
	}); err != nil {
		return nil, fmt.Errorf("failed to reconcile managed UserCA configMap: %w", err)
	}
	return trustedCABundle, nil
}

func (r *HostedControlPlaneReconciler) reconcileIgnitionCerts(ctx context.Context, hcp *hyperv1.HostedControlPlane, p *pki.PKIParams, createOrUpdate upsert.CreateOrUpdateFN, rootCASecret *corev1.Secret) error {
	if _, exists := hcp.Annotations[hyperv1.DisableIgnitionServerAnnotation]; exists {
		return nil
	}
	machineConfigServerCert := manifests.MachineConfigServerCert(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, machineConfigServerCert, func() error {
		return pki.ReconcileMachineConfigServerCert(machineConfigServerCert, rootCASecret, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile machine config server cert secret: %w", err)
	}
	if hcp.Spec.Platform.Type != hyperv1.IBMCloudPlatform {
		ignitionServerCert := manifests.IgnitionServerCertSecret(hcp.Namespace)
		if _, err := createOrUpdate(ctx, r, ignitionServerCert, func() error {
			return pki.ReconcileIgnitionServerCertSecret(ignitionServerCert, rootCASecret, p.OwnerRef)
		}); err != nil {
			return fmt.Errorf("failed to reconcile ignition server cert: %w", err)
		}
	}
	return nil
}

// reconcilePreInfraPKI reconciles the subset of PKI that does not depend on
// external load balancer hostnames so etcd, ignition-server, and MCS configs
// can bootstrap before InfrastructureStatus reports ready.
func (r *HostedControlPlaneReconciler) reconcilePreInfraPKI(ctx context.Context, hcp *hyperv1.HostedControlPlane, createOrUpdate upsert.CreateOrUpdateFN) error {
	p := pki.NewPKIParams(hcp, "", "", "")

	rootCASecret, err := r.reconcileRootCAAndConfigMap(ctx, hcp, p, createOrUpdate)
	if err != nil {
		return err
	}

	if err := r.reconcileEtcdCerts(ctx, hcp, p, createOrUpdate); err != nil {
		return err
	}

	totalKASClientCABundle := pkimanifests.TotalKASClientCABundle(hcp.Namespace)
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(totalKASClientCABundle), totalKASClientCABundle); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to fetch KAS total client CA bundle: %w", err)
	}
	if err := r.setupKASClientSigners(ctx, hcp, p, createOrUpdate, rootCASecret, totalKASClientCABundle); err != nil {
		return err
	}

	if _, err := r.reconcileTrustedCABundle(ctx, hcp, createOrUpdate); err != nil {
		return err
	}

	serviceAccountSigningKeySecret := manifests.ServiceAccountSigningKeySecret(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, serviceAccountSigningKeySecret, func() error {
		return pki.ReconcileServiceAccountSigningKeySecret(serviceAccountSigningKeySecret, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile api server service account key secret: %w", err)
	}

	return r.reconcileIgnitionCerts(ctx, hcp, p, createOrUpdate, rootCASecret)
}

func (r *HostedControlPlaneReconciler) reconcilePKI(ctx context.Context, hcp *hyperv1.HostedControlPlane, infraStatus infra.InfrastructureStatus, createOrUpdate upsert.CreateOrUpdateFN) error {
	p := pki.NewPKIParams(hcp, infraStatus.APIHost, infraStatus.OAuthHost, infraStatus.KonnectivityHost)

	rootCASecret, err := r.reconcileRootCAAndConfigMap(ctx, hcp, p, createOrUpdate)
	if err != nil {
		return err
	}

	if err := r.reconcileEtcdCerts(ctx, hcp, p, createOrUpdate); err != nil {
		return err
	}

	if err := r.reconcileKASCerts(ctx, hcp, p, createOrUpdate, rootCASecret); err != nil {
		return err
	}

	if err := r.reconcileOpenshiftCerts(ctx, hcp, p, createOrUpdate, rootCASecret); err != nil {
		return err
	}

	if err := r.reconcileKonnectivityCerts(ctx, hcp, p, createOrUpdate); err != nil {
		return err
	}

	if capabilities.IsIngressCapabilityEnabled(hcp.Spec.Capabilities) {
		ingressCert := manifests.IngressCert(hcp.Namespace)
		if _, err := createOrUpdate(ctx, r, ingressCert, func() error {
			return pki.ReconcileIngressCert(ingressCert, rootCASecret, p.OwnerRef, p.IngressSubdomain)
		}); err != nil {
			return fmt.Errorf("failed to reconcile ingress cert secret: %w", err)
		}
	}

	trustedCABundle, err := r.reconcileTrustedCABundle(ctx, hcp, createOrUpdate)
	if err != nil {
		return err
	}

	if reconcilerpolicy.HCPOAuthEnabled(hcp) {
		if err := r.reconcileOAuthCerts(ctx, hcp, p, createOrUpdate, rootCASecret, trustedCABundle); err != nil {
			return err
		}
	}

	if err := r.reconcileIgnitionCerts(ctx, hcp, p, createOrUpdate, rootCASecret); err != nil {
		return err
	}

	if err := r.reconcileOLMAndMiscCerts(ctx, hcp, p, createOrUpdate, rootCASecret); err != nil {
		return err
	}

	if err := r.reconcileNetworkServingCerts(ctx, hcp, p, createOrUpdate, rootCASecret); err != nil {
		return err
	}

	return r.reconcilePlatformSpecificCerts(ctx, hcp, p, createOrUpdate, rootCASecret)
}

// reconcilePlatformSpecificCerts dispatches to the platform-specific PKI reconciliation logic, if any,
// for the given HostedControlPlane's platform type.
func (r *HostedControlPlaneReconciler) reconcilePlatformSpecificCerts(ctx context.Context, hcp *hyperv1.HostedControlPlane, p *pki.PKIParams, createOrUpdate upsert.CreateOrUpdateFN, rootCASecret *corev1.Secret) error {
	switch hcp.Spec.Platform.Type {
	case hyperv1.AWSPlatform:
		return r.reconcileAWSPlatformCerts(ctx, hcp, p, createOrUpdate, rootCASecret)
	case hyperv1.AzurePlatform:
		return r.reconcileAzurePlatformCerts(ctx, hcp, p, createOrUpdate, rootCASecret)
	case hyperv1.GCPPlatform:
		return r.reconcileGCPPlatformCerts(ctx, hcp, p, createOrUpdate, rootCASecret)
	}
	return nil
}

// getNamedCertificateCAs extracts CA certificates from named certificate Secrets
// so they can be included in the root-ca ConfigMap and ultimately propagated to
// the guest cluster's kube-root-ca.crt trust bundle.
//
// CA certificates are collected from both the tls.crt chain (non-leaf CA
// certs) and the ca.crt key (if present), merging both sources. This covers
// Secrets where the chain and the root CA are split across the two keys.
// If neither source provides a valid CA, a warning is logged.
func (r *HostedControlPlaneReconciler) getNamedCertificateCAs(ctx context.Context, hcp *hyperv1.HostedControlPlane) ([]*corev1.Secret, error) {
	if hcp.Spec.Configuration == nil {
		return nil, nil
	}
	var namedCertCAs []*corev1.Secret
	for _, namedCert := range hcp.Spec.Configuration.GetNamedCertificates() {
		if namedCert.ServingCertificate.Name == "" {
			continue
		}
		certSecret := &corev1.Secret{}
		if err := r.Get(ctx, client.ObjectKey{
			Namespace: hcp.Namespace,
			Name:      namedCert.ServingCertificate.Name,
		}, certSecret); err != nil {
			// Return an error for all failures including NotFound so we
			// never publish a root-ca ConfigMap with an incomplete CA
			// bundle. The controller will requeue and the existing
			// ConfigMap stays intact until all configured Secrets are
			// available.
			return nil, fmt.Errorf("failed to get named certificate secret %s: %w", namedCert.ServingCertificate.Name, err)
		}
		// Extract CAs from the tls.crt chain (non-leaf certificates)
		// and also from ca.crt if present, merging both sources so that
		// a Secret with leaf+intermediate in tls.crt and the root in
		// ca.crt contributes the full trust chain.
		caCerts := pki.ExtractCACertificatesFromChain(certSecret.Data[corev1.TLSCertKey])
		if caData, ok := certSecret.Data[certs.CASignerCertMapKey]; ok && len(caData) > 0 {
			caCerts = append(caCerts, pki.FilterCACertificates(caData)...)
		}
		if len(caCerts) > 0 {
			namedCertCAs = append(namedCertCAs, &corev1.Secret{
				Data: map[string][]byte{
					certs.CASignerCertMapKey: caCerts,
				},
			})
		} else {
			r.Log.Info("Named certificate secret has no valid CA certificate in tls.crt chain or ca.crt; its signer will not be included in the root-ca trust bundle",
				"secret", namedCert.ServingCertificate.Name)
		}
	}
	return namedCertCAs, nil
}

func (r *HostedControlPlaneReconciler) reconcileUnmanagedEtcd(ctx context.Context, hcp *hyperv1.HostedControlPlane, createOrUpdate upsert.CreateOrUpdateFN) error {
	// reconcile client secret over
	if hcp.Spec.Etcd.Unmanaged == nil || len(hcp.Spec.Etcd.Unmanaged.TLS.ClientSecret.Name) == 0 || len(hcp.Spec.Etcd.Unmanaged.Endpoint) == 0 {
		return fmt.Errorf("etcd metadata not specified for unmanaged deployment")
	}
	r.Log.Info("Retrieving tls secret", "name", hcp.Spec.Etcd.Unmanaged.TLS.ClientSecret.Name)
	var src corev1.Secret
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: hcp.GetNamespace(), Name: hcp.Spec.Etcd.Unmanaged.TLS.ClientSecret.Name}, &src); err != nil {
		return fmt.Errorf("failed to get etcd client cert %s: %w", hcp.Spec.Etcd.Unmanaged.TLS.ClientSecret.Name, err)
	}
	if _, ok := src.Data["etcd-client.crt"]; !ok {
		return fmt.Errorf("etcd secret %s does not have client cert", hcp.Spec.Etcd.Unmanaged.TLS.ClientSecret.Name)
	}
	if _, ok := src.Data["etcd-client.key"]; !ok {
		return fmt.Errorf("etcd secret %s does not have client key", hcp.Spec.Etcd.Unmanaged.TLS.ClientSecret.Name)
	}
	if _, ok := src.Data["etcd-client-ca.crt"]; !ok {
		return fmt.Errorf("etcd secret %s does not have client ca", hcp.Spec.Etcd.Unmanaged.TLS.ClientSecret.Name)
	}
	kubeComponentEtcdClientSecret := manifests.EtcdClientSecret(hcp.GetNamespace())
	r.Log.Info("Reconciling openshift control plane etcd client tls secret", "name", kubeComponentEtcdClientSecret.Name)
	_, err := createOrUpdate(ctx, r.Client, kubeComponentEtcdClientSecret, func() error {
		if kubeComponentEtcdClientSecret.Data == nil {
			kubeComponentEtcdClientSecret.Data = map[string][]byte{}
		}
		kubeComponentEtcdClientSecret.Data = src.Data
		kubeComponentEtcdClientSecret.Type = corev1.SecretTypeOpaque
		return nil
	})
	return err
}

func (r *HostedControlPlaneReconciler) cleanupOldKonnectivityServerDeployment(ctx context.Context, hcp *hyperv1.HostedControlPlane) error {
	serverDeployment := manifests.KonnectivityServerDeployment(hcp.Namespace)
	// Remove the konnectivity-server deployment if it exists
	if _, err := k8sutil.DeleteIfNeeded(ctx, r, serverDeployment); err != nil {
		return fmt.Errorf("failed to remove konnectivity-server deployment: %w", err)
	}
	return nil
}

func (r *HostedControlPlaneReconciler) cleanupOldPKIOperatorDeployment(ctx context.Context, hcp *hyperv1.HostedControlPlane) error {
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pkioperatorv2.ComponentName,
			Namespace: hcp.Namespace,
		},
	}
	// Remove the pki-operator deployment if it exists with outdated selector.
	if _, err := k8sutil.DeleteIfNeededWithPredicate(ctx, r, deployment, func(d *appsv1.Deployment) bool {
		return d.Spec.Selector != nil && d.Spec.Selector.MatchLabels["name"] == "control-plane-pki-operator"
	}); err != nil {
		return fmt.Errorf("failed to remove pki-operator deployment: %w", err)
	}
	return nil
}

func (r *HostedControlPlaneReconciler) cleanupOldRedHatMarketplaceCatalogResources(ctx context.Context, hcp *hyperv1.HostedControlPlane) error {
	oldResources := []client.Object{
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: "redhat-marketplace-catalog"}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: "redhat-marketplace-catalog"}},
		&hyperv1.ControlPlaneComponent{ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: "redhat-marketplace-catalog"}},
	}
	for _, resource := range oldResources {
		if _, err := k8sutil.DeleteIfNeeded(ctx, r.Client, resource); err != nil {
			return fmt.Errorf("failed to delete %T %s: %w", resource, resource.GetName(), err)
		}
	}
	return nil
}

func (r *HostedControlPlaneReconciler) reconcileValidIDPConfigurationCondition(ctx context.Context, hcp *hyperv1.HostedControlPlane, releaseImageProvider imageprovider.ReleaseImageProvider, oauthHost string, oauthPort int32) error {
	p := oauth.NewOAuthServerParams(hcp, releaseImageProvider, oauthHost, oauthPort, r.SetDefaultSecurityContext)

	// The condition below is evaluated from the spec at this generation. If the spec
	// changes before we patch, the evaluation is stale and must not be applied blindly.
	// Note: p.OauthConfigOverrides is derived from IDP-override annotations, which don't
	// bump Generation — an annotation-only change in this window isn't caught by this guard.
	evaluatedGeneration := hcp.Generation

	// Report any IDP configuration errors as a condition on the HCP
	new := metav1.Condition{
		Type:    string(hyperv1.ValidIDPConfiguration),
		Status:  metav1.ConditionTrue,
		Reason:  "IDPConfigurationValid",
		Message: "Identity provider configuration is valid",
	}
	if _, _, err := oauth.ConvertIdentityProviders(ctx, p.IdentityProviders(), p.OauthConfigOverrides, r, hcp.Namespace); err != nil {
		// Report the error in a condition on the HCP
		r.Log.Error(err, "failed to initialize identity providers")
		new = metav1.Condition{
			Type:    string(hyperv1.ValidIDPConfiguration),
			Status:  metav1.ConditionFalse,
			Reason:  "IDPConfigurationError",
			Message: fmt.Sprintf("failed to initialize identity providers: %v", err),
		}
	}
	if err := statuspatching.PatchStatus(ctx, r.Client, hcp, func() error {
		if hcp.Generation != evaluatedGeneration {
			return fmt.Errorf("hcp generation changed from %d to %d while evaluating IDP configuration, requeueing to re-evaluate", evaluatedGeneration, hcp.Generation)
		}
		meta.SetStatusCondition(&hcp.Status.Conditions, new)
		return nil
	}); err != nil {
		return fmt.Errorf("failed to patch valid IDP configuration condition: %w", err)
	}
	return nil
}

func (r *HostedControlPlaneReconciler) cleanupClusterNetworkOperatorResources(ctx context.Context, hcp *hyperv1.HostedControlPlane, hasRouteCap bool) error {
	// Clean up ovnkube-sbdb Route if exists
	if hasRouteCap {
		if _, err := k8sutil.DeleteIfNeeded(ctx, r.Client, manifests.OVNKubeSBDBRoute(hcp.Namespace)); err != nil {
			return fmt.Errorf("failed to clean up ovnkube-sbdb route: %w", err)
		}
	}

	// Clean up ovnkube-master-external Service if exists
	if _, err := k8sutil.DeleteIfNeeded(ctx, r.Client, manifests.MasterExternalService(hcp.Namespace)); err != nil {
		return fmt.Errorf("failed to clean up ovnkube-master-external service: %w", err)
	}

	// Clean up ovnkube-master-internal Service if exists
	if _, err := k8sutil.DeleteIfNeeded(ctx, r.Client, manifests.MasterInternalService(hcp.Namespace)); err != nil {
		return fmt.Errorf("failed to clean up ovnkube-master-internal service: %w", err)
	}

	return nil
}

func (r *HostedControlPlaneReconciler) reconcileEarlyIgnitionBootstrapResources(cpContext component.ControlPlaneContext) {
	// Seed bootstrap-kubeconfig and platform cloud-config ConfigMaps before CPOv2
	// components (which gate on etcd/kube-apiserver) so ignition-server can generate
	// node payloads in parallel with control plane startup. Errors are logged rather
	// than returned so missing external PKI/secrets never block etcd or KAS startup;
	// the owning component reconciles these resources normally once ready.
	if err := kasv2.ReconcileBootstrapKubeconfig(cpContext); err != nil {
		r.Log.Error(err, "Failed to seed bootstrap-kubeconfig early; will retry via kube-apiserver component")
	}
	if err := azureccmv2.ReconcileCloudConfig(cpContext); err != nil {
		r.Log.Error(err, "Failed to seed azure-cloud-config early; will retry via azure-cloud-controller-manager component")
	}
	if err := openstackccmv2.ReconcileCloudConfig(cpContext); err != nil {
		r.Log.Error(err, "Failed to seed openstack-cloud-config early; will retry via openstack-cloud-controller-manager component")
	}
}

func (r *HostedControlPlaneReconciler) reconcileIgnitionServerConfigs(ctx context.Context, hcp *hyperv1.HostedControlPlane, createOrUpdate upsert.CreateOrUpdateFN) error {
	// Reconcile core ignition config
	r.Log.Info("Reconciling core ignition config")
	if err := r.reconcileCoreIgnitionConfig(ctx, hcp, createOrUpdate); err != nil {
		return fmt.Errorf("failed to reconcile core ignition config: %w", err)
	}

	// Reconcile machine config server config
	r.Log.Info("Reconciling machine config server config")
	if err := r.reconcileMachineConfigServerConfig(ctx, hcp, createOrUpdate); err != nil {
		return fmt.Errorf("failed to reconcile mcs config: %w", err)
	}
	return nil
}

func (r *HostedControlPlaneReconciler) reconcileMachineConfigServerConfig(ctx context.Context, hcp *hyperv1.HostedControlPlane, createOrUpdate upsert.CreateOrUpdateFN) error {
	if hcp.Status.ControlPlaneEndpoint.Host == "" || hcp.Status.ControlPlaneEndpoint.Port == 0 {
		return fmt.Errorf("control plane endpoint is not ready yet (host=%q, port=%d)", hcp.Status.ControlPlaneEndpoint.Host, hcp.Status.ControlPlaneEndpoint.Port)
	}

	rootCA := manifests.RootCASecret(hcp.Namespace)
	if err := r.Get(ctx, client.ObjectKeyFromObject(rootCA), rootCA); err != nil {
		return fmt.Errorf("failed to get root ca: %w", err)
	}

	pullSecret := common.PullSecret(hcp.Namespace)
	if err := r.Get(ctx, client.ObjectKeyFromObject(pullSecret), pullSecret); err != nil {
		return fmt.Errorf("failed to get pull secret: %w", err)
	}

	trustedCABundle := manifests.TrustedCABundleConfigMap(hcp.Namespace)
	if err := r.Get(ctx, client.ObjectKeyFromObject(trustedCABundle), trustedCABundle); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get trustedCABundle: %w", err)
	}

	kubeletClientCA := manifests.KubeletClientCABundle(hcp.Namespace)
	if err := r.Get(ctx, client.ObjectKeyFromObject(kubeletClientCA), kubeletClientCA); err != nil {
		return fmt.Errorf("failed to get root kubelet client CA: %w", err)
	}

	p, err := mcs.NewMCSParams(hcp, rootCA, pullSecret, trustedCABundle, kubeletClientCA)
	if err != nil {
		return fmt.Errorf("failed to initialize machine config server parameters config: %w", err)
	}

	cm := manifests.MachineConfigServerConfig(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, cm, func() error {
		return mcs.ReconcileMachineConfigServerConfig(cm, p)
	}); err != nil {
		return fmt.Errorf("failed to reconcile machine config server config: %w", err)
	}
	return nil
}

func (r *HostedControlPlaneReconciler) reconcileManagedTrustedCABundle(ctx context.Context, trustedCABundle *corev1.ConfigMap, caBundleConfigMaps []client.ObjectKey) error {
	caBundles := make([]string, len(caBundleConfigMaps))
	for _, key := range caBundleConfigMaps {
		cm := &corev1.ConfigMap{}
		if err := r.Get(ctx, key, cm); err != nil {
			return fmt.Errorf("failed to get configMap %s: %w", key.Name, err)
		}
		data, hasData := cm.Data[certs.UserCABundleMapKey]
		if !hasData {
			return fmt.Errorf("configMap %s must have a %s key", cm.Name, certs.UserCABundleMapKey)
		}

		caBundles = append(caBundles, data)
	}

	trustedCABundle.Data = make(map[string]string)
	trustedCABundle.Data[certs.UserCABundleMapKey] = strings.Join(caBundles, "")

	return nil
}

func (r *HostedControlPlaneReconciler) reconcileCoreIgnitionConfig(ctx context.Context, hcp *hyperv1.HostedControlPlane, createOrUpdate upsert.CreateOrUpdateFN) error {
	// With the re-architected ignition system, each IgnitionPayload consumer renders the core
	// MachineConfigs (FIPS, worker SSH, image digest mirrors) per pool, so a control-plane upgrade
	// never changes a pool's rollout inputs. The CPO's per-HostedControlPlane copies have no reader
	// then; stand them down, the same feature-set mutual exclusion as the ignition-server components.
	if featuregates.Gate().Enabled(featuregates.IgnitionPayloadSystem) {
		return r.removeCoreIgnitionConfig(ctx, hcp.Namespace)
	}

	sshKey := ""
	if len(hcp.Spec.SSHKey.Name) > 0 {
		var sshKeySecret corev1.Secret
		err := r.Client.Get(ctx, client.ObjectKey{Namespace: hcp.Namespace, Name: hcp.Spec.SSHKey.Name}, &sshKeySecret)
		if err != nil {
			return fmt.Errorf("failed to get SSH key secret %s: %w", hcp.Spec.SSHKey.Name, err)
		}
		data, hasSSHKeyData := sshKeySecret.Data["id_rsa.pub"]
		if !hasSSHKeyData {
			return fmt.Errorf("SSH key secret %s is missing the id_rsa.pub key", hcp.Spec.SSHKey.Name)
		}
		sshKey = string(data)
	}

	p := ignition.NewIgnitionConfigParams(hcp, sshKey)

	fipsConfig := manifests.IgnitionFIPSConfig(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, fipsConfig, func() error {
		return ignition.ReconcileFIPSIgnitionConfig(fipsConfig, p.OwnerRef, p.FIPSEnabled)
	}); err != nil {
		return fmt.Errorf("failed to reconcile fips ignition config: %w", err)
	}

	sshKeyConfig := manifests.IgnitionWorkerSSHConfig(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r, sshKeyConfig, func() error {
		return ignition.ReconcileWorkerSSHIgnitionConfig(sshKeyConfig, p.OwnerRef, sshKey)
	}); err != nil {
		return fmt.Errorf("failed to reconcile ssh key ignition config: %w", err)
	}

	// Ensure the imageDigestMirrorSet configmap has been removed if no longer needed
	imageContentPolicyIgnitionConfig := manifests.ImageContentPolicyIgnitionConfig(hcp.GetNamespace())
	if !p.HasImageMirrorPolicies {
		_, err := k8sutil.DeleteIfNeeded(ctx, r.Client, imageContentPolicyIgnitionConfig)
		if err != nil {
			return fmt.Errorf("failed to delete image content source policy configuration configmap: %w", err)
		}

		return nil
	}

	// ImageDigestMirrorSet is only applicable for release image versions >= 4.13
	r.Log.Info("Reconciling ImageDigestMirrorSet")
	imageDigestMirrorSet := globalconfig.ImageDigestMirrorSet()
	if err := globalconfig.ReconcileImageDigestMirrors(imageDigestMirrorSet, hcp); err != nil {
		return fmt.Errorf("failed to reconcile image content policy: %w", err)
	}

	if _, err := createOrUpdate(ctx, r, imageContentPolicyIgnitionConfig, func() error {
		return ignition.ReconcileImageSourceMirrorsIgnitionConfigFromIDMS(imageContentPolicyIgnitionConfig, p.OwnerRef, imageDigestMirrorSet)
	}); err != nil {
		return fmt.Errorf("failed to reconcile image content source policy ignition config: %w", err)
	}

	return nil
}

// removeCoreIgnitionConfig deletes the CPO's core ignition ConfigMaps, if present.
func (r *HostedControlPlaneReconciler) removeCoreIgnitionConfig(ctx context.Context, namespace string) error {
	for _, cm := range []*corev1.ConfigMap{
		manifests.IgnitionFIPSConfig(namespace),
		manifests.IgnitionWorkerSSHConfig(namespace),
		manifests.ImageContentPolicyIgnitionConfig(namespace),
	} {
		if _, err := k8sutil.DeleteIfNeeded(ctx, r.Client, cm); err != nil {
			return fmt.Errorf("failed to delete core ignition config %s: %w", cm.Name, err)
		}
	}
	return nil
}

func (r *HostedControlPlaneReconciler) cleanupOldRouterResources(ctx context.Context, hcp *hyperv1.HostedControlPlane) error {
	oldRouterResources := []client.Object{
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: "private-router"}},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: "private-router"}},
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: "private-router"}},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: "private-router"}},
		manifests.RouterTemplateConfigMap(hcp.Namespace),
		manifests.RouterServiceAccount(hcp.Namespace),
		manifests.RouterRole(hcp.Namespace),
		manifests.RouterRoleBinding(hcp.Namespace),
	}
	for _, resource := range oldRouterResources {
		if _, err := k8sutil.DeleteIfNeeded(ctx, r.Client, resource); err != nil {
			return fmt.Errorf("failed to delete %T %s: %w", resource, resource.GetName(), err)
		}
	}

	return nil
}

func (r *HostedControlPlaneReconciler) removeHCPIngressFromRoutes(ctx context.Context, hcp *hyperv1.HostedControlPlane) error {
	if !r.ManagementClusterCapabilities.Has(capabilities.CapabilityRoute) {
		return nil
	}
	routeList := &routev1.RouteList{}
	if err := r.List(ctx, routeList, client.InNamespace(hcp.Namespace)); err != nil {
		return fmt.Errorf("failed to list routes: %w", err)
	}

	for i := range routeList.Items {
		route := &routeList.Items[i]
		if _, hasHCPLabel := route.Labels[netutil.HCPRouteLabel]; hasHCPLabel {
			// Skip routes that should be managed by the HCP router
			continue
		}
		// Only clear ingress entries that correspond to router named "router".
		// This matches the RouterName used by ReconcileRouteStatus in ingress/router.go
		// when the HCP router admits routes. We filter by this specific name to ensure
		// we only remove ingress entries from the HCP router, not from other routers
		// (e.g., the default ingress controller router).
		// The filtering is recomputed inside the PatchStatus closure against whatever is
		// freshly fetched on each retry, rather than a value captured beforehand, so a
		// concurrent ingress write from the actual router controller isn't clobbered.
		if err := statuspatching.PatchStatus(ctx, r.Client, route, func() error {
			filteredIngress := make([]routev1.RouteIngress, 0, len(route.Status.Ingress))
			for _, ingress := range route.Status.Ingress {
				if ingress.RouterName != "router" {
					filteredIngress = append(filteredIngress, ingress)
				}
			}
			route.Status.Ingress = filteredIngress
			return nil
		}); err != nil {
			return fmt.Errorf("failed to clear route %s ingress: %w", route.Name, err)
		}
	}

	return nil
}

// removeServiceCAAnnotationAndSecret will delete Secret 'secret' and
// remove the annotation "service.beta.openshift.io/serving-cert-secret-name"
// from Service 'service' if it contains this annotation.
// This is used to remove Secrets generated by the service-ca in case
// of upgrade, from a control-plane version using service-ca generated certs
// to a version where the service uses HCP controller generated certs.
func removeServiceCAAnnotationAndSecret(ctx context.Context, c client.Client, service *corev1.Service, secret *corev1.Secret) error {
	if err := c.Get(ctx, client.ObjectKeyFromObject(service), service); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get service: %w", err)
		}
	} else {
		_, ok := service.Annotations["service.alpha.openshift.io/serving-cert-secret-name"]
		if ok {
			delete(service.Annotations, "service.alpha.openshift.io/serving-cert-secret-name")
			err := c.Update(ctx, service)
			if err != nil {
				return fmt.Errorf("failed to update service: %w", err)
			}
		}

		_, ok = service.Annotations["service.beta.openshift.io/serving-cert-secret-name"]
		if ok {
			delete(service.Annotations, "service.beta.openshift.io/serving-cert-secret-name")
			err := c.Update(ctx, service)
			if err != nil {
				return fmt.Errorf("failed to update service: %w", err)
			}
		}
	}

	err := removeServiceCASecret(ctx, c, secret)
	if err != nil {
		return err
	}

	return nil
}

func doesServiceHaveServiceCAAnnotation(service *corev1.Service) bool {
	_, ok := service.Annotations["service.alpha.openshift.io/serving-cert-secret-name"]
	if ok {
		return true
	}

	_, ok = service.Annotations["service.beta.openshift.io/serving-cert-secret-name"]
	return ok
}

func removeServiceCASecret(ctx context.Context, c client.Client, secret *corev1.Secret) error {
	if err := c.Get(ctx, client.ObjectKeyFromObject(secret), secret); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get secret: %w", err)
		}
	} else {
		_, ok := secret.Annotations["service.alpha.openshift.io/originating-service-name"]
		if ok {
			_, err := k8sutil.DeleteIfNeeded(ctx, c, secret)
			if err != nil {
				return fmt.Errorf("failed to delete secret generated by service-ca: %w", err)
			}
		}

		_, ok = secret.Annotations["service.beta.openshift.io/originating-service-name"]
		if ok {
			_, err := k8sutil.DeleteIfNeeded(ctx, c, secret)
			if err != nil {
				return fmt.Errorf("failed to delete secret generated by service-ca: %w", err)
			}
		}
	}

	return nil
}

func generateKubeadminPassword() (string, error) {
	const (
		lowerLetters = "abcdefghijkmnopqrstuvwxyz"
		upperLetters = "ABCDEFGHIJKLMNPQRSTUVWXYZ"
		digits       = "23456789"
		all          = lowerLetters + upperLetters + digits
		length       = 23
	)
	var password string
	for i := 0; i < length; i++ {
		n, err := crand.Int(crand.Reader, big.NewInt(int64(len(all))))
		if err != nil {
			return "", err
		}
		newchar := string(all[n.Int64()])
		if password == "" {
			password = newchar
		}
		if i < length-1 {
			n, err = crand.Int(crand.Reader, big.NewInt(int64(len(password)+1)))
			if err != nil {
				return "", err
			}
			j := n.Int64()
			password = password[0:j] + newchar + password[j:]
		}
	}
	pw := []rune(password)
	for _, replace := range []int{5, 11, 17} {
		pw[replace] = '-'
	}
	return string(pw), nil
}

func reconcileKubeadminPasswordSecret(secret *corev1.Secret, hcp *hyperv1.HostedControlPlane, password *string) error {
	ownerRef := config.OwnerRefFrom(hcp)
	ownerRef.ApplyTo(secret)
	existingPassword, exists := secret.Data["password"]
	if !exists || len(existingPassword) == 0 {
		generated, err := generateKubeadminPassword()
		if err != nil {
			return fmt.Errorf("failed to generate kubeadmin password: %w", err)
		}
		*password = generated
		secret.Data = map[string][]byte{"password": []byte(generated)}
	} else {
		*password = string(existingPassword)
	}
	return nil
}

func (r *HostedControlPlaneReconciler) hostedControlPlaneInNamespace(ctx context.Context, resource client.Object) []reconcile.Request {
	hcpList := &hyperv1.HostedControlPlaneList{}
	if err := r.List(ctx, hcpList, &client.ListOptions{
		Namespace: resource.GetNamespace(),
	}); err != nil {
		r.Log.Error(err, "failed to list hosted control planes in namespace", "namespace", resource.GetNamespace())
		return nil
	}
	if len(hcpList.Items) > 1 {
		r.Log.Error(fmt.Errorf("more than one HostedControlPlane resource found in namespace %s", resource.GetNamespace()), "unexpected number of HostedControlPlane resources")
		return nil
	}
	var result []reconcile.Request
	for _, hcp := range hcpList.Items {
		result = append(result, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: hcp.Namespace, Name: hcp.Name}})
	}
	return result
}

func (r *HostedControlPlaneReconciler) etcdRestoredCondition(ctx context.Context, sts *appsv1.StatefulSet) *metav1.Condition {
	if sts.Status.ReadyReplicas == *sts.Spec.Replicas {
		// Check that all etcd pods have initContainers that started
		podList := &corev1.PodList{}
		initContainerCount := int32(0)
		if err := r.List(ctx, podList, &client.ListOptions{
			Namespace:     sts.Namespace,
			LabelSelector: labels.SelectorFromValidatedSet(labels.Set{"app": "etcd"}),
		}); err == nil {
			for _, pod := range podList.Items {
				for _, status := range pod.Status.InitContainerStatuses {
					if status.Name == "etcd-init" {
						if status.Ready {
							initContainerCount += 1
						} else if status.LastTerminationState.Terminated != nil {
							if status.LastTerminationState.Terminated.ExitCode != 0 {
								return &metav1.Condition{
									Type:   string(hyperv1.EtcdSnapshotRestored),
									Status: metav1.ConditionFalse,
									Reason: status.LastTerminationState.Terminated.Reason,
								}
							}
						}
					}
				}
			}
		}

		if initContainerCount == *sts.Spec.Replicas {
			return &metav1.Condition{
				Type:   string(hyperv1.EtcdSnapshotRestored),
				Status: metav1.ConditionTrue,
				Reason: hyperv1.AsExpectedReason,
			}
		}
	}
	return nil
}

func (r *HostedControlPlaneReconciler) etcdStatefulSetCondition(ctx context.Context, sts *appsv1.StatefulSet) (*metav1.Condition, error) {
	if sts.Status.ReadyReplicas >= *sts.Spec.Replicas/2+1 {
		return &metav1.Condition{
			Type:   string(hyperv1.EtcdAvailable),
			Status: metav1.ConditionTrue,
			Reason: hyperv1.EtcdQuorumAvailableReason,
		}, nil
	}

	var message string

	// Check that any etcd PVCs have been provisioned
	pvcList := &corev1.PersistentVolumeClaimList{}
	if err := r.List(ctx, pvcList, &client.ListOptions{
		Namespace:     sts.Namespace,
		LabelSelector: labels.SelectorFromValidatedSet(labels.Set{"app": "etcd"}),
	}); err != nil {
		return nil, err
	}

	messageCollector := events.NewMessageCollector(ctx, r.Client)
	for _, pvc := range pvcList.Items {
		if pvc.Status.Phase != corev1.ClaimBound {
			eventMessages, err := messageCollector.ErrorMessages(&pvc)
			if err != nil {
				return nil, err
			}
			if len(eventMessages) > 0 {
				message = fmt.Sprintf("Etcd volume claim %s pending: %s", pvc.Name, strings.Join(eventMessages, "; "))
				break
			}
		}
	}

	if len(message) == 0 {
		message = "Waiting for etcd to reach quorum"
	}
	return &metav1.Condition{
		Type:    string(hyperv1.EtcdAvailable),
		Status:  metav1.ConditionFalse,
		Reason:  hyperv1.EtcdWaitingForQuorumReason,
		Message: message,
	}, nil
}

func shouldCleanupCloudResources(log logr.Logger, hcp *hyperv1.HostedControlPlane) bool {
	if msg, isValid := hasValidCloudCredentials(hcp); !isValid {
		log.Info("Skipping hosted cluster cloud resources cleanup", "reason", msg)
		return false
	}
	return hcp.Annotations[hyperv1.CleanupCloudResourcesAnnotation] == "true"
}

func (r *HostedControlPlaneReconciler) removeCloudResources(ctx context.Context, hcp *hyperv1.HostedControlPlane) (bool, error) {
	log := ctrl.LoggerFrom(ctx)
	log.Info("Removing cloud resources")

	// check if resources have been destroyed
	resourcesDestroyedCond := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.CloudResourcesDestroyed))
	if resourcesDestroyedCond != nil && resourcesDestroyedCond.Status == metav1.ConditionTrue {
		log.Info("Guest resources have been destroyed")
		return true, nil
	}

	// check if cleanup has been skipped or timed out
	if resourcesDestroyedCond != nil && resourcesDestroyedCond.Status == metav1.ConditionFalse &&
		(resourcesDestroyedCond.Reason == string(hyperv1.CloudResourcesCleanupSkippedReason) ||
			resourcesDestroyedCond.Reason == string(hyperv1.CloudResourcesDeletionTimedOutReason)) {
		log.Info("Cloud resource cleanup reached terminal state",
			"reason", resourcesDestroyedCond.Reason,
			"message", resourcesDestroyedCond.Message)
		return true, nil
	}

	// if CVO has been scaled down, we're waiting for resources to be destroyed
	cvoScaledDownCond := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.CVOScaledDown))
	if cvoScaledDownCond != nil && cvoScaledDownCond.Status == metav1.ConditionTrue {
		log.Info("Waiting for guest resources to be destroyed")

		// Determine if too much time has passed since the last time we got an update
		var timeElapsed time.Duration
		if resourcesDestroyedCond != nil {
			timeElapsed = time.Since(resourcesDestroyedCond.LastTransitionTime.Time)
		} else {
			timeElapsed = time.Since(cvoScaledDownCond.LastTransitionTime.Time)
		}

		if timeElapsed > resourceDeletionTimeout {
			log.Info("Giving up on resource deletion after timeout", "timeElapsed", duration.ShortHumanDuration(timeElapsed))
			if err := statuspatching.PatchStatus(ctx, r.Client, hcp, func() error {
				// HCCO writes this same condition concurrently when it actually finishes
				// destroying resources. Re-check the freshly fetched object so we don't
				// clobber a concurrent True with a stale timeout.
				if fresh := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.CloudResourcesDestroyed)); fresh != nil && fresh.Status == metav1.ConditionTrue {
					return nil
				}
				message := fmt.Sprintf("Giving up on cloud resource deletion after %s", duration.ShortHumanDuration(timeElapsed))
				if resourcesDestroyedCond != nil && resourcesDestroyedCond.Message != "" {
					message = fmt.Sprintf("%s (last status: %s)", message, resourcesDestroyedCond.Message)
				}
				meta.SetStatusCondition(&hcp.Status.Conditions, metav1.Condition{
					Type:    string(hyperv1.CloudResourcesDestroyed),
					Status:  metav1.ConditionFalse,
					Reason:  string(hyperv1.CloudResourcesDeletionTimedOutReason),
					Message: message,
				})
				return nil
			}); err != nil {
				return false, fmt.Errorf("failed to patch cloud resources destroyed condition: %w", err)
			}
			return true, nil
		}
		return false, nil
	}

	// ensure CVO has been scaled down
	cvoDeployment := manifests.ClusterVersionOperatorDeployment(hcp.Namespace)
	err := r.Get(ctx, client.ObjectKeyFromObject(cvoDeployment), cvoDeployment)
	if err != nil && !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("failed get CVO deployment: %w", err)
	}
	if err == nil && cvoDeployment.Spec.Replicas != nil && *cvoDeployment.Spec.Replicas > 0 {
		log.Info("Scaling down cluster version operator deployment")
		cvoDeployment.Spec.Replicas = ptr.To[int32](0)
		if err := r.Update(ctx, cvoDeployment); err != nil {
			return false, fmt.Errorf("failed to scale down CVO deployment: %w", err)
		}
	}
	if cvoDeployment.Status.Replicas > 0 {
		log.Info("Waiting for CVO to scale down to 0")
		return false, nil
	}
	if cvoScaledDownCond == nil || cvoScaledDownCond.Status != metav1.ConditionTrue {
		if err := statuspatching.PatchStatusCondition(ctx, r.Client, hcp, &hcp.Status.Conditions, metav1.Condition{
			Type:   string(hyperv1.CVOScaledDown),
			Status: metav1.ConditionTrue,
			Reason: "CVOScaledDown",
		}); err != nil {
			return false, fmt.Errorf("failed to patch CVO scaled down condition: %w", err)
		}
	}
	return false, nil
}

// deleteAWSEndpointServices deletes the AWSEndpointServices in the HCP namespace and reports
// whether HCP deletion may proceed. It runs while the HCP (and therefore KAS, token-minter
// credentials and SharedVPC role configuration) still exists, so the awsprivatelink controller
// can remove the VPC endpoint in the guest VPC before the control plane is torn down.
// Only the control-plane-operator finalizer is awaited; the hypershift-operator finalizer does
// not depend on the HCP and is awaited by the HostedCluster controller. If cleanup does not finish
// within awsEndpointServiceDeletionTimeout (or credentials are invalid), HCP deletion proceeds and
// the HostedCluster controller's deleteAWSEndpointServices removes the leftover finalizer.
func (r *HostedControlPlaneReconciler) deleteAWSEndpointServices(ctx context.Context, hcp *hyperv1.HostedControlPlane) (bool, error) {
	log := ctrl.LoggerFrom(ctx)

	// The hypershift-operator gates its cleanup on GetCredentialStatus, which needs both
	// ValidOIDCConfiguration and ValidAWSIdentityProvider. We only have ValidAWSIdentityProvider on
	// the HCP (ValidOIDCConfiguration is a HostedCluster-level condition), so we key off that alone,
	// like the other HCP credential checks here (hasValidCloudCredentials, security group creation).
	// Skip only when it is explicitly False; Unknown or missing still tries, since cleanup is best effort.
	if cond := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ValidAWSIdentityProvider)); cond != nil && cond.Status == metav1.ConditionFalse {
		log.Info("Skipping AWSEndpointService cleanup because the AWS identity provider is invalid", "reason", cond.Reason)
		return true, nil
	}

	awsEndpointServiceList := &hyperv1.AWSEndpointServiceList{}
	if err := r.List(ctx, awsEndpointServiceList, client.InNamespace(hcp.Namespace)); err != nil {
		return false, fmt.Errorf("failed to list AWSEndpointServices: %w", err)
	}

	done := true
	for i := range awsEndpointServiceList.Items {
		awsEndpointService := &awsEndpointServiceList.Items[i]
		if awsEndpointService.DeletionTimestamp.IsZero() {
			log.Info("Deleting AWSEndpointService", "name", awsEndpointService.Name)
			if err := r.Delete(ctx, awsEndpointService); err != nil && !apierrors.IsNotFound(err) {
				return false, fmt.Errorf("failed to delete AWSEndpointService %s: %w", awsEndpointService.Name, err)
			}
			done = false
			continue
		}
		if !controllerutil.ContainsFinalizer(awsEndpointService, awsEndpointServiceCPOFinalizer) {
			continue
		}
		if elapsed := time.Since(awsEndpointService.DeletionTimestamp.Time); elapsed > awsEndpointServiceDeletionTimeout {
			log.Error(fmt.Errorf("timed out after %s", duration.ShortHumanDuration(elapsed)),
				"AWSEndpointService cleanup incomplete, VPC endpoint may be leaked; continuing HCP deletion",
				"name", awsEndpointService.Name)
			continue
		}
		done = false
	}
	if !done {
		log.Info("Waiting for AWSEndpointService cleanup")
	}
	return done, nil
}

func (r *HostedControlPlaneReconciler) reconcileDefaultSecurityGroup(ctx context.Context, hcp *hyperv1.HostedControlPlane) error {
	logger := ctrl.LoggerFrom(ctx)
	if hcp.Spec.Platform.Type != hyperv1.AWSPlatform {
		// Not AWS platform, skip
		return nil
	}

	if hcp.Status.Platform != nil && hcp.Status.Platform.AWS != nil && hcp.Status.Platform.AWS.DefaultWorkerSecurityGroupID != "" {
		// Security group has already been created, update tags if necessary and return.
		lastAppliedTags, err := getLastAppliedSecurityGroupTags(hcp)
		if err != nil {
			return fmt.Errorf("failed to get last applied security group tags annotation: %w", err)
		}

		// if we failed to apply the annotation prviously, fallback to fetching the current tags from the SG resource directly.
		if lastAppliedTags == nil {
			sg, err := supportawsutil.GetSecurityGroupById(ctx, r.ec2Client, hcp.Status.Platform.AWS.DefaultWorkerSecurityGroupID)
			if err != nil {
				return fmt.Errorf("failed to get default security group: %w", err)
			}
			lastAppliedTags = supportawsutil.EC2TagsToMap(sg.Tags)
		}

		desiredTags := awsSecurityGroupTags(hcp)
		changed, deleted, isDifferent := util.MapsDiff(lastAppliedTags, desiredTags)
		if !isDifferent {
			return nil
		}

		logger.Info("Security group tags have changed", "changed", changed, "deleted", deleted)
		if err := supportawsutil.UpdateResourceTags(ctx, r.ec2Client, hcp.Status.Platform.AWS.DefaultWorkerSecurityGroupID, changed, deleted); err != nil {
			if supportawsutil.IsPermissionsError(err) {
				logger.Info("insufficient permissions to update security group tags",
					"sg", hcp.Status.Platform.AWS.DefaultWorkerSecurityGroupID,
					"errorCode", supportawsutil.AWSErrorCode(err),
					"error", err.Error())
				return nil
			}
			return err
		}

		// Update the last-applied-security-group-tags annotation on the HCP with the tags applied to the SG.
		// This is used to track changes to the tags and update them if necessary.
		if err := k8sutil.UpdateObject(ctx, r.Client, hcp, func() error {
			if err := updateLastAppliedSecurityGroupTagsAnnotation(hcp, desiredTags); err != nil {
				return fmt.Errorf("failed to update last applied security group tags annotation")
			}
			return nil
		}); err != nil {
			return fmt.Errorf("failed to update HostedControlPlane object: %w", err)
		}

		return nil
	}

	validProvider := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ValidAWSIdentityProvider))
	if validProvider == nil || validProvider.Status != metav1.ConditionTrue {
		logger.Info("Identity provider not ready. Skipping security group creation.")
		return nil
	}

	// The security group result below is derived from the spec at this generation
	// (VPC, machine CIDR). If the spec changes before we patch, that result is stale.
	evaluatedGeneration := hcp.Generation

	var condition metav1.Condition
	sgID, appliedTags, creationErr := createAWSDefaultSecurityGroup(ctx, r.ec2Client, hcp)
	if creationErr != nil {
		condition = metav1.Condition{
			Type:    string(hyperv1.AWSDefaultSecurityGroupCreated),
			Status:  metav1.ConditionFalse,
			Message: creationErr.Error(),
			Reason:  hyperv1.AWSErrorReason,
		}
	} else {
		// Ensure the last-applied-security-group-tags annotation is set on the HCP on SG creation.
		// This is used to track changes to the tags and update them if necessary.
		if err := k8sutil.UpdateObject(ctx, r.Client, hcp, func() error {
			if err := updateLastAppliedSecurityGroupTagsAnnotation(hcp, appliedTags); err != nil {
				return fmt.Errorf("failed to update last applied security group tags annotation")
			}
			return nil
		}); err != nil {
			return fmt.Errorf("failed to update HostedControlPlane object: %w", err)
		}

		condition = metav1.Condition{
			Type:    string(hyperv1.AWSDefaultSecurityGroupCreated),
			Status:  metav1.ConditionTrue,
			Message: hyperv1.AllIsWellMessage,
			Reason:  hyperv1.AsExpectedReason,
		}
	}

	if err := statuspatching.PatchStatus(ctx, r.Client, hcp, func() error {
		if hcp.Generation != evaluatedGeneration {
			return fmt.Errorf("hcp generation changed from %d to %d while creating default security group, requeueing to re-evaluate", evaluatedGeneration, hcp.Generation)
		}
		meta.SetStatusCondition(&hcp.Status.Conditions, condition)
		if creationErr == nil {
			if hcp.Status.Platform == nil {
				hcp.Status.Platform = &hyperv1.PlatformStatus{}
			}
			if hcp.Status.Platform.AWS == nil {
				hcp.Status.Platform.AWS = &hyperv1.AWSPlatformStatus{}
			}
			hcp.Status.Platform.AWS.DefaultWorkerSecurityGroupID = sgID
		}
		return nil
	}); err != nil {
		return fmt.Errorf("failed to update status: %w", err)
	}

	return creationErr
}

// reconcileGCPWorkerFirewallRules reconciles the managed GCP worker firewall
// rule (<infra-id>-internal-cluster) and records the outcome on the HCP's
// GCPFirewallRulesReady condition.
//
// It follows the "degrade, don't wedge" contract: expected recoverable states
// (missing WIF credentials, insufficient IAM permissions, unresolvable
// project/VPC, ownership conflicts, in-flight operations) set the condition to
// False with an actionable message and return nil, so the overall HCP reconcile
// is not marked failed and component deployment/bootstrap is never blocked. Only
// genuinely unexpected failures return an error into the reconcile aggregate.
func (r *HostedControlPlaneReconciler) reconcileGCPWorkerFirewallRules(ctx context.Context, hcp *hyperv1.HostedControlPlane) error {
	logger := ctrl.LoggerFrom(ctx)
	if hcp.Spec.Platform.Type != hyperv1.GCPPlatform {
		return nil
	}

	logger.Info("Reconciling GCP worker firewall rules")
	// Captured before NewFirewallManager evaluates hcp.Spec, so the guard below
	// can detect a concurrent spec change across the PatchStatus refetch instead
	// of stamping a stale error with the refetched object's generation.
	evaluatedGeneration := hcp.Generation
	manager, err := cloudgcp.NewFirewallManager(hcp, logger)
	if err != nil {
		// Missing GCP platform spec on a GCP HCP is a configuration problem, not a
		// transient state: report it but do not wedge the reconcile.
		result := metav1.Condition{
			Type:    string(hyperv1.GCPFirewallRulesReady),
			Status:  metav1.ConditionFalse,
			Reason:  hyperv1.GCPFirewallWaitingForInfra,
			Message: err.Error(),
		}
		if patchErr := statuspatching.PatchStatus(ctx, r.Client, hcp, func() error {
			if hcp.Generation != evaluatedGeneration {
				return fmt.Errorf("hcp generation changed from %d to %d while validating GCP platform spec, requeueing to re-evaluate", evaluatedGeneration, hcp.Generation)
			}
			result.ObservedGeneration = hcp.Generation
			meta.SetStatusCondition(&hcp.Status.Conditions, result)
			return nil
		}); patchErr != nil {
			return fmt.Errorf("failed to update GCPFirewallRulesReady status: %w", patchErr)
		}
		return nil
	}

	// Durably record a creation attempt before the manager mutates GCP, so a later
	// deletion with unavailable WIF credentials can distinguish "no rule was ever
	// created" from "a rule may exist". See gcpFirewallSkipOnWIFUnavailableReason.
	manager.SetProvisioningAttemptHook(func(ctx context.Context) error {
		return r.markGCPFirewallProvisioningAttempted(ctx, hcp)
	})

	// The result below is derived from the spec at this generation (project, VPC,
	// network type, infra ID). If the spec changes before we patch, re-evaluate.
	result := manager.Reconcile(ctx)
	condition := result.Condition(evaluatedGeneration)

	if patchErr := statuspatching.PatchStatus(ctx, r.Client, hcp, func() error {
		if hcp.Generation != evaluatedGeneration {
			return fmt.Errorf("hcp generation changed from %d to %d while reconciling worker firewall rules, requeueing to re-evaluate", evaluatedGeneration, hcp.Generation)
		}
		condition.ObservedGeneration = hcp.Generation
		meta.SetStatusCondition(&hcp.Status.Conditions, condition)
		return nil
	}); patchErr != nil {
		return fmt.Errorf("failed to update GCPFirewallRulesReady status: %w", patchErr)
	}

	// Only hard errors enter the reconcile aggregate; degraded/pending outcomes
	// are communicated by the condition alone.
	if result.Status == cloudgcp.OutcomeError {
		return result.Err
	}
	return nil
}

// destroyGCPWorkerFirewallRules deletes the managed GCP worker firewall rule
// during HCP deletion. A missing rule is success, and an ownership conflict is a
// terminal skip (the unowned rule is left untouched so finalization can
// proceed). If WIF credentials are unavailable, deletion normally returns an
// error so the caller retains the HCP finalizer and retries; see
// gcpFirewallSkipOnWIFUnavailableReason for the narrow cases where it is safe to
// skip instead.
func (r *HostedControlPlaneReconciler) destroyGCPWorkerFirewallRules(ctx context.Context, hcp *hyperv1.HostedControlPlane) error {
	if hcp.Spec.Platform.Type != hyperv1.GCPPlatform {
		return nil
	}

	logger := ctrl.LoggerFrom(ctx)
	manager, err := cloudgcp.NewFirewallManager(hcp, logger)
	if err != nil {
		return fmt.Errorf("failed to build GCP firewall manager: %w", err)
	}
	return manager.Delete(ctx, gcpFirewallSkipOnWIFUnavailableReason(hcp))
}

// gcpFirewallSkipOnWIFUnavailableReason decides whether it is safe to let
// firewall deletion proceed when GCP WIF credentials are unavailable, and
// returns a non-empty reason if so.
//
// It relies only on durable evidence persisted before any GCP mutation, never on
// the GCPFirewallRulesReady status condition (which is written after the rule is
// created and can be lost to a failed status patch or overwritten by a later
// WaitingForCredentials reconcile — so it cannot prove a rule was never created).
//
//   - GCPFirewallRuleProvisioningAttemptedAnnotation absent: the control-plane-operator
//     persists this marker before its first InsertFirewall, so its absence proves
//     no rule was ever created and deletion is a safe no-op.
//   - GCPFirewallSkipDeletionAnnotation == "true": an operator has manually
//     confirmed no rule is left behind and wants deletion to proceed regardless.
//
// Otherwise it returns "" so Delete errors, the HCP finalizer is retained, and
// deletion retries until WIF credentials return and the rule can be checked.
func gcpFirewallSkipOnWIFUnavailableReason(hcp *hyperv1.HostedControlPlane) string {
	if hcp.Annotations[hyperv1.GCPFirewallSkipDeletionAnnotation] == "true" {
		return "explicit " + hyperv1.GCPFirewallSkipDeletionAnnotation + " annotation is set"
	}
	if hcp.Annotations[hyperv1.GCPFirewallRuleProvisioningAttemptedAnnotation] != "true" {
		return "the " + hyperv1.GCPFirewallRuleProvisioningAttemptedAnnotation + " marker was never persisted; no firewall rule was ever created"
	}
	return ""
}

// markGCPFirewallProvisioningAttempted durably records, before any GCP mutation, that a
// firewall rule creation is being attempted. It is wired as the manager's
// before-create hook so the InsertFirewall only runs once this annotation is
// persisted; see GCPFirewallRuleProvisioningAttemptedAnnotation and
// gcpFirewallSkipOnWIFUnavailableReason. The patch is additive metadata and does
// not bump the HCP generation, so it does not disturb the reconcile's
// generation guard.
func (r *HostedControlPlaneReconciler) markGCPFirewallProvisioningAttempted(ctx context.Context, hcp *hyperv1.HostedControlPlane) error {
	if hcp.Annotations[hyperv1.GCPFirewallRuleProvisioningAttemptedAnnotation] == "true" {
		return nil
	}
	original := hcp.DeepCopy()
	if hcp.Annotations == nil {
		hcp.Annotations = map[string]string{}
	}
	hcp.Annotations[hyperv1.GCPFirewallRuleProvisioningAttemptedAnnotation] = "true"
	if err := r.Client.Patch(ctx, hcp, client.MergeFrom(original)); err != nil {
		return fmt.Errorf("failed to persist %s annotation: %w", hyperv1.GCPFirewallRuleProvisioningAttemptedAnnotation, err)
	}
	return nil
}

func awsSecurityGroupFilters(infraID string) []ec2types.Filter {
	return []ec2types.Filter{
		{
			Name:   aws.String(fmt.Sprintf("tag:kubernetes.io/cluster/%s", infraID)),
			Values: []string{"owned"},
		},
		{
			Name:   aws.String("tag:Name"),
			Values: []string{awsSecurityGroupName(infraID)},
		},
	}
}

func awsSecurityGroupName(infraID string) string {
	return fmt.Sprintf("%s-default-sg", infraID)
}

func createAWSDefaultSecurityGroup(ctx context.Context, ec2Client awsapi.EC2API, hcp *hyperv1.HostedControlPlane) (string, map[string]string, error) {
	logger := ctrl.LoggerFrom(ctx)

	var (
		vpcID   = hcp.Spec.Platform.AWS.CloudProviderConfig.VPC
		infraID = hcp.Spec.InfraID
	)

	// Validate VPC exists
	vpcResult, err := ec2Client.DescribeVpcs(ctx, &ec2.DescribeVpcsInput{
		VpcIds: []string{vpcID},
	})
	if err != nil {
		logger.Error(err, "Failed to describe vpc", "vpcID", vpcID)
		return "", nil, fmt.Errorf("failed to describe vpc %s, code %s", vpcID, supportawsutil.AWSErrorCode(err))
	}
	if len(vpcResult.Vpcs) == 0 {
		return "", nil, fmt.Errorf("vpc %s not found", vpcID)
	}

	if len(hcp.Spec.Networking.MachineNetwork) == 0 {
		// Should never happen
		return "", nil, errors.New("failed to extract machine CIDR while creating default security group: hostedcontrolplane.spec.networking.machineNetwork length is 0")
	}
	machineCIDRs := make([]string, len(hcp.Spec.Networking.MachineNetwork))
	for i, mNet := range hcp.Spec.Networking.MachineNetwork {
		machineCIDRs[i] = mNet.CIDR.String()
	}

	// Search for an existing default worker security group and create one if not found
	describeSGResult, err := ec2Client.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{Filters: awsSecurityGroupFilters(infraID)})
	if err != nil {
		return "", nil, fmt.Errorf("cannot list security groups, code: %s", supportawsutil.AWSErrorCode(err))
	}
	sgID := ""
	var sg *ec2types.SecurityGroup
	if len(describeSGResult.SecurityGroups) > 0 {
		sg = &describeSGResult.SecurityGroups[0]
		sgID = aws.ToString(sg.GroupId)
	}

	var tags map[string]string
	if sgID == "" {
		// Create a security group if one is not found
		tags = awsSecurityGroupTags(hcp)

		createSGResult, err := ec2Client.CreateSecurityGroup(ctx, &ec2.CreateSecurityGroupInput{
			GroupName:   aws.String(awsSecurityGroupName(infraID)),
			Description: aws.String("default worker security group"),
			VpcId:       aws.String(vpcID),
			TagSpecifications: []ec2types.TagSpecification{
				{
					ResourceType: ec2types.ResourceTypeSecurityGroup,
					Tags:         supportawsutil.MapToEC2Tags(tags),
				},
			},
		})
		if err != nil {
			return "", nil, fmt.Errorf("failed to create security group, code: %s", supportawsutil.AWSErrorCode(err))
		}
		sgID = aws.ToString(createSGResult.GroupId)

		// Fetch just-created SG. Use 30s to match the v1 SDK default (MaxAttempts: 6, Delay: 5s).
		waiter := ec2.NewSecurityGroupExistsWaiter(ec2Client)
		if err = waiter.Wait(ctx, &ec2.DescribeSecurityGroupsInput{
			GroupIds: []string{sgID},
		}, 30*time.Second); err != nil {
			return "", nil, fmt.Errorf("failed to find created security group (id: %s), code: %s", sgID, supportawsutil.AWSErrorCode(err))
		}

		describeSGResult, err = ec2Client.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{
			GroupIds: []string{sgID},
		})
		if err != nil || len(describeSGResult.SecurityGroups) == 0 {
			return "", nil, fmt.Errorf("failed to fetch security group (id: %s), code: %s", sgID, supportawsutil.AWSErrorCode(err))
		}

		sg = &describeSGResult.SecurityGroups[0]
		logger.Info("Created security group", "id", sgID)
	} else {
		tags = supportawsutil.EC2TagsToMap(sg.Tags)
	}

	ingressPermissions := supportawsutil.DefaultWorkerSGIngressRules(machineCIDRs, sgID, aws.ToString(sg.OwnerId))
	_, err = ec2Client.AuthorizeSecurityGroupIngress(ctx, &ec2.AuthorizeSecurityGroupIngressInput{
		GroupId:       aws.String(sgID),
		IpPermissions: ingressPermissions,
	})
	if err != nil {
		if supportawsutil.AWSErrorCode(err) != "InvalidPermission.Duplicate" {
			return "", nil, fmt.Errorf("failed to set security group ingress rules, code: %s", supportawsutil.AWSErrorCode(err))
		}
		logger.Info("WARNING: got duplicate permissions error when setting security group ingress permissions", "sgID", sgID)
	}
	return sgID, tags, nil
}

func updateLastAppliedSecurityGroupTagsAnnotation(hcp *hyperv1.HostedControlPlane, tags map[string]string) error {
	if hcp.Annotations == nil {
		hcp.Annotations = make(map[string]string)
	}

	jsonTags, err := json.Marshal(tags)
	if err != nil {
		return err
	}

	hcp.Annotations[LastAppliedSecurityGroupTagsAnnotation] = string(jsonTags)
	return nil
}

func getLastAppliedSecurityGroupTags(hcp *hyperv1.HostedControlPlane) (map[string]string, error) {
	tagsAnnotation, ok := hcp.Annotations[LastAppliedSecurityGroupTagsAnnotation]
	if !ok {
		return nil, nil
	}

	tags := make(map[string]string)
	if err := json.Unmarshal([]byte(tagsAnnotation), &tags); err != nil {
		return nil, err
	}
	return tags, nil
}

func awsSecurityGroupTags(hcp *hyperv1.HostedControlPlane) map[string]string {
	var (
		infraID        = hcp.Spec.InfraID
		additionalTags = hcp.Spec.Platform.AWS.ResourceTags
	)

	tags := map[string]string{}
	for _, tag := range additionalTags {
		tags[tag.Key] = tag.Value
	}

	clusterKey := fmt.Sprintf("kubernetes.io/cluster/%s", infraID)
	if _, exist := tags[clusterKey]; !exist {
		tags[clusterKey] = "owned"
	}

	if _, exist := tags["Name"]; !exist {
		tags["Name"] = awsSecurityGroupName(infraID)
	}

	if karpenterutil.IsKarpenterEnabled(hcp.Spec.AutoNode) {
		if _, exist := tags["karpenter.sh/discovery"]; !exist {
			tags["karpenter.sh/discovery"] = infraID
		}
	}

	return tags
}

func (r *HostedControlPlaneReconciler) destroyAWSDefaultSecurityGroup(ctx context.Context, hcp *hyperv1.HostedControlPlane) (string, error) {
	log := ctrl.LoggerFrom(ctx)

	if hcp.Spec.Platform.Type != hyperv1.AWSPlatform {
		return "", nil
	}

	// Get the security group to delete. If it no longer exists, then there's nothing to do
	sg, err := supportawsutil.GetSecurityGroup(ctx, r.ec2Client, awsSecurityGroupFilters(hcp.Spec.InfraID))
	if err != nil {
		code := supportawsutil.AWSErrorCode(err)
		return code, err
	}
	if sg == nil {
		return "", nil
	}

	if len(sg.IpPermissions) > 0 {
		if _, err = r.ec2Client.RevokeSecurityGroupIngress(ctx, &ec2.RevokeSecurityGroupIngressInput{
			GroupId:       sg.GroupId,
			IpPermissions: sg.IpPermissions,
		}); err != nil {
			code := supportawsutil.AWSErrorCode(err)
			log.Error(err, "failed to revoke security group ingress permissions", "SecurityGroupID", aws.ToString(sg.GroupId), "code", code)

			return code, fmt.Errorf("failed to revoke security group ingress rules: %s", code)
		}
	}

	if len(sg.IpPermissionsEgress) > 0 {
		if _, err = r.ec2Client.RevokeSecurityGroupEgress(ctx, &ec2.RevokeSecurityGroupEgressInput{
			GroupId:       sg.GroupId,
			IpPermissions: sg.IpPermissionsEgress,
		}); err != nil {
			code := supportawsutil.AWSErrorCode(err)
			log.Error(err, "failed to revoke security group egress permissions", "SecurityGroupID", aws.ToString(sg.GroupId), "code", code)

			return code, fmt.Errorf("failed to revoke security group egress rules: %s", code)
		}
	}

	if _, err = r.ec2Client.DeleteSecurityGroup(ctx, &ec2.DeleteSecurityGroupInput{
		GroupId: sg.GroupId,
	}); err != nil {
		code := supportawsutil.AWSErrorCode(err)
		log.Error(err, "failed to delete security group", "SecurityGroupID", aws.ToString(sg.GroupId), "code", code)

		return code, fmt.Errorf("failed to delete security group %s: %s", aws.ToString(sg.GroupId), code)
	}

	// Once the security group delete function has been invoked, attempt to get the security group again
	// to ensure that it no longer exists. If it does still exist, then return an error so that we can retry
	// the delete until it's no longer there.
	sg, err = supportawsutil.GetSecurityGroup(ctx, r.ec2Client, awsSecurityGroupFilters(hcp.Spec.InfraID))
	if err != nil {
		code := supportawsutil.AWSErrorCode(err)
		return code, err
	}
	if sg != nil {
		return "", fmt.Errorf("security group still exists, waiting on deletion")
	}
	return "", nil
}

func hasValidCloudCredentials(hcp *hyperv1.HostedControlPlane) (string, bool) {
	if hcp.Spec.Platform.Type != hyperv1.AWSPlatform {
		return "", true
	}
	validIdentityProvider := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ValidAWSIdentityProvider))
	if validIdentityProvider != nil && validIdentityProvider.Status != metav1.ConditionTrue {
		return "Invalid AWS identity provider", false
	}
	return "", true
}

func (r *HostedControlPlaneReconciler) defaultGetGuestToken(ctx context.Context, hcp *hyperv1.HostedControlPlane) (string, error) {
	guestClient, err := r.GetGuestClusterClient(ctx, hcp)
	if err != nil {
		return "", fmt.Errorf("failed to create guest client: %w", err)
	}

	sa := manifests.KASContainerKMSProviderServiceAccount()
	token, err := k8sutil.CreateTokenForServiceAccount(ctx, sa, k8sutil.ServiceAccountClient(guestClient, sa.Namespace))
	if err != nil {
		return "", fmt.Errorf("failed to create token for KMS provider service account: %w", err)
	}
	return token, nil
}

func (r *HostedControlPlaneReconciler) validateAWSKMSConfig(ctx context.Context, hcp *hyperv1.HostedControlPlane) {
	if hcp.Spec.SecretEncryption == nil || hcp.Spec.SecretEncryption.KMS == nil || hcp.Spec.SecretEncryption.KMS.AWS == nil {
		// AWS KMS not configured
		condition := metav1.Condition{
			Type:               string(hyperv1.ValidAWSKMSConfig),
			ObservedGeneration: hcp.Generation,
			Status:             metav1.ConditionUnknown,
			Message:            "AWS KMS is not configured",
			Reason:             hyperv1.StatusUnknownReason,
		}
		meta.SetStatusCondition(&hcp.Status.Conditions, condition)
		return
	}
	log := ctrl.LoggerFrom(ctx)

	roleArn := hcp.Spec.SecretEncryption.KMS.AWS.Auth.AWSKMSRoleARN
	kmsKeyArn := hcp.Spec.SecretEncryption.KMS.AWS.ActiveKey.ARN
	kmsRegion := hcp.Spec.SecretEncryption.KMS.AWS.Region

	if kmsRegion == "" {
		meta.SetStatusCondition(&hcp.Status.Conditions, metav1.Condition{
			Type:               string(hyperv1.ValidAWSKMSConfig),
			ObservedGeneration: hcp.Generation,
			Status:             metav1.ConditionFalse,
			Message:            "AWS KMS region is not configured",
			Reason:             hyperv1.InvalidConfigurationReason,
		})
		return
	}

	token, err := r.getGuestToken(ctx, hcp)
	if err != nil {
		// Guest cluster API is unavailable. Attempt a direct KMS key validation
		// to detect key-level issues that might be causing the guest cluster to be down.
		log.Error(err, "failed to get guest token for KMS validation, falling back to direct KMS key check")
		r.validateKMSKeyDirect(ctx, hcp, kmsKeyArn, kmsRegion)
		return
	}

	creds, err := r.assumeRoleWithWebIdentity(ctx, r.awsSession, "control-plane-operator", roleArn, token)
	if err != nil {
		condition := metav1.Condition{
			Type:               string(hyperv1.ValidAWSKMSConfig),
			ObservedGeneration: hcp.Generation,
			Status:             metav1.ConditionFalse,
			Message:            fmt.Sprintf("failed to assume role web identity (%s), code: %s", roleArn, supportawsutil.AWSErrorCode(err)),
			Reason:             hyperv1.InvalidIAMRoleReason,
		}
		meta.SetStatusCondition(&hcp.Status.Conditions, condition)
		return
	}

	awsSession := *r.awsSession
	awsSession.Credentials = credentials.NewStaticCredentialsProvider(
		creds.AccessKeyID,
		creds.SecretAccessKey,
		creds.SessionToken,
	)

	condition := metav1.Condition{
		Type:               string(hyperv1.ValidAWSKMSConfig),
		ObservedGeneration: hcp.Generation,
		Status:             metav1.ConditionTrue,
		Message:            hyperv1.AllIsWellMessage,
		Reason:             hyperv1.AsExpectedReason,
	}

	kmsService := r.newKMSClient(awsSession, func(o *kms.Options) {
		o.Region = kmsRegion
	})

	input := &kms.EncryptInput{
		KeyId:     aws.String(kmsKeyArn),
		Plaintext: []byte("test"),
	}
	if _, err = kmsService.Encrypt(ctx, input); err != nil {
		condition = metav1.Condition{
			Type:               string(hyperv1.ValidAWSKMSConfig),
			ObservedGeneration: hcp.Generation,
			Status:             metav1.ConditionFalse,
			Message:            fmt.Sprintf("failed to encrypt data using KMS (key: %s), code: %s", kmsKeyArn, supportawsutil.AWSErrorCode(err)),
			Reason:             hyperv1.AWSErrorReason,
		}
	}

	meta.SetStatusCondition(&hcp.Status.Conditions, condition)
}

// validateKMSKeyDirect attempts to validate the KMS key using the CPO's own
// credentials when the guest cluster is unavailable. This detects key-level
// issues (non-existent, disabled, pending deletion) without the full
// role-assumption chain that depends on the guest cluster API.
//
// In self-managed deployments the KMS key and the CPO are in the same AWS
// account, so the probe surfaces real key errors (NotFoundException,
// DisabledException, etc.). In ROSA the customer provides a KMS key from
// their own account while the CPO runs in Red Hat's account; AWS will return
// AccessDeniedException for all cross-account cases (including non-existent
// keys) to avoid leaking key existence, so the fallback reports
// ConditionUnknown.
func (r *HostedControlPlaneReconciler) validateKMSKeyDirect(ctx context.Context, hcp *hyperv1.HostedControlPlane, kmsKeyArn, kmsRegion string) {
	if r.awsSession == nil {
		meta.SetStatusCondition(&hcp.Status.Conditions, metav1.Condition{
			Type:               string(hyperv1.ValidAWSKMSConfig),
			ObservedGeneration: hcp.Generation,
			Status:             metav1.ConditionUnknown,
			Message:            "Unable to validate KMS configuration: guest cluster API is unavailable and no AWS session is configured",
			Reason:             hyperv1.StatusUnknownReason,
		})
		return
	}

	kmsService := r.newKMSClient(*r.awsSession, func(o *kms.Options) {
		o.Region = kmsRegion
	})

	input := &kms.EncryptInput{
		KeyId:     aws.String(kmsKeyArn),
		Plaintext: []byte("test"),
	}

	_, err := kmsService.Encrypt(ctx, input)
	if err != nil {
		errorCode := supportawsutil.AWSErrorCode(err)
		condition := metav1.Condition{
			Type:               string(hyperv1.ValidAWSKMSConfig),
			ObservedGeneration: hcp.Generation,
			Status:             metav1.ConditionUnknown,
			Reason:             hyperv1.StatusUnknownReason,
		}
		switch errorCode {
		case "NotFoundException", "DisabledException", "KeyUnavailableException", "KMSInvalidStateException", "InvalidKeyUsageException":
			// These errors indicate a problem with the KMS key itself.
			condition.Status = metav1.ConditionFalse
			condition.Reason = hyperv1.AWSErrorReason
			condition.Message = fmt.Sprintf("KMS key validation failed (key: %s), code: %s", kmsKeyArn, errorCode)
		case "AccessDeniedException":
			// CPO doesn't have direct access to the key (expected in ROSA cross-account setups).
			condition.Message = "Unable to validate KMS configuration: guest cluster API is unavailable and direct KMS key access is not permitted"
		default:
			condition.Message = fmt.Sprintf("Unable to validate KMS configuration: guest cluster API is unavailable, direct KMS check failed with code: %s", errorCode)
		}
		meta.SetStatusCondition(&hcp.Status.Conditions, condition)
		return
	}

	// KMS encrypt succeeded with CPO credentials — key is accessible.
	// Full role-chain validation could not be completed because the guest cluster is unavailable.
	condition := metav1.Condition{
		Type:               string(hyperv1.ValidAWSKMSConfig),
		ObservedGeneration: hcp.Generation,
		Status:             metav1.ConditionUnknown,
		Message:            "KMS key is accessible but full validation cannot be completed: guest cluster API is unavailable for role assumption validation",
		Reason:             hyperv1.StatusUnknownReason,
	}
	meta.SetStatusCondition(&hcp.Status.Conditions, condition)
}

func (r *HostedControlPlaneReconciler) validateAzureKMSConfig(ctx context.Context, hcp *hyperv1.HostedControlPlane) {
	var (
		cred azcore.TokenCredential
		ok   bool
		err  error
	)

	log := ctrl.LoggerFrom(ctx)

	if hcp.Spec.SecretEncryption == nil || hcp.Spec.SecretEncryption.KMS == nil || hcp.Spec.SecretEncryption.KMS.Azure == nil {
		condition := metav1.Condition{
			Type:               string(hyperv1.ValidAzureKMSConfig),
			ObservedGeneration: hcp.Generation,
			Status:             metav1.ConditionUnknown,
			Message:            "Azure KMS is not configured",
			Reason:             hyperv1.StatusUnknownReason,
		}
		meta.SetStatusCondition(&hcp.Status.Conditions, condition)
		return
	}
	azureKmsSpec := hcp.Spec.SecretEncryption.KMS.Azure

	// keysTransport stays nil on every path except a private Key Vault on ARO
	// HCP, where the keys client has to reach the vault through the private
	// router instead of its public FQDN.
	var keysTransport policy.Transporter

	if hyperazureutil.IsAroHCPByHCP(hcp) {
		// CPO cannot reach private Key Vault endpoints directly. The private
		// router runs on the customer VNet (via Swift) and already relays Key
		// Vault traffic for the azure-kms-provider sidecar, which gets there
		// through a hostAlias. Do the same in-process so the condition
		// reflects a real probe rather than staying Unknown forever.
		if hyperazureutil.IsPrivateKeyVault(hcp) {
			// Resolve the vault FQDN here rather than inside the relay lookup.
			// A vault name or cloud that cannot produce an FQDN is a permanent
			// configuration error, and the pending reason below is tolerated
			// indefinitely by the health expectation, so reporting it there
			// would hide a cluster that can never validate.
			keyVaultFQDN, err := hyperazureutil.GetKeyVaultFQDN(hcp)
			if err != nil {
				conditions.SetFalseCondition(hcp, hyperv1.ValidAzureKMSConfig, hyperv1.InvalidAzureCredentialsReason,
					fmt.Sprintf("failed to resolve Key Vault FQDN: %v", err))
				return
			}

			// Bound the router lookup on its own context. It reads through the
			// cache, which blocks on an informer sync the first time, and this
			// runs before the status patch, so an unbounded wait would stall
			// every condition this reconcile reports. The probe and the
			// credential reloader keep the caller's context.
			lookupCtx, lookupCancel := context.WithTimeout(ctx, azureKMSRouterLookupTimeout)
			keyVaultClient, err := hyperazureutil.PrivateRouterKeyVaultClient(lookupCtx, r.Client, hcp.Namespace, keyVaultFQDN)
			lookupCancel()
			if err != nil {
				// The relay may still be provisioning. Report Unknown and let
				// the next reconcile retry until the router is available. This
				// uses its own reason so that consumers can tell a transient
				// "not yet" apart from a validator that never ran at all.
				meta.SetStatusCondition(&hcp.Status.Conditions, metav1.Condition{
					Type:               string(hyperv1.ValidAzureKMSConfig),
					ObservedGeneration: hcp.Generation,
					Status:             metav1.ConditionUnknown,
					Reason:             hyperv1.PrivateKeyVaultValidationPendingReason,
					Message:            fmt.Sprintf("Private Key Vault cannot be validated yet: %v", err),
				})
				return
			}
			defer keyVaultClient.CloseIdleConnections()
			keysTransport = keyVaultClient
		}

		key := hcp.Namespace + kmsAzureCredentials

		// We need to only store the Azure credentials once and reuse them after that.
		storedCreds, found := r.kmsAzureCredentialsLoaded.Load(key)
		if !found {
			// Retrieve the KMS UserAssignedCredentials path
			credentialsPath := config.ManagedAzureCredentialsPathForKMS + hcp.Spec.SecretEncryption.KMS.Azure.KMS.CredentialsSecretName
			cloudConfig, err := hyperazureutil.GetAzureCloudConfiguration(hcp.Spec.Platform.Azure.Cloud)
			if err != nil {
				conditions.SetFalseCondition(hcp, hyperv1.ValidAzureKMSConfig, hyperv1.InvalidAzureCredentialsReason,
					fmt.Sprintf("failed to get Azure cloud configuration: %v", err))
				return
			}
			newCredential := r.newAzureKMSCredential
			if newCredential == nil {
				newCredential = dataplane.NewUserAssignedIdentityCredential
			}
			cred, err = newCredential(ctx, credentialsPath, dataplane.WithClientOpts(azcore.ClientOptions{Cloud: cloudConfig}))
			if err != nil {
				conditions.SetFalseCondition(hcp, hyperv1.ValidAzureKMSConfig, hyperv1.InvalidAzureCredentialsReason,
					fmt.Sprintf("failed to obtain azure client credentials: %v", err))
				return
			}
			r.kmsAzureCredentialsLoaded.Store(key, cred)
			log.Info("Storing new UserAssignedManagedIdentity credentials for KMS to authenticate to Azure")
		} else {
			cred, ok = storedCreds.(azcore.TokenCredential)
			if !ok {
				conditions.SetFalseCondition(hcp, hyperv1.ValidAzureKMSConfig, hyperv1.InvalidAzureCredentialsReason,
					fmt.Sprintf("expected %T to be a TokenCredential", storedCreds))
				return
			}
			log.Info("Reusing existing UserAssignedManagedIdentity credentials for KMS to authenticate to Azure")
		}
	} else if hyperazureutil.IsSelfManagedAzure(hcp.Spec.Platform.Type) {
		// For self-managed Azure, the KMS provider uses workload identity with a federated token
		// minted inside the KAS pod. The CPO cannot validate Key Vault access directly because
		// it does not have the KMS workload identity credentials. Key Vault access is validated
		// at runtime by the azure-kms-provider container.
		condition := metav1.Condition{
			Type:               string(hyperv1.ValidAzureKMSConfig),
			ObservedGeneration: hcp.Generation,
			Status:             metav1.ConditionTrue,
			Message:            "KMS configuration accepted; Key Vault access is validated at runtime by the KMS provider",
			Reason:             hyperv1.AsExpectedReason,
		}
		meta.SetStatusCondition(&hcp.Status.Conditions, condition)
		return
	}

	// Build the probe URL from the resolved FQDN rather than interpolating the
	// vault name here, so the public probe gets the same name validation as
	// the private one. The CRD bounds only the name's length, and the keys
	// client dials whatever host the URL ends up with.
	keyVaultFQDN, err := hyperazureutil.GetKeyVaultFQDN(hcp)
	if err != nil {
		conditions.SetFalseCondition(hcp, hyperv1.ValidAzureKMSConfig, hyperv1.InvalidAzureCredentialsReason,
			fmt.Sprintf("failed to resolve Key Vault FQDN: %v", err))
		return
	}

	keysCloudConfig, err := hyperazureutil.GetAzureCloudConfiguration(hcp.Spec.Platform.Azure.Cloud)
	if err != nil {
		conditions.SetFalseCondition(hcp, hyperv1.ValidAzureKMSConfig, hyperv1.InvalidAzureCredentialsReason,
			fmt.Sprintf("failed to get Azure cloud configuration for keys client: %v", err))
		return
	}

	vaultURL := "https://" + keyVaultFQDN
	keysClient, err := azkeys.NewClient(vaultURL, cred, &azkeys.ClientOptions{
		ClientOptions: azcore.ClientOptions{
			Cloud: keysCloudConfig,
			Telemetry: policy.TelemetryOptions{
				ApplicationID: hyperazureutil.CPOUserAgent,
			},
			// nil for public vaults, which leaves the azcore default transport
			// in place.
			Transport: keysTransport,
		},
	})
	if err != nil {
		conditions.SetFalseCondition(hcp, hyperv1.ValidAzureKMSConfig, hyperv1.AzureErrorReason,
			fmt.Sprintf("failed to create azure keys client: %v", err))
		return
	}

	condition := metav1.Condition{
		Type:               string(hyperv1.ValidAzureKMSConfig),
		ObservedGeneration: hcp.Generation,
		Status:             metav1.ConditionTrue,
		Message:            hyperv1.AllIsWellMessage,
		Reason:             hyperv1.AsExpectedReason,
	}

	input := azkeys.KeyOperationParameters{
		Algorithm: ptr.To(azkeys.EncryptionAlgorithmRSAOAEP256),
		Value:     []byte("text"),
	}
	// Bound authentication, HTTP requests and retries without canceling the
	// cached credential's background reloader or the rest of reconciliation.
	probeCtx, cancel := context.WithTimeout(ctx, azureKMSValidationTimeout)
	defer cancel()
	if _, err := keysClient.Encrypt(probeCtx, azureKmsSpec.ActiveKey.KeyName, azureKmsSpec.ActiveKey.KeyVersion, input, &azkeys.EncryptOptions{}); err != nil {
		condition = metav1.Condition{
			Type:               string(hyperv1.ValidAzureKMSConfig),
			ObservedGeneration: hcp.Generation,
			Status:             metav1.ConditionFalse,
			Message:            fmt.Sprintf("failed to encrypt data using KMS (key: %s/%s): %v", azureKmsSpec.ActiveKey.KeyName, azureKmsSpec.ActiveKey.KeyVersion, err),
			Reason:             hyperv1.AzureErrorReason,
		}
	}

	meta.SetStatusCondition(&hcp.Status.Conditions, condition)
}

func (r *HostedControlPlaneReconciler) GetGuestClusterClient(ctx context.Context, hcp *hyperv1.HostedControlPlane) (*kubernetes.Clientset, error) {
	kubeconfigSecret := manifests.KASAdminKubeconfigSecret(hcp.Namespace, hcp.Spec.KubeConfig)
	if err := r.Get(ctx, client.ObjectKeyFromObject(kubeconfigSecret), kubeconfigSecret); err != nil {
		return nil, err
	}

	kubeconfig := kubeconfigSecret.Data[DefaultAdminKubeconfigKey]
	restConfig, err := clientcmd.RESTConfigFromKubeConfig(kubeconfig)
	if err != nil {
		return nil, err
	}

	return kubernetes.NewForConfig(restConfig)
}

// reconcileSREMetricsConfig ensures that if using the SRE metrics set that the loaded configuration
// is the latest from the ConfigMap.
func (r *HostedControlPlaneReconciler) reconcileSREMetricsConfig(ctx context.Context, cpNamespace string) error {
	log := ctrl.LoggerFrom(ctx)
	if r.MetricsSet != metrics.MetricsSetSRE {
		return nil
	}
	log.Info("Reconciling SRE metrics configuration")
	cm := metrics.SREMetricsSetConfigurationConfigMap(cpNamespace)
	if err := r.Get(ctx, client.ObjectKeyFromObject(cm), cm); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("SRE configuration does not exist")
			return nil
		}
		return fmt.Errorf("failed to get SRE configuration configmap: %w", err)
	}
	currentMetricsSetConfigHash := metrics.SREMetricsSetConfigHash(cm)
	if currentMetricsSetConfigHash != r.SREConfigHash {
		// Only load a new config if configuration content has changed
		if err := metrics.LoadSREMetricsSetConfigurationFromConfigMap(cm); err != nil {
			return fmt.Errorf("failed to load SRE configuration: %w", err)
		}
		r.SREConfigHash = currentMetricsSetConfigHash
	}
	return nil
}

// verifyResourceGroupLocationsMatch verifies the locations match for the VNET, network security group, and managed resource groups
func (r *HostedControlPlaneReconciler) verifyResourceGroupLocationsMatch(ctx context.Context, hcp *hyperv1.HostedControlPlane) error {
	var (
		creds     azcore.TokenCredential
		found, ok bool
		err       error
		key       = hcp.Namespace + cpoAzureCredentials
		log       = ctrl.LoggerFrom(ctx)
		cloudName = hcp.Spec.Platform.Azure.Cloud
	)

	// We need to only store the Azure credentials once and reuse them after that.
	storedCreds, found := r.cpoAzureCredentialsLoaded.Load(key)
	if !found {
		certPath := config.ManagedAzureCertificatePath + hcp.Spec.Platform.Azure.AzureAuthenticationConfig.ManagedIdentities.ControlPlane.ControlPlaneOperator.CredentialsSecretName
		cloudConfig, err := hyperazureutil.GetAzureCloudConfiguration(hcp.Spec.Platform.Azure.Cloud)
		if err != nil {
			return fmt.Errorf("failed to get Azure cloud configuration: %w", err)
		}
		creds, err = dataplane.NewUserAssignedIdentityCredential(ctx, certPath, dataplane.WithClientOpts(azcore.ClientOptions{Cloud: cloudConfig}), dataplane.WithLogger(&log))
		if err != nil {
			return fmt.Errorf("failed to create azure creds to verify resource group locations: %w", err)
		}

		r.cpoAzureCredentialsLoaded.Store(key, creds)
		log.Info("Storing new UserAssignedManagedIdentity credentials for the CPO to authenticate to Azure")
	} else {
		creds, ok = storedCreds.(azcore.TokenCredential)
		if !ok {
			return fmt.Errorf("expected %T to be a TokenCredential", storedCreds)
		}
		log.Info("Reusing existing UserAssignedManagedIdentity credentials for the CPO to authenticate to Azure")
	}

	// Retrieve full vnet information from the VNET ID
	vnet, err := hyperazureutil.GetVnetInfoFromVnetID(ctx, hcp.Spec.Platform.Azure.VnetID, hcp.Spec.Platform.Azure.SubscriptionID, creds, cloudName)
	if err != nil {
		return fmt.Errorf("failed to get vnet info to verify its location: %w", err)
	}
	// Retrieve full network security group information from the network security group ID
	nsg, err := hyperazureutil.GetNetworkSecurityGroupInfo(ctx, hcp.Spec.Platform.Azure.SecurityGroupID, hcp.Spec.Platform.Azure.SubscriptionID, creds, cloudName)
	if err != nil {
		return fmt.Errorf("failed to get network security group info to verify its location: %w", err)
	}
	// Retrieve full resource group information from the resource group name
	rg, err := hyperazureutil.GetResourceGroupInfo(ctx, hcp.Spec.Platform.Azure.ResourceGroupName, hcp.Spec.Platform.Azure.SubscriptionID, creds, cloudName)
	if err != nil {
		return fmt.Errorf("failed to get resource group info to verify its location: %w", err)
	}
	// Verify the vnet resource group location, network security group resource group location, and the managed resource group location match
	if ptr.Deref(vnet.Location, "") != ptr.Deref(nsg.Location, "") || ptr.Deref(nsg.Location, "") != ptr.Deref(rg.Location, "") {
		return fmt.Errorf("the locations of the resource groups do not match - vnet location: %v; network security group location: %v; managed resource group location: %v", ptr.Deref(vnet.Location, ""), ptr.Deref(nsg.Location, ""), ptr.Deref(rg.Location, ""))
	}
	return nil
}

func setKASCustomKubeconfigStatus(ctx context.Context, hcp *hyperv1.HostedControlPlane, c client.Client) error {
	customKubeconfig := cpomanifests.KASCustomKubeconfigSecret(hcp.Namespace, nil)
	if err := c.Get(ctx, client.ObjectKeyFromObject(customKubeconfig), customKubeconfig); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get custom kubeconfig secret: %w", err)
		}
		// Secret does not exist yet; do not advertise it in status.
		hcp.Status.CustomKubeconfig = nil
		return nil
	}

	if len(hcp.Spec.KubeAPIServerDNSName) > 0 {
		// Reconcile custom kubeconfig status
		hcp.Status.CustomKubeconfig = &hyperv1.KubeconfigSecretRef{
			Name: customKubeconfig.Name,
			Key:  DefaultAdminKubeconfigKey,
		}
	} else {
		// Cleaning up custom kubeconfig status
		hcp.Status.CustomKubeconfig = nil
	}

	return nil
}

// includeServingCertificates includes additional serving certificates into the provided root CA ConfigMap.
// It retrieves the named certificates specified in the HostedControlPlane's APIServer configuration and appends
// their contents to the "ca.crt" entry in the root CA ConfigMap.
func includeServingCertificates(ctx context.Context, c client.Client, hcp *hyperv1.HostedControlPlane, rootCA *corev1.ConfigMap) (*corev1.ConfigMap, error) {
	var tlsCRT string
	newRootCA := rootCA.DeepCopy()

	if hcp.Spec.Configuration != nil && hcp.Spec.Configuration.APIServer != nil && len(hcp.Spec.Configuration.APIServer.ServingCerts.NamedCertificates) > 0 {
		for _, servingCert := range hcp.Spec.Configuration.APIServer.ServingCerts.NamedCertificates {
			newCRT := &corev1.Secret{}
			if err := c.Get(ctx, client.ObjectKey{Namespace: hcp.Namespace, Name: servingCert.ServingCertificate.Name}, newCRT); err != nil {
				return nil, fmt.Errorf("failed to get serving certificate secret: %w", err)
			}

			if len(tlsCRT) <= 0 {
				tlsCRT = newRootCA.Data["ca.crt"]
			}

			tlsCRT = fmt.Sprintf("%s\n%s", tlsCRT, string(newCRT.Data["tls.crt"]))
		}

		if len(tlsCRT) > 0 {
			newRootCA.Data["ca.crt"] = tlsCRT
		}
	}

	return newRootCA, nil
}
