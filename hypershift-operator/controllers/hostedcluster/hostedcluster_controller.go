/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at
    http://www.apache.org/licenses/LICENSE-2.0
Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package hostedcluster

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	hyperkarpenterv1 "github.com/openshift/hypershift/api/karpenter/v1"
	"github.com/openshift/hypershift/api/util/configrefs"
	"github.com/openshift/hypershift/cmd/util"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/imageprovider"
	cpomanifests "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	capimanagerv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/capi_manager"
	capiproviderv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/capi_provider"
	cpov2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/controlplaneoperator"
	"github.com/openshift/hypershift/control-plane-pki-operator/certificates"
	"github.com/openshift/hypershift/hypershift-operator/controllers/hostedcluster/internal/platform"
	platformaws "github.com/openshift/hypershift/hypershift-operator/controllers/hostedcluster/internal/platform/aws"
	"github.com/openshift/hypershift/hypershift-operator/controllers/hostedcluster/internal/proxy"
	hcmetrics "github.com/openshift/hypershift/hypershift-operator/controllers/hostedcluster/metrics"
	"github.com/openshift/hypershift/hypershift-operator/controllers/hostedcluster/validations"
	"github.com/openshift/hypershift/hypershift-operator/controllers/manifests"
	"github.com/openshift/hypershift/hypershift-operator/controllers/manifests/clusterapi"
	"github.com/openshift/hypershift/hypershift-operator/controllers/manifests/controlplaneoperator"
	controlplanepkioperatormanifests "github.com/openshift/hypershift/hypershift-operator/controllers/manifests/controlplanepkioperator"
	"github.com/openshift/hypershift/hypershift-operator/controllers/manifests/ignitionserver"
	"github.com/openshift/hypershift/hypershift-operator/featuregate"
	kvinfra "github.com/openshift/hypershift/kubevirtexternalinfra"
	cpconst "github.com/openshift/hypershift/pkg/controlplane"
	pkgmanifests "github.com/openshift/hypershift/pkg/manifests"
	pkgetcdrecovery "github.com/openshift/hypershift/pkg/manifests/etcdrecovery"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/awsapi"
	"github.com/openshift/hypershift/support/azureutil"
	"github.com/openshift/hypershift/support/backwardcompat"
	"github.com/openshift/hypershift/support/capabilities"
	"github.com/openshift/hypershift/support/certs"
	"github.com/openshift/hypershift/support/config"
	controlplanecomponent "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/gcpapi"
	"github.com/openshift/hypershift/support/globalconfig"
	"github.com/openshift/hypershift/support/imageregistry"
	"github.com/openshift/hypershift/support/infraid"
	"github.com/openshift/hypershift/support/k8sutil"
	"github.com/openshift/hypershift/support/metrics"
	"github.com/openshift/hypershift/support/netutil"
	"github.com/openshift/hypershift/support/oidc"
	"github.com/openshift/hypershift/support/podspec"
	supportproxy "github.com/openshift/hypershift/support/proxy"
	"github.com/openshift/hypershift/support/pullsecret"
	"github.com/openshift/hypershift/support/reconcilerpolicy"
	"github.com/openshift/hypershift/support/releaseinfo"
	"github.com/openshift/hypershift/support/secretproviderclass"
	"github.com/openshift/hypershift/support/statuspatching"
	"github.com/openshift/hypershift/support/supportedversion"
	"github.com/openshift/hypershift/support/thirdparty/library-go/pkg/image/reference"
	"github.com/openshift/hypershift/support/tracing"
	"github.com/openshift/hypershift/support/upsert"
	hyperutil "github.com/openshift/hypershift/support/util"
	supportvalidations "github.com/openshift/hypershift/support/validations"

	configv1 "github.com/openshift/api/config/v1"
	routev1 "github.com/openshift/api/route/v1"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"

	capov1alpha1 "sigs.k8s.io/cluster-api-provider-openstack/api/v1alpha1"
	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/blang/semver"
	"github.com/go-logr/logr"
	"github.com/google/uuid"
	orcv1alpha1 "github.com/k-orc/openstack-resource-controller/v2/api/v1alpha1"
	prometheusoperatorv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"gopkg.in/ini.v1"
)

const (
	HostedClusterFinalizer              = "hypershift.openshift.io/finalizer"
	clusterDeletionRequeueDuration      = 5 * time.Second
	ReportingGracePeriodRequeueDuration = 25 * time.Second

	ImageStreamCAPI            = "cluster-capi-controllers"
	ImageStreamAutoscalerImage = "cluster-autoscaler"

	controlPlaneOperatorSubcommandsLabel                 = "io.openshift.hypershift.control-plane-operator-subcommands"
	controlPlaneOperatorSupportsKASCustomKubeconfigLabel = "io.openshift.hypershift.control-plane-operator-supports-kas-custom-kubeconfig"
	controlPlaneOperatorSupportsGCPResourceTagsLabel     = "io.openshift.hypershift.control-plane-operator-supports-gcp-resource-tags"
	controlPlaneOperatorSupportsGMPMonitoringLabel       = "io.openshift.hypershift.control-plane-operator-supports-gmp-monitoring"

	controlPlaneOperatorAppliesManagementKASNetworkPolicyLabel = "io.openshift.hypershift.control-plane-operator-applies-management-kas-network-policy-label"
	controlPlanePKIOperatorSignsCSRsLabel                      = "io.openshift.hypershift.control-plane-pki-operator-signs-csrs"
	useRestrictedPodSecurityLabel                              = "io.openshift.hypershift.restricted-psa"
	defaultToControlPlaneV2Label                               = "io.openshift.hypershift.control-plane-operator.v2-isdefault"
	controlPlaneOperatorSupportsDeterministicLBLabel           = "io.openshift.hypershift.control-plane-operator-supports-deterministic-lb"

	apiOpenShiftComLabelPrefix = "api.openshift.com/"

	etcdEncKeyPostfix = "-etcd-encryption-key"

	jobHostedClusterNameLabel      = "hypershift.openshift.io/cluster-name"
	jobHostedClusterNamespaceLabel = "hypershift.openshift.io/cluster-namespace"

	etcdCheckRequeueInterval = 10 * time.Second

	awsEndpointDeletionGracePeriod = 10 * time.Minute

	previouslySyncedRestartDateAnnotation = "hypershift.openshift.io/previous-restart-date"
	kasServingCertHashAnnotation          = "hypershift.openshift.io/kas-serving-cert-hash"
)

var (
	// NoopReconcile is just a default mutation function that does nothing.
	NoopReconcile controllerutil.MutateFn = func() error { return nil }

	ErrHostedClusterSpecConfigurationConfigMaps         = errors.New("hosted cluster handling spec.configuration config maps")
	ErrHostedClusterSpecConfigurationSecrets            = errors.New("hosted cluster handling spec.configuration secrets")
	ErrHostedClusterSpecOperatorConfigurationConfigMaps = errors.New("hosted cluster handling spec.operatorConfiguration config maps")
)

// HostedClusterReconciler reconciles a HostedCluster object
type HostedClusterReconciler struct {
	client.Client

	// ManagementClusterCapabilities can be asked for support of optional management cluster capabilities
	ManagementClusterCapabilities capabilities.CapabiltyChecker

	// HypershiftOperatorImage is the image used to deploy the control plane operator if
	// 1) There is no hypershift.openshift.io/control-plane-operator-image annotation on the HostedCluster and
	// 2) The OCP version being deployed is the latest version supported by Hypershift
	HypershiftOperatorImage string

	RegistryOverrides map[string]string

	// SetDefaultSecurityContext is used to configure Security Context for containers
	SetDefaultSecurityContext bool

	// Clock is used to determine the time in a testable way.
	Clock clock.WithTickerAndDelayedExecution

	EnableOCPClusterMonitoring bool

	createOrUpdate func(reconcile.Request) upsert.CreateOrUpdateFN

	EnableCIDebugOutput bool

	PrivatePlatform hyperv1.PlatformType

	OIDCStorageProviderS3BucketName string
	S3Client                        awsapi.S3API

	GCPOIDCStorageBucketName string
	GCSClient                gcpapi.GCSAPI

	MetricsSet    metrics.MetricsSet
	SREConfigHash string

	// EnableGMPMonitoring selects Google Managed Prometheus monitoring resources
	// instead of monitoring.coreos.com resources.
	EnableGMPMonitoring bool

	OperatorNamespace string

	// ControlPlaneReleasePullSecretName is the name of the Secret in
	// OperatorNamespace holding the provider's additional credential for control
	// plane release lookups. When empty, pullsecret.ControlPlaneReleaseSecretName
	// is used.
	ControlPlaneReleasePullSecretName string

	RegistryProvider globalconfig.RegistryProvider

	overwriteReconcile   func(ctx context.Context, req ctrl.Request, log logr.Logger, hcluster *hyperv1.HostedCluster) (ctrl.Result, error)
	now                  func() metav1.Time
	KubevirtInfraClients kvinfra.KubevirtInfraClientMap

	MonitoringDashboards bool

	CertRotationScale time.Duration

	EnableCVOManagementClusterMetricsAccess bool

	EnableEtcdRecovery bool

	ReconcileLegacy bool

	FeatureSet configv1.FeatureSet

	OpenShiftTrustedCAFilePath string

	// ProbeSharedIngressEndpoint tests whether a public endpoint is reachable
	// via the shared ingress. Defaults to probeSharedIngressEndpoint. Override
	// in tests to avoid real network calls.
	ProbeSharedIngressEndpoint func(context context.Context, serviceIP string, servicePort int, kasHostname string) bool
	// HCPEgressBlockCIDRs, when non-empty, provides a static list of CIDRs to
	// block in HCP namespace egress NetworkPolicies. These replace the
	// dynamically-discovered management cluster KAS endpoint IPs, eliminating
	// NetworkPolicy churn during KAS rolling restarts that can trigger OVN
	// port-group reconciliation races and cause traffic drops to HCP routers.
	HCPEgressBlockCIDRs []string
}

// +kubebuilder:rbac:groups=hypershift.openshift.io,resources=hostedclusters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=hypershift.openshift.io,resources=hostedclusters/status,verbs=get;update;patch

func (r *HostedClusterReconciler) SetupWithManager(mgr ctrl.Manager, createOrUpdate upsert.CreateOrUpdateProvider, metricsSet metrics.MetricsSet, operatorNamespace string) error {
	if r.Clock == nil {
		r.Clock = clock.RealClock{}
	}
	if r.now == nil {
		r.now = metav1.Now
	}
	r.createOrUpdate = createOrUpdateWithAnnotationFactory(createOrUpdate)

	// Index HostedClusters by the referenced ingress default certificate Secret name
	// so the Secret watch can map a recreated (unannotated) Secret back to its owner.
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &hyperv1.HostedCluster{}, hostedClusterIngressDefaultCertSecretIndex, indexHostedClusterByIngressDefaultCertSecret); err != nil {
		return fmt.Errorf("failed to set up ingress default certificate secret index: %w", err)
	}

	// Index HostedClusters by the referenced auth proxy trusted CA ConfigMap name
	// so the ConfigMap watch can map a missing or recreated source back to its
	// owner: the auth proxy CA sync withholds on a missing source before any
	// referenced-resource annotation can exist.
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &hyperv1.HostedCluster{}, hostedClusterAuthProxyTrustedCAConfigMapIndex, indexHostedClusterByAuthProxyTrustedCAConfigMap); err != nil {
		return fmt.Errorf("failed to set up auth proxy trusted CA configmap index: %w", err)
	}

	// Set up watches for resource types the controller manages. The list basically
	// tracks types of the resources in the clusterapi, controlplaneoperator, and
	// ignitionserver manifests packages. Since we're receiving watch events across
	// namespaces, the events are filtered to enqueue only those resources which
	// are annotated as being associated with a hostedcluster (using an annotation).
	bldr := ctrl.NewControllerManagedBy(mgr).
		For(&hyperv1.HostedCluster{}, builder.WithPredicates(reconcilerpolicy.PredicatesForHostedClusterAnnotationScoping(mgr.GetClient()))).
		WithOptions(controller.Options{
			RateLimiter:             workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](1*time.Second, 10*time.Second),
			MaxConcurrentReconciles: 10,
		})
	for _, managedResource := range r.managedResources() {
		bldr.Watches(managedResource, handler.EnqueueRequestsFromMapFunc(enqueueHostedClustersFunc(metricsSet, operatorNamespace, mgr.GetClient())), builder.WithPredicates(reconcilerpolicy.PredicatesForHostedClusterAnnotationScoping(mgr.GetClient())))
	}

	// Watch the operator-namespace control plane release pull secret directly.
	// That Secret carries no hostedcluster annotations, so events for it would
	// map to nothing in enqueueHostedClustersFunc and would be dropped by
	// PredicatesForHostedClusterAnnotationScoping. Rotating or deleting it must
	// re-reconcile every HostedCluster pinning a control plane release, so that
	// the copy in each control plane namespace follows the new content. The
	// provider may rotate the credential as often as hourly.
	bldr.Watches(
		&corev1.Secret{},
		handler.EnqueueRequestsFromMapFunc(enqueueHostedClustersPinningControlPlaneRelease(mgr.GetClient())),
		builder.WithPredicates(controlPlaneReleasePullSecretPredicate(pullsecret.SourceSecretKey(operatorNamespace, r.ControlPlaneReleasePullSecretName))),
	)

	// Watch ControlPlaneComponents separately with a predicate that filters
	// update events to only enqueue when Available or RolloutComplete conditions
	// change. Without this, every CPC status update (which the CPO writes
	// frequently) would trigger a full HC reconcile.
	bldr.Watches(&hyperv1.ControlPlaneComponent{},
		handler.EnqueueRequestsFromMapFunc(enqueueHostedClustersFunc(metricsSet, operatorNamespace, mgr.GetClient())),
		builder.WithPredicates(predicate.And(
			cpcConditionChangedPredicate(),
			reconcilerpolicy.PredicatesForHostedClusterAnnotationScoping(mgr.GetClient()),
		)),
	)

	// Set based on SCC capability
	// When SCC is available (OpenShift), the container's security context and UID range is automatically set
	// When SCC is not available (Kubernetes), we want to explicitly set a default (non-root) security context
	r.SetDefaultSecurityContext = !r.ManagementClusterCapabilities.Has(capabilities.CapabilitySecurityContextConstraint)

	return bldr.Complete(r)
}

// cpcConditionChangedPredicate returns a predicate that filters ControlPlaneComponent
// events to only pass through when the Available or RolloutComplete conditions have
// changed. Create and Delete events always pass through; Update events are filtered
// to avoid unnecessary HC reconciliations from frequent CPC status updates that don't
// affect conditions the HC controller reads (installation stage, resource pressure,
// metrics).
func cpcConditionChangedPredicate() predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldCPC, ok := e.ObjectOld.(*hyperv1.ControlPlaneComponent)
			if !ok {
				return true
			}
			newCPC, ok := e.ObjectNew.(*hyperv1.ControlPlaneComponent)
			if !ok {
				return true
			}
			return cpcConditionChanged(oldCPC, newCPC, string(hyperv1.ControlPlaneComponentAvailable)) ||
				cpcConditionChanged(oldCPC, newCPC, string(hyperv1.ControlPlaneComponentRolloutComplete))
		},
	}
}

// cpcConditionChanged returns true if the named condition differs between old and new CPC.
func cpcConditionChanged(oldCPC, newCPC *hyperv1.ControlPlaneComponent, conditionType string) bool {
	oldCond := meta.FindStatusCondition(oldCPC.Status.Conditions, conditionType)
	newCond := meta.FindStatusCondition(newCPC.Status.Conditions, conditionType)
	if oldCond == nil && newCond == nil {
		return false
	}
	if oldCond == nil || newCond == nil {
		return true
	}
	return oldCond.Status != newCond.Status ||
		oldCond.Reason != newCond.Reason ||
		oldCond.Message != newCond.Message
}

// managedResources are all the resources that are managed as childresources for a HostedCluster
func (r *HostedClusterReconciler) managedResources() []client.Object {
	managedResources := []client.Object{
		&hyperv1.HostedControlPlane{},
		&appsv1.Deployment{},
		&prometheusoperatorv1.PodMonitor{},
		&networkingv1.NetworkPolicy{},
		&rbacv1.ClusterRole{},
		&rbacv1.ClusterRoleBinding{},
		&rbacv1.Role{},
		&rbacv1.RoleBinding{},
		&corev1.ConfigMap{},
		&corev1.Secret{},
		&corev1.Namespace{},
		&corev1.ServiceAccount{},
		&corev1.Service{},
		//nolint:staticcheck // SA1019: corev1.Endpoints is intentionally used for backward compatibility
		&corev1.Endpoints{},
		&hyperv1.NodePool{},
	}

	// Watch based on platforms installed
	if platformsInstalled := os.Getenv("PLATFORMS_INSTALLED"); len(platformsInstalled) > 0 {
		managedResources = append(managedResources, k8sutil.GetHostedClusterManagedResources(platformsInstalled)...)
	} else {
		managedResources = append(managedResources, k8sutil.BaseResources...)
		managedResources = append(managedResources, k8sutil.AWSResources...)
		managedResources = append(managedResources, k8sutil.AzureResources...)
		managedResources = append(managedResources, k8sutil.IBMCloudResources...)
		managedResources = append(managedResources, k8sutil.KubevirtResources...)
		managedResources = append(managedResources, k8sutil.AgentResources...)
		managedResources = append(managedResources, k8sutil.OpenStackResources...)
	}

	// Only watch managed Azure resources if the HO is explicitly configured to do so. Otherwise, the HO will fail to
	// reconcile HostedClusters since some CRs are only installed in the managed Azure use case.
	if azureutil.IsAroHCP() {
		managedResources = append(managedResources, k8sutil.ManagedAzure...)
	}

	// Watch if etcd recovery is enabled
	if r.EnableEtcdRecovery {
		managedResources = append(managedResources, []client.Object{
			&appsv1.StatefulSet{},
			&batchv1.Job{},
		}...)
	}

	// Watch based on Routes capability
	if r.ManagementClusterCapabilities.Has(capabilities.CapabilityRoute) {
		managedResources = append(managedResources, &routev1.Route{})
	}

	// Watch based on Ingress capability
	if r.ManagementClusterCapabilities.Has(capabilities.CapabilityIngress) {
		managedResources = append(managedResources, &configv1.Ingress{})
	}

	return managedResources
}

// serviceFirstNodePortAvailable checks if the first port in a service has a node port available. Utilized to
// check status of the ignition service
func serviceFirstNodePortAvailable(svc *corev1.Service) bool {
	return svc != nil && len(svc.Spec.Ports) > 0 && svc.Spec.Ports[0].NodePort > 0
}

// pauseHostedControlPlane will handle adding the pausedUntil field to the hostedControlPlane object if it exists.
// If it doesn't exist: it returns as there's no need to add it
func pauseHostedControlPlane(ctx context.Context, c client.Client, hcp *hyperv1.HostedControlPlane, pauseValue *string) error {
	// At the initial hosted cluster creation time, there is no HCP.
	if hcp == nil {
		return nil
	}

	err := c.Get(ctx, client.ObjectKeyFromObject(hcp), hcp)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get hostedcontrolplane: %w", err)
		}
		return nil
	}

	if hcp.Spec.PausedUntil != pauseValue {
		hcp.Spec.PausedUntil = pauseValue
		if err := c.Update(ctx, hcp); err != nil {
			return fmt.Errorf("failed to pause hostedcontrolplane: %w", err)
		}
	}

	return nil
}

var hostedClusterTracer = tracing.Tracer("hostedcluster")

func (r *HostedClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)

	// Look up the HostedCluster instance to reconcile
	hcluster := &hyperv1.HostedCluster{}
	err := r.Get(ctx, req.NamespacedName, hcluster)
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("hostedcluster not found, aborting reconcile", "name", req.NamespacedName)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get cluster %q: %w", req.NamespacedName, err)
	}

	startOpts := []trace.SpanStartOption{
		trace.WithAttributes(
			tracing.AttrHostedClusterName.String(hcluster.Name),
			tracing.AttrHostedClusterNamespace.String(hcluster.Namespace),
			tracing.AttrHostedClusterPlatform.String(string(hcluster.Spec.Platform.Type)),
		),
	}
	if link := tracing.SpanLinkFromAnnotations(hcluster.Annotations); link.SpanContext.IsValid() {
		startOpts = append(startOpts, trace.WithLinks(link))
	}
	ctx, span := hostedClusterTracer.Start(ctx, tracing.SpanHostedClusterReconcile, startOpts...)
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	if hcluster.Spec.InfraID != "" {
		span.SetAttributes(tracing.AttrHostedClusterInfraID.String(hcluster.Spec.InfraID))
		span.SetAttributes(tracing.CorrelationAttrs(hcluster.Spec.InfraID)...)
	}
	if hcluster.Spec.ClusterID != "" {
		span.SetAttributes(tracing.AttrHostedClusterClusterID.String(hcluster.Spec.ClusterID))
	}
	if !hcluster.DeletionTimestamp.IsZero() {
		span.SetAttributes(tracing.AttrHostedClusterDeleting.Bool(true))
	}

	var res reconcile.Result
	if r.overwriteReconcile != nil {
		res, err = r.overwriteReconcile(ctx, req, log, hcluster)
	} else if r.ReconcileLegacy {
		res, err = r.reconcileLegacy(ctx, req, log, hcluster)
	} else {
		res, err = r.reconcile(ctx, req, log, hcluster)
	}

	condition := metav1.Condition{
		Type:               string(hyperv1.ReconciliationSucceeded),
		ObservedGeneration: hcluster.Generation,
		Status:             metav1.ConditionTrue,
		Reason:             "ReconciliatonSucceeded",
		Message:            "Reconciliation completed successfully",
		LastTransitionTime: r.now(),
	}
	if err != nil {
		condition.Status = metav1.ConditionFalse
		condition.Reason = "ReconciliationError"
		condition.Message = err.Error()
	}
	old := meta.FindStatusCondition(hcluster.Status.Conditions, string(hyperv1.ReconciliationSucceeded))
	if old != nil {
		old.LastTransitionTime = condition.LastTransitionTime
	}
	if !reflect.DeepEqual(old, &condition) {
		meta.SetStatusCondition(&hcluster.Status.Conditions, condition)
		return res, utilerrors.NewAggregate([]error{err, r.Client.Status().Update(ctx, hcluster)})
	}

	return res, err
}

//nolint:gocyclo
func (r *HostedClusterReconciler) reconcile(ctx context.Context, req ctrl.Request, log logr.Logger, hcluster *hyperv1.HostedCluster) (ctrl.Result, error) {
	// Phase 0: Initialization — get the HostedControlPlane and set up the control plane namespace.
	controlPlaneNamespace := manifests.HostedControlPlaneNamespaceObject(hcluster.Namespace, hcluster.Name)
	hcp := controlplaneoperator.HostedControlPlane(controlPlaneNamespace.Name, hcluster.Name)
	err := r.Client.Get(ctx, client.ObjectKeyFromObject(hcp), hcp)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("failed to get hostedcontrolplane: %w", err)
		} else {
			hcp = nil
		}
	}

	// Whether the control plane release pull secret still applies is decided once,
	// from the HostedControlPlane as it was observed at the start of the reconcile.
	controlPlaneReleasePinned := isControlPlaneReleasePinned(hcluster, hcp)

	// Remove a control plane release pull secret copy that no longer applies before
	// anything below can end the reconcile early (pause, validation, registry
	// lookups), so the provider credential does not outlive its source.
	if err := r.removeStaleControlPlaneReleasePullSecret(ctx, controlPlaneReleasePinned, controlPlaneNamespace.Name); err != nil {
		return ctrl.Result{}, err
	}
	// For the same reason, bring the copy up to date with a rotated credential
	// here, so that a blocked reconcile does not leave the control plane holding
	// an expired one, or none at all after the provider recreated its Secret.
	// A failed refresh must not hold up teardown, pause handling or any other
	// work, so its error does not end the reconcile here. It is dropped while the
	// HostedCluster is being deleted, returned by a paused reconcile, and
	// otherwise returned only by a reconcile that ends before the regular sync
	// writes the copy again, so that the refresh is retried.
	refreshErr := r.refreshControlPlaneReleasePullSecretCopy(ctx, hcluster, hcp, controlPlaneReleasePinned, controlPlaneNamespace.Name)
	if refreshErr != nil {
		log.Error(refreshErr, "Failed to refresh the control plane release pull secret copy")
	}

	// Phase 1: Bubble up pre-deletion conditions from HCP.
	// These conditions are set even during deletion so consumers have clear signals.

	// Bubble up ValidIdentityProvider condition from the hostedControlPlane.
	// We set this condition even if the HC is being deleted. Otherwise, a hostedCluster with a conflicted identity provider
	// would fail to complete deletion forever with no clear signal for consumers.
	if hcluster.Spec.Platform.Type == hyperv1.AWSPlatform {
		updated := false
		var validIdentityProviderCondition *metav1.Condition
		if hcp != nil {
			validIdentityProviderCondition = meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ValidAWSIdentityProvider))
		}

		// condition not found in HCP or HCP has been deleted
		if validIdentityProviderCondition == nil {
			updated = meta.SetStatusCondition(&hcluster.Status.Conditions, metav1.Condition{
				Type:               string(hyperv1.ValidAWSIdentityProvider),
				Status:             metav1.ConditionUnknown,
				Reason:             hyperv1.StatusUnknownReason,
				ObservedGeneration: hcluster.Generation,
			})
		} else {
			validIdentityProviderCondition.ObservedGeneration = hcluster.Generation
			updated = meta.SetStatusCondition(&hcluster.Status.Conditions, *validIdentityProviderCondition)
		}

		if updated {
			// Persist status updates
			if err := r.Client.Status().Update(ctx, hcluster); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to update status: %w", err)
			}
		}
	}

	// Bubble up ValidGCPWorkloadIdentity and ValidGCPCredentials conditions from the hostedControlPlane.
	// We set these conditions even if the HC is being deleted so that
	// DeleteOrphanedMachines has a fresh signal for credential validity.
	if hcluster.Spec.Platform.Type == hyperv1.GCPPlatform {
		if err := r.reconcileGCPCredentialConditions(ctx, hcluster, hcp); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Bubble up AWSDefaultSecurityGroupDeleted condition from the hostedControlPlane to report blocking objects on deletion.
	if condition, changed := computeAWSDefaultSGDeletedCondition(hcluster, hcp); changed {
		meta.SetStatusCondition(&hcluster.Status.Conditions, *condition)
		if err := r.Client.Status().Update(ctx, hcluster); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to update status: %w", err)
		}
	}

	// Bubble up CloudResourcesDestroyed condition from the hostedControlPlane.
	// We set this condition even if the HC is being deleted, so we can construct SLIs for deletion times.
	{
		if hcp != nil && !hcp.DeletionTimestamp.IsZero() {
			freshCondition := &metav1.Condition{
				Type:               string(hyperv1.CloudResourcesDestroyed),
				Status:             metav1.ConditionUnknown,
				Reason:             hyperv1.StatusUnknownReason,
				ObservedGeneration: hcluster.Generation,
			}

			cloudResourcesDestroyedCondition := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.CloudResourcesDestroyed))
			if cloudResourcesDestroyedCondition != nil {
				freshCondition = cloudResourcesDestroyedCondition
			}

			oldCondition := meta.FindStatusCondition(hcluster.Status.Conditions, string(hyperv1.CloudResourcesDestroyed))
			if oldCondition == nil || oldCondition.Message != freshCondition.Message {
				freshCondition.ObservedGeneration = hcluster.Generation
				meta.SetStatusCondition(&hcluster.Status.Conditions, *freshCondition)
				// Persist status updates
				if err := r.Client.Status().Update(ctx, hcluster); err != nil {
					return ctrl.Result{}, fmt.Errorf("failed to update status: %w", err)
				}
			}
		}
	}

	// Reject unsafe external KubeVirt credentials before anything below can
	// discover the infrastructure cluster, including during deletion.
	if err := r.reconcileKubevirtCredentialSafety(ctx, hcluster, hcp); err != nil {
		return ctrl.Result{}, err
	}

	// Phase 2: Deletion handling — if the cluster is being deleted, clean up and return early.
	var hcDestroyGracePeriod time.Duration

	if gracePeriodString := hcluster.Annotations[hyperv1.HCDestroyGracePeriodAnnotation]; len(gracePeriodString) > 0 {
		hcDestroyGracePeriod, err = time.ParseDuration(gracePeriodString)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to parse %s annotation: %w", hyperv1.HCDestroyGracePeriodAnnotation, err)
		}
	}

	if !hcluster.DeletionTimestamp.IsZero() {
		ctx, deleteSpan := hostedClusterTracer.Start(ctx, tracing.SpanHostedClusterDelete,
			trace.WithAttributes(
				tracing.AttrHostedClusterName.String(hcluster.Name),
				tracing.AttrHostedClusterNamespace.String(hcluster.Namespace),
			),
		)
		defer deleteSpan.End()

		// This new condition is necessary for OCM personnel to report any cloud dangling objects to the user.
		// The grace period is customizable using an annotation called HCDestroyGracePeriodAnnotation. It's a time.Duration annotation.
		// This annotation will create a new condition called HostedClusterDestroyed which in conjunction with CloudResourcesDestroyed
		// a SRE could determine if there are dangling objects once the HostedCluster is deleted. These cloud dangling objects will remain
		// in AWS, and SRE will report them to the final user.
		hostedClusterDestroyedCondition := meta.FindStatusCondition(hcluster.Status.Conditions, string(hyperv1.HostedClusterDestroyed))
		if hostedClusterDestroyedCondition == nil || hostedClusterDestroyedCondition.Status != metav1.ConditionTrue {
			// Keep trying to delete until we know it's safe to finalize.
			completed, err := r.delete(ctx, hcluster)
			if err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to delete hostedcluster: %w", err)
			}
			if !completed {
				log.Info("hostedcluster is still deleting", "name", req.NamespacedName)
				return ctrl.Result{RequeueAfter: clusterDeletionRequeueDuration}, nil
			}
		}

		// Once the deletion has occurred, we need to clean up cluster-wide resources
		selector := client.MatchingLabelsSelector{Selector: labels.SelectorFromSet(labels.Set{
			controlplanepkioperatormanifests.OwningHostedClusterNamespaceLabel: hcluster.Namespace,
			controlplanepkioperatormanifests.OwningHostedClusterNameLabel:      hcluster.Name,
		})}
		var crs rbacv1.ClusterRoleList
		if err := r.List(ctx, &crs, selector); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to list cluster roles: %w", err)
		}
		if len(crs.Items) > 0 {
			if err := r.DeleteAllOf(ctx, &rbacv1.ClusterRole{}, selector); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to delete cluster roles: %w", err)
			}
		}
		var crbs rbacv1.ClusterRoleBindingList
		if err := r.List(ctx, &crbs, selector); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to list cluster role bindings: %w", err)
		}
		if len(crbs.Items) > 0 {
			if err := r.DeleteAllOf(ctx, &rbacv1.ClusterRoleBinding{}, selector); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to delete cluster role bindings: %w", err)
			}
		}

		// Remove any referenced resource annotations for this hosted cluster from secrets and configmaps
		deleteReferencedResourceAnnotation := func(obj client.Object) error {
			annotations := obj.GetAnnotations()
			if annotations == nil {
				return nil
			}
			key := k8sutil.ReferencedResourceAnnotationPrefix + hcluster.Name
			if _, ok := annotations[key]; !ok {
				return nil
			}
			delete(annotations, key)
			obj.SetAnnotations(annotations)
			if err := r.Update(ctx, obj); err != nil {
				return err
			}
			return nil
		}

		var secretList corev1.SecretList
		if err := r.List(ctx, &secretList, client.InNamespace(hcluster.Namespace)); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to list secrets: %w", err)
		}
		for _, secret := range secretList.Items {
			if err := deleteReferencedResourceAnnotation(&secret); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to delete referenced resource annotation on secret: %w", err)
			}
		}

		var configmapList corev1.ConfigMapList
		if err := r.List(ctx, &configmapList, client.InNamespace(hcluster.Namespace)); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to list configmaps: %w", err)
		}
		for _, configmap := range configmapList.Items {
			if err := deleteReferencedResourceAnnotation(&configmap); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to delete referenced resource annotation on configmap: %w", err)
			}
		}

		if hcDestroyGracePeriod > 0 {
			if hostedClusterDestroyedCondition == nil || hostedClusterDestroyedCondition.Status != metav1.ConditionTrue {
				hostedClusterDestroyedCondition = &metav1.Condition{
					Type:               string(hyperv1.HostedClusterDestroyed),
					Status:             metav1.ConditionTrue,
					Message:            fmt.Sprintf("Grace period set: %v", hcDestroyGracePeriod),
					Reason:             hyperv1.WaitingForGracePeriodReason,
					LastTransitionTime: metav1.NewTime(r.Clock.Now()),
					ObservedGeneration: hcluster.Generation,
				}

				meta.SetStatusCondition(&hcluster.Status.Conditions, *hostedClusterDestroyedCondition)
				if err := r.Client.Status().Update(ctx, hcluster); err != nil {
					return ctrl.Result{}, fmt.Errorf("failed to update status: %w", err)
				}
				log.Info("Waiting for grace period", "gracePeriod", hcDestroyGracePeriod)
				return ctrl.Result{RequeueAfter: hcDestroyGracePeriod}, nil
			}

			elapsed := r.Clock.Since(hostedClusterDestroyedCondition.LastTransitionTime.Time)
			if elapsed < hcDestroyGracePeriod {
				log.Info("Waiting for grace period", "gracePeriod", hcDestroyGracePeriod)
				return ctrl.Result{RequeueAfter: hcDestroyGracePeriod - elapsed}, nil
			}
			log.Info("grace period finished", "gracePeriod", hcDestroyGracePeriod)
		}

		// Now we can remove the finalizer.
		if controllerutil.ContainsFinalizer(hcluster, HostedClusterFinalizer) {
			controllerutil.RemoveFinalizer(hcluster, HostedClusterFinalizer)
			if err := r.Update(ctx, hcluster); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to remove finalizer from hostedcluster: %w", err)
			}
		}

		log.Info("Deleted hostedcluster", "name", req.NamespacedName)
		return ctrl.Result{}, nil
	}

	// Phase 3: Fix up conversion and reconcile platform defaults.
	originalSpec := hcluster.Spec.DeepCopy()

	// Reconcile converted AWS roles.
	if hcluster.Spec.Platform.AWS != nil {
		if err := r.dereferenceAWSRoles(ctx, hcluster.Name, &hcluster.Spec.Platform.AWS.RolesRef, hcluster.Namespace); err != nil {
			return ctrl.Result{}, err
		}
	}
	if hcluster.Spec.SecretEncryption != nil && hcluster.Spec.SecretEncryption.KMS != nil && hcluster.Spec.SecretEncryption.KMS.AWS != nil {
		if strings.HasPrefix(hcluster.Spec.SecretEncryption.KMS.AWS.Auth.AWSKMSRoleARN, "arn-from-secret::") {
			secretName := strings.TrimPrefix(hcluster.Spec.SecretEncryption.KMS.AWS.Auth.AWSKMSRoleARN, "arn-from-secret::")
			arn, err := r.getARNFromSecret(ctx, hcluster.Name, secretName, hcluster.Namespace)
			if err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to get ARN from secret %s/%s: %w", hcluster.Namespace, secretName, err)
			}
			hcluster.Spec.SecretEncryption.KMS.AWS.Auth.AWSKMSRoleARN = arn
		}
	}

	createOrUpdate := r.createOrUpdate(req)

	// Reconcile platform defaults
	if err := r.reconcilePlatformDefaultSettings(ctx, hcluster, createOrUpdate, log); err != nil {
		return ctrl.Result{}, err
	}

	// Update fields if required.
	if !equality.Semantic.DeepEqual(&hcluster.Spec, originalSpec) {
		log.Info("Updating deprecated fields for hosted cluster")
		return ctrl.Result{}, r.Client.Update(ctx, hcluster)
	}

	// Phase 4: Update status conditions and persist.

	// Set kubeconfig status
	{
		kubeConfigSecret := manifests.KubeConfigSecret(hcluster.Namespace, hcluster.Name)
		err := r.Client.Get(ctx, client.ObjectKeyFromObject(kubeConfigSecret), kubeConfigSecret)
		if err != nil {
			if !apierrors.IsNotFound(err) {
				return ctrl.Result{}, fmt.Errorf("failed to reconcile kubeconfig secret: %w", err)
			}
		} else {
			hcluster.Status.KubeConfig = &corev1.LocalObjectReference{Name: kubeConfigSecret.Name}
		}
	}

	// Reconcile the ICSP/IDMS from the management cluster
	err = r.RegistryProvider.Reconcile(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	releaseProvider := r.RegistryProvider.GetReleaseProvider()
	registryClientImageMetadataProvider := r.RegistryProvider.GetMetadataProvider()

	// Set kubeconfig status unconditionally — all supported CPO versions expose the custom kubeconfig.
	if len(hcluster.Spec.KubeAPIServerDNSName) > 0 {
		CustomKubeconfigSecret := manifests.KubeConfigExternalSecret(hcluster.Namespace, hcluster.Name)
		err := r.Client.Get(ctx, client.ObjectKeyFromObject(CustomKubeconfigSecret), CustomKubeconfigSecret)
		if err != nil {
			if !apierrors.IsNotFound(err) {
				return ctrl.Result{}, fmt.Errorf("failed to reconcile external kubeconfig secret: %w", err)
			}
		} else {
			hcluster.Status.CustomKubeconfig = &corev1.LocalObjectReference{Name: CustomKubeconfigSecret.Name}
		}
	}

	// Set kubeadminPassword status
	{
		explicitOauthConfig := hcluster.Spec.Configuration != nil && hcluster.Spec.Configuration.OAuth != nil
		if explicitOauthConfig {
			hcluster.Status.KubeadminPassword = nil
		} else {
			kubeadminPasswordSecret := manifests.KubeadminPasswordSecret(hcluster.Namespace, hcluster.Name)
			err := r.Client.Get(ctx, client.ObjectKeyFromObject(kubeadminPasswordSecret), kubeadminPasswordSecret)
			if err != nil {
				if !apierrors.IsNotFound(err) {
					return ctrl.Result{}, fmt.Errorf("failed to reconcile kubeadmin password secret: %w", err)
				}
			} else {
				hcluster.Status.KubeadminPassword = &corev1.LocalObjectReference{Name: kubeadminPasswordSecret.Name}
			}
		}
	}

	// Set version status
	hcluster.Status.Version = computeClusterVersionStatus(r.Clock, hcluster, hcp)

	// Copy the CVO conditions from the HCP.
	hcpCVOConditions := map[hyperv1.ConditionType]*metav1.Condition{
		hyperv1.ClusterVersionSucceeding:       nil,
		hyperv1.ClusterVersionProgressing:      nil,
		hyperv1.ClusterVersionReleaseAccepted:  nil,
		hyperv1.ClusterVersionRetrievedUpdates: nil,
		hyperv1.ClusterVersionUpgradeable:      nil,
		hyperv1.ClusterVersionAvailable:        nil,
	}
	if hcp != nil {
		hcpCVOConditions = map[hyperv1.ConditionType]*metav1.Condition{
			hyperv1.ClusterVersionSucceeding:       meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ClusterVersionFailing)),
			hyperv1.ClusterVersionProgressing:      meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ClusterVersionProgressing)),
			hyperv1.ClusterVersionReleaseAccepted:  meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ClusterVersionReleaseAccepted)),
			hyperv1.ClusterVersionRetrievedUpdates: meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ClusterVersionRetrievedUpdates)),
			hyperv1.ClusterVersionUpgradeable:      meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ClusterVersionUpgradeable)),
			hyperv1.ClusterVersionAvailable:        meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ClusterVersionAvailable)),
		}
	}

	for conditionType := range hcpCVOConditions {
		var hcCVOCondition *metav1.Condition
		// Set unknown status.
		var unknownStatusMessage string
		if hcpCVOConditions[conditionType] == nil {
			unknownStatusMessage = "Condition not found in the CVO."
		}

		hcCVOCondition = &metav1.Condition{
			Type:               string(conditionType),
			Status:             metav1.ConditionUnknown,
			Reason:             hyperv1.StatusUnknownReason,
			Message:            unknownStatusMessage,
			ObservedGeneration: hcluster.Generation,
		}

		if hcp != nil && hcpCVOConditions[conditionType] != nil {
			// Bubble up info from HCP.
			hcCVOCondition = hcpCVOConditions[conditionType]
			hcCVOCondition.ObservedGeneration = hcluster.Generation

			// Inverse ClusterVersionFailing condition into ClusterVersionSucceeding
			// So consumers e.g. UI can categorize as good (True) / bad (False).
			if conditionType == hyperv1.ClusterVersionSucceeding {
				hcCVOCondition.Type = string(hyperv1.ClusterVersionSucceeding)
				hcCVOCondition.Status = invertConditionStatus(hcpCVOConditions[conditionType].Status)
			}
		}

		if hcCVOCondition.Type == string(hyperv1.ClusterVersionRetrievedUpdates) && hcCVOCondition.Reason == hyperv1.StatusUnknownReason {
			// until all HostedControlPlane controllers understand how to propagate this condition, avoid bothering folks with unknown status in HostedCluster conditions.
			meta.RemoveStatusCondition(&hcluster.Status.Conditions, string(hyperv1.ClusterVersionRetrievedUpdates))
			continue
		}

		meta.SetStatusCondition(&hcluster.Status.Conditions, *hcCVOCondition)
	}

	// Copy the Degraded condition on the hostedcontrolplane
	{
		condition := &metav1.Condition{
			Type:               string(hyperv1.HostedClusterDegraded),
			Status:             metav1.ConditionUnknown,
			Reason:             hyperv1.StatusUnknownReason,
			Message:            "The hosted control plane is not found",
			ObservedGeneration: hcluster.Generation,
		}
		if hcp != nil {
			degradedCondition := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.HostedControlPlaneDegraded))
			if degradedCondition != nil {
				condition = degradedCondition
				condition.Type = string(hyperv1.HostedClusterDegraded)
				if condition.Status == metav1.ConditionFalse {
					condition.Message = "The hosted cluster is not degraded"
				}
			}
		}
		condition.ObservedGeneration = hcluster.Generation
		meta.SetStatusCondition(&hcluster.Status.Conditions, *condition)
	}

	// Copy the ValidKubeVirtInfraNetworkMTU condition from the HostedControlPlane
	if hcluster.Spec.Platform.Type == hyperv1.KubevirtPlatform {
		if hcp != nil {
			validMtuCondCreated := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ValidKubeVirtInfraNetworkMTU))
			if validMtuCondCreated != nil {
				validMtuCondCreated.ObservedGeneration = hcluster.Generation
				meta.SetStatusCondition(&hcluster.Status.Conditions, *validMtuCondCreated)
			}
		}
		if err := r.syncKVLiveMigratableCondition(ctx, hcluster); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to update condition: %w", err)
		}
	}

	// Copy conditions from hostedcontrolplane
	{
		hcpConditions := []hyperv1.ConditionType{
			hyperv1.EtcdAvailable,
			hyperv1.KubeAPIServerAvailable,
			hyperv1.InfrastructureReady,
			hyperv1.ExternalDNSReachable,
			hyperv1.ValidHostedControlPlaneConfiguration,
			hyperv1.ValidReleaseInfo,
			hyperv1.ValidIDPConfiguration,
			hyperv1.HostedClusterRestoredFromBackup,
			hyperv1.DataPlaneConnectionAvailable,
			hyperv1.ControlPlaneConnectionAvailable,
			hyperv1.EtcdBackupSucceeded,
			hyperv1.ConfigOperatorReconciliationSucceeded,
		}
		// GCPFirewallRulesReady is GCP-specific; only propagate it for GCP
		// HostedClusters so non-GCP clusters don't gain an Unknown condition.
		if hcluster.Spec.Platform.Type == hyperv1.GCPPlatform {
			hcpConditions = append(hcpConditions, hyperv1.GCPFirewallRulesReady)
		}

		if hcluster.Spec.Platform.AWS != nil && hcluster.Spec.Platform.AWS.ManagedDNS.IngressDomainPrefix != "" {
			hcpConditions = append(hcpConditions, hyperv1.AWSManagedDNSAvailable)
		} else {
			// Managed DNS was disabled (or never enabled); drop any stale condition
			// so consumers don't read outdated managed-DNS status.
			meta.RemoveStatusCondition(&hcluster.Status.Conditions, string(hyperv1.AWSManagedDNSAvailable))
		}

		for _, conditionType := range hcpConditions {
			condition := &metav1.Condition{
				Type:               string(conditionType),
				Status:             metav1.ConditionUnknown,
				Reason:             hyperv1.StatusUnknownReason,
				Message:            "The hosted control plane is not found",
				ObservedGeneration: hcluster.Generation,
			}
			if hcp != nil {
				hcpCondition := meta.FindStatusCondition(hcp.Status.Conditions, string(conditionType))
				if hcpCondition != nil {
					if conditionType == hyperv1.GCPFirewallRulesReady {
						hcpCondition = gcpFirewallRulesReadyCondition(hcp, hcpCondition)
					}
					condition = hcpCondition
				} else {
					condition.Message = "Condition not found in the HCP"
				}
			}
			condition.ObservedGeneration = hcluster.Generation
			meta.SetStatusCondition(&hcluster.Status.Conditions, *condition)
		}
	}

	// Aggregate deprecated-configuration warnings from the HostedCluster and the HCP.
	r.reconcileDeprecatedConfigurationStatus(hcluster, hcp)

	// Copy the platform status from the hostedcontrolplane
	if hcp != nil {
		hcluster.Status.Platform = hcp.Status.Platform
		hcluster.Status.AutoNode = hcp.Status.AutoNode
	}

	// Copy the secret encryption status from the hostedcontrolplane
	if hcp != nil {
		hcp.Status.SecretEncryption.DeepCopyInto(&hcluster.Status.SecretEncryption)
	}

	// Copy the control plane version status from the hostedcontrolplane
	propagateControlPlaneVersion(hcluster, hcp)
	reconcileInstallationStage(ctx, r.Client, hcluster, hcp, controlPlaneNamespace.Name)

	// Set the AutoNodeEnabled condition reflecting both spec intent and actual component rollout progress.
	autoNodeCondition, autoNodeProgressing := r.reconcileAutoNodeEnabledCondition(ctx, hcluster, controlPlaneNamespace.Name)
	meta.SetStatusCondition(&hcluster.Status.Conditions, autoNodeCondition)

	// Copy the AWSDefaultSecurityGroupCreated condition from the hostedcontrolplane
	if hcluster.Spec.Platform.Type == hyperv1.AWSPlatform {
		if hcp != nil {
			sgCreated := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.AWSDefaultSecurityGroupCreated))
			if sgCreated != nil {
				sgCreated.ObservedGeneration = hcluster.Generation
				meta.SetStatusCondition(&hcluster.Status.Conditions, *sgCreated)
			}

			validKMSConfig := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ValidAWSKMSConfig))
			if validKMSConfig != nil {
				validKMSConfig.ObservedGeneration = hcluster.Generation
				meta.SetStatusCondition(&hcluster.Status.Conditions, *validKMSConfig)
			}
		}
	}

	if hcluster.Spec.Platform.Type == hyperv1.AzurePlatform {
		if hcp != nil {
			validKMSConfig := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ValidAzureKMSConfig))
			if validKMSConfig != nil {
				validKMSConfig.ObservedGeneration = hcluster.Generation
				meta.SetStatusCondition(&hcluster.Status.Conditions, *validKMSConfig)
			}
		}
	}

	// Copy the EtcdDataEncryptionUpToDate condition from the HostedControlPlane
	if hcp != nil {
		encryptionCond := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.EtcdDataEncryptionUpToDate))
		if encryptionCond != nil {
			encryptionCond.ObservedGeneration = hcluster.Generation
			meta.SetStatusCondition(&hcluster.Status.Conditions, *encryptionCond)
		}
	}

	// Reconcile unmanaged etcd client tls secret validation error status. Note only update status on validation error case to
	// provide clear status to the user on the resource without having to look at operator logs.
	{
		if hcluster.Spec.Etcd.ManagementType == hyperv1.Unmanaged {
			unmanagedEtcdTLSClientSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: hcluster.GetNamespace(),
					Name:      hcluster.Spec.Etcd.Unmanaged.TLS.ClientSecret.Name,
				},
			}
			if err := r.Client.Get(ctx, client.ObjectKeyFromObject(unmanagedEtcdTLSClientSecret), unmanagedEtcdTLSClientSecret); err != nil {
				if apierrors.IsNotFound(err) {
					unmanagedEtcdTLSClientSecret = nil
				} else {
					return ctrl.Result{}, fmt.Errorf("failed to get unmanaged etcd tls secret: %w", err)
				}
			}
			meta.SetStatusCondition(&hcluster.Status.Conditions, computeUnmanagedEtcdAvailability(hcluster, unmanagedEtcdTLSClientSecret))
		}
	}

	// Set the Available condition
	// TODO: This is really setting something that could be more granular like
	// HostedControlPlaneAvailable, and then the HostedCluster high-level Available
	// condition could be computed as a function of the granular ThingAvailable
	// conditions (so that it could incorporate e.g. HostedControlPlane and IgnitionServer
	// availability in the ultimate HostedCluster Available condition)
	{
		availableCondition := computeHostedClusterAvailability(hcluster, hcp)
		_, isHasBeenAvailableAnnotationSet := hcluster.Annotations[hcmetrics.HasBeenAvailableAnnotation]

		meta.SetStatusCondition(&hcluster.Status.Conditions, availableCondition)

		if availableCondition.Status == metav1.ConditionTrue && !isHasBeenAvailableAnnotationSet {
			original := hcluster.DeepCopy()

			if hcluster.Annotations == nil {
				hcluster.Annotations = make(map[string]string)
			}

			hcluster.Annotations[hcmetrics.HasBeenAvailableAnnotation] = "true"

			if err := r.Patch(ctx, hcluster, client.MergeFromWithOptions(original)); err != nil {
				return ctrl.Result{}, fmt.Errorf("cannot patch hosted cluster with has been available annotation: %w", err)
			}
		}
	}

	// Set ManagementClusterResourcePressure condition based on pod scheduling failures.
	reconcileManagementClusterResourcePressure(ctx, r.Client, hcluster, controlPlaneNamespace.Name)

	// Copy AWSEndpointAvailable and AWSEndpointServiceAvailable conditions from the AWSEndpointServices.
	if hcluster.Spec.Platform.Type == hyperv1.AWSPlatform {
		hcpNamespace := pkgmanifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name)
		var awsEndpointServiceList hyperv1.AWSEndpointServiceList
		if err := r.List(ctx, &awsEndpointServiceList, &client.ListOptions{Namespace: hcpNamespace}); err != nil {
			condition := metav1.Condition{
				Type:    string(hyperv1.AWSEndpointAvailable),
				Status:  metav1.ConditionUnknown,
				Reason:  hyperv1.NotFoundReason,
				Message: fmt.Sprintf("error listing awsendpointservices in namespace %s: %v", hcpNamespace, err),
			}
			meta.SetStatusCondition(&hcluster.Status.Conditions, condition)
		} else {
			meta.SetStatusCondition(&hcluster.Status.Conditions, computeAWSEndpointServiceCondition(awsEndpointServiceList, hyperv1.AWSEndpointAvailable))
			meta.SetStatusCondition(&hcluster.Status.Conditions, computeAWSEndpointServiceCondition(awsEndpointServiceList, hyperv1.AWSEndpointServiceAvailable))
		}
	}

	// Copy GCPEndpointAvailable, GCPServiceAttachmentAvailable and GCPACMECNAMEAvailable conditions from the GCPPrivateServiceConnect resources.
	if hcluster.Spec.Platform.Type == hyperv1.GCPPlatform {
		hcpNamespace := pkgmanifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name)
		var gcpPSCList hyperv1.GCPPrivateServiceConnectList
		if err := r.List(ctx, &gcpPSCList, &client.ListOptions{Namespace: hcpNamespace}); err != nil {
			condition := metav1.Condition{
				Type:    string(hyperv1.GCPEndpointAvailable),
				Status:  metav1.ConditionUnknown,
				Reason:  hyperv1.NotFoundReason,
				Message: fmt.Sprintf("error listing GCPPrivateServiceConnect in namespace %s: %v", hcpNamespace, err),
			}
			meta.SetStatusCondition(&hcluster.Status.Conditions, condition)
		} else {
			meta.SetStatusCondition(&hcluster.Status.Conditions, computeGCPPSCCondition(gcpPSCList, hyperv1.GCPEndpointAvailable))
			meta.SetStatusCondition(&hcluster.Status.Conditions, computeGCPPSCCondition(gcpPSCList, hyperv1.GCPServiceAttachmentAvailable))
			propagateGCPPSCACMECNAMECondition(hcluster, gcpPSCList)
		}
	}

	// Copy Azure Private Link conditions from the AzurePrivateLinkService resources.
	// ARO HCP uses Swift networking, not Private Link Services.
	if hcluster.Spec.Platform.Type == hyperv1.AzurePlatform && !netutil.UseSwiftNetworkingHC(hcluster) {
		hcpNamespace := pkgmanifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name)
		var azPLSList hyperv1.AzurePrivateLinkServiceList
		if err := r.List(ctx, &azPLSList, &client.ListOptions{Namespace: hcpNamespace}); err != nil {
			condition := metav1.Condition{
				Type:    string(hyperv1.AzurePrivateLinkServiceAvailable),
				Status:  metav1.ConditionUnknown,
				Reason:  hyperv1.NotFoundReason,
				Message: fmt.Sprintf("error listing AzurePrivateLinkService in namespace %s: %v", hcpNamespace, err),
			}
			meta.SetStatusCondition(&hcluster.Status.Conditions, condition)
		} else if len(azPLSList.Items) > 0 {
			meta.SetStatusCondition(&hcluster.Status.Conditions, computeAzurePLSCondition(azPLSList, hyperv1.AzurePrivateLinkServiceAvailable))
			meta.SetStatusCondition(&hcluster.Status.Conditions, computeAzurePLSCondition(azPLSList, hyperv1.AzurePLSCreated))
			meta.SetStatusCondition(&hcluster.Status.Conditions, computeAzurePLSCondition(azPLSList, hyperv1.AzureInternalLoadBalancerAvailable))
			meta.SetStatusCondition(&hcluster.Status.Conditions, computeAzurePLSCondition(azPLSList, hyperv1.AzurePrivateEndpointAvailable))
			meta.SetStatusCondition(&hcluster.Status.Conditions, computeAzurePLSCondition(azPLSList, hyperv1.AzurePrivateDNSAvailable))
		}
	}

	// Set ValidConfiguration condition
	{
		condition := metav1.Condition{
			Type:               string(hyperv1.ValidHostedClusterConfiguration),
			ObservedGeneration: hcluster.Generation,
		}
		if err := r.validateConfigAndClusterCapabilities(ctx, hcluster); err != nil {
			condition.Status = metav1.ConditionFalse
			condition.Message = err.Error()
			condition.Reason = hyperv1.InvalidConfigurationReason
		} else {
			condition.Status = metav1.ConditionTrue
			condition.Message = "Configuration passes validation"
			condition.Reason = hyperv1.AsExpectedReason
		}
		meta.SetStatusCondition(&hcluster.Status.Conditions, condition)
	}

	// Set SupportedHostedCluster condition
	{
		condition := metav1.Condition{
			Type:               string(hyperv1.SupportedHostedCluster),
			ObservedGeneration: hcluster.Generation,
		}
		if err := r.validateHostedClusterSupport(hcluster); err != nil {
			condition.Status = metav1.ConditionFalse
			condition.Message = err.Error()
			condition.Reason = hyperv1.UnsupportedHostedClusterReason
		} else {
			condition.Status = metav1.ConditionTrue
			condition.Message = "HostedCluster is supported by operator configuration"
			condition.Reason = hyperv1.AsExpectedReason
		}
		meta.SetStatusCondition(&hcluster.Status.Conditions, condition)
	}

	// Set ValidProxyConfiguration condition
	meta.SetStatusCondition(&hcluster.Status.Conditions, r.validProxyConfigurationCondition(ctx, log, hcluster))

	// Set Ignition Server endpoint
	{
		serviceStrategy := servicePublishingStrategyByType(hcluster, hyperv1.Ignition)
		if serviceStrategy == nil {
			// We don't return the error here as reconciling won't solve the input problem.
			// An update event will trigger reconciliation.
			log.Error(fmt.Errorf("ignition server service strategy not specified"), "")
			return ctrl.Result{}, refreshErr // retry a failed refresh of the control plane release pull secret copy
		}
		switch serviceStrategy.Type {
		case hyperv1.Route:
			if serviceStrategy.Route != nil && serviceStrategy.Route.Hostname != "" {
				hcluster.Status.IgnitionEndpoint = serviceStrategy.Route.Hostname
			} else {
				ignitionServerRoute := ignitionserver.Route(controlPlaneNamespace.GetName())
				if err := r.Client.Get(ctx, client.ObjectKeyFromObject(ignitionServerRoute), ignitionServerRoute); err != nil {
					if !apierrors.IsNotFound(err) {
						return ctrl.Result{}, fmt.Errorf("failed to get ignitionServerRoute: %w", err)
					}
				}
				if ignitionServerRoute.Spec.Host != "" {
					hcluster.Status.IgnitionEndpoint = ignitionServerRoute.Spec.Host
				}
			}
		case hyperv1.NodePort:
			if serviceStrategy.NodePort == nil {
				// We don't return the error here as reconciling won't solve the input problem.
				// An update event will trigger reconciliation.
				log.Error(fmt.Errorf("nodeport metadata not specified for ignition service"), "")
				return ctrl.Result{}, refreshErr // retry a failed refresh of the control plane release pull secret copy
			}
			ignitionService := ignitionserver.ProxyService(controlPlaneNamespace.GetName())
			if err = r.Client.Get(ctx, client.ObjectKeyFromObject(ignitionService), ignitionService); err != nil {
				if !apierrors.IsNotFound(err) {
					return ctrl.Result{}, fmt.Errorf("failed to get ignition proxy service: %w", err)
				} else {
					// ignition-server-proxy service not found, possible IBM platform or older CPO that doesn't create the service
					ignitionService = ignitionserver.Service(controlPlaneNamespace.GetName())
					if err = r.Client.Get(ctx, client.ObjectKeyFromObject(ignitionService), ignitionService); err != nil {
						if !apierrors.IsNotFound(err) {
							return ctrl.Result{}, fmt.Errorf("failed to get ignition service: %w", err)
						}
					}
				}
			}
			if err == nil && serviceFirstNodePortAvailable(ignitionService) {
				hcluster.Status.IgnitionEndpoint = net.JoinHostPort(serviceStrategy.NodePort.Address, strconv.Itoa(int(ignitionService.Spec.Ports[0].NodePort)))
			}
		default:
			// We don't return the error here as reconciling won't solve the input problem.
			// An update event will trigger reconciliation.
			log.Error(fmt.Errorf("unknown service strategy type for ignition service: %s", serviceStrategy.Type), "")
			return ctrl.Result{}, refreshErr // retry a failed refresh of the control plane release pull secret copy
		}
	}

	// Set the Control Plane and OAuth endpoints URL
	{
		if hcp != nil {
			hcluster.Status.ControlPlaneEndpoint = hcp.Status.ControlPlaneEndpoint

			// TODO: (cewong) Remove this hack when we no longer need to support HostedControlPlanes that report
			// the wrong port for the route strategy.
			if isAPIServerRoute(hcluster) {
				hcluster.Status.ControlPlaneEndpoint.Port = 443
			}
			hcluster.Status.OAuthCallbackURLTemplate = hcp.Status.OAuthCallbackURLTemplate
		}
	}

	// Set the ignition server availability condition by checking its deployment.
	{
		// Assume the server is unavailable unless proven otherwise.
		newCondition := metav1.Condition{
			Type:   string(hyperv1.IgnitionEndpointAvailable),
			Status: metav1.ConditionUnknown,
			Reason: hyperv1.StatusUnknownReason,
		}
		// Check to ensure the deployment exists and is available.
		deployment := ignitionserver.Deployment(controlPlaneNamespace.Name)
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(deployment), deployment); err != nil {
			if apierrors.IsNotFound(err) {
				newCondition = metav1.Condition{
					Type:    string(hyperv1.IgnitionEndpointAvailable),
					Status:  metav1.ConditionFalse,
					Reason:  hyperv1.NotFoundReason,
					Message: "Ignition server deployment not found",
				}
			} else {
				return ctrl.Result{}, fmt.Errorf("failed to get ignition server deployment: %w", err)
			}
		} else {
			// Assume the deployment is unavailable until proven otherwise.
			newCondition = metav1.Condition{
				Type:    string(hyperv1.IgnitionEndpointAvailable),
				Status:  metav1.ConditionFalse,
				Reason:  hyperv1.WaitingForAvailableReason,
				Message: "Ignition server deployment is not yet available",
			}
			for _, cond := range deployment.Status.Conditions {
				if cond.Type == appsv1.DeploymentAvailable && cond.Status == corev1.ConditionTrue {
					newCondition = metav1.Condition{
						Type:    string(hyperv1.IgnitionEndpointAvailable),
						Status:  metav1.ConditionTrue,
						Reason:  hyperv1.AsExpectedReason,
						Message: "Ignition server deployment is available",
					}
					break
				}
			}
		}
		newCondition.ObservedGeneration = hcluster.Generation
		meta.SetStatusCondition(&hcluster.Status.Conditions, newCondition)
	}
	meta.SetStatusCondition(&hcluster.Status.Conditions, reconcilerpolicy.GenerateReconciliationActiveCondition(hcluster.Spec.PausedUntil, hcluster.Generation))

	// Set ValidReleaseImage condition
	{
		condition := meta.FindStatusCondition(hcluster.Status.Conditions, string(hyperv1.ValidReleaseImage))

		// This check can be expensive looking up release image versions
		// (hopefully they are cached).  Skip if we have already observed for
		// this generation.
		if condition == nil || condition.ObservedGeneration != hcluster.Generation || condition.Status != metav1.ConditionTrue {
			condition := metav1.Condition{
				Type:               string(hyperv1.ValidReleaseImage),
				ObservedGeneration: hcluster.Generation,
			}
			err := r.validateReleaseImage(ctx, hcluster, releaseProvider)
			if err != nil {
				condition.Status = metav1.ConditionFalse
				condition.Message = err.Error()

				if errors.Is(err, hyperutil.ErrPullSecretUnavailable) {
					condition.Reason = hyperv1.SecretNotFoundReason
				} else {
					condition.Reason = hyperv1.InvalidImageReason
				}
			} else {
				condition.Status = metav1.ConditionTrue
				condition.Message = "Release image is valid"
				condition.Reason = hyperv1.AsExpectedReason
			}
			meta.SetStatusCondition(&hcluster.Status.Conditions, condition)
		}
	}

	// Set HostedCluster payload arch
	payloadArch, err := hyperutil.DetermineHostedClusterPayloadArch(ctx, r.Client, hcluster, registryClientImageMetadataProvider)
	if err != nil {
		log.Error(err, "failed to determine payload arch")
		reason := hyperv1.PayloadArchNotFoundReason
		if errors.Is(err, hyperutil.ErrPullSecretUnavailable) {
			reason = hyperv1.SecretNotFoundReason
		}
		meta.SetStatusCondition(&hcluster.Status.Conditions, metav1.Condition{
			Type:               string(hyperv1.ValidReleaseImage),
			Status:             metav1.ConditionFalse,
			ObservedGeneration: hcluster.Generation,
			Message:            err.Error(),
			Reason:             reason,
		})
	} else {
		hcluster.Status.PayloadArch = payloadArch
	}

	var releaseImage *releaseinfo.ReleaseImage

	// Set Progressing condition
	{
		condition := metav1.Condition{
			Type:               string(hyperv1.HostedClusterProgressing),
			ObservedGeneration: hcluster.Generation,
			Status:             metav1.ConditionFalse,
			Message:            "HostedCluster is at expected version",
			Reason:             hyperv1.AsExpectedReason,
		}
		refWithDigest := func() (string, error) {
			ps, psErr := hyperutil.GetPullSecretBytes(ctx, r.Client, hcluster)
			if psErr != nil {
				return "", psErr
			}
			_, ref, err := registryClientImageMetadataProvider.GetDigest(ctx, hcluster.Spec.Release.Image, ps)
			if err != nil {
				return "", err
			}
			return ref.String(), nil
		}

		releaseImage, err = r.lookupReleaseImage(ctx, hcluster, releaseProvider)
		if err != nil {
			condition.Status = metav1.ConditionFalse
			condition.Message = err.Error()
			condition.Reason = hyperv1.BlockedReason
		} else {
			progressing, err := isProgressing(hcluster, releaseImage, refWithDigest)
			if err != nil {
				condition.Status = metav1.ConditionFalse
				condition.Message = err.Error()
				condition.Reason = hyperv1.BlockedReason
			}
			if progressing {
				condition.Status = metav1.ConditionTrue
				condition.Message = "HostedCluster is deploying, upgrading, or reconfiguring"
				condition.Reason = "Progressing"
			}
		}

		meta.SetStatusCondition(&hcluster.Status.Conditions, condition)
	}

	// Copy the configuration status from the hostedcontrolplane
	if hcp != nil {
		hcluster.Status.Configuration = hcp.Status.Configuration
	}

	// Persist status updates
	if err := r.Client.Status().Update(ctx, hcluster); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to update status: %w", err)
	}

	// Phase 5: Prerequisites — finalizers, pause check, validation gates, namespace, platform setup.

	// Ensure the cluster has a finalizer for cleanup and update right away.
	if !controllerutil.ContainsFinalizer(hcluster, HostedClusterFinalizer) {
		controllerutil.AddFinalizer(hcluster, HostedClusterFinalizer)
		if err := r.Update(ctx, hcluster); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{Requeue: true}, nil
			}
			return ctrl.Result{}, fmt.Errorf("failed to add finalizer to cluster: %w", err)
		}
	}

	// Ensure the CAPI deployments have finalizers
	if err := r.reconcileCAPIFinalizers(ctx, hcluster, false); err != nil {
		return ctrl.Result{}, fmt.Errorf("error adding finalizers to CAPI deployments: %w", err)
	}

	// if paused: ensure associated HostedControlPlane (if it exists) is also paused and stop reconciliation
	if isPaused, duration := reconcilerpolicy.IsReconciliationPaused(log, hcluster.Spec.PausedUntil); isPaused {
		if err := pauseHostedControlPlane(ctx, r.Client, hcp, hcluster.Spec.PausedUntil); err != nil {
			return ctrl.Result{}, err
		}
		if err := pauseCAPICluster(ctx, r.Client, hcluster, true); err != nil {
			return ctrl.Result{}, err
		}
		log.Info("Reconciliation paused", "name", req.NamespacedName, "pausedUntil", *hcluster.Spec.PausedUntil)
		if refreshErr != nil {
			// Retry the refresh: a paused reconcile is otherwise not requeued
			// before the pause ends.
			return ctrl.Result{}, refreshErr
		}
		return ctrl.Result{RequeueAfter: duration}, nil
	}
	// From here on the regular sync writes the copy again and reports its own
	// failure, so a failed refresh is only returned by the gates below that end
	// the reconcile without an error before that sync runs.

	if err := r.defaultClusterIDsIfNeeded(ctx, hcluster); err != nil {
		return ctrl.Result{}, err
	}

	// Set the infraID as Tag on all created AWS
	if err := r.reconcileAWSResourceTags(ctx, hcluster); err != nil {
		return ctrl.Result{}, err
	}

	// Block here if the cluster configuration does not pass validation
	{
		validConfig := meta.FindStatusCondition(hcluster.Status.Conditions, string(hyperv1.ValidHostedClusterConfiguration))
		if validConfig != nil && validConfig.Status == metav1.ConditionFalse {
			// an error should be returned here because the ValidHostedClusterConfiguration status may be transient
			return ctrl.Result{}, fmt.Errorf("configuration is invalid: %s", validConfig.Message)
		}
		supportedHostedCluster := meta.FindStatusCondition(hcluster.Status.Conditions, string(hyperv1.SupportedHostedCluster))
		if supportedHostedCluster != nil && supportedHostedCluster.Status == metav1.ConditionFalse {
			log.Error(fmt.Errorf("not supported by operator configuration"), "reconciliation is blocked", "message", supportedHostedCluster.Message)
			return ctrl.Result{}, refreshErr
		}
		validReleaseImage := meta.FindStatusCondition(hcluster.Status.Conditions, string(hyperv1.ValidReleaseImage))
		if validReleaseImage != nil && validReleaseImage.Status == metav1.ConditionFalse {
			if validReleaseImage.Reason == hyperv1.SecretNotFoundReason {
				// Continue with degraded reconciliation — PullSecretSync will capture
				// the error as critical and CoreHCPChain will still reconcile the HCP.
				log.Error(fmt.Errorf("%s", validReleaseImage.Message), "pull secret unavailable, continuing with degraded reconciliation")
			} else {
				log.Error(fmt.Errorf("release image is invalid"), "reconciliation is blocked", "message", validReleaseImage.Message)
				return ctrl.Result{}, refreshErr
			}
		}
		if releaseImage != nil {
			upgrading, msg, err := isUpgrading(hcluster, releaseImage)
			if upgrading {
				if err != nil {
					log.Error(err, "reconciliation is blocked", "message", validReleaseImage.Message)
					return ctrl.Result{}, refreshErr
				}
				if msg != "" {
					log.Info(msg)
				}
			}
		}
	}

	// --- Categorized reconcile operations with structured error reporting ---
	//
	// Operations are classified as critical or nonCritical:
	//   - critical: failures block downstream component operations (Phase 8).
	//   - nonCritical: failures are collected but never block other work.
	//
	// Blocking rules:
	//   - Critical sync failures → Phase 8 components blocked.
	//   - Core HCP chain failure / nil HCP → Phase 8 components blocked.
	//   - Non-critical sync → never blocked, always runs.

	report := &reconcileReport{ctx: ctx}

	// Phase 5: Pull secret, CPO image resolution, and namespace setup.
	// These are grouped because namespace PSA labels depend on CPO image labels —
	// reconciling the namespace without them could downgrade security. When this
	// block fails (e.g. pull secret unavailable), the namespace retains its
	// existing labels from a previous successful reconcile, and CoreHCPChain
	// still runs to propagate HCP spec fields.
	var pullSecretBytes []byte
	controlPlaneOperatorImage := r.HypershiftOperatorImage
	var controlPlaneOperatorImageLabels map[string]string
	controlPlaneOperatorImageLabelsResolved := false

	report.execute("CPOImageAndNamespace", critical, func() error {
		basePullSecretBytes, err := hyperutil.GetPullSecretBytes(ctx, r.Client, hcluster)
		if err != nil {
			return fmt.Errorf("failed to get pull secret: %w", err)
		}
		// pullSecretBytes carries the additional control plane release credential
		// and is only for lookups of the control plane release payload: the CPO
		// image resolution here and platform.GetPlatform below. Data plane lookups
		// in this reconcile read the pull secret separately and must not use it.
		pullSecretBytes, err = pullsecret.ForHostedCluster(ctx, r.Client, hcluster, r.controlPlaneReleasePullSecretSourceKey(), basePullSecretBytes)
		if err != nil {
			return fmt.Errorf("failed to resolve control plane release pull secret: %w", err)
		}
		// The CPO image may come from an annotation, the overrides or the operator
		// image rather than the payload; its metadata is then read with the base
		// pull secret.
		var cpoImagePullSecret []byte
		controlPlaneOperatorImage, cpoImagePullSecret, err = imageregistry.ResolveControlPlaneOperatorImage(ctx, hcluster, releaseProvider, r.HypershiftOperatorImage, basePullSecretBytes, pullSecretBytes)
		if err != nil {
			return fmt.Errorf("failed to get controlPlaneOperatorImage: %w", err)
		}
		controlPlaneOperatorImageLabels, err = imageregistry.GetControlPlaneOperatorImageLabels(ctx, hcluster, controlPlaneOperatorImage, cpoImagePullSecret, registryClientImageMetadataProvider)
		if err != nil {
			return fmt.Errorf("failed to get controlPlaneOperatorImageLabels: %w", err)
		}
		controlPlaneOperatorImageLabelsResolved = true

		return r.reconcileControlPlaneNamespace(ctx, createOrUpdate, hcluster, controlPlaneNamespace, controlPlaneOperatorImageLabels)
	})

	report.execute("ValidateAndReconcileGCPTags", critical, func() error {
		return validateGCPResourceTagsSupport(hcluster, controlPlaneOperatorImageLabelsResolved, controlPlaneOperatorImageLabels)
	})

	cpoHasUtilities := false
	utilitiesImage := r.HypershiftOperatorImage
	if _, hasLabel := controlPlaneOperatorImageLabels[controlPlaneOperatorSubcommandsLabel]; hasLabel {
		cpoHasUtilities = true
		utilitiesImage = controlPlaneOperatorImage
	}
	// This sync runs before platform.GetPlatform, which can end the reconcile
	// early. Removal of a stale copy does not depend on it: that already ran at
	// the start of the reconcile, ahead of pause handling and validation.
	report.execute("ControlPlaneReleasePullSecretSync", critical, func() error {
		return r.reconcileControlPlaneReleasePullSecretSync(ctx, controlPlaneReleasePinned, createOrUpdate, controlPlaneNamespace.Name)
	})

	// Platform is a hard prerequisite — all framework operations use the platform
	// interface and would panic on nil. GetPlatform handles nil pullSecretBytes.
	p, err := platform.GetPlatform(ctx, hcluster, releaseProvider, utilitiesImage, pullSecretBytes)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Phase 6a: Critical sync operations.
	// These must succeed for downstream component deployments to function.
	report.execute("PlatformCredentials", critical, func() error {
		return r.reconcilePlatformCredentialsWithStatus(ctx, hcluster, createOrUpdate, controlPlaneNamespace.Name, p)
	})

	report.execute("PullSecretSync", critical, func() error {
		return r.reconcilePullSecretSync(ctx, hcluster, createOrUpdate, controlPlaneNamespace.Name)
	})

	report.execute("SecretEncryptionSync", critical, func() error {
		return r.reconcileSecretEncryptionSync(ctx, hcluster, createOrUpdate, controlPlaneNamespace.Name, p)
	})

	// Phase 6b: Non-critical sync operations.
	// These run independently and never block downstream work.
	// TODO: move RestoredFromBackup to Phase 4 — it's status/annotation propagation, not a sync operation.
	report.execute("RestoredFromBackup", nonCritical, func() error {
		return r.reconcileRestoredFromBackupWithStatus(ctx, hcluster, hcp)
	})

	report.execute("AuditWebhookSync", nonCritical, func() error {
		return r.reconcileAuditWebhookSync(ctx, hcluster, createOrUpdate, controlPlaneNamespace.Name)
	})

	report.execute("SSHKeySync", nonCritical, func() error {
		return r.reconcileSSHKeySync(ctx, hcluster, createOrUpdate, controlPlaneNamespace.Name)
	})

	report.execute("IngressDefaultCertSync", nonCritical, func() error {
		return r.reconcileIngressDefaultCertSync(ctx, hcluster, createOrUpdate, controlPlaneNamespace.Name)
	})

	report.execute("AdditionalTrustBundle", nonCritical, func() error {
		return r.reconcileAdditionalTrustBundle(ctx, hcluster, createOrUpdate, controlPlaneNamespace.Name)
	})

	if hcluster.Spec.ServiceAccountSigningKey != nil {
		report.execute("ServiceAccountSigningKey", nonCritical, func() error {
			return r.reconcileServiceAccountSigningKey(ctx, hcluster, controlPlaneNamespace.Name, createOrUpdate)
		})
	}

	report.execute("UnmanagedEtcdMTLS", nonCritical, func() error {
		return r.reconcileUnmanagedEtcdMTLSSync(ctx, hcluster, createOrUpdate, controlPlaneNamespace.Name)
	})

	if r.EnableEtcdRecovery &&
		hcluster.Spec.Etcd.ManagementType == hyperv1.Managed &&
		hcluster.Spec.ControllerAvailabilityPolicy == hyperv1.HighlyAvailable {
		report.execute("ETCDMemberRecovery", nonCritical, func() error {
			requeueAfter, etcdErr := r.reconcileETCDMemberRecovery(ctx, hcluster, createOrUpdate)
			if etcdErr != nil {
				return fmt.Errorf("failed to perform etcd member recovery: %w", etcdErr)
			}
			report.requestRequeue(requeueAfter)
			return nil
		})
	}

	report.execute("GlobalConfigSync", nonCritical, func() error {
		return r.reconcileGlobalConfigSync(ctx, hcluster, createOrUpdate, controlPlaneNamespace.Name)
	})

	// Runs before the core HCP chain so the authentication propagation can
	// require a successful CA synchronization. The step stays nonCritical:
	// a failed synchronization withholds only the authentication change,
	// and the rest of the HostedCluster keeps reconciling.
	authProxyCASynced := true
	report.execute("AuthProxyTrustedCASync", nonCritical, func() error {
		synced, err := r.reconcileAuthProxyTrustedCA(ctx, hcluster, createOrUpdate, controlPlaneNamespace.Name)
		authProxyCASynced = synced
		return err
	})

	_, cpoSupportsKASCustomKubeconfig := controlPlaneOperatorImageLabels[controlPlaneOperatorSupportsKASCustomKubeconfigLabel]
	enableGMPMonitoring := r.effectiveGMPMonitoring(log, hcluster.Spec.Platform.Type, controlPlaneOperatorImageLabels, controlPlaneOperatorImageLabelsResolved)
	_, controlPlaneOperatorAppliesManagementKASNetworkPolicyLabel := controlPlaneOperatorImageLabels[controlPlaneOperatorAppliesManagementKASNetworkPolicyLabel]
	_, controlPlanePKIOperatorSignsCSRs := controlPlaneOperatorImageLabels[controlPlanePKIOperatorSignsCSRsLabel]
	// Default to true when labels are unavailable (pull secret outage) — all
	// current CPO images set v2-isdefault=true. Defaulting to false would
	// incorrectly enable the stale cert check on CPOv2 clusters.
	defaultToControlPlaneV2 := true
	if controlPlaneOperatorImageLabels != nil {
		_, defaultToControlPlaneV2 = controlPlaneOperatorImageLabels[defaultToControlPlaneV2Label]
	}

	// Version-skew detection: the HC may ask for deterministic LB fields the
	// CPO image predates. This is informational and non-blocking: the fields are
	// ignored until the image is upgraded, and the condition clears by itself
	// once the label shows up.
	if controlPlaneOperatorImageLabelsResolved {
		report.execute("DeterministicLBIPSupport", nonCritical, func() error {
			// Not using statuspatching.PatchStatusCondition here on purpose: it
			// re-fetches the HostedCluster, which would drop in-memory spec
			// mutations made earlier in this reconcile (e.g. the KMS role ARN
			// dereferenced from a Secret). Writing only on an actual change keeps
			// the steady state free of status writes.
			if !meta.SetStatusCondition(&hcluster.Status.Conditions, deterministicLBIPSupportedCondition(hcluster, controlPlaneOperatorImageLabels)) {
				return nil
			}
			if err := r.Client.Status().Update(ctx, hcluster); err != nil {
				return fmt.Errorf("failed to update %s condition: %w", hyperv1.DeterministicLBIPSupported, err)
			}
			return nil
		})
	}

	// Phase 7: Core HCP chain — sequential (HCP → InfraCR → CAPI Cluster).
	// Always runs regardless of Phase 6a failures (these are K8s resource operations).
	report.execute("CoreHCPChain", critical, func() error {
		var chainErr error
		hcp, chainErr = r.reconcileCoreHCPChain(ctx, log, hcluster, hcp, createOrUpdate,
			controlPlaneNamespace.Name, defaultToControlPlaneV2, authProxyCASynced, p)
		if chainErr != nil {
			return chainErr
		}
		if hcp == nil {
			return fmt.Errorf("HCP object is nil")
		}
		return nil
	})

	// Phase 8a: Components that don't depend on release image version.
	// Evaluated before ReleaseImageVersion so they run even when the
	// release image is unavailable.
	report.executeOrBlock("KubeconfigAndPasswordSync", func() error {
		requeue, err := r.reconcileKubeconfigAndPasswordSync(ctx, createOrUpdate, hcluster, hcp, cpoSupportsKASCustomKubeconfig)
		report.requestRequeue(requeue)
		return err
	})

	report.executeOrBlock("PlatformOIDCAndCSI", func() error {
		return r.reconcilePlatformSpecific(ctx, log, hcluster, hcp, createOrUpdate)
	})

	report.executeOrBlock("MonitoringAndCLISecrets", func() error {
		return r.reconcileAuxiliary(ctx, createOrUpdate, hcluster, hcp)
	})

	// Phase 8b: Release-image-dependent components.
	// ReleaseImageVersion is critical — a zero-value version would produce
	// wrong deployments. Failure here blocks OperatorDeployments and RBACAndPolicies.
	var releaseImageVersion semver.Version
	report.execute("ReleaseImageVersion", critical, func() error {
		if releaseImage == nil {
			return fmt.Errorf("release image is not available")
		}
		var err error
		releaseImageVersion, err = semver.Parse(releaseImage.Version())
		if err != nil {
			return fmt.Errorf("failed to parse release image version: %w", err)
		}
		return nil
	})

	// Block reconciliation when Managed HSM is configured on a release that
	// does not support it (< 4.22). Sets ValidHostedClusterConfiguration=False.
	report.execute("ManagedHSMVersionCheck", critical, func() error {
		if report.shouldBlock() {
			return nil
		}
		if err := validateManagedHSMVersion(hcluster, releaseImageVersion); err != nil {
			meta.SetStatusCondition(&hcluster.Status.Conditions, metav1.Condition{
				Type:               string(hyperv1.ValidHostedClusterConfiguration),
				ObservedGeneration: hcluster.Generation,
				Status:             metav1.ConditionFalse,
				Reason:             hyperv1.InvalidConfigurationReason,
				Message:            err.Error(),
			})
			return err
		}
		return nil
	})

	report.executeOrBlock("OperatorDeployments", func() error {
		return r.reconcileOperatorDeployments(ctx, createOrUpdate, hcluster, hcp, controlPlaneNamespace, p,
			controlPlaneOperatorImage, utilitiesImage,
			cpoHasUtilities, enableGMPMonitoring, r.CertRotationScale, releaseImage, releaseImageVersion, releaseProvider)
	})

	report.executeOrBlock("RBACAndPolicies", func() error {
		return r.reconcileRBACAndPolicies(ctx, log, createOrUpdate, hcluster, hcp,
			controlPlanePKIOperatorSignsCSRs, controlPlaneOperatorAppliesManagementKASNetworkPolicyLabel,
			releaseImageVersion)
	})

	report.executeOrBlock("PublicEndpointExposed", func() error {
		pubEndpointRequeue, err := r.reconcilePublicEndpointExposedCondition(ctx, hcluster)
		if err != nil {
			return fmt.Errorf("failed to reconcile PublicEndpointExposed condition: %w", err)
		}
		report.requestRequeue(pubEndpointRequeue)
		return nil
	})

	// Aggregate results and return.
	result := ctrl.Result{}
	if report.requeueAfter != nil {
		result.RequeueAfter = *report.requeueAfter
	}
	if autoNodeProgressing {
		autoNodeRequeue := 15 * time.Second
		if result.RequeueAfter == 0 || autoNodeRequeue < result.RequeueAfter {
			result.RequeueAfter = autoNodeRequeue
		}
	}

	if errs := report.allErrors(); len(errs) == 0 {
		log.Info("successfully reconciled")
	} else if msg := report.logSummary(); msg != "" {
		log.Info("reconciliation completed with errors", "summary", msg)
	}
	return result, report.aggregate()
}

// deprecatedMetricsForwardingMessageFmt is the HostedCluster-only deprecation message surfaced by
// reconcileDeprecatedConfigurationStatus. It is declared here, where it is produced, so the
// controller and its test share a single source of truth for the text. It takes a single %q
// argument identifying the deprecated annotation.
const deprecatedMetricsForwardingMessageFmt = "The deprecated %q annotation is set; migrate to spec.monitoring.metricsForwarding and remove the annotation"

// reconcileDeprecatedConfigurationStatus aggregates deprecated-configuration warnings
// from two sources and surfaces them on the generic HostedClusterConfigurationDeprecated
// condition: mechanisms visible only on the HostedCluster, and those detected by the HCP
// controller (which reports them on the HCP's own copy of the condition). If any fire, the
// condition is True with all messages joined together; otherwise it is False. When the HCP
// does not yet exist and there are no HostedCluster-only warnings, the condition is left
// Unknown, since the HCP-sourced warnings cannot be evaluated yet. Each HostedCluster-only
// deprecation check appends its message to the list, so new checks are easy to add.
func (r *HostedClusterReconciler) reconcileDeprecatedConfigurationStatus(hcluster *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane) {
	var messages []string

	// HostedCluster-only deprecation checks go here as they are added. Enumerate
	// deprecations from api/hypershift/v1beta1/*.go only; deprecations in the
	// generated CRD from embedded configv1 types are OpenShift-owned and out of
	// scope. Fire on presence so users are guided to migrate even when a newer
	// field currently overrides the deprecated mechanism.
	if _, ok := hcluster.Annotations[hyperv1.EnableMetricsForwarding]; ok {
		messages = append(messages, fmt.Sprintf(deprecatedMetricsForwardingMessageFmt, hyperv1.EnableMetricsForwarding))
	}

	// Fold in deprecations detected by the HCP controller.
	if hcp != nil {
		if c := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.HostedClusterConfigurationDeprecated)); c != nil && c.Status == metav1.ConditionTrue && c.Message != "" {
			messages = append(messages, c.Message)
		}
	}

	condition := metav1.Condition{
		Type:               string(hyperv1.HostedClusterConfigurationDeprecated),
		ObservedGeneration: hcluster.Generation,
	}
	switch {
	case len(messages) > 0:
		condition.Status = metav1.ConditionTrue
		condition.Reason = hyperv1.DeprecatedConfigurationInUseReason
		condition.Message = strings.Join(messages, "; ")
	case hcp == nil:
		// No HostedCluster-only warnings and the HCP is not available yet, so the
		// HCP-sourced warnings cannot be evaluated.
		condition.Status = metav1.ConditionUnknown
		condition.Reason = hyperv1.StatusUnknownReason
		condition.Message = "The hosted control plane is not found"
	default:
		condition.Status = metav1.ConditionFalse
		condition.Reason = hyperv1.AsExpectedReason
		condition.Message = "No deprecated configuration is in use"
	}
	meta.SetStatusCondition(&hcluster.Status.Conditions, condition)
}

// reconcileCoreHCPChain reconciles the core HCP chain: reconcile the HCP object,
// CAPI Infra CR, AWS subnets, and CAPI Cluster. These operations are sequential
// because each depends on the previous. Returns the (potentially reassigned) HCP
// and any error.
func (r *HostedClusterReconciler) reconcileCoreHCPChain(
	ctx context.Context, log logr.Logger, hcluster *hyperv1.HostedCluster,
	hcp *hyperv1.HostedControlPlane, createOrUpdate upsert.CreateOrUpdateFN,
	controlPlaneNamespace string, defaultToControlPlaneV2 bool, authProxyCASynced bool,
	p platform.Platform,
) (*hyperv1.HostedControlPlane, error) {
	isAutoscalingNeeded, err := r.isAutoscalingNeeded(ctx, hcluster)
	if err != nil {
		return hcp, fmt.Errorf("failed to determine if autoscaler is needed: %w", err)
	}

	isAWSNodeTerminationHandlerNeeded, err := r.isAWSNodeTerminationHandlerNeeded(ctx, hcluster)
	if err != nil {
		return hcp, fmt.Errorf("failed to determine if AWS node termination handler is needed: %w", err)
	}

	hcp = controlplaneoperator.HostedControlPlane(controlPlaneNamespace, hcluster.Name)
	_, err = createOrUpdate(ctx, r.Client, hcp, func() error {
		return reconcileHostedControlPlane(hcp, hcluster, isAutoscalingNeeded, isAWSNodeTerminationHandlerNeeded, authProxyCASynced,
			annotationsForCertRenewal(log,
				hcp,
				shouldCheckForStaleCerts(hcluster, defaultToControlPlaneV2),
				r.kasServingCertHashFromSecret(ctx, hcp),
				r.kasServingCertHashFromEndpoint(ctx, kasHostAndPortFromHCP(hcp))))
	})
	if err != nil {
		return hcp, fmt.Errorf("failed to reconcile hostedcontrolplane: %w", err)
	}

	infraCR, err := p.ReconcileCAPIInfraCR(ctx, r.Client, createOrUpdate,
		hcluster,
		controlPlaneNamespace,
		hcp.Status.ControlPlaneEndpoint)
	if err != nil {
		return hcp, fmt.Errorf("failed to reconcile CAPI infra CR: %w", err)
	}

	// Reconcile the CAPI Cluster resource
	// In the None platform case, there is no CAPI provider/resources so infraCR is nil
	if infraCR != nil {
		capiCluster := controlplaneoperator.CAPICluster(controlPlaneNamespace, hcluster.Spec.InfraID)
		_, err = createOrUpdate(ctx, r.Client, capiCluster, func() error {
			return reconcileCAPICluster(capiCluster, hcluster, hcp, infraCR)
		})
		if err != nil {
			return hcp, fmt.Errorf("failed to reconcile capi cluster: %w", err)
		}
	}

	return hcp, nil
}

// reconcileKubeconfigAndPasswordSync groups kubeconfig, custom kubeconfig, and kubeadmin
// password sync operations. Each runs independently and errors are collected.
func (r *HostedClusterReconciler) reconcileKubeconfigAndPasswordSync(
	ctx context.Context, createOrUpdate upsert.CreateOrUpdateFN,
	hcluster *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane,
	cpoSupportsKASCustomKubeconfig bool,
) (*time.Duration, error) {
	var errs []error
	if err := r.reconcileKubeconfigSync(ctx, hcluster, hcp, createOrUpdate); err != nil {
		errs = append(errs, fmt.Errorf("failed to reconcile kubeconfig: %w", err))
	}
	requeue, err := r.reconcileCustomKubeconfigSync(ctx, hcluster, hcp, createOrUpdate, cpoSupportsKASCustomKubeconfig)
	if err != nil {
		errs = append(errs, fmt.Errorf("failed to reconcile custom kubeconfig: %w", err))
	}
	if err := r.reconcileKubeadminPasswordSync(ctx, hcluster, hcp, createOrUpdate); err != nil {
		errs = append(errs, fmt.Errorf("failed to reconcile kubeadmin password: %w", err))
	}
	return requeue, utilerrors.NewAggregate(errs)
}

// reconcileOperatorDeployments groups CPO, CAPI manager/provider, and karpenter operator
// reconciliation. Each runs independently and errors are collected.
func (r *HostedClusterReconciler) reconcileOperatorDeployments(ctx context.Context,
	createOrUpdate upsert.CreateOrUpdateFN,
	hcluster *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane, controlPlaneNamespace *corev1.Namespace,
	p platform.Platform,
	controlPlaneOperatorImage, utilitiesImage string,
	cpoHasUtilities, enableGMPMonitoring bool, certRotationScale time.Duration,
	releaseImage *releaseinfo.ReleaseImage,
	releaseImageVersion semver.Version,
	releaseProvider releaseinfo.ProviderWithOpenShiftImageRegistryOverrides,
) error {
	var errs []error

	securityContextUID := controlplanecomponent.DefaultSecurityContextUID
	if r.SetDefaultSecurityContext {
		var err error
		securityContextUID, err = strconv.ParseInt(controlPlaneNamespace.Annotations[DefaultSecurityContextUIDAnnnotation], 10, 64)
		if err != nil {
			return fmt.Errorf("failed to parse SecurityContext UID: %w", err)
		}
	}

	imageProvider := imageprovider.New(releaseImage)
	imageProvider.ComponentImages()["token-minter"] = utilitiesImage
	imageProvider.ComponentImages()[podspec.AvailabilityProberImageName] = utilitiesImage

	metricsSet := r.effectiveMetricsSet(hcluster.Spec.Monitoring)
	cpContext := controlplanecomponent.ControlPlaneContext{
		Context:                   ctx,
		Client:                    r.Client,
		ApplyProvider:             upsert.NewApplyProvider(r.EnableCIDebugOutput),
		HCP:                       hcp,
		SetDefaultSecurityContext: r.SetDefaultSecurityContext,
		DefaultSecurityContextUID: securityContextUID,
		EnableCIDebugOutput:       r.EnableCIDebugOutput,
		MetricsSet:                metricsSet,
		EnableGMPMonitoring:       enableGMPMonitoring,
		ReleaseImageProvider:      imageProvider,
		OmitOwnerReference:        true,
	}

	if err := r.reconcileControlPlaneOperator(cpContext, createOrUpdate, hcluster,
		controlPlaneOperatorImage, utilitiesImage,
		cpoHasUtilities, certRotationScale, releaseImageVersion, releaseProvider); err != nil {
		errs = append(errs, fmt.Errorf("failed to reconcile control plane operator: %w", err))
	}
	if err := r.reconcileCAPIManager(cpContext, createOrUpdate, hcluster, releaseImageVersion); err != nil {
		errs = append(errs, fmt.Errorf("failed to reconcile CAPI manager: %w", err))
	}
	if err := r.reconcileCAPIProvider(cpContext, hcluster, hcp, p); err != nil {
		errs = append(errs, fmt.Errorf("failed to reconcile CAPI provider: %w", err))
	}
	if err := r.reconcileKarpenterOperator(cpContext, hcluster,
		r.HypershiftOperatorImage, controlPlaneOperatorImage); err != nil {
		errs = append(errs, fmt.Errorf("failed to reconcile karpenter operator: %w", err))
	}
	return utilerrors.NewAggregate(errs)
}

// reconcileRBACAndPolicies groups prometheus RBAC, PKI RBAC, and network policies
// reconciliation. Each runs independently and errors are collected.
func (r *HostedClusterReconciler) reconcileRBACAndPolicies(
	ctx context.Context, log logr.Logger, createOrUpdate upsert.CreateOrUpdateFN,
	hcluster *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane,
	controlPlanePKIOperatorSignsCSRs, controlPlaneOperatorAppliesManagementKASNetworkPolicyLabel bool,
	releaseImageVersion semver.Version,
) error {
	var errs []error
	if r.EnableOCPClusterMonitoring {
		if err := r.reconcileClusterPrometheusRBAC(ctx, createOrUpdate, hcp.Namespace); err != nil {
			errs = append(errs, fmt.Errorf("failed to reconcile cluster prometheus RBAC: %w", err))
		}
	}
	if _, pkiDisabled := hcp.Annotations[hyperv1.DisablePKIReconciliationAnnotation]; controlPlanePKIOperatorSignsCSRs && !pkiDisabled {
		if err := r.reconcileControlPlanePKIOperatorRBAC(ctx, createOrUpdate, hcluster); err != nil {
			errs = append(errs, fmt.Errorf("failed to reconcile PKI operator RBAC: %w", err))
		}
	}
	if err := r.reconcileNetworkPolicies(ctx, log, createOrUpdate, hcluster, hcp,
		releaseImageVersion, controlPlaneOperatorAppliesManagementKASNetworkPolicyLabel); err != nil {
		errs = append(errs, fmt.Errorf("failed to reconcile network policies: %w", err))
	}
	return utilerrors.NewAggregate(errs)
}

// reconcilePlatformCredentialsWithStatus reconciles platform credentials and updates
// the PlatformCredentialsFound status condition on the HostedCluster.
func (r *HostedClusterReconciler) reconcilePlatformCredentialsWithStatus(
	ctx context.Context, hcluster *hyperv1.HostedCluster, createOrUpdate upsert.CreateOrUpdateFN,
	controlPlaneNamespace string, p platform.Platform,
) error {
	if err := p.ReconcileCredentials(ctx, r.Client, createOrUpdate, hcluster, controlPlaneNamespace); err != nil {
		setPlatformCredentialsNotFound(hcluster, err)
		if statusErr := r.Client.Status().Update(ctx, hcluster); statusErr != nil {
			return fmt.Errorf("failed to reconcile platform credentials: %w, failed to update status: %w", err, statusErr)
		}
		return fmt.Errorf("failed to reconcile platform credentials: %w", err)
	}
	if !meta.IsStatusConditionTrue(hcluster.Status.Conditions, string(hyperv1.PlatformCredentialsFound)) {
		meta.SetStatusCondition(&hcluster.Status.Conditions, metav1.Condition{
			Type:               string(hyperv1.PlatformCredentialsFound),
			Status:             metav1.ConditionTrue,
			Reason:             hyperv1.AsExpectedReason,
			ObservedGeneration: hcluster.Generation,
			Message:            "Required platform credentials are found",
		})
		if statusErr := r.Client.Status().Update(ctx, hcluster); statusErr != nil {
			return fmt.Errorf("failed to update platform credentials status: %w", statusErr)
		}
	}
	return nil
}

// reconcileRestoredFromBackupWithStatus reconciles the HostedClusterRestoredFromBackup
// condition by propagating it from the HCP and updating status.
func (r *HostedClusterReconciler) reconcileRestoredFromBackupWithStatus(
	ctx context.Context, hcluster *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane,
) error {
	if _, exists := hcluster.Annotations[hyperv1.HostedClusterRestoredFromBackupAnnotation]; !exists {
		return nil
	}

	freshCondition := &metav1.Condition{
		Type:               string(hyperv1.HostedClusterRestoredFromBackup),
		Reason:             hyperv1.RecoveryFinishedReason,
		Status:             metav1.ConditionUnknown,
		ObservedGeneration: hcluster.Generation,
	}

	if hcp != nil {
		hostedClusterRestoredFromBackupCondition := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.HostedClusterRestoredFromBackup))
		if hostedClusterRestoredFromBackupCondition != nil {
			freshCondition = hostedClusterRestoredFromBackupCondition
		}
	}

	oldCondition := meta.FindStatusCondition(hcluster.Status.Conditions, string(hyperv1.HostedClusterRestoredFromBackup))

	// Preserve previous status if we can no longer determine the status
	if oldCondition != nil && freshCondition.Status == metav1.ConditionUnknown {
		freshCondition.Status = oldCondition.Status
	}

	// If the condition is not set, or the status is different, set the condition
	if oldCondition == nil || oldCondition.Status != freshCondition.Status {
		freshCondition.ObservedGeneration = hcluster.Generation
	}

	// If the condition is true, delete the hc annotation. It will be eventually bubbled down to the hcp.
	if freshCondition.Status == metav1.ConditionTrue {
		hclusterAnnotations := hcluster.GetAnnotations()
		delete(hclusterAnnotations, hyperv1.HostedClusterRestoredFromBackupAnnotation)
		hcluster.SetAnnotations(hclusterAnnotations)
		if err := r.Client.Update(ctx, hcluster); err != nil {
			return fmt.Errorf("failed to remove annotations %v: %w", string(hyperv1.HostedClusterRestoredFromBackup), err)
		}
	}

	// Persist status updates
	meta.SetStatusCondition(&hcluster.Status.Conditions, *freshCondition)
	if err := r.Client.Status().Update(ctx, hcluster); err != nil {
		return fmt.Errorf("failed to update status %v: %w", string(hyperv1.HostedClusterRestoredFromBackup), err)
	}
	return nil
}

// reconcileControlPlaneNamespace reconciles the control plane namespace labels
// and annotations (PSA, monitoring, security context UID).
func (r *HostedClusterReconciler) reconcileControlPlaneNamespace(
	ctx context.Context, createOrUpdate upsert.CreateOrUpdateFN,
	hcluster *hyperv1.HostedCluster, controlPlaneNamespace *corev1.Namespace,
	controlPlaneOperatorImageLabels map[string]string,
) error {
	_, useRestrictedPSA := controlPlaneOperatorImageLabels[useRestrictedPodSecurityLabel]

	_, err := createOrUpdate(ctx, r.Client, controlPlaneNamespace, func() error {
		if controlPlaneNamespace.Labels == nil {
			controlPlaneNamespace.Labels = make(map[string]string)
		}
		controlPlaneNamespace.Labels[ControlPlaneNamespaceLabelKey] = "true"

		psaOverride := hcluster.Annotations[hyperv1.PodSecurityAdmissionLabelOverrideAnnotation]
		if psaOverride != "" {
			controlPlaneNamespace.Labels["pod-security.kubernetes.io/enforce"] = psaOverride
			controlPlaneNamespace.Labels["pod-security.kubernetes.io/audit"] = psaOverride
			controlPlaneNamespace.Labels["pod-security.kubernetes.io/warn"] = psaOverride
		} else if useRestrictedPSA {
			controlPlaneNamespace.Labels["pod-security.kubernetes.io/enforce"] = "restricted"
			controlPlaneNamespace.Labels["pod-security.kubernetes.io/audit"] = "restricted"
			controlPlaneNamespace.Labels["pod-security.kubernetes.io/warn"] = "restricted"
		} else {
			controlPlaneNamespace.Labels["pod-security.kubernetes.io/enforce"] = "privileged"
			controlPlaneNamespace.Labels["pod-security.kubernetes.io/audit"] = "privileged"
			controlPlaneNamespace.Labels["pod-security.kubernetes.io/warn"] = "privileged"
		}
		controlPlaneNamespace.Labels["security.openshift.io/scc.podSecurityLabelSync"] = "false"

		if r.EnableOCPClusterMonitoring {
			controlPlaneNamespace.Labels["openshift.io/cluster-monitoring"] = "true"
		}

		if r.SetDefaultSecurityContext {
			_, ok := controlPlaneNamespace.Annotations[DefaultSecurityContextUIDAnnnotation]
			if !ok {
				uid, err := getNextAvailableSecurityContextUID(ctx, r.Client)
				if err != nil {
					return fmt.Errorf("failed to get next available SecurityContext UID: %w", err)
				}
				if controlPlaneNamespace.Annotations == nil {
					controlPlaneNamespace.Annotations = make(map[string]string)
				}
				controlPlaneNamespace.Annotations[DefaultSecurityContextUIDAnnnotation] = strconv.FormatInt(uid, 10)
			}
		}

		metrics.EnableOBOMonitoring(controlPlaneNamespace)

		propagateAzureResourceIDAnnotation(hcluster, controlPlaneNamespace)

		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to reconcile namespace: %w", err)
	}
	return nil
}

func (r *HostedClusterReconciler) reconcilePullSecretSync(
	ctx context.Context, hcluster *hyperv1.HostedCluster, createOrUpdate upsert.CreateOrUpdateFN,
	controlPlaneNamespace string,
) error {
	var src corev1.Secret
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: hcluster.GetNamespace(), Name: hcluster.Spec.PullSecret.Name}, &src); err != nil {
		return fmt.Errorf("failed to get pull secret %s: %w", hcluster.Spec.PullSecret.Name, err)
	}
	if err := ensureReferencedResourceAnnotation(ctx, r.Client, hcluster.Name, &src); err != nil {
		return fmt.Errorf("failed to set referenced resource annotation: %w", err)
	}
	dst := controlplaneoperator.PullSecret(controlPlaneNamespace)
	srcData, srcHasData := src.Data[".dockerconfigjson"]
	if !srcHasData {
		return fmt.Errorf("hostedcluster pull secret %q must have a .dockerconfigjson key", src.Name)
	}
	_, err := createOrUpdate(ctx, r.Client, dst, func() error {
		dst.Type = corev1.SecretTypeDockerConfigJson
		if dst.Data == nil {
			dst.Data = map[string][]byte{}
		}
		dst.Data[".dockerconfigjson"] = srcData
		return nil
	})
	if err != nil {
		return err
	}
	return nil
}

// isControlPlaneReleasePinned reports whether a distinct control plane release is
// pinned by the HostedCluster or is still applied to its HostedControlPlane.
//
// The HostedControlPlane is consulted because clearing spec.controlPlaneRelease only
// takes effect once the reconcile propagates it. Pause handling or a failed release
// validation can hold that back, and until then the control plane operator and HCCO
// keep resolving the private release and still need the credential.
func isControlPlaneReleasePinned(hcluster *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane) bool {
	if hcluster.Spec.ControlPlaneRelease != nil {
		return true
	}
	return hcp != nil && hcp.Spec.ControlPlaneReleaseImage != nil
}

// validateReferencedSecretName rejects a Secret referenced from spec.configuration
// whose name is reserved for a Secret the hypershift-operator manages in the control
// plane namespace. Referenced Secrets are copied there under their own names, so one
// named like the control plane release pull secret copy would replace the provider
// credential and strip its ownership and backup-exclusion labels.
func validateReferencedSecretName(name string) error {
	if name == pullsecret.SyncedControlPlaneReleaseSecretName {
		return fmt.Errorf("secret name %q is reserved for the control plane release pull secret and cannot be referenced from spec.configuration", name)
	}
	return nil
}

// controlPlaneReleasePullSecretSourceKey returns the key of the provider-supplied
// control plane release pull secret: ControlPlaneReleasePullSecretName, or the
// default name when that is unset, in the operator's own namespace.
func (r *HostedClusterReconciler) controlPlaneReleasePullSecretSourceKey() types.NamespacedName {
	return pullsecret.SourceSecretKey(r.OperatorNamespace, r.ControlPlaneReleasePullSecretName)
}

// controlPlaneReleasePullSecretSource returns the provider-supplied control plane
// release pull secret that applies to the cluster, or nil when none applies: either
// no distinct control plane release is pinned (see isControlPlaneReleasePinned), or
// the provider has not configured the Secret. A control plane release held in a
// public registry is a legitimate configuration, so an absent Secret is not an error.
func (r *HostedClusterReconciler) controlPlaneReleasePullSecretSource(ctx context.Context, controlPlaneReleasePinned bool) (*corev1.Secret, error) {
	if !controlPlaneReleasePinned {
		return nil, nil
	}
	src := &corev1.Secret{}
	srcKey := r.controlPlaneReleasePullSecretSourceKey()
	if err := r.Client.Get(ctx, srcKey, src); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get control plane release pull secret %s: %w", srcKey, err)
	}
	return src, nil
}

// removeStaleControlPlaneReleasePullSecret deletes the synced copy of the control
// plane release pull secret when it no longer applies to the cluster.
//
// It only reads the provider Secret, never a registry, so both reconcile paths run
// it before pause handling, release image validation and any registry lookup. Those
// can all end a reconcile early, and must not leave the provider credential behind
// in the control plane namespace.
//
// The copy is removed as soon as the provider deletes its Secret. When the cluster
// stops pinning a control plane release, it is removed only once the
// HostedControlPlane no longer applies the pin: a paused or rejected unpin leaves the
// control plane on the private release, which still needs the credential.
func (r *HostedClusterReconciler) removeStaleControlPlaneReleasePullSecret(ctx context.Context, controlPlaneReleasePinned bool, controlPlaneNamespace string) error {
	src, err := r.controlPlaneReleasePullSecretSource(ctx, controlPlaneReleasePinned)
	if err != nil {
		return err
	}
	if src != nil {
		return nil
	}
	return r.deleteControlPlaneReleasePullSecretCopy(ctx, controlPlaneNamespace)
}

// refreshControlPlaneReleasePullSecretCopy brings the synced copy of the control
// plane release pull secret up to date with the provider Secret.
//
// The provider credential can be short lived: the system that owns it may rotate
// it as often as hourly, and the previous content stops working soon after. The
// control plane operator, HCCO and the other readers of the copy keep running while
// a HostedCluster reconcile is paused or blocked by validation, and a copy left
// behind at that point would hand them an expired credential for as long as the
// reconcile stays blocked. Like removeStaleControlPlaneReleasePullSecret, this only
// reads the provider Secret, never a registry, so both reconcile paths run it
// before those gates.
//
// A rotation can rewrite the provider Secret in place, or delete and recreate it:
//   - An existing copy is rewritten when its content differs.
//   - A missing copy is restored for a control plane that already runs the pinned
//     release (see controlPlaneRunsPinnedRelease). The removal of a stale copy
//     deletes it as soon as the provider Secret is gone, so without this a
//     recreated Secret would leave a blocked reconcile without a copy.
//
// The first copy for a control plane that does not run the pinned release yet is
// left to reconcileControlPlaneReleasePullSecretSync. So is reporting a provider
// Secret that lacks the dockerconfigjson key or whose payload cannot be parsed, or a
// Secret under the copy's name that the hypershift-operator does not own; none of
// them is touched or reported here. A payload that cannot be parsed in particular
// never replaces a working copy, because the readers of the copy would then fail
// every release lookup.
//
// The callers log a returned error and carry on, so that a copy that cannot be
// written does not hold up deletion, pause handling or the rest of the reconcile.
func (r *HostedClusterReconciler) refreshControlPlaneReleasePullSecretCopy(ctx context.Context, hcluster *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane, controlPlaneReleasePinned bool, controlPlaneNamespace string) error {
	src, err := r.controlPlaneReleasePullSecretSource(ctx, controlPlaneReleasePinned)
	if err != nil {
		return err
	}
	if src == nil {
		return nil
	}
	srcData, ok := src.Data[corev1.DockerConfigJsonKey]
	if !ok {
		return nil
	}
	if err := pullsecret.Validate(srcData); err != nil {
		// The sync phase reports this too, but a paused or blocked reconcile never
		// gets there. The payload is a credential and is not logged.
		ctrl.LoggerFrom(ctx).Error(err, "Control plane release pull secret payload cannot be used, leaving its copy unchanged", "secret", client.ObjectKeyFromObject(src))
		return nil
	}

	existing := &corev1.Secret{}
	key := client.ObjectKey{Namespace: controlPlaneNamespace, Name: pullsecret.SyncedControlPlaneReleaseSecretName}
	if err := r.Client.Get(ctx, key, existing); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get control plane release pull secret copy %s: %w", key, err)
		}
		if !controlPlaneRunsPinnedRelease(hcluster, hcp) {
			return nil
		}
		restored := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Namespace: key.Namespace,
			Name:      key.Name,
			// The sync phase sets this annotation through createOrUpdate. Without
			// it, deleting the restored copy would not enqueue the HostedCluster,
			// and a blocked reconcile would not restore the copy again.
			Annotations: map[string]string{k8sutil.HostedClusterAnnotation: client.ObjectKeyFromObject(hcluster).String()},
		}}
		setControlPlaneReleasePullSecretCopy(restored, srcData)
		// A Secret that appeared under this name in the meantime is not overwritten;
		// the sync phase decides what to do with it.
		if err := r.Client.Create(ctx, restored); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("failed to restore control plane release pull secret copy %s: %w", key, err)
		}
		return nil
	}
	if !pullsecret.IsManagedCopy(existing) || bytes.Equal(existing.Data[corev1.DockerConfigJsonKey], srcData) {
		return nil
	}

	if existing.Data == nil {
		existing.Data = map[string][]byte{}
	}
	existing.Data[corev1.DockerConfigJsonKey] = srcData
	// The update carries the resource version that was just read, so it fails with
	// a conflict, and the reconcile is retried, if the Secret changed in between.
	if err := r.Client.Update(ctx, existing); err != nil {
		return fmt.Errorf("failed to refresh control plane release pull secret copy %s: %w", key, err)
	}
	return nil
}

// controlPlaneRunsPinnedRelease reports whether the HostedControlPlane already
// applies a pinned control plane release, so that its operators depend on the
// control plane release pull secret copy right now. A cluster or control plane that
// is being deleted is excluded: its namespace is going away, and nothing may be
// created in it.
func controlPlaneRunsPinnedRelease(hcluster *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane) bool {
	if hcp == nil || hcp.Spec.ControlPlaneReleaseImage == nil {
		return false
	}
	return hcluster.DeletionTimestamp.IsZero() && hcp.DeletionTimestamp.IsZero()
}

// setControlPlaneReleasePullSecretCopy sets the content of the control plane
// release pull secret copy on dst and labels it as owned by the hypershift-operator
// and excluded from OADP backups.
func setControlPlaneReleasePullSecretCopy(dst *corev1.Secret, dockerConfigJSON []byte) {
	if dst.Labels == nil {
		dst.Labels = map[string]string{}
	}
	dst.Labels[pullsecret.ManagedByLabel] = "true"
	dst.Labels[pullsecret.VeleroExcludeFromBackupLabel] = "true"
	dst.Type = corev1.SecretTypeDockerConfigJson
	if dst.Data == nil {
		dst.Data = map[string][]byte{}
	}
	dst.Data[corev1.DockerConfigJsonKey] = dockerConfigJSON
}

// deleteControlPlaneReleasePullSecretCopy deletes the synced copy of the control
// plane release pull secret from controlPlaneNamespace. A Secret with the same name
// that the hypershift-operator does not own is left alone.
func (r *HostedClusterReconciler) deleteControlPlaneReleasePullSecretCopy(ctx context.Context, controlPlaneNamespace string) error {
	existing := &corev1.Secret{}
	key := client.ObjectKey{Namespace: controlPlaneNamespace, Name: pullsecret.SyncedControlPlaneReleaseSecretName}
	if err := r.Client.Get(ctx, key, existing); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get control plane release pull secret copy %s: %w", key, err)
	}
	if !pullsecret.IsManagedCopy(existing) {
		return nil
	}
	if err := r.Client.Delete(ctx, existing, client.Preconditions{UID: &existing.UID, ResourceVersion: &existing.ResourceVersion}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete stale control plane release pull secret copy %s: %w", key, err)
	}
	return nil
}

// reconcileControlPlaneReleasePullSecretSync copies the provider-supplied control
// plane release pull secret from the operator's namespace into the control plane
// namespace, where the control plane operator and HCCO read it when resolving the
// control plane release image.
//
// The Secret is optional and only applies to clusters pinning a distinct control
// plane release. It is deliberately kept separate from the cluster pull-secret
// Secret, which HCCO propagates into the guest cluster and onto nodes; merging these
// credentials there would expose them to the data plane.
//
// The copy is written under its own name and labeled as owned by the
// hypershift-operator, so it cannot collide with a Secret copied from
// spec.configuration, and it is excluded from OADP backups so the credential does
// not travel with a backup to another management cluster.
//
// When the Secret is absent, or no control plane release is pinned any longer, any
// previously synced copy is removed so the credential does not linger.
func (r *HostedClusterReconciler) reconcileControlPlaneReleasePullSecretSync(
	ctx context.Context, controlPlaneReleasePinned bool, createOrUpdate upsert.CreateOrUpdateFN,
	controlPlaneNamespace string,
) error {
	src, err := r.controlPlaneReleasePullSecretSource(ctx, controlPlaneReleasePinned)
	if err != nil {
		return err
	}
	if src == nil {
		return r.deleteControlPlaneReleasePullSecretCopy(ctx, controlPlaneNamespace)
	}

	srcData, ok := src.Data[corev1.DockerConfigJsonKey]
	if !ok {
		return fmt.Errorf("control plane release pull secret %s/%s must have a %s key", src.Namespace, src.Name, corev1.DockerConfigJsonKey)
	}
	// Kubernetes accepts payloads the readers of the copy cannot use. Leave the
	// copy as it is rather than replace a working credential with one of them.
	if err := pullsecret.Validate(srcData); err != nil {
		return fmt.Errorf("control plane release pull secret %s/%s has an unusable %s payload, leaving the copy unchanged: %w", src.Namespace, src.Name, corev1.DockerConfigJsonKey, err)
	}

	dst := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: controlPlaneNamespace,
			Name:      pullsecret.SyncedControlPlaneReleaseSecretName,
		},
	}
	_, err = createOrUpdate(ctx, r.Client, dst, func() error {
		// The ownership check runs on the object createOrUpdate just read, so a
		// Secret created by someone else between a separate read and this update
		// cannot be overwritten. An object that does not exist yet has no
		// ResourceVersion and is created normally.
		if dst.ResourceVersion != "" && !pullsecret.IsManagedCopy(dst) {
			return fmt.Errorf("secret %s/%s exists but is not managed by the hypershift-operator; refusing to overwrite it with the control plane release pull secret", dst.Namespace, dst.Name)
		}
		setControlPlaneReleasePullSecretCopy(dst, srcData)
		return nil
	})
	return err
}

// reconcileSecretEncryptionSync syncs secret encryption configuration from the
// HostedCluster to the control plane namespace.
func (r *HostedClusterReconciler) reconcileSecretEncryptionSync(
	ctx context.Context, hcluster *hyperv1.HostedCluster, createOrUpdate upsert.CreateOrUpdateFN,
	controlPlaneNamespace string, p platform.Platform,
) error {
	if hcluster.Spec.SecretEncryption == nil {
		return nil
	}
	log := ctrl.LoggerFrom(ctx)
	log.Info("Reconciling secret encryption configuration")
	switch hcluster.Spec.SecretEncryption.Type {
	case hyperv1.AESCBC:
		if hcluster.Spec.SecretEncryption.AESCBC == nil || len(hcluster.Spec.SecretEncryption.AESCBC.ActiveKey.Name) == 0 {
			log.Error(fmt.Errorf("aescbc metadata  is nil"), "")
			// don't return error here as reconciling won't fix input error
			return nil
		}
		var src corev1.Secret
		if err := r.Client.Get(ctx, client.ObjectKey{Namespace: hcluster.GetNamespace(), Name: hcluster.Spec.SecretEncryption.AESCBC.ActiveKey.Name}, &src); err != nil {
			return fmt.Errorf("failed to get active aescbc secret %s: %w", hcluster.Spec.SecretEncryption.AESCBC.ActiveKey.Name, err)
		}
		if err := ensureReferencedResourceAnnotation(ctx, r.Client, hcluster.Name, &src); err != nil {
			return fmt.Errorf("failed to set referenced resource annotation: %w", err)
		}
		if _, ok := src.Data[hyperv1.AESCBCKeySecretKey]; !ok {
			log.Error(fmt.Errorf("no key field %s specified for aescbc active key secret", hyperv1.AESCBCKeySecretKey), "")
			// don't return error here as reconciling won't fix input error
			return nil
		}
		hostedControlPlaneActiveKeySecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: controlPlaneNamespace,
				Name:      src.Name,
			},
		}
		_, err := createOrUpdate(ctx, r.Client, hostedControlPlaneActiveKeySecret, func() error {
			if hostedControlPlaneActiveKeySecret.Data == nil {
				hostedControlPlaneActiveKeySecret.Data = map[string][]byte{}
			}
			hostedControlPlaneActiveKeySecret.Data[hyperv1.AESCBCKeySecretKey] = src.Data[hyperv1.AESCBCKeySecretKey]
			hostedControlPlaneActiveKeySecret.Type = corev1.SecretTypeOpaque
			return nil
		})
		if err != nil {
			return fmt.Errorf("failed reconciling aescbc active key: %w", err)
		}
		if hcluster.Spec.SecretEncryption.AESCBC.BackupKey != nil && len(hcluster.Spec.SecretEncryption.AESCBC.BackupKey.Name) > 0 { //nolint:staticcheck
			var src corev1.Secret
			if err := r.Client.Get(ctx, client.ObjectKey{Namespace: hcluster.GetNamespace(), Name: hcluster.Spec.SecretEncryption.AESCBC.BackupKey.Name}, &src); err != nil { //nolint:staticcheck
				return fmt.Errorf("failed to get backup aescbc secret %s: %w", hcluster.Spec.SecretEncryption.AESCBC.BackupKey.Name, err) //nolint:staticcheck
			}
			if err := ensureReferencedResourceAnnotation(ctx, r.Client, hcluster.Name, &src); err != nil {
				return fmt.Errorf("failed to set referenced resource annotation: %w", err)
			}
			if _, ok := src.Data[hyperv1.AESCBCKeySecretKey]; !ok {
				log.Error(fmt.Errorf("no key field %s specified for aescbc backup key secret", hyperv1.AESCBCKeySecretKey), "")
				// don't return error here as reconciling won't fix input error
				return nil
			}
			hostedControlPlaneBackupKeySecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: controlPlaneNamespace,
					Name:      src.Name,
				},
			}
			_, err = createOrUpdate(ctx, r.Client, hostedControlPlaneBackupKeySecret, func() error {
				if hostedControlPlaneBackupKeySecret.Data == nil {
					hostedControlPlaneBackupKeySecret.Data = map[string][]byte{}
				}
				hostedControlPlaneBackupKeySecret.Data[hyperv1.AESCBCKeySecretKey] = src.Data[hyperv1.AESCBCKeySecretKey]
				hostedControlPlaneBackupKeySecret.Type = corev1.SecretTypeOpaque
				return nil
			})
			if err != nil {
				return fmt.Errorf("failed reconciling aescbc backup key: %w", err)
			}
		}
	case hyperv1.KMS:
		if hcluster.Spec.SecretEncryption.KMS == nil {
			log.Error(fmt.Errorf("kms metadata nil"), "")
			// don't return error here as reconciling won't fix input error
			return nil
		}
		if err := p.ReconcileSecretEncryption(ctx, r.Client, createOrUpdate,
			hcluster,
			controlPlaneNamespace); err != nil {
			return err
		}
	default:
		log.Error(fmt.Errorf("unsupported encryption type %s", hcluster.Spec.SecretEncryption.Type), "")
		// don't return error here as reconciling won't fix input error
		return nil
	}
	return nil
}

// reconcileAuditWebhookSync syncs the audit webhook secret from the HostedCluster
// namespace to the control plane namespace.
func (r *HostedClusterReconciler) reconcileAuditWebhookSync(
	ctx context.Context, hcluster *hyperv1.HostedCluster, createOrUpdate upsert.CreateOrUpdateFN,
	controlPlaneNamespace string,
) error {
	if hcluster.Spec.AuditWebhook == nil || len(hcluster.Spec.AuditWebhook.Name) == 0 {
		return nil
	}
	var src corev1.Secret
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: hcluster.GetNamespace(), Name: hcluster.Spec.AuditWebhook.Name}, &src); err != nil {
		return fmt.Errorf("failed to get audit webhook config %s: %w", hcluster.Spec.AuditWebhook.Name, err)
	}
	if err := ensureReferencedResourceAnnotation(ctx, r.Client, hcluster.Name, &src); err != nil {
		return fmt.Errorf("failed to set referenced resource annotation: %w", err)
	}
	configData, ok := src.Data[hyperv1.AuditWebhookKubeconfigKey]
	if !ok {
		return fmt.Errorf("audit webhook secret does not contain key %s", hyperv1.AuditWebhookKubeconfigKey)
	}

	hostedControlPlaneAuditWebhookSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: controlPlaneNamespace,
			Name:      src.Name,
		},
	}
	_, err := createOrUpdate(ctx, r.Client, hostedControlPlaneAuditWebhookSecret, func() error {
		if hostedControlPlaneAuditWebhookSecret.Data == nil {
			hostedControlPlaneAuditWebhookSecret.Data = map[string][]byte{}
		}
		hostedControlPlaneAuditWebhookSecret.Data[hyperv1.AuditWebhookKubeconfigKey] = configData
		hostedControlPlaneAuditWebhookSecret.Type = corev1.SecretTypeOpaque
		return nil
	})
	return err
}

// reconcileSSHKeySync syncs the SSH key secret from the HostedCluster namespace
// to the control plane namespace.
func (r *HostedClusterReconciler) reconcileSSHKeySync(
	ctx context.Context, hcluster *hyperv1.HostedCluster, createOrUpdate upsert.CreateOrUpdateFN,
	controlPlaneNamespace string,
) error {
	if len(hcluster.Spec.SSHKey.Name) == 0 {
		dest := controlplaneoperator.SSHKey(controlPlaneNamespace)
		if _, err := k8sutil.DeleteIfNeeded(ctx, r.Client, dest); err != nil {
			return fmt.Errorf("failed to delete unused SSHKey secret: %w", err)
		}
		return nil
	}
	var src corev1.Secret
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: hcluster.Namespace, Name: hcluster.Spec.SSHKey.Name}, &src); err != nil {
		return fmt.Errorf("failed to get hostedcluster SSHKey secret %s: %w", hcluster.Spec.SSHKey.Name, err)
	}
	if err := ensureReferencedResourceAnnotation(ctx, r.Client, hcluster.Name, &src); err != nil {
		return fmt.Errorf("failed to set referenced resource annotation: %w", err)
	}
	dest := controlplaneoperator.SSHKey(controlPlaneNamespace)
	_, err := createOrUpdate(ctx, r.Client, dest, func() error {
		srcData, srcHasData := src.Data["id_rsa.pub"]
		if !srcHasData {
			return fmt.Errorf("hostedcluster SSHKey secret %q must have a id_rsa.pub key", src.Name)
		}
		dest.Type = corev1.SecretTypeOpaque
		if dest.Data == nil {
			dest.Data = map[string][]byte{}
		}
		dest.Data["id_rsa.pub"] = srcData
		return nil
	})
	return err
}

// reconcileIngressDefaultCertSync syncs the user-provided ingress default
// certificate secret from the HostedCluster namespace to the control plane
// namespace and reports the outcome via the IngressDefaultCertificateSynced
// condition on the HostedCluster status.
//
// A missing or malformed source secret is user-correctable: it is surfaced
// through the condition (set to False) without failing reconciliation, so the
// previously synced certificate — or the auto-generated wildcard certificate —
// keeps serving and the HostedCluster does not become degraded.
func (r *HostedClusterReconciler) reconcileIngressDefaultCertSync(
	ctx context.Context, hcluster *hyperv1.HostedCluster, createOrUpdate upsert.CreateOrUpdateFN,
	controlPlaneNamespace string,
) error {
	log := ctrl.LoggerFrom(ctx)

	// Skip when the ingress capability is disabled — no ingress controller will be
	// created to consume the certificate — or when no certificate is configured.
	if !capabilities.IsIngressCapabilityEnabled(hcluster.Spec.Capabilities) ||
		hcluster.Spec.OperatorConfiguration == nil ||
		hcluster.Spec.OperatorConfiguration.IngressOperator == nil ||
		len(hcluster.Spec.OperatorConfiguration.IngressOperator.DefaultCertificate.Name) == 0 {
		// Fast path: with no synced condition the feature was never active for this
		// HostedCluster, so there is nothing to clean up. This is the common case
		// and runs on every reconcile, so avoid the re-Get/DeepCopy that PatchStatus
		// would otherwise do.
		if meta.FindStatusCondition(hcluster.Status.Conditions, string(hyperv1.IngressDefaultCertificateSynced)) == nil {
			return nil
		}
		// The feature was active before; clean up the stale synced secret and drop
		// the condition.
		staleSecret := cpomanifests.ServiceProviderDefaultIngressServingCert(controlPlaneNamespace)
		if _, err := k8sutil.DeleteIfNeeded(ctx, r.Client, staleSecret); err != nil {
			return fmt.Errorf("failed to delete stale ingress default certificate secret: %w", err)
		}
		return statuspatching.PatchStatus(ctx, r.Client, hcluster, func() error {
			meta.RemoveStatusCondition(&hcluster.Status.Conditions, string(hyperv1.IngressDefaultCertificateSynced))
			return nil
		})
	}

	// setSyncedCondition records the outcome on the HostedCluster status using an
	// optimistic-lock patch. It only returns an error if persisting the status fails.
	setSyncedCondition := func(status metav1.ConditionStatus, reason, message string) error {
		return statuspatching.PatchStatusCondition(ctx, r.Client, hcluster, &hcluster.Status.Conditions, metav1.Condition{
			Type:               string(hyperv1.IngressDefaultCertificateSynced),
			Status:             status,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: hcluster.Generation,
		})
	}

	// The IBM Cloud ingress controller does not consume a user-provided default
	// certificate: ReconcileDefaultIngressController skips spec.defaultCertificate
	// for IBM Cloud, so nothing in the guest cluster would use the synced secret.
	// Skip the sync entirely and surface it, rather than reporting a successful
	// sync that has no effect.
	if hcluster.Spec.Platform.Type == hyperv1.IBMCloudPlatform {
		log.Info("ingress default certificate is not supported on the IBM Cloud platform; skipping sync")
		return setSyncedCondition(metav1.ConditionFalse, hyperv1.IngressDefaultCertificatePlatformNotSupportedReason,
			"ingress default certificate is not supported on the IBM Cloud platform")
	}

	sourceSecretName := hcluster.Spec.OperatorConfiguration.IngressOperator.DefaultCertificate.Name
	var src corev1.Secret
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: hcluster.Namespace, Name: sourceSecretName}, &src); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("ingress default certificate secret not found; keeping the previously synced certificate", "secret", sourceSecretName)
			return setSyncedCondition(metav1.ConditionFalse, hyperv1.SecretNotFoundReason,
				fmt.Sprintf("ingress default certificate secret %q not found in namespace %q", sourceSecretName, hcluster.Namespace))
		}
		return fmt.Errorf("failed to get ingress default certificate secret %s: %w", sourceSecretName, err)
	}

	// Annotate the referenced secret before validating it so that a later
	// correction to a malformed secret (or any content change) enqueues the
	// HostedCluster for reconciliation via the secret watch.
	if err := ensureReferencedResourceAnnotation(ctx, r.Client, hcluster.Name, &src); err != nil {
		return fmt.Errorf("failed to set referenced resource annotation: %w", err)
	}

	// Validate the source before touching the destination so a malformed secret
	// leaves the previously synced certificate in place.
	for _, key := range []string{corev1.TLSCertKey, corev1.TLSPrivateKeyKey} {
		if _, ok := src.Data[key]; !ok {
			log.Info("ingress default certificate secret is missing a required key; keeping the previously synced certificate", "secret", sourceSecretName, "key", key)
			return setSyncedCondition(metav1.ConditionFalse, hyperv1.IngressDefaultCertificateInvalidReason,
				fmt.Sprintf("ingress default certificate secret %q must contain a %s key", sourceSecretName, key))
		}
	}

	dest := cpomanifests.ServiceProviderDefaultIngressServingCert(controlPlaneNamespace)
	if _, err := createOrUpdate(ctx, r.Client, dest, func() error {
		dest.Type = corev1.SecretTypeTLS
		if dest.Data == nil {
			dest.Data = map[string][]byte{}
		}
		dest.Data[corev1.TLSCertKey] = src.Data[corev1.TLSCertKey]
		dest.Data[corev1.TLSPrivateKeyKey] = src.Data[corev1.TLSPrivateKeyKey]
		return nil
	}); err != nil {
		return fmt.Errorf("failed to sync ingress default certificate to control plane namespace: %w", err)
	}

	return setSyncedCondition(metav1.ConditionTrue, hyperv1.AsExpectedReason,
		fmt.Sprintf("ingress default certificate synced from secret %q", sourceSecretName))
}

// reconcileUnmanagedEtcdMTLSSync syncs the unmanaged etcd client MTLS secret
// from the HostedCluster namespace to the control plane namespace.
func (r *HostedClusterReconciler) reconcileUnmanagedEtcdMTLSSync(
	ctx context.Context, hcluster *hyperv1.HostedCluster, createOrUpdate upsert.CreateOrUpdateFN,
	controlPlaneNamespace string,
) error {
	if hcluster.Spec.Etcd.ManagementType != hyperv1.Unmanaged {
		return nil
	}
	log := ctrl.LoggerFrom(ctx)
	unmanagedEtcdTLSClientSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: hcluster.GetNamespace(),
			Name:      hcluster.Spec.Etcd.Unmanaged.TLS.ClientSecret.Name,
		},
	}
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(unmanagedEtcdTLSClientSecret), unmanagedEtcdTLSClientSecret); err != nil {
		return fmt.Errorf("failed to get unmanaged etcd tls secret: %w", err)
	}
	if err := ensureReferencedResourceAnnotation(ctx, r.Client, hcluster.Name, unmanagedEtcdTLSClientSecret); err != nil {
		return fmt.Errorf("failed to set referenced resource annotation: %w", err)
	}
	hostedControlPlaneEtcdClientSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: controlPlaneNamespace,
			Name:      hcluster.Spec.Etcd.Unmanaged.TLS.ClientSecret.Name,
		},
	}
	if result, err := createOrUpdate(ctx, r.Client, hostedControlPlaneEtcdClientSecret, func() error {
		if hostedControlPlaneEtcdClientSecret.Data == nil {
			hostedControlPlaneEtcdClientSecret.Data = map[string][]byte{}
		}
		hostedControlPlaneEtcdClientSecret.Data = unmanagedEtcdTLSClientSecret.Data
		hostedControlPlaneEtcdClientSecret.Type = corev1.SecretTypeOpaque
		return nil
	}); err != nil {
		return fmt.Errorf("failed reconciling etcd client secret: %w", err)
	} else {
		log.Info("reconciled etcd client mtls secret to control plane namespace", "result", result)
	}
	return nil
}

// reconcileGlobalConfigSync syncs global configuration configmaps and secrets
// from the HostedCluster namespace to the control plane namespace.
func (r *HostedClusterReconciler) reconcileGlobalConfigSync(
	ctx context.Context, hcluster *hyperv1.HostedCluster, createOrUpdate upsert.CreateOrUpdateFN,
	controlPlaneNamespace string,
) error {
	if hcluster.Spec.Configuration != nil {
		configMapRefs := configrefs.ConfigMapRefs(hcluster.Spec.Configuration)
		err := r.handleConfigMapFromRefs(
			ctx,
			configMapRefs,
			hcluster,
			controlPlaneNamespace,
			createOrUpdate,
		)
		if err != nil {
			return errors.Join(ErrHostedClusterSpecConfigurationConfigMaps, err)
		}

		secretRefs := configrefs.SecretRefs(hcluster.Spec.Configuration)
		err = r.handleSecretFromRefs(
			ctx,
			secretRefs,
			hcluster,
			controlPlaneNamespace,
			createOrUpdate,
		)
		if err != nil {
			return errors.Join(ErrHostedClusterSpecConfigurationSecrets, err)
		}
	}

	return nil
}

// reconcileAuthProxyTrustedCA synchronizes the CA bundle referenced by the
// auth-scoped proxy override into the control plane namespace under the fixed
// destination name, and reports whether the bundle the desired authentication
// configuration requires is in place.
//
// It returns true when nothing needs synchronizing: the gate is off, or the
// override carries no trusted CA. It returns false, without an error, when the
// source bundle is missing or unparsable: the change is withheld, the
// previously synchronized copy stays, and the ValidProxyConfiguration
// condition reports the failure. It returns false with the error when reading
// or writing fails, so the reconcile retries. The caller withholds the
// authentication propagation on any false, so a failed synchronization never
// leaves a new proxy reading a stale CA from the fixed destination.
//
// It reads the auth proxy reference directly rather than a generic reference
// list: the fixed destination name holds exactly this one bundle, and every
// step below (the PEM validation, the restore, the removal) is specific to it.
// A list would silently route a second operatorConfiguration reference into
// the same destination.
func (r *HostedClusterReconciler) reconcileAuthProxyTrustedCA(
	ctx context.Context, hcluster *hyperv1.HostedCluster, createOrUpdate upsert.CreateOrUpdateFN,
	controlPlaneNamespace string,
) (bool, error) {
	// The authentication operator configuration (auth-scoped proxy) is only
	// propagated while the AuthenticationComponentProxyExternalOIDC feature
	// gate is enabled on the HyperShift operator. Without the gate, the
	// referenced CA must not be synchronized into the control plane namespace
	// either. An existing copy stays: a disabled gate is not a user removing
	// the reference, and re-enabling the gate must not need a resync.
	if !featuregate.Gate().Enabled(featuregate.AuthenticationComponentProxyExternalOIDC) {
		return true, nil
	}

	var ref string
	if hcluster.Spec.OperatorConfiguration != nil {
		ref = hcluster.Spec.OperatorConfiguration.Authentication.Proxy.TrustedCA.Name
	}
	if ref == "" {
		return true, r.removeUnreferencedAuthProxyTrustedCA(ctx, hcluster, controlPlaneNamespace)
	}

	// The auth proxy trusted CA is synchronized under a fixed
	// destination name: the control plane component machinery excludes
	// that name from the pod config hash, so a CA rotation hot-reloads
	// in the webhook instead of rolling the pod.
	//
	// The source is read exactly once and validated before the copy:
	// the data written to the destination is the data that was
	// validated, so a concurrent malformed update to the source can
	// never replace a valid destination bundle.
	sourceCM := &corev1.ConfigMap{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: hcluster.Namespace, Name: ref}, sourceCM); err != nil {
		if !apierrors.IsNotFound(err) {
			// A transient read failure needs a retry: no watch event
			// follows it, so only the returned error requeues this
			// HostedCluster.
			return false, errors.Join(ErrHostedClusterSpecOperatorConfigurationConfigMaps, err)
		}
		// The bundle is missing: withhold the change, keeping the
		// previously synchronized copy, and let the ValidProxyConfiguration
		// condition report the failure. The rest of the HostedCluster keeps
		// reconciling. The creation of the source is matched by the
		// spec field index, not by a retry.
		ctrl.LoggerFrom(ctx).Info("withholding auth proxy trusted CA sync: source not found", "error", err)
		return false, r.restorePropagatedAuthProxyTrustedCA(ctx, hcluster, ref, createOrUpdate, controlPlaneNamespace)
	}
	// The annotation must land before the validation can exit: the
	// referenced-resource mapper enqueues this HostedCluster only for
	// annotated objects, so without it the correction of an invalid
	// bundle would wait for an unrelated reconcile. The sync below
	// annotates again; the call is idempotent.
	if annErr := ensureReferencedResourceAnnotation(ctx, r.Client, hcluster.Name, sourceCM); annErr != nil {
		return false, errors.Join(ErrHostedClusterSpecOperatorConfigurationConfigMaps, annErr)
	}
	if _, err := proxy.LoadCABundle(*sourceCM); err != nil {
		// The bundle is unparsable: withhold the change, keeping the
		// previously synchronized copy, and let the ValidProxyConfiguration
		// condition report the failure. The rest of the HostedCluster keeps
		// reconciling. An input change, not a retry, clears this path.
		ctrl.LoggerFrom(ctx).Info("withholding auth proxy trusted CA sync: invalid bundle", "error", err)
		return false, r.restorePropagatedAuthProxyTrustedCA(ctx, hcluster, ref, createOrUpdate, controlPlaneNamespace)
	}
	if err := r.syncConfigMap(ctx, sourceCM, supportproxy.AuthProxyTrustedCAConfigMapName, hcluster, controlPlaneNamespace, createOrUpdate); err != nil {
		return false, errors.Join(ErrHostedClusterSpecOperatorConfigurationConfigMaps, err)
	}
	return true, nil
}

// removeUnreferencedAuthProxyTrustedCA deletes the fixed destination bundle
// once nothing references it: neither the desired HostedCluster spec, which
// the caller already checked, nor the authentication configuration currently
// propagated on the HostedControlPlane.
//
// The propagated reference is the gating one. This runs before the
// propagation, so on the reconcile that clears the reference the running
// webhook still reads the destination through the previous configuration.
// Deleting it there would drop the webhook to system trust before its proxy
// changed. The removal waits for the next reconcile, which the propagation
// itself triggers.
func (r *HostedClusterReconciler) removeUnreferencedAuthProxyTrustedCA(
	ctx context.Context, hcluster *hyperv1.HostedCluster, controlPlaneNamespace string,
) error {
	hcp := &hyperv1.HostedControlPlane{}
	switch err := r.Get(ctx, client.ObjectKey{Namespace: controlPlaneNamespace, Name: hcluster.Name}, hcp); {
	case err == nil:
		if hcp.Spec.OperatorConfiguration != nil &&
			hcp.Spec.OperatorConfiguration.Authentication.Proxy.TrustedCA.Name != "" {
			return nil
		}
	case apierrors.IsNotFound(err):
		// Nothing is propagated, so nothing reads the destination.
	default:
		return errors.Join(ErrHostedClusterSpecOperatorConfigurationConfigMaps, err)
	}

	destCM := &corev1.ConfigMap{}
	destCM.Name = supportproxy.AuthProxyTrustedCAConfigMapName
	destCM.Namespace = controlPlaneNamespace
	if err := r.Delete(ctx, destCM); err != nil && !apierrors.IsNotFound(err) {
		return errors.Join(ErrHostedClusterSpecOperatorConfigurationConfigMaps, err)
	}
	return nil
}

// restorePropagatedAuthProxyTrustedCA converges the fixed destination back
// to the CA required by the authentication configuration currently
// propagated on the HostedControlPlane. A withheld change must never leave
// the destination holding a newer CA than the propagated pair it serves: the
// webhook would trust only the new CA while still using the previous proxy.
// The restore stays quiet when there is nothing to restore: no propagated
// configuration, the propagated source equal to the withheld one, or a
// propagated source that is itself missing or unparsable. Operational
// failures are returned so the reconcile retries them.
func (r *HostedClusterReconciler) restorePropagatedAuthProxyTrustedCA(
	ctx context.Context, hcluster *hyperv1.HostedCluster, withheldRef string,
	createOrUpdate upsert.CreateOrUpdateFN, controlPlaneNamespace string,
) error {
	hcp := &hyperv1.HostedControlPlane{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: controlPlaneNamespace, Name: hcluster.Name}, hcp); err != nil {
		if apierrors.IsNotFound(err) {
			// Nothing is propagated yet, so no pair depends on the destination.
			return nil
		}
		return errors.Join(ErrHostedClusterSpecOperatorConfigurationConfigMaps, err)
	}
	var propagatedRef string
	if hcp.Spec.OperatorConfiguration != nil {
		propagatedRef = hcp.Spec.OperatorConfiguration.Authentication.Proxy.TrustedCA.Name
	}
	if propagatedRef == "" || propagatedRef == withheldRef {
		// The propagated pair either uses system trust or the same source
		// the spec wants: the withheld copy already serves it.
		return nil
	}
	sourceCM := &corev1.ConfigMap{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: hcluster.Namespace, Name: propagatedRef}, sourceCM); err != nil {
		if apierrors.IsNotFound(err) {
			// The propagated source is gone too: nothing to restore from.
			ctrl.LoggerFrom(ctx).Info("cannot restore the propagated auth proxy trusted CA: source not found", "source", propagatedRef)
			return nil
		}
		return errors.Join(ErrHostedClusterSpecOperatorConfigurationConfigMaps, err)
	}
	if _, err := proxy.LoadCABundle(*sourceCM); err != nil {
		// An unparsable propagated source cannot restore anything: an input
		// change, not a retry, clears this.
		ctrl.LoggerFrom(ctx).Info("cannot restore the propagated auth proxy trusted CA: invalid bundle", "source", propagatedRef, "error", err)
		return nil
	}
	if err := r.syncConfigMap(ctx, sourceCM, supportproxy.AuthProxyTrustedCAConfigMapName, hcluster, controlPlaneNamespace, createOrUpdate); err != nil {
		return errors.Join(ErrHostedClusterSpecOperatorConfigurationConfigMaps, err)
	}
	return nil
}

func (r *HostedClusterReconciler) handleSecretFromRefs(
	ctx context.Context,
	secretRefs []string,
	hcluster *hyperv1.HostedCluster,
	controlPlaneNamespace string,
	createOrUpdate upsert.CreateOrUpdateFN,
) error {
	for _, secretRef := range secretRefs {
		if err := validateReferencedSecretName(secretRef); err != nil {
			return err
		}
		sourceSecret := &corev1.Secret{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: hcluster.Namespace, Name: secretRef}, sourceSecret); err != nil {
			return fmt.Errorf("failed to get referenced secret %s/%s: %w", hcluster.Namespace, secretRef, err)
		}
		if err := ensureReferencedResourceAnnotation(ctx, r.Client, hcluster.Name, sourceSecret); err != nil {
			return fmt.Errorf("failed to set referenced resource annotation: %w", err)
		}
		if err := ensureHostedResourcesAreEmpty(ctx, r.Client, hcluster, sourceSecret); err != nil {
			return fmt.Errorf("failed to validate referenced secret %s/%s: %w", hcluster.Namespace, secretRef, err)
		}
		destSecret := &corev1.Secret{}
		destSecret.Name = sourceSecret.Name
		destSecret.Namespace = controlPlaneNamespace
		if _, err := createOrUpdate(ctx, r.Client, destSecret, func() error {
			destSecret.Annotations = sourceSecret.Annotations
			destSecret.Labels = sourceSecret.Labels
			destSecret.Data = sourceSecret.Data
			destSecret.Immutable = sourceSecret.Immutable
			destSecret.Type = sourceSecret.Type
			return nil
		}); err != nil {
			return fmt.Errorf("failed to reconcile secret %s/%s: %w", destSecret.Namespace, destSecret.Name, err)
		}
	}
	return nil
}

func (r *HostedClusterReconciler) handleConfigMapFromRefs(
	ctx context.Context,
	configMapRefs []string,
	hcluster *hyperv1.HostedCluster,
	controlPlaneNamespace string,
	createOrUpdate upsert.CreateOrUpdateFN,
) error {
	for _, configMapRef := range configMapRefs {
		if err := r.syncReferencedConfigMap(ctx, configMapRef, configMapRef, hcluster, controlPlaneNamespace, createOrUpdate); err != nil {
			return err
		}
	}
	return nil
}

// syncReferencedConfigMap copies a ConfigMap referenced by the HostedCluster
// spec into the control plane namespace under destName. The copy inherits the
// source's annotations, including the referenced-resource annotation, so the
// existing watch chains keep firing on content-only updates of the copy.
func (r *HostedClusterReconciler) syncReferencedConfigMap(
	ctx context.Context,
	sourceName, destName string,
	hcluster *hyperv1.HostedCluster,
	controlPlaneNamespace string,
	createOrUpdate upsert.CreateOrUpdateFN,
) error {
	sourceCM := &corev1.ConfigMap{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: hcluster.Namespace, Name: sourceName}, sourceCM); err != nil {
		return fmt.Errorf("failed to get referenced configmap %s/%s: %w", hcluster.Namespace, sourceName, err)
	}
	return r.syncConfigMap(ctx, sourceCM, destName, hcluster, controlPlaneNamespace, createOrUpdate)
}

// syncConfigMap copies the given source ConfigMap into the control plane
// namespace under destName. The caller owns the trust decision on sourceCM's
// data: this function writes it verbatim.
func (r *HostedClusterReconciler) syncConfigMap(
	ctx context.Context,
	sourceCM *corev1.ConfigMap,
	destName string,
	hcluster *hyperv1.HostedCluster,
	controlPlaneNamespace string,
	createOrUpdate upsert.CreateOrUpdateFN,
) error {
	if err := ensureReferencedResourceAnnotation(ctx, r.Client, hcluster.Name, sourceCM); err != nil {
		return fmt.Errorf("failed to set referenced resource annotation: %w", err)
	}
	destCM := &corev1.ConfigMap{}
	destCM.Name = destName
	destCM.Namespace = controlPlaneNamespace
	if _, err := createOrUpdate(ctx, r.Client, destCM, func() error {
		destCM.Annotations = sourceCM.Annotations
		destCM.Labels = sourceCM.Labels
		destCM.Data = sourceCM.Data
		destCM.BinaryData = sourceCM.BinaryData
		// A fixed destination name follows a changing spec reference, so it
		// must stay mutable: an immutable destination could never adopt the
		// data of a later source. Only a name-preserving copy, where the
		// destination is tied to this one source, inherits immutability.
		if destName == sourceCM.Name {
			destCM.Immutable = sourceCM.Immutable
		}
		return nil
	}); err != nil {
		return fmt.Errorf("failed to reconcile referenced config map %s/%s: %w", destCM.Namespace, destCM.Name, err)
	}
	return nil
}

// reconcileKubeconfigSync syncs the kubeconfig secret from the HCP namespace
// to the HostedCluster namespace.
func (r *HostedClusterReconciler) reconcileKubeconfigSync(
	ctx context.Context, hcluster *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane,
	createOrUpdate upsert.CreateOrUpdateFN,
) error {
	if hcp.Status.KubeConfig == nil {
		return nil
	}
	src := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: hcp.Namespace,
			Name:      hcp.Status.KubeConfig.Name,
		},
	}
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(src), src); err != nil {
		return fmt.Errorf("failed to get controlplane kubeconfig secret %q: %w", client.ObjectKeyFromObject(src), err)
	}
	dest := manifests.KubeConfigSecret(hcluster.Namespace, hcluster.Name)
	_, err := createOrUpdate(ctx, r.Client, dest, func() error {
		key := hcp.Status.KubeConfig.Key
		srcData, srcHasData := src.Data[key]
		if !srcHasData {
			return fmt.Errorf("controlplane kubeconfig secret %q must have a %q key", client.ObjectKeyFromObject(src), key)
		}
		dest.Labels = hcluster.Labels
		dest.Type = corev1.SecretTypeOpaque
		if dest.Data == nil {
			dest.Data = map[string][]byte{}
		}
		dest.Data["kubeconfig"] = srcData
		dest.SetOwnerReferences([]metav1.OwnerReference{{
			APIVersion: hyperv1.GroupVersion.String(),
			Kind:       "HostedCluster",
			Name:       hcluster.Name,
			UID:        hcluster.UID,
		}})
		return nil
	})
	return err
}

// reconcileCustomKubeconfigSync syncs the custom external kubeconfig secret
// from the HCP namespace to the HostedCluster namespace, or deletes it if not needed.
func (r *HostedClusterReconciler) reconcileCustomKubeconfigSync(
	ctx context.Context, hcluster *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane,
	createOrUpdate upsert.CreateOrUpdateFN, cpoSupportsKASCustomKubeconfig bool,
) (*time.Duration, error) {
	if !cpoSupportsKASCustomKubeconfig {
		return nil, nil
	}
	if len(hcp.Spec.KubeAPIServerDNSName) > 0 {
		return r.reconcileCustomExternalKubeconfig(ctx, createOrUpdate, hcp, hcluster)
	}
	if hcluster.Status.CustomKubeconfig != nil {
		customKubeconfig := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: hcluster.Namespace,
				Name:      hcluster.Status.CustomKubeconfig.Name,
			},
		}
		if _, err := k8sutil.DeleteIfNeeded(ctx, r.Client, customKubeconfig); err != nil {
			return nil, fmt.Errorf("failed to delete custom external kubeconfig secret %q: %w", client.ObjectKeyFromObject(customKubeconfig), err)
		}
		hcluster.Status.CustomKubeconfig = nil
	}
	return nil, nil
}

// reconcileKubeadminPasswordSync syncs the kubeadmin password secret from the HCP
// namespace to the HostedCluster namespace, or deletes it if not present in HCP.
func (r *HostedClusterReconciler) reconcileKubeadminPasswordSync(
	ctx context.Context, hcluster *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane,
	createOrUpdate upsert.CreateOrUpdateFN,
) error {
	if hcp.Status.KubeadminPassword != nil {
		src := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: hcp.Namespace,
				Name:      hcp.Status.KubeadminPassword.Name,
			},
		}
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(src), src); err != nil {
			return fmt.Errorf("failed to get controlplane kubeadmin password secret %q: %w", client.ObjectKeyFromObject(src), err)
		}
		dest := manifests.KubeadminPasswordSecret(hcluster.Namespace, hcluster.Name)
		_, err := createOrUpdate(ctx, r.Client, dest, func() error {
			dest.Type = corev1.SecretTypeOpaque
			dest.Data = map[string][]byte{}
			for k, v := range src.Data {
				dest.Data[k] = v
			}
			dest.SetOwnerReferences([]metav1.OwnerReference{{
				APIVersion: hyperv1.GroupVersion.String(),
				Kind:       "HostedCluster",
				Name:       hcluster.Name,
				UID:        hcluster.UID,
			}})
			return nil
		})
		if err != nil {
			return fmt.Errorf("failed to reconcile hostedcluster kubeadmin password secret: %w", err)
		}
	} else {
		KubeadminPasswordSecret := manifests.KubeadminPasswordSecret(hcluster.Namespace, hcluster.Name)
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(KubeadminPasswordSecret), KubeadminPasswordSecret); err != nil {
			if !apierrors.IsNotFound(err) {
				return fmt.Errorf("failed to get hostedcluster kubeadmin password secret %q: %w", client.ObjectKeyFromObject(KubeadminPasswordSecret), err)
			}
		} else {
			if err := r.Client.Delete(ctx, KubeadminPasswordSecret); err != nil {
				return fmt.Errorf("failed to delete hostedcluster kubeadmin password secret %q: %w", client.ObjectKeyFromObject(KubeadminPasswordSecret), err)
			}
		}
	}
	return nil
}

// reconcileAuxiliary groups monitoring, SRE metrics, trusted CAs, and CLI secrets
// reconciliation. Each runs independently and errors are collected.
func (r *HostedClusterReconciler) reconcileAuxiliary(
	ctx context.Context, createOrUpdate upsert.CreateOrUpdateFN,
	hcluster *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane,
) error {
	var errs []error
	if err := r.reconcileCLISecrets(ctx, createOrUpdate, hcluster); err != nil {
		errs = append(errs, fmt.Errorf("failed to reconcile CLI secrets: %w", err))
	}
	if r.MonitoringDashboards {
		if err := r.reconcileMonitoringDashboard(ctx, createOrUpdate, hcluster); err != nil {
			errs = append(errs, fmt.Errorf("failed to reconcile monitoring dashboard: %w", err))
		}
	}
	if err := r.reconcileSREMetricsConfig(ctx, createOrUpdate, hcp); err != nil {
		errs = append(errs, fmt.Errorf("failed to reconcile SRE metrics config: %w", err))
	}
	if err := r.reconcileOpenShiftTrustedCAs(ctx, hcp); err != nil {
		errs = append(errs, fmt.Errorf("failed to reconcile OpenShift trusted CAs: %w", err))
	}
	return utilerrors.NewAggregate(errs)
}

// reconcilePlatformSpecific handles platform-specific reconciliation including
// KubeVirt CSI RBAC, AWS OIDC documents, and Azure SecretProviderClass resources.
func (r *HostedClusterReconciler) reconcilePlatformSpecific(
	ctx context.Context, log logr.Logger, hcluster *hyperv1.HostedCluster,
	hcp *hyperv1.HostedControlPlane, createOrUpdate upsert.CreateOrUpdateFN,
) error {
	switch hcluster.Spec.Platform.Type {
	case hyperv1.KubevirtPlatform:
		if err := r.reconcileKubevirtCSIClusterRBAC(ctx, createOrUpdate, hcluster); err != nil {
			return fmt.Errorf("failed to reconcile kubevirt CSI cluster wide RBAC: %w", err)
		}
	case hyperv1.AWSPlatform:
		if err := r.reconcileOIDCDocumentsWithStatus(ctx, hcluster, func() error {
			return r.reconcileAWSOIDCDocuments(ctx, log, hcluster, hcp)
		}); err != nil {
			return err
		}
	case hyperv1.AzurePlatform:
		if azureutil.IsAroHCPByHC(hcluster) {
			// Reconcile CPO SecretProviderClass CR
			cpoSecretProviderClass := cpomanifests.ManagedAzureSecretProviderClass(config.ManagedAzureCPOSecretProviderClassName, hcp.Namespace)
			if _, err := createOrUpdate(ctx, r, cpoSecretProviderClass, func() error {
				secretproviderclass.ReconcileManagedAzureSecretProviderClass(cpoSecretProviderClass, hcp, hcp.Spec.Platform.Azure.AzureAuthenticationConfig.ManagedIdentities.ControlPlane.ControlPlaneOperator)
				return nil
			}); err != nil {
				return fmt.Errorf("failed to reconcile control plane operator secret provider class: %w", err)
			}

			// Reconcile CAPZ SecretProviderClass CR
			nodepoolMgmtSecretProviderClass := cpomanifests.ManagedAzureSecretProviderClass(config.ManagedAzureNodePoolMgmtSecretProviderClassName, hcp.Namespace)
			if _, err := createOrUpdate(ctx, r, nodepoolMgmtSecretProviderClass, func() error {
				secretproviderclass.ReconcileManagedAzureSecretProviderClass(nodepoolMgmtSecretProviderClass, hcp, hcp.Spec.Platform.Azure.AzureAuthenticationConfig.ManagedIdentities.ControlPlane.NodePoolManagement)
				return nil
			}); err != nil {
				return fmt.Errorf("failed to reconcile nodepool management secret provider class: %w", err)
			}
		}

		if hcluster.Spec.SecretEncryption != nil && hcluster.Spec.SecretEncryption.KMS != nil {
			if azureutil.IsAroHCPByHC(hcluster) {
				// Reconcile KMS SecretProviderClass CR
				kmsSecretProviderClass := cpomanifests.ManagedAzureSecretProviderClass(config.ManagedAzureKMSSecretProviderClassName, hcp.Namespace)
				if _, err := createOrUpdate(ctx, r, kmsSecretProviderClass, func() error {
					secretproviderclass.ReconcileManagedAzureSecretProviderClass(kmsSecretProviderClass, hcp, hcp.Spec.SecretEncryption.KMS.Azure.KMS)
					return nil
				}); err != nil {
					return fmt.Errorf("failed to reconcile KMS SecretProviderClass: %w", err)
				}
			}
		}
	case hyperv1.GCPPlatform:
		if err := r.reconcileOIDCDocumentsWithStatus(ctx, hcluster, func() error {
			return r.reconcileGCPOIDCDocuments(ctx, log, hcluster, hcp)
		}); err != nil {
			return err
		}
	}
	return nil
}

// reconcileCustomExternalKubeconfig copies the custom kubeconfig secret from the
// HCP namespace to the HostedCluster namespace. It returns a requeue duration if
// the source secret does not exist yet (e.g. during initial provisioning).
func (r *HostedClusterReconciler) reconcileCustomExternalKubeconfig(ctx context.Context, createOrUpdate upsert.CreateOrUpdateFN, hcp *hyperv1.HostedControlPlane, hcluster *hyperv1.HostedCluster) (*time.Duration, error) {
	if hcp.Status.CustomKubeconfig == nil {
		return nil, nil
	}

	log := ctrl.LoggerFrom(ctx)
	src := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: hcp.Namespace,
			Name:      hcp.Status.CustomKubeconfig.Name,
		},
	}
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(src), src); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("failed to get controlplane custom external kubeconfig secret %q: %w", client.ObjectKeyFromObject(src), err)
		}
		// The CPO has advertised the secret name in status but the secret
		// does not exist yet (e.g. during initial provisioning or retarget).
		// Continue reconciliation so downstream steps like CPO deployment
		// updates are not blocked. Requeue to retry the copy once the
		// secret is created.
		log.Info("custom external kubeconfig secret not found yet, will retry", "secret", client.ObjectKeyFromObject(src))
		requeue := 30 * time.Second
		return &requeue, nil
	}

	dest := manifests.KubeConfigExternalSecret(hcluster.Namespace, hcluster.Name)
	_, err := createOrUpdate(ctx, r.Client, dest, func() error {
		key := hcp.Status.CustomKubeconfig.Key
		srcData, srcHasData := src.Data[key]
		if !srcHasData {
			return fmt.Errorf("controlplane custom external kubeconfig secret %q must have a %q key", client.ObjectKeyFromObject(src), key)
		}
		dest.Labels = hcluster.Labels
		dest.Type = corev1.SecretTypeOpaque
		if dest.Data == nil {
			dest.Data = map[string][]byte{}
		}
		dest.Data["kubeconfig"] = srcData
		dest.SetOwnerReferences([]metav1.OwnerReference{{
			APIVersion: hyperv1.GroupVersion.String(),
			Kind:       "HostedCluster",
			Name:       hcluster.Name,
			UID:        hcluster.UID,
		}})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to reconcile hostedcluster custom external kubeconfig secret: %w", err)
	}
	return nil, nil
}

const (
	ControlPlaneNamespaceLabelKey = "hypershift.openshift.io/hosted-control-plane"
)

// annotationsForCertRenewal returns a set of annotations to set based on the current state of the KAS
// serving certificate. These could include the annotation to restart control plane pods.
// It will always return an empty map whenever the HostedCluster should not be checked for
// stale certs (see shouldCheckForStaleCerts)
func annotationsForCertRenewal(
	log logr.Logger,
	hcp *hyperv1.HostedControlPlane,
	shouldCheckForStaleCerts func() bool,
	kasServingCertHashFromSecret func() (string, error),
	kasServingCertHashFromEndpoint func() (string, error),
) func() (map[string]string, error) {
	return func() (map[string]string, error) {
		if !shouldCheckForStaleCerts() {
			return nil, nil
		}

		// The hash from the KAS serving secret is the source of truth for what
		// certificate we should be using for KAS
		// We can check whether we need to restart pods in one of 2 ways:
		// 1. We have previously saved an annotation on the HCP that says which was the last
		//    observed certificate hash. If they don't match, we need to restart.
		// 2. We have not previously saved an annotation, and therefore we make a request
		//    to the KAS endpoint to determine if the current secret matches what the KAS
		//    pod is using as its serving cert. We then save the observed secret hash as an
		//    annotation for next time. If they also don't match, we add the annotation to restart.
		hashFromSecret, err := kasServingCertHashFromSecret()
		if err != nil {
			return nil, err
		}

		// The simplest check is to see if the hash of the KAS serving cert secret has changed
		// since we last saw it.
		if annotationServingCertHash := hcp.Annotations[kasServingCertHashAnnotation]; annotationServingCertHash != "" {
			if annotationServingCertHash != hashFromSecret {
				log.Info("WARNING: A change in the KAS server certificate hash detected. Setting the annotation to restart control plane workloads.")
				return map[string]string{
					kasServingCertHashAnnotation:  hashFromSecret,
					hyperv1.RestartDateAnnotation: fmt.Sprintf("CertHash:%s", hashFromSecret),
				}, nil
			}
			return nil, nil
		}

		// If we've never stored the kasServingCertHash, check the actual serving cert hash from the endpoint
		// against the one from the secret
		hashFromServerEndpoint, err := kasServingCertHashFromEndpoint()
		if err != nil {
			return nil, err
		}
		// If they match, we still need to store the hash for future comparisons
		if hashFromServerEndpoint == hashFromSecret {
			return map[string]string{
				kasServingCertHashAnnotation: hashFromSecret,
			}, nil
		}
		// If they don't match, we store the hash AND initiate a restart
		log.Info("WARNING: The KAS endpoint server certificate does not match the serving certificate secret. Setting the annotation to restart control plane workloads.")
		return map[string]string{
			kasServingCertHashAnnotation:  hashFromSecret,
			hyperv1.RestartDateAnnotation: fmt.Sprintf("CertHash:%s", hashFromSecret),
		}, nil
	}
}

func kasHostAndPortFromHCP(hcp *hyperv1.HostedControlPlane) string {
	// NOTE: On IBM Cloud platform, the service port is different than the default. However, in that platform
	// PKI is not managed by the CPO, therefore this check would never run. For simplicity, we only use the default
	// port here.
	return fmt.Sprintf("kube-apiserver.%s.svc:%d", hcp.Namespace, config.KASSVCPort)
}

func (r *HostedClusterReconciler) kasServingCertHashFromSecret(ctx context.Context, hcp *hyperv1.HostedControlPlane) func() (string, error) {
	return func() (string, error) {
		servingCertSecret := manifests.KASServingCertSecret(hcp.Namespace)
		if err := r.Get(ctx, client.ObjectKeyFromObject(servingCertSecret), servingCertSecret); err != nil {
			return "", err
		}
		if value := servingCertSecret.Data[corev1.TLSCertKey]; len(value) == 0 {
			return "", fmt.Errorf("no value for KAS serving certificate in %s", client.ObjectKeyFromObject(servingCertSecret).String())
		} else {
			return hyperutil.HashSimple(value), nil
		}
	}
}

func (r *HostedClusterReconciler) kasServingCertHashFromEndpoint(ctx context.Context, kasHostAndPort string) func() (string, error) {
	return func() (string, error) {
		netConn, err := (&tls.Dialer{Config: &tls.Config{
			InsecureSkipVerify: true,
			ServerName:         "kubernetes",
		}}).DialContext(ctx, "tcp", kasHostAndPort)
		if err != nil {
			return "", fmt.Errorf("failed to dial %s: %w", kasHostAndPort, err)
		}
		defer netConn.Close()
		conn, ok := netConn.(*tls.Conn)
		if !ok {
			return "", fmt.Errorf("connection to %s is not a TLS connection", kasHostAndPort)
		}
		kasCerts := conn.ConnectionState().PeerCertificates
		if len(kasCerts) == 0 {
			return "", fmt.Errorf("no certificate found on KAS endpoint %s", kasHostAndPort)
		}
		pemBytes := certs.CertToPem(kasCerts[0])
		return hyperutil.HashSimple(pemBytes), nil
	}
}

// shouldCheckForStaleCerts returns true if a HostedCluster should be checked for stale certs
// The following pre-conditions must be met:
// - The HostedCluster must be managing its own PKI (the hyperv1.DisablePKIReconciliationAnnotation is not present)
// - The HostedCluster has been available once
// - The cluster is using ControlPlaneOperator v2
func shouldCheckForStaleCerts(hc *hyperv1.HostedCluster, defaultingToControlPlaneV2 bool) func() bool {
	return func() bool {
		if hc.Annotations[hcmetrics.HasBeenAvailableAnnotation] != "true" {
			return false
		}
		if hc.Annotations[hyperv1.DisablePKIReconciliationAnnotation] == "true" {
			return false
		}
		if defaultingToControlPlaneV2 {
			return false
		}
		return true
	}
}

func reconcileHostedControlPlaneAnnotations(hcp *hyperv1.HostedControlPlane, hcluster *hyperv1.HostedCluster, isAutoscalingNeeded bool, isAWSNodeTerminationHandlerNeeded bool, certRenewalAnnotations func() (map[string]string, error)) error {
	if hcp.Annotations == nil {
		hcp.Annotations = map[string]string{}
	}

	hcp.Annotations[k8sutil.HostedClusterAnnotation] = client.ObjectKeyFromObject(hcluster).String()

	// These annotations are copied from the HostedCluster
	mirroredAnnotations := []string{
		hyperv1.DisablePKIReconciliationAnnotation,
		hyperv1.OauthLoginURLOverrideAnnotation,
		hyperv1.KonnectivityAgentImageAnnotation,
		hyperv1.KonnectivityServerImageAnnotation,
		hyperv1.ClusterAutoscalerImage,
		hyperv1.IBMCloudKMSProviderImage,
		hyperv1.AWSKMSProviderImage,
		hyperv1.PortierisImageAnnotation,
		k8sutil.DebugDeploymentsAnnotation,
		hyperv1.DisableProfilingAnnotation,
		hyperv1.PrivateIngressControllerAnnotation,
		hyperv1.IngressControllerLoadBalancerScope,
		hyperv1.CleanupCloudResourcesAnnotation,
		hyperv1.GCPFirewallSkipDeletionAnnotation,
		hyperv1.ControlPlanePriorityClass,
		hyperv1.APICriticalPriorityClass,
		hyperv1.EtcdPriorityClass,
		hyperv1.EnsureExistsPullSecretReconciliation,
		hyperv1.TopologyAnnotation,
		hyperv1.DisableMachineManagement,
		hyperv1.CertifiedOperatorsCatalogImageAnnotation,
		hyperv1.CommunityOperatorsCatalogImageAnnotation,
		hyperv1.RedHatMarketplaceCatalogImageAnnotation,
		hyperv1.RedHatOperatorsCatalogImageAnnotation,
		hyperv1.OLMCatalogsISRegistryOverridesAnnotation,
		hyperv1.KubeAPIServerGOGCAnnotation,
		hyperv1.KubeAPIServerGOMemoryLimitAnnotation,
		hyperv1.RequestServingNodeAdditionalSelectorAnnotation,
		// Deprecated and no longer written by the scheduler. Kept here so the mirror
		// keeps pruning any stale value from existing HCPs once the HC no longer has it.
		hyperv1.AWSLoadBalancerSubnetsAnnotation,
		hyperv1.AWSLoadBalancerTargetNodesAnnotation,
		hyperv1.AWSLoadBalancerHealthProbeModeAnnotation,
		hyperv1.AzureLoadBalancerHealthProbeModeAnnotation,
		hyperv1.SharedLoadBalancerHealthProbePathAnnotation,
		hyperv1.SharedLoadBalancerHealthProbePortAnnotation,
		hyperv1.ManagementPlatformAnnotation,
		hyperv1.KubeAPIServerVerbosityLevelAnnotation,
		hyperv1.KubeAPIServerMaximumRequestsInFlight,
		hyperv1.KubeAPIServerMaximumMutatingRequestsInFlight,
		hyperv1.DisableIgnitionServerAnnotation,
		hyperv1.AWSMachinePublicIPs,
		hyperv1.AWSKarpenterDefaultInstanceProfile,
		hyperkarpenterv1.KarpenterProviderAWSImage,
		hyperkarpenterv1.KarpenterOperatorImage,
		hyperv1.KubeAPIServerGoAwayChance,
		hyperv1.KubeAPIServerServiceAccountTokenMaxExpiration,
		hyperv1.HostedClusterRestoredFromBackupAnnotation,
		// TODO: Remove this once the input is in the HostedCluster AWS API.
		"hypershift.openshift.io/aws-termination-handler-queue-url",
		hyperv1.SwiftPodNetworkInstanceAnnotation,
		hyperv1.EnableMetricsForwarding,
	}
	for _, key := range mirroredAnnotations {
		val, hasVal := hcluster.Annotations[key]
		if hasVal {
			hcp.Annotations[key] = val
		} else {
			delete(hcp.Annotations, key)
		}
	}

	prefixesToSync := []string{
		hyperv1.IdentityProviderOverridesAnnotationPrefix,
		hyperv1.ResourceRequestOverrideAnnotationPrefix,
	}

	// All annotations on the HostedCluster with prefixes to sync
	// should be synced
	for key := range hcp.Annotations {
		for _, prefix := range prefixesToSync {
			if strings.HasPrefix(key, prefix) {
				delete(hcp.Annotations, key)
			}
		}
	}
	for key, val := range hcluster.Annotations {
		for _, prefix := range prefixesToSync {
			if strings.HasPrefix(key, prefix) {
				hcp.Annotations[key] = val
			}
		}
	}

	// Only set the restart date annotation if it has not been previously synced.
	// This allows other values to be set on the HCP restart date annotation (for cert rotation) without
	// causing a constant reconcile of the annotation value set on the HostedCluster.
	if hcluster.Annotations[hyperv1.RestartDateAnnotation] != "" &&
		hcp.Annotations[previouslySyncedRestartDateAnnotation] != hcluster.Annotations[hyperv1.RestartDateAnnotation] {
		hcp.Annotations[previouslySyncedRestartDateAnnotation] = hcluster.Annotations[hyperv1.RestartDateAnnotation]
		hcp.Annotations[hyperv1.RestartDateAnnotation] = hcluster.Annotations[hyperv1.RestartDateAnnotation]
	}

	// Determine which certRenewalAnnotations to set based on the current state of the KAS serving certificate.
	// These could include an override of the RestartDateAnnotation
	certAnnotations, err := certRenewalAnnotations()
	if err != nil {
		return err
	}
	maps.Copy(hcp.Annotations, certAnnotations)

	// Set the DisableClusterAutoscalerAnnotation if autoscaling is not needed
	if !isAutoscalingNeeded {
		hcp.Annotations[hyperv1.DisableClusterAutoscalerAnnotation] = "true"
	} else {
		delete(hcp.Annotations, hyperv1.DisableClusterAutoscalerAnnotation)
	}

	// Set the DisableAWSNodeTerminationHandlerAnnotation if not needed
	if !isAWSNodeTerminationHandlerNeeded {
		hcp.Annotations[hyperv1.DisableAWSNodeTerminationHandlerAnnotation] = "true"
	} else {
		delete(hcp.Annotations, hyperv1.DisableAWSNodeTerminationHandlerAnnotation)
	}

	return nil
}

// reconcileHostedControlPlane reconciles the given HostedControlPlane, which
// will be mutated.
func reconcileHostedControlPlane(hcp *hyperv1.HostedControlPlane, hcluster *hyperv1.HostedCluster, isAutoscalingNeeded bool, isAWSNodeTerminationHandlerNeeded bool, authProxyCASynced bool, certRenewalAnnotations func() (map[string]string, error)) error {
	if err := reconcileHostedControlPlaneAnnotations(hcp, hcluster, isAutoscalingNeeded, isAWSNodeTerminationHandlerNeeded, certRenewalAnnotations); err != nil {
		return err
	}

	if hcp.Labels == nil {
		hcp.Labels = make(map[string]string)
	}
	// These labels are managed by OCM. Delete-then-copy ensures removals
	// on the HostedCluster (e.g., clearing limited-support) propagate to the HCP.
	for key := range hcp.Labels {
		if strings.HasPrefix(key, apiOpenShiftComLabelPrefix) {
			if _, exists := hcluster.Labels[key]; !exists {
				delete(hcp.Labels, key)
			}
		}
	}
	for key, val := range hcluster.Labels {
		if strings.HasPrefix(key, apiOpenShiftComLabelPrefix) {
			hcp.Labels[key] = val
		}
	}

	hcp.Spec.UpdateService = hcluster.Spec.UpdateService
	hcp.Spec.Channel = hcluster.Spec.Channel
	hcp.Spec.ReleaseImage = hcluster.Spec.Release.Image
	if hcluster.Spec.ControlPlaneRelease != nil {
		hcp.Spec.ControlPlaneReleaseImage = &hcluster.Spec.ControlPlaneRelease.Image
	} else {
		hcp.Spec.ControlPlaneReleaseImage = nil
	}

	hcp.Spec.PullSecret = corev1.LocalObjectReference{Name: controlplaneoperator.PullSecret(hcp.Namespace).Name}
	if len(hcluster.Spec.SSHKey.Name) > 0 {
		hcp.Spec.SSHKey = corev1.LocalObjectReference{Name: controlplaneoperator.SSHKey(hcp.Namespace).Name}
	} else {
		hcp.Spec.SSHKey = corev1.LocalObjectReference{}
	}
	if hcluster.Spec.AuditWebhook != nil && len(hcluster.Spec.AuditWebhook.Name) > 0 {
		hcp.Spec.AuditWebhook = hcluster.Spec.AuditWebhook.DeepCopy()
	}

	hcp.Spec.FIPS = hcluster.Spec.FIPS
	hcp.Spec.IssuerURL = hcluster.Spec.IssuerURL
	hcp.Spec.ServiceAccountSigningKey = hcluster.Spec.ServiceAccountSigningKey

	hcp.Spec.Networking = hcluster.Spec.Networking

	hcp.Spec.ClusterID = hcluster.Spec.ClusterID
	hcp.Spec.InfraID = hcluster.Spec.InfraID
	hcp.Spec.DNS = hcluster.Spec.DNS
	hcp.Spec.Services = hcluster.Spec.Services
	hcp.Spec.ControllerAvailabilityPolicy = hcluster.Spec.ControllerAvailabilityPolicy
	hcp.Spec.InfrastructureAvailabilityPolicy = hcluster.Spec.InfrastructureAvailabilityPolicy
	hcp.Spec.Etcd.ManagementType = hcluster.Spec.Etcd.ManagementType
	if hcluster.Spec.Etcd.ManagementType == hyperv1.Unmanaged && hcluster.Spec.Etcd.Unmanaged != nil {
		hcp.Spec.Etcd.Unmanaged = hcluster.Spec.Etcd.Unmanaged.DeepCopy()
	}
	if hcluster.Spec.Etcd.ManagementType == hyperv1.Managed && hcluster.Spec.Etcd.Managed != nil {
		hcp.Spec.Etcd.Managed = hcluster.Spec.Etcd.Managed.DeepCopy()
	}
	if hcluster.Spec.ImageContentSources != nil {
		hcp.Spec.ImageContentSources = hcluster.Spec.ImageContentSources
	}
	if hcluster.Spec.AdditionalTrustBundle != nil {
		hcp.Spec.AdditionalTrustBundle = &corev1.LocalObjectReference{Name: controlplaneoperator.UserCABundle(hcp.Namespace).Name}
	} else {
		hcp.Spec.AdditionalTrustBundle = nil
	}
	if hcluster.Spec.SecretEncryption != nil {
		hcp.Spec.SecretEncryption = hcluster.Spec.SecretEncryption.DeepCopy()
	}

	hcp.Spec.KubeAPIServerDNSName = hcluster.Spec.KubeAPIServerDNSName
	hcp.Spec.PausedUntil = hcluster.Spec.PausedUntil
	hcp.Spec.OLMCatalogPlacement = hcluster.Spec.OLMCatalogPlacement
	hcp.Spec.Autoscaling = hcluster.Spec.Autoscaling
	hcp.Spec.AutoNode = hcluster.Spec.AutoNode
	hcp.Spec.NodeSelector = hcluster.Spec.NodeSelector
	hcp.Spec.Tolerations = hcluster.Spec.Tolerations
	hcp.Spec.Labels = hcluster.Spec.Labels
	hcp.Spec.ImageContentSources = hcluster.Spec.ImageContentSources

	// Pass through Platform spec.
	hcp.Spec.Platform = *hcluster.Spec.Platform.DeepCopy()
	switch hcluster.Spec.Platform.Type {
	case hyperv1.AgentPlatform:
		// Agent platform uses None platform for the hcp.
		hcp.Spec.Platform.Type = hyperv1.NonePlatform
	}

	if hcluster.Spec.Configuration != nil {
		hcp.Spec.Configuration = hcluster.Spec.Configuration.DeepCopy()
	} else {
		hcp.Spec.Configuration = nil
	}

	hcp.Spec.Capabilities = hcluster.Spec.Capabilities

	if hcluster.Spec.OperatorConfiguration != nil {
		// The authentication operator configuration previously propagated to
		// the HostedControlPlane, kept when the current desired value is
		// withheld below.
		var previouslyPropagatedAuth hyperv1.AuthenticationOperatorSpec
		if hcp.Spec.OperatorConfiguration != nil {
			previouslyPropagatedAuth = hcp.Spec.OperatorConfiguration.Authentication
		}
		hcp.Spec.OperatorConfiguration = hcluster.Spec.OperatorConfiguration.DeepCopy()
		// The authentication operator configuration (auth-scoped proxy) is only
		// propagated while the AuthenticationComponentProxyExternalOIDC feature
		// gate is enabled on the HyperShift operator. The gate check is
		// load-bearing while it is preview-scoped: a CRD variant newer than the
		// operator's registry could otherwise let the field through to the
		// HostedControlPlane.
		if !featuregate.Gate().Enabled(featuregate.AuthenticationComponentProxyExternalOIDC) {
			hcp.Spec.OperatorConfiguration.Authentication = hyperv1.AuthenticationOperatorSpec{}
		} else if !authProxyCASynced {
			// The referenced CA bundle did not reach the fixed destination,
			// because it is missing, unparsable, or the copy failed: withhold
			// the proxy change only, keeping the HostedControlPlane at its
			// previously propagated state while the rest of the spec keeps
			// reconciling. A new proxy must never read a stale CA. The
			// ValidProxyConfiguration condition reports why.
			hcp.Spec.OperatorConfiguration.Authentication = previouslyPropagatedAuth
		}
	} else {
		hcp.Spec.OperatorConfiguration = nil
	}

	hcp.Spec.Monitoring = hcluster.Spec.Monitoring
	// Backward compat: if the deprecated annotation is present and the spec mode is not explicitly set,
	// enable metrics forwarding on the HCP so that downstream consumers (CPO, HCCO) use the spec field.
	// An explicit None mode takes precedence over the annotation.
	if hcp.Spec.Monitoring.MetricsForwarding.Mode == "" {
		if _, hasAnnotation := hcluster.Annotations[hyperv1.EnableMetricsForwarding]; hasAnnotation {
			hcp.Spec.Monitoring.MetricsForwarding.Mode = hyperv1.MetricsForwardingModeForward
		}
	}

	// N-1 compat: older CPOs (4.22) only read the annotation, not the spec field.
	// Mirror the spec mode to the annotation so they can still deploy metrics forwarding.
	switch hcp.Spec.Monitoring.MetricsForwarding.Mode {
	case hyperv1.MetricsForwardingModeForward:
		if hcp.Annotations == nil {
			hcp.Annotations = map[string]string{}
		}
		hcp.Annotations[hyperv1.EnableMetricsForwarding] = "true"
	case hyperv1.MetricsForwardingModeNone:
		delete(hcp.Annotations, hyperv1.EnableMetricsForwarding)
	}

	return nil
}

// reconcileCAPIManager orchestrates all CAPI manager components.
func (r *HostedClusterReconciler) reconcileCAPIManager(cpContext controlplanecomponent.ControlPlaneContext, createOrUpdate upsert.CreateOrUpdateFN, hcluster *hyperv1.HostedCluster, releaseVersion semver.Version) error {
	controlPlaneNamespace := manifests.HostedControlPlaneNamespaceObject(hcluster.Namespace, hcluster.Name)
	err := r.Client.Get(cpContext, client.ObjectKeyFromObject(controlPlaneNamespace), controlPlaneNamespace)
	if err != nil {
		return fmt.Errorf("failed to get control plane namespace: %w", err)
	}

	capiManagerServiceAccount := clusterapi.CAPIManagerServiceAccount(controlPlaneNamespace.Name)

	// Reconcile CAPI manager cluster role
	capiManagerClusterRole := clusterapi.CAPIManagerClusterRole(controlPlaneNamespace.Name)
	_, err = createOrUpdate(cpContext, r.Client, capiManagerClusterRole, func() error {
		return reconcileCAPIManagerClusterRole(capiManagerClusterRole)
	})
	if err != nil {
		return fmt.Errorf("failed to reconcile capi manager cluster role: %w", err)
	}

	// Reconcile CAPI manager cluster role binding
	capiManagerClusterRoleBinding := clusterapi.CAPIManagerClusterRoleBinding(controlPlaneNamespace.Name)
	_, err = createOrUpdate(cpContext, r.Client, capiManagerClusterRoleBinding, func() error {
		return reconcileCAPIManagerClusterRoleBinding(capiManagerClusterRoleBinding, capiManagerClusterRole, capiManagerServiceAccount)
	})
	if err != nil {
		return fmt.Errorf("failed to reconcile capi manager cluster role binding: %w", err)
	}

	imageOverride := hcluster.Annotations[hyperv1.ClusterAPIManagerImage]
	var usesBackwardCompatibleImage bool

	// When machine management is disabled the CAPI manager component reconciles
	// into its cleanup path, which must not be blocked by the pinned image
	// lookup (e.g. when the pull secret is unavailable or the pinned release
	// cannot be resolved).
	_, machineManagementDisabled := cpContext.HCP.Annotations[hyperv1.DisableMachineManagement]
	if imageOverride == "" && !machineManagementDisabled {
		pullSecret, err := hyperutil.GetPullSecretBytes(cpContext, r.Client, hcluster)
		if err != nil {
			return err
		}

		imageOverride, err = backwardcompat.GetBackwardCompatibleCAPIImage(cpContext, pullSecret, r.RegistryProvider.GetReleaseProvider(), releaseVersion, ImageStreamCAPI)
		if err != nil {
			return err
		}
		usesBackwardCompatibleImage = imageOverride != ""
	}

	capiManager := capimanagerv2.NewComponent(imageOverride, usesBackwardCompatibleImage)
	if err := capiManager.Reconcile(cpContext); err != nil {
		return fmt.Errorf("failed to reconcile capi manager component: %w", err)
	}

	return nil
}

// reconcileCAPIProvider orchestrates reconciliation of the CAPI provider
// components for a given platform.
func (r *HostedClusterReconciler) reconcileCAPIProvider(cpContext controlplanecomponent.ControlPlaneContext, hcluster *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane, p platform.Platform,
) error {
	capiProviderDeploymentSpec, err := p.CAPIProviderDeploymentSpec(hcluster, hcp)
	if err != nil {
		return fmt.Errorf("failed to get capi provider deployment spec: %w", err)
	}

	if capiProviderDeploymentSpec == nil {
		// If there's no capiProviderDeploymentSpec implementation return early.
		return nil
	}

	// Fix: Remove existing CAPI provider deployment if it contains outdated labels
	controlPlaneNamespace := manifests.HostedControlPlaneNamespaceObject(hcluster.Namespace, hcluster.Name)
	capiProviderDeployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "capi-provider",
			Namespace: controlPlaneNamespace.Name,
		},
	}
	err = cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(capiProviderDeployment), capiProviderDeployment)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to fetch capi provider deployment: %w", err)
	}
	if err == nil {
		if capiProviderDeployment.Spec.Template.ObjectMeta.Labels[hyperv1.ControlPlaneComponentLabel] != "capi-provider" {
			_, err = k8sutil.DeleteIfNeeded(cpContext, cpContext.Client, capiProviderDeployment)
			// Always return an error so we can retry when the cache is updated
			return fmt.Errorf("provider with outdated labels exists, delete result: %w", err)
		}
	}

	capi := capiproviderv2.NewComponent(capiProviderDeploymentSpec, p.CAPIProviderPolicyRules(), hcluster.Spec.Platform.Type)
	if err := capi.Reconcile(cpContext); err != nil {
		return fmt.Errorf("failed to reconcile capi provider component: %w", err)
	}

	return nil
}

// reconcileControlPlaneOperator orchestrates reconciliation of the control plane
// operator components.
func (r *HostedClusterReconciler) reconcileControlPlaneOperator(cpContext controlplanecomponent.ControlPlaneContext, createOrUpdate upsert.CreateOrUpdateFN, hcluster *hyperv1.HostedCluster, controlPlaneOperatorImage, utilitiesImage string, cpoHasUtilities bool, certRotationScale time.Duration, releaseVersion semver.Version, releaseProvider releaseinfo.ProviderWithOpenShiftImageRegistryOverrides) error {
	controlPlaneNamespace := manifests.HostedControlPlaneNamespaceObject(hcluster.Namespace, hcluster.Name)
	err := r.Client.Get(cpContext, client.ObjectKeyFromObject(controlPlaneNamespace), controlPlaneNamespace)
	if err != nil {
		return fmt.Errorf("failed to get control plane namespace: %w", err)
	}

	defaultIngressDomain, err := r.defaultIngressDomain(cpContext)
	if err != nil {
		return fmt.Errorf("failed to determine default ingress domain: %w", err)
	}

	// TODO: Remove this block after initial merge of this feature. It is not needed for latest CPO version
	if r.ManagementClusterCapabilities.Has(capabilities.CapabilityRoute) && releaseVersion.Major == 4 && releaseVersion.Minor <= 14 {
		controlPlaneOperatorServiceAccount := controlplaneoperator.OperatorServiceAccount(controlPlaneNamespace.Name)

		// Reconcile operator role - for ingress
		controlPlaneOperatorIngressRole := controlplaneoperator.OperatorIngressRole("openshift-ingress", controlPlaneNamespace.Name)
		_, err = createOrUpdate(cpContext, r.Client, controlPlaneOperatorIngressRole, func() error {
			return reconcileControlPlaneOperatorIngressRole(controlPlaneOperatorIngressRole)
		})
		if err != nil {
			return fmt.Errorf("failed to reconcile controlplane operator ingress role: %w", err)
		}

		// Reconcile operator role binding - for ingress
		controlPlaneOperatorIngressRoleBinding := controlplaneoperator.OperatorIngressRoleBinding("openshift-ingress", controlPlaneNamespace.Name)
		_, err = createOrUpdate(cpContext, r.Client, controlPlaneOperatorIngressRoleBinding, func() error {
			return reconcileControlPlaneOperatorIngressRoleBinding(controlPlaneOperatorIngressRoleBinding, controlPlaneOperatorIngressRole, controlPlaneOperatorServiceAccount)
		})
		if err != nil {
			return fmt.Errorf("failed to reconcile controlplane operator ingress rolebinding: %w", err)
		}

		// Reconcile operator role - for ingress operator
		controlPlaneOperatorIngressOperatorRole := controlplaneoperator.OperatorIngressOperatorRole("openshift-ingress-operator", controlPlaneNamespace.Name)
		_, err = createOrUpdate(cpContext, r.Client, controlPlaneOperatorIngressOperatorRole, func() error {
			return reconcilecontrolPlaneOperatorIngressOperatorRole(controlPlaneOperatorIngressOperatorRole)
		})
		if err != nil {
			return fmt.Errorf("failed to reconcile controlplane operator ingress operator role: %w", err)
		}

		// Reconcile operator role binding - for ingress operator
		controlPlaneOperatorIngressOperatorRoleBinding := controlplaneoperator.OperatorIngressOperatorRoleBinding("openshift-ingress-operator", controlPlaneNamespace.Name)
		_, err = createOrUpdate(cpContext, r.Client, controlPlaneOperatorIngressOperatorRoleBinding, func() error {
			return reconcilecontrolPlaneOperatorIngressOperatorRoleBinding(controlPlaneOperatorIngressOperatorRoleBinding, controlPlaneOperatorIngressOperatorRole, controlPlaneOperatorServiceAccount)
		})
		if err != nil {
			return fmt.Errorf("failed to reconcile controlplane operator ingress operator rolebinding: %w", err)
		}
	}

	// Reconcile ControlPlaneOperator deployment and resources.
	cpo := cpov2.NewComponent(&cpov2.ControlPlaneOperatorOptions{
		HostedCluster:               hcluster,
		Image:                       controlPlaneOperatorImage,
		UtilitiesImage:              utilitiesImage,
		HasUtilities:                cpoHasUtilities,
		CertRotationScale:           certRotationScale,
		RegistryOverrideCommandLine: imageregistry.ConvertRegistryOverridesToCommandLineFlag(releaseProvider.GetRegistryOverrides()),
		OpenShiftRegistryOverrides:  imageregistry.ConvertOpenShiftImageRegistryOverridesToCommandLineFlag(releaseProvider.GetOpenShiftImageRegistryOverrides()),
		DefaultIngressDomain:        defaultIngressDomain,
		FeatureSet:                  r.FeatureSet,
	})

	if err := cpo.Reconcile(cpContext); err != nil {
		return fmt.Errorf("failed to reconcile controlplane operator component: %w", err)
	}

	return nil
}

func (r *HostedClusterReconciler) reconcileControlPlanePKIOperatorRBAC(ctx context.Context, createOrUpdate upsert.CreateOrUpdateFN, hcluster *hyperv1.HostedCluster) error {
	// We don't create this ServiceAccount, the CPO does, but we can reference it in RBAC before it's created as the system is eventually consistent
	serviceAccount := cpomanifests.PKIOperatorServiceAccount(pkgmanifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name))

	// Reconcile controlplane PKI operator CSR approver cluster role
	controlPlanePKIOperatorCSRApproverClusterRole := controlplanepkioperatormanifests.CSRApproverClusterRole(hcluster)
	_, err := createOrUpdate(ctx, r.Client, controlPlanePKIOperatorCSRApproverClusterRole, func() error {
		return controlplanepkioperatormanifests.ReconcileCSRApproverClusterRole(controlPlanePKIOperatorCSRApproverClusterRole, hcluster, certificates.CustomerBreakGlassSigner, certificates.SREBreakGlassSigner)
	})
	if err != nil {
		return fmt.Errorf("failed to reconcile controlplane PKI operator CSR approver cluster role: %w", err)
	}

	// Reconcile controlplane PKI operator CSR approver cluster role binding
	controlPlanePKIOperatorCSRApproverClusterRoleBinding := controlplanepkioperatormanifests.ClusterRoleBinding(hcluster, controlPlanePKIOperatorCSRApproverClusterRole)
	_, err = createOrUpdate(ctx, r.Client, controlPlanePKIOperatorCSRApproverClusterRoleBinding, func() error {
		return controlplanepkioperatormanifests.ReconcileClusterRoleBinding(controlPlanePKIOperatorCSRApproverClusterRoleBinding, controlPlanePKIOperatorCSRApproverClusterRole, serviceAccount)
	})
	if err != nil {
		return fmt.Errorf("failed to reconcile controlplane PKI operator CSR approver cluster role binding: %w", err)
	}

	// Reconcile controlplane PKI operator CSR signer cluster role
	controlPlanePKIOperatorCSRSignerClusterRole := controlplanepkioperatormanifests.CSRSignerClusterRole(hcluster)
	_, err = createOrUpdate(ctx, r.Client, controlPlanePKIOperatorCSRSignerClusterRole, func() error {
		return controlplanepkioperatormanifests.ReconcileCSRSignerClusterRole(controlPlanePKIOperatorCSRSignerClusterRole, hcluster, certificates.CustomerBreakGlassSigner, certificates.SREBreakGlassSigner)
	})
	if err != nil {
		return fmt.Errorf("failed to reconcile controlplane PKI operator CSR signer cluster role: %w", err)
	}

	// Reconcile controlplane PKI operator CSR signer cluster role binding
	controlPlanePKIOperatorCSRSignerClusterRoleBinding := controlplanepkioperatormanifests.ClusterRoleBinding(hcluster, controlPlanePKIOperatorCSRSignerClusterRole)
	_, err = createOrUpdate(ctx, r.Client, controlPlanePKIOperatorCSRSignerClusterRoleBinding, func() error {
		return controlplanepkioperatormanifests.ReconcileClusterRoleBinding(controlPlanePKIOperatorCSRSignerClusterRoleBinding, controlPlanePKIOperatorCSRSignerClusterRole, serviceAccount)
	})
	if err != nil {
		return fmt.Errorf("failed to reconcile controlplane PKI operator CSR signer cluster role binding: %w", err)
	}

	return nil
}

func (r *HostedClusterReconciler) reconcileKubevirtCSIClusterRBAC(ctx context.Context, createOrUpdate upsert.CreateOrUpdateFN, hcluster *hyperv1.HostedCluster) error {
	// We don't create this ServiceAccount, it's part of the kubevirt CSI manifests, but we can reference it due to eventual consistency
	hcpns := pkgmanifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name)
	serviceAccount := cpomanifests.KubevirtCSIDriverInfraSA(hcpns)

	kubevirtCSIClusterRole := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("%s-kubevirt-csi-cluster", hcpns),
			Labels: map[string]string{
				controlplanepkioperatormanifests.OwningHostedClusterNamespaceLabel: hcluster.Namespace,
				controlplanepkioperatormanifests.OwningHostedClusterNameLabel:      hcluster.Name,
			},
		},
	}
	_, err := createOrUpdate(ctx, r.Client, kubevirtCSIClusterRole, func() error {
		kubevirtCSIClusterRole.Rules = []rbacv1.PolicyRule{
			{
				APIGroups: []string{""},
				Resources: []string{"persistentvolumes"},
				Verbs:     []string{"get"},
			},
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to reconcile kubevirt CSI cluster role: %w", err)
	}

	kubevirtCSIClusterRoleBinding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: kubevirtCSIClusterRole.Name,
			Labels: map[string]string{
				controlplanepkioperatormanifests.OwningHostedClusterNamespaceLabel: hcluster.Namespace,
				controlplanepkioperatormanifests.OwningHostedClusterNameLabel:      hcluster.Name,
			},
		},
	}
	_, err = createOrUpdate(ctx, r.Client, kubevirtCSIClusterRoleBinding, func() error {
		kubevirtCSIClusterRoleBinding.RoleRef = rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "ClusterRole",
			Name:     kubevirtCSIClusterRole.Name,
		}
		kubevirtCSIClusterRoleBinding.Subjects = []rbacv1.Subject{
			{
				Kind:      "ServiceAccount",
				Name:      serviceAccount.Name,
				Namespace: serviceAccount.Namespace,
			},
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to reconcile kubevirt CSI cluster role binding: %w", err)
	}

	return nil
}

// reconcileOpenShiftTrustedCAs checks for the existence of /etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem, if it exists,
// creates a new ConfigMap to be mounted in the CPO deployment utilizing the file
func (r *HostedClusterReconciler) reconcileOpenShiftTrustedCAs(ctx context.Context, hostedControlPlane *hyperv1.HostedControlPlane) error {
	trustedCABundle := new(bytes.Buffer)
	var trustCABundleFile []byte

	_, err := os.Stat(r.OpenShiftTrustedCAFilePath)
	if err == nil {
		trustCABundleFile, err = os.ReadFile(r.OpenShiftTrustedCAFilePath)
		if err != nil {
			return fmt.Errorf("unable to read trust bundle file: %w", err)
		}
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return err
	}

	if _, err = trustedCABundle.Write(trustCABundleFile); err != nil {
		return fmt.Errorf("unable to write trust bundle to buffer: %w", err)
	}

	// Next, save the contents to a new ConfigMap in the hosted control plane's namespace
	openShiftTrustedCABundleConfigMapForCPO := manifests.OpenShiftTrustedCABundleForNamespace(hostedControlPlane.Namespace)
	openShiftTrustedCABundleConfigMapForCPO.Data["ca-bundle.crt"] = trustedCABundle.String()
	if _, err = controllerutil.CreateOrUpdate(ctx, r.Client, openShiftTrustedCABundleConfigMapForCPO, NoopReconcile); err != nil {
		return fmt.Errorf("failed to create openshift-config-managed-trusted-ca-bundle for CPO deployment %T: %w", trustedCABundle.String(), err)
	}

	return nil
}

func servicePublishingStrategyByType(hcp *hyperv1.HostedCluster, svcType hyperv1.ServiceType) *hyperv1.ServicePublishingStrategy {
	for _, mapping := range hcp.Spec.Services {
		if mapping.Service == svcType {
			return &mapping.ServicePublishingStrategy
		}
	}
	return nil
}

// hcUsesLBIPFields returns true if the APIServer service in the HC spec has
// serviceAnnotations or loadBalancerClass set. Used for version-skew detection:
// if the HC uses these fields but the CPO image does not support them, the
// fields are silently ignored. Only the APIServer service is wired through to
// the KAS Services, so the other service types are unaffected by the skew.
func hcUsesLBIPFields(hc *hyperv1.HostedCluster) bool {
	for _, mapping := range hc.Spec.Services {
		if mapping.Service != hyperv1.APIServer || mapping.ServicePublishingStrategy.LoadBalancer == nil {
			continue
		}
		if len(mapping.ServicePublishingStrategy.LoadBalancer.ServiceAnnotations) > 0 ||
			mapping.ServicePublishingStrategy.LoadBalancer.LoadBalancerClass != "" {
			return true
		}
	}
	return false
}

// deterministicLBIPSupportedCondition reports whether the control plane operator
// image honors the deterministic LB fields configured on the HostedCluster. It is
// True when the image advertises support or when the HC does not use the fields.
func deterministicLBIPSupportedCondition(hc *hyperv1.HostedCluster, controlPlaneOperatorImageLabels map[string]string) metav1.Condition {
	condition := metav1.Condition{
		Type:               string(hyperv1.DeterministicLBIPSupported),
		ObservedGeneration: hc.Generation,
		Status:             metav1.ConditionTrue,
		Reason:             hyperv1.AsExpectedReason,
		Message:            "The control plane operator supports deterministic load balancer IP configuration",
	}

	_, supportsDeterministicLB := controlPlaneOperatorImageLabels[controlPlaneOperatorSupportsDeterministicLBLabel]
	if supportsDeterministicLB || !hcUsesLBIPFields(hc) {
		return condition
	}

	condition.Status = metav1.ConditionFalse
	condition.Reason = hyperv1.UnsupportedControlPlaneOperatorReason
	condition.Message = "HostedCluster specifies serviceAnnotations or loadBalancerClass but the control plane operator image does not support deterministic LB IP management; upgrade the control plane release image"
	return condition
}

// reconcileCLISecrets makes sure the secrets that were created by the cli, and are safe to be deleted with the
// hosted cluster, has an owner reference of the hosted cluster.
func (r *HostedClusterReconciler) reconcileCLISecrets(ctx context.Context, createOrUpdate upsert.CreateOrUpdateFN, hcluster *hyperv1.HostedCluster) error {
	log := ctrl.LoggerFrom(ctx)
	secrets := &corev1.SecretList{}
	err := r.List(ctx, secrets, client.InNamespace(hcluster.Namespace), client.MatchingLabels{
		util.DeleteWithClusterLabelName: "true",
		util.AutoInfraLabelName:         hcluster.Spec.InfraID,
	})
	if err != nil {
		return fmt.Errorf("failed to retrieve cli created secrets: %w", err)
	}

	ownerRef := config.OwnerRefFrom(hcluster)
	for _, secret := range secrets.Items {
		res, err := createOrUpdate(ctx, r.Client, &secret, func() error {
			ownerRef.ApplyTo(&secret)
			return nil
		})
		if err != nil {
			return fmt.Errorf("failed to set '%s' secret's owner reference: %w", secret.Name, err)
		}
		if res == controllerutil.OperationResultUpdated {
			log.Info("added owner reference of the Hosted cluster, to the secret", "secret", secret.Name)
		}
	}

	return nil
}

func reconcileControlPlaneOperatorIngressRole(role *rbacv1.Role) error {
	role.Rules = []rbacv1.PolicyRule{
		{
			APIGroups: []string{""},
			Resources: []string{"services"},
			Verbs:     []string{"get", "list", "watch"},
		},
	}
	return nil
}

func reconcileControlPlaneOperatorIngressRoleBinding(binding *rbacv1.RoleBinding, role *rbacv1.Role, sa *corev1.ServiceAccount) error {
	binding.RoleRef = rbacv1.RoleRef{
		APIGroup: "rbac.authorization.k8s.io",
		Kind:     "Role",
		Name:     role.Name,
	}

	binding.Subjects = []rbacv1.Subject{
		{
			Kind:      "ServiceAccount",
			Name:      sa.Name,
			Namespace: sa.Namespace,
		},
	}

	return nil
}

func reconcilecontrolPlaneOperatorIngressOperatorRole(role *rbacv1.Role) error {
	role.Rules = []rbacv1.PolicyRule{
		{
			APIGroups: []string{"operator.openshift.io"},
			Resources: []string{"ingresscontrollers"},
			Verbs:     []string{"*"},
		},
	}
	return nil
}

func reconcilecontrolPlaneOperatorIngressOperatorRoleBinding(binding *rbacv1.RoleBinding, role *rbacv1.Role, sa *corev1.ServiceAccount) error {
	binding.RoleRef = rbacv1.RoleRef{
		APIGroup: "rbac.authorization.k8s.io",
		Kind:     "Role",
		Name:     role.Name,
	}

	binding.Subjects = []rbacv1.Subject{
		{
			Kind:      "ServiceAccount",
			Name:      sa.Name,
			Namespace: sa.Namespace,
		},
	}

	return nil
}

func reconcileCAPICluster(cluster *capiv1.Cluster, hcluster *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane, infraCR client.Object) error {
	// We only create this resource once and then let CAPI own it
	if !cluster.CreationTimestamp.IsZero() {
		// make sure cluster is not paused.
		cluster.Spec.Paused = ptr.To(false)
		return nil
	}
	infraCRGVK, err := apiutil.GVKForObject(infraCR, api.Scheme)
	if err != nil {
		return fmt.Errorf("failed to get gvk for %T: %w", infraCR, err)
	}

	cluster.Annotations = map[string]string{
		k8sutil.HostedClusterAnnotation: client.ObjectKeyFromObject(hcluster).String(),
	}
	cluster.Spec = capiv1.ClusterSpec{
		ControlPlaneEndpoint: capiv1.APIEndpoint{},
		ControlPlaneRef: capiv1.ContractVersionedObjectReference{
			APIGroup: "hypershift.openshift.io",
			Kind:     "HostedControlPlane",
			Name:     hcp.Name,
		},
		InfrastructureRef: capiv1.ContractVersionedObjectReference{
			APIGroup: infraCRGVK.Group,
			Kind:     infraCRGVK.Kind,
			Name:     infraCR.GetName(),
		},
	}

	return nil
}

func pauseCAPICluster(ctx context.Context, c client.Client, hc *hyperv1.HostedCluster, paused bool) error {
	if hc == nil {
		return nil
	}

	controlPlaneNamespace := pkgmanifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name)
	capiCluster := controlplaneoperator.CAPICluster(controlPlaneNamespace, hc.Spec.InfraID)
	err := c.Get(ctx, client.ObjectKeyFromObject(capiCluster), capiCluster)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get CAPI Cluster: %w", err)
		}
		return nil
	}

	if ptr.Deref(capiCluster.Spec.Paused, false) != paused {
		capiCluster.Spec.Paused = ptr.To(paused)
		if err := c.Update(ctx, capiCluster); err != nil {
			return fmt.Errorf("failed to update CAPI Cluster: %w", err)
		}
	}
	return nil
}

func reconcileCAPIManagerClusterRole(role *rbacv1.ClusterRole) error {
	role.Rules = []rbacv1.PolicyRule{
		{
			APIGroups: []string{"apiextensions.k8s.io"},
			Resources: []string{"customresourcedefinitions"},
			Verbs:     []string{"get", "list", "watch"},
		},
	}
	return nil
}

func reconcileCAPIManagerClusterRoleBinding(binding *rbacv1.ClusterRoleBinding, role *rbacv1.ClusterRole, sa *corev1.ServiceAccount) error {
	binding.RoleRef = rbacv1.RoleRef{
		APIGroup: "rbac.authorization.k8s.io",
		Kind:     "ClusterRole",
		Name:     role.Name,
	}

	binding.Subjects = []rbacv1.Subject{
		{
			Kind:      "ServiceAccount",
			Name:      sa.Name,
			Namespace: sa.Namespace,
		},

		// capi-provider shares this role because it only grants read-only access to CRDs (get, list, watch).
		// See reconcileCAPIManagerClusterRole above for the role definition.
		// If the CAPI manager role scope diverges beyond CRDs, capi-provider will need its own ClusterRole and ClusterRoleBinding.
		{
			Kind:      "ServiceAccount",
			Name:      "capi-provider",
			Namespace: sa.Namespace,
		},
	}
	return nil
}

func invertConditionStatus(s metav1.ConditionStatus) metav1.ConditionStatus {
	switch s {
	case metav1.ConditionTrue:
		return metav1.ConditionFalse
	case metav1.ConditionFalse:
		return metav1.ConditionTrue
	default:
		return metav1.ConditionUnknown
	}
}

// computeClusterVersionStatus determines the ClusterVersionStatus of the
// given HostedCluster and returns it.
func computeClusterVersionStatus(clock clock.WithTickerAndDelayedExecution, hcluster *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane) *hyperv1.ClusterVersionStatus {
	if hcp != nil && hcp.Status.VersionStatus != nil {
		return hcp.Status.VersionStatus
	}

	// The following code is legacy support to preserve
	// compatibility with older HostedControlPlane controllers, which
	// may not be populating hcp.Status.VersionStatus.
	//
	// It is also used before the HostedControlPlane is created to bootstrap
	// the ClusterVersionStatus.

	releaseImage := imageregistry.HCControlPlaneReleaseImage(hcluster)

	// If there's no history, rebuild it from scratch.
	if hcluster.Status.Version == nil || len(hcluster.Status.Version.History) == 0 {
		return &hyperv1.ClusterVersionStatus{
			Desired: configv1.Release{
				Image: releaseImage,
			},
			ObservedGeneration: hcluster.Generation,
			History: []configv1.UpdateHistory{
				{
					State:       configv1.PartialUpdate,
					Image:       releaseImage,
					StartedTime: metav1.NewTime(clock.Now()),
				},
			},
		}
	}

	// Assume the previous status is still current.
	version := hcluster.Status.Version.DeepCopy()

	// If a new rollout is needed, update the desired version and prepend a new
	// partial history entry to unblock rollouts.
	if releaseImage != hcluster.Status.Version.Desired.Image {
		version.Desired.Image = releaseImage
		version.ObservedGeneration = hcluster.Generation
		// TODO: leaky
		version.History = append([]configv1.UpdateHistory{
			{
				State:       configv1.PartialUpdate,
				Image:       releaseImage,
				StartedTime: metav1.NewTime(clock.Now()),
			},
		}, version.History...)
	}

	// If the hosted control plane doesn't exist, there's no way to assess the
	// rollout so return early.
	if hcp == nil {
		return version
	}

	// If a rollout is in progress, we need to wait before updating.
	// TODO: This is a potentially weak check. Conditions checks don't seem
	// quite right because the intent here is to identify a terminal rollout
	// state. For now it assumes when status.releaseImage matches, that rollout
	// is definitely done.
	//lint:ignore SA1019 consume the deprecated property until we can drop compatibility with HostedControlPlane controllers that do not populate hcp.Status.VersionStatus.
	hcpRolloutComplete := (imageregistry.HCPControlPlaneReleaseImage(hcp) == hcp.Status.ReleaseImage) && (version.Desired.Image == hcp.Status.ReleaseImage)
	if !hcpRolloutComplete {
		return version
	}

	// The rollout is complete, so update the current history entry
	version.History[0].State = configv1.CompletedUpdate
	//lint:ignore SA1019 consume the deprecated property until we can drop compatibility with HostedControlPlane controllers that do not populate hcp.Status.VersionStatus.
	version.History[0].Version = hcp.Status.Version
	//lint:ignore SA1019 consume the deprecated property until we can drop compatibility with HostedControlPlane controllers that do not populate hcp.Status.VersionStatus.
	if hcp.Status.LastReleaseImageTransitionTime != nil {
		//lint:ignore SA1019 consume the deprecated property until we can drop compatibility with HostedControlPlane controllers that do not populate hcp.Status.VersionStatus.
		version.History[0].CompletionTime = hcp.Status.LastReleaseImageTransitionTime.DeepCopy()
	}

	return version
}

// computeHostedClusterAvailability determines the Available condition for the
// given HostedCluster and returns it.
func computeHostedClusterAvailability(hcluster *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane) metav1.Condition {
	// Determine whether the hosted control plane is available.
	hcpAvailableStatus := metav1.ConditionFalse
	hcpAvailableMessage := "Waiting for hosted control plane to be healthy"
	hcpAvailableReason := hyperv1.WaitingForAvailableReason
	var hcpAvailableCondition *metav1.Condition
	if hcp != nil {
		hcpAvailableCondition = meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.HostedControlPlaneAvailable))
	}
	if hcpAvailableCondition != nil {
		hcpAvailableStatus = hcpAvailableCondition.Status
		hcpAvailableMessage = hcpAvailableCondition.Message
		hcpAvailableReason = hcpAvailableCondition.Reason
		if hcpAvailableStatus == metav1.ConditionTrue {
			hcpAvailableReason = hyperv1.AsExpectedReason
			hcpAvailableMessage = "The hosted control plane is available"
		}
	} else {
		// This catches and bubbles up validation errors that prevent the HCP from being created.
		hcProgressingCondition := meta.FindStatusCondition(hcluster.Status.Conditions, string(hyperv1.HostedClusterProgressing))
		if hcProgressingCondition != nil && hcProgressingCondition.Reason == hyperv1.BlockedReason {
			hcpAvailableMessage = hcProgressingCondition.Message
		}
	}

	return metav1.Condition{
		Type:               string(hyperv1.HostedClusterAvailable),
		Status:             hcpAvailableStatus,
		ObservedGeneration: hcluster.Generation,
		Reason:             hcpAvailableReason,
		Message:            hcpAvailableMessage,
	}
}

// computeUnmanagedEtcdAvailability calculates the current status of unmanaged etcd.
func computeUnmanagedEtcdAvailability(hcluster *hyperv1.HostedCluster, unmanagedEtcdTLSClientSecret *corev1.Secret) metav1.Condition {
	if unmanagedEtcdTLSClientSecret == nil {
		return metav1.Condition{
			Type:    string(hyperv1.UnmanagedEtcdAvailable),
			Status:  metav1.ConditionFalse,
			Reason:  hyperv1.UnmanagedEtcdMisconfiguredReason,
			Message: fmt.Sprintf("missing TLS client secret %s", hcluster.Spec.Etcd.Unmanaged.TLS.ClientSecret.Name),
		}
	}
	if hcluster.Spec.Etcd.Unmanaged == nil || len(hcluster.Spec.Etcd.Unmanaged.TLS.ClientSecret.Name) == 0 || len(hcluster.Spec.Etcd.Unmanaged.Endpoint) == 0 {
		return metav1.Condition{
			Type:    string(hyperv1.UnmanagedEtcdAvailable),
			Status:  metav1.ConditionFalse,
			Reason:  hyperv1.UnmanagedEtcdMisconfiguredReason,
			Message: "etcd metadata not specified for unmanaged deployment",
		}
	}
	if _, ok := unmanagedEtcdTLSClientSecret.Data["etcd-client.crt"]; !ok {
		return metav1.Condition{
			Type:    string(hyperv1.UnmanagedEtcdAvailable),
			Status:  metav1.ConditionFalse,
			Reason:  hyperv1.UnmanagedEtcdMisconfiguredReason,
			Message: fmt.Sprintf("etcd secret %s does not have client cert", hcluster.Spec.Etcd.Unmanaged.TLS.ClientSecret.Name),
		}
	}
	if _, ok := unmanagedEtcdTLSClientSecret.Data["etcd-client.key"]; !ok {
		return metav1.Condition{
			Type:    string(hyperv1.UnmanagedEtcdAvailable),
			Status:  metav1.ConditionFalse,
			Reason:  hyperv1.UnmanagedEtcdMisconfiguredReason,
			Message: fmt.Sprintf("etcd secret %s does not have client key", hcluster.Spec.Etcd.Unmanaged.TLS.ClientSecret.Name),
		}
	}
	if _, ok := unmanagedEtcdTLSClientSecret.Data["etcd-client-ca.crt"]; !ok {
		return metav1.Condition{
			Type:    string(hyperv1.UnmanagedEtcdAvailable),
			Status:  metav1.ConditionFalse,
			Reason:  hyperv1.UnmanagedEtcdMisconfiguredReason,
			Message: fmt.Sprintf("etcd secret %s does not have client ca", hcluster.Spec.Etcd.Unmanaged.TLS.ClientSecret.Name),
		}
	}
	return metav1.Condition{
		Type:   string(hyperv1.UnmanagedEtcdAvailable),
		Status: metav1.ConditionTrue,
		Reason: hyperv1.UnmanagedEtcdAsExpected,
	}
}

func computeAWSDefaultSGDeletedCondition(hcluster *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane) (*metav1.Condition, bool) {
	if hcluster.Spec.Platform.Type != hyperv1.AWSPlatform || hcp == nil || hcp.DeletionTimestamp.IsZero() {
		return nil, false
	}

	freshCondition := &metav1.Condition{
		Type:               string(hyperv1.AWSDefaultSecurityGroupDeleted),
		Status:             metav1.ConditionUnknown,
		Reason:             hyperv1.StatusUnknownReason,
		ObservedGeneration: hcluster.Generation,
	}

	if sgCondition := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.AWSDefaultSecurityGroupDeleted)); sgCondition != nil {
		freshCondition = sgCondition
	}

	oldCondition := meta.FindStatusCondition(hcluster.Status.Conditions, string(hyperv1.AWSDefaultSecurityGroupDeleted))
	if oldCondition != nil && oldCondition.Message == freshCondition.Message {
		return nil, false
	}

	freshCondition.ObservedGeneration = hcluster.Generation
	return freshCondition, true
}

func computeAWSEndpointServiceCondition(awsEndpointServiceList hyperv1.AWSEndpointServiceList, conditionType hyperv1.ConditionType) metav1.Condition {
	var messages []string
	var conditions []metav1.Condition

	for _, awsEndpoint := range awsEndpointServiceList.Items {
		condition := meta.FindStatusCondition(awsEndpoint.Status.Conditions, string(conditionType))
		if condition != nil {
			conditions = append(conditions, *condition)

			if condition.Status == metav1.ConditionFalse {
				messages = append(messages, condition.Message)
			}
		}
	}

	if len(conditions) == 0 {
		return metav1.Condition{
			Type:    string(conditionType),
			Status:  metav1.ConditionUnknown,
			Reason:  hyperv1.StatusUnknownReason,
			Message: "AWSEndpointService conditions not found",
		}
	}

	if len(messages) > 0 {
		return metav1.Condition{
			Type:    string(conditionType),
			Status:  metav1.ConditionFalse,
			Reason:  hyperv1.AWSErrorReason,
			Message: strings.Join(messages, "; "),
		}
	}

	return metav1.Condition{
		Type:    string(conditionType),
		Status:  metav1.ConditionTrue,
		Reason:  hyperv1.AWSSuccessReason,
		Message: hyperv1.AllIsWellMessage,
	}
}

func listNodePools(ctx context.Context, c client.Client, clusterNamespace, clusterName string) ([]hyperv1.NodePool, error) {
	nodePoolList := &hyperv1.NodePoolList{}
	if err := c.List(ctx, nodePoolList); err != nil {
		return nil, fmt.Errorf("failed getting nodePool list: %w", err)
	}
	// TODO: do a label association or something
	filtered := []hyperv1.NodePool{}
	for i, nodePool := range nodePoolList.Items {
		if nodePool.Namespace == clusterNamespace && nodePool.Spec.ClusterName == clusterName {
			filtered = append(filtered, nodePoolList.Items[i])
		}
	}
	return filtered, nil
}

func (r *HostedClusterReconciler) deleteNodePools(ctx context.Context, c client.Client, namespace, name string) error {
	nodePools, err := listNodePools(ctx, c, namespace, name)
	if err != nil {
		return fmt.Errorf("failed to get NodePools by cluster name for cluster %q: %w", name, err)
	}
	for key, nodePool := range nodePools {
		if nodePool.DeletionTimestamp != nil {
			continue
		}
		if err := c.Delete(ctx, &nodePools[key]); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete NodePool %q for cluster %q: %w", nodePool.GetName(), name, err)
		}
	}
	return nil
}

// deleteAWSEndpointServices deletes the AWSEndpointServices in the control plane namespace and
// returns true while any still exist.
//
// The control-plane-operator deletes AWSEndpointServices and waits for its VPC endpoint cleanup
// while the HostedControlPlane is being deleted (HostedControlPlaneReconciler.deleteAWSEndpointServices),
// because that cleanup needs KAS-minted credentials. By the time this runs the HostedControlPlane is
// gone, so the control-plane-operator can no longer clean up. A control-plane-operator finalizer
// still present here means the control-plane-operator gave up (timeout or invalid credentials) or is
// an older version without that step; it is removed so deletion can proceed.
//
// The hypershift-operator finalizer (VPC endpoint service cleanup) does not depend on the
// HostedControlPlane and is always awaited.
func deleteAWSEndpointServices(ctx context.Context, c client.Client, hc *hyperv1.HostedCluster, namespace string) (bool, error) {
	log := ctrl.LoggerFrom(ctx)
	var awsEndpointServiceList hyperv1.AWSEndpointServiceList
	if err := c.List(ctx, &awsEndpointServiceList, &client.ListOptions{Namespace: namespace}); err != nil && !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("error listing awsendpointservices in namespace %s: %w", namespace, err)
	}
	for _, ep := range awsEndpointServiceList.Items {
		if ep.DeletionTimestamp != nil {
			// ValidAWSIdentityProvider is copied from the HostedControlPlane, which no longer exists at
			// this point, so the status is normally Unknown and the finalizer is removed immediately.
			// The grace period only applies if credentials are still reported as valid.
			if platformaws.GetCredentialStatus(hc) == platformaws.CredentialStatusValid && time.Since(ep.DeletionTimestamp.Time) < awsEndpointDeletionGracePeriod {
				continue
			}

			// We remove the CPO finalizer if there's no valid credentials so deletion can proceed.
			cpoFinalizer := "hypershift.openshift.io/control-plane-operator-finalizer"
			if controllerutil.ContainsFinalizer(&ep, cpoFinalizer) {
				controllerutil.RemoveFinalizer(&ep, cpoFinalizer)
				if err := c.Update(ctx, &ep); err != nil {
					return false, fmt.Errorf("failed to remove finalizer from awsendpointservice: %w", err)
				}
				log.Info("Removed CPO finalizer for awsendpointservice because the HC has no valid aws credentials", "name", ep.Name, "endpoint-id", ep.Status.EndpointID)
			}
			continue
		}

		if err := c.Delete(ctx, &ep); err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("error deleting awsendpointservices %s in namespace %s: %w", ep.Name, namespace, err)
		}
	}

	if len(awsEndpointServiceList.Items) != 0 {
		// The CPO puts a finalizer on AWSEndpointService resources and should
		// not be terminated until the resources are removed from the API server
		return true, nil
	}

	return false, nil
}

// deleteGCPPrivateServiceConnect loops over GCPPrivateServiceConnectList items and sends a delete request for each.
// It returns true if len(gcpPrivateServiceConnectList.Items) != 0.
func deleteGCPPrivateServiceConnect(ctx context.Context, c client.Client, _ *hyperv1.HostedCluster, namespace string) (bool, error) {
	log := ctrl.LoggerFrom(ctx)
	var gcpPrivateServiceConnectList hyperv1.GCPPrivateServiceConnectList
	if err := c.List(ctx, &gcpPrivateServiceConnectList, &client.ListOptions{Namespace: namespace}); err != nil && !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("error listing gcpprivateserviceconnects in namespace %s: %w", namespace, err)
	}
	for _, psc := range gcpPrivateServiceConnectList.Items {
		if psc.DeletionTimestamp != nil {
			continue
		}

		if err := c.Delete(ctx, &psc); err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("error deleting gcpprivateserviceconnect %s in namespace %s: %w", psc.Name, namespace, err)
		}
	}

	if len(gcpPrivateServiceConnectList.Items) != 0 {
		// GCP PSC CRs may have finalizers and should not be terminated until the resources are removed
		log.Info("Waiting for gcpprivateserviceconnect deletion", "controlPlaneNamespace", namespace)
		return true, nil
	}

	return false, nil
}

// deleteOpenStackOrcImages deletes all ORC Image CRs in the control plane namespace and waits for
// them to be fully removed. ORC Images have a finalizer that is only removed after the controller
// has deleted the corresponding Glance image. This must complete before the namespace is deleted,
// because namespace deletion terminates the CAPO/ORC pod, leaving the finalizer permanently stuck.
func deleteOpenStackOrcImages(ctx context.Context, c client.Client, namespace string) (bool, error) {
	imageList := &orcv1alpha1.ImageList{}
	if err := c.List(ctx, imageList, &client.ListOptions{Namespace: namespace}); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return false, nil
		}
		return false, fmt.Errorf("error listing ORC Images in namespace %s: %w", namespace, err)
	}
	for i := range imageList.Items {
		img := &imageList.Items[i]
		if img.DeletionTimestamp != nil {
			continue
		}
		if err := c.Delete(ctx, img); err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("error deleting ORC Image %s in namespace %s: %w", img.Name, namespace, err)
		}
	}
	return len(imageList.Items) != 0, nil
}

// removeOpenStackOrcSecretFinalizers strips the ORC image finalizer from any Secrets in the control plane
// namespace. ORC places a finalizer (openstack.k-orc.cloud/image) on the cloud-credentials Secret referenced
// by Image CRs to prevent the Secret from being deleted while the Image still needs it. Once all ORC Image CRs
// are gone, the finalizer serves no purpose but will block namespace deletion if it hasn't been removed — the
// ORC controller that would normally remove it is killed when the HCP is torn down.
func removeOpenStackOrcSecretFinalizers(ctx context.Context, c client.Client, namespace string) error {
	const orcImageFinalizer = "openstack.k-orc.cloud/image"

	secretList := &corev1.SecretList{}
	if err := c.List(ctx, secretList, &client.ListOptions{Namespace: namespace}); err != nil {
		return fmt.Errorf("error listing Secrets in namespace %s: %w", namespace, err)
	}
	for i := range secretList.Items {
		secret := &secretList.Items[i]
		if !controllerutil.ContainsFinalizer(secret, orcImageFinalizer) {
			continue
		}
		controllerutil.RemoveFinalizer(secret, orcImageFinalizer)
		if err := c.Update(ctx, secret); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("error removing ORC finalizer from Secret %s in namespace %s: %w", secret.Name, namespace, err)
		}
	}
	return nil
}

// deleteOpenStackCAPOServers deletes all CAPO OpenStackServer CRs in the control plane namespace and waits for
// them to be fully removed. OpenStackServer objects have a finalizer managed by the CAPO controller, which runs
// in the control plane namespace. This must complete before the namespace is deleted, because namespace deletion
// terminates the CAPO pod, leaving the finalizer permanently stuck.
func deleteOpenStackCAPOServers(ctx context.Context, c client.Client, namespace string) (bool, error) {
	serverList := &capov1alpha1.OpenStackServerList{}
	if err := c.List(ctx, serverList, &client.ListOptions{Namespace: namespace}); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return false, nil
		}
		return false, fmt.Errorf("error listing OpenStackServers in namespace %s: %w", namespace, err)
	}
	for i := range serverList.Items {
		srv := &serverList.Items[i]
		if srv.DeletionTimestamp != nil {
			continue
		}
		if err := c.Delete(ctx, srv); err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("error deleting OpenStackServer %s in namespace %s: %w", srv.Name, namespace, err)
		}
	}
	return len(serverList.Items) != 0, nil
}

func deleteControlPlaneOperatorRBAC(ctx context.Context, c client.Client, rbacNamespace string, controlPlaneNamespace string) error {
	if _, err := k8sutil.DeleteIfNeeded(ctx, c, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "control-plane-operator-" + controlPlaneNamespace, Namespace: rbacNamespace}}); err != nil {
		return err
	}
	if _, err := k8sutil.DeleteIfNeeded(ctx, c, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "control-plane-operator-" + controlPlaneNamespace, Namespace: rbacNamespace}}); err != nil {
		return err
	}
	return nil
}

//nolint:gocyclo
func (r *HostedClusterReconciler) delete(ctx context.Context, hc *hyperv1.HostedCluster) (bool, error) {
	controlPlaneNamespace := pkgmanifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name)
	log := ctrl.LoggerFrom(ctx)

	// Unpause CAPI cluster to allow deletion to proceed
	if err := pauseCAPICluster(ctx, r.Client, hc, false); err != nil {
		return false, err
	}

	if err := r.resolveKarpenterFinalizer(ctx, hc); err != nil {
		return false, fmt.Errorf("failed to resolve karpenter finalizer: %w", err)
	}

	// ensure that the cleanup annotation has been propagated to the hcp if it is set
	if hc.Annotations[hyperv1.CleanupCloudResourcesAnnotation] == "true" {
		hcp := controlplaneoperator.HostedControlPlane(controlPlaneNamespace, hc.Name)
		err := r.Get(ctx, client.ObjectKeyFromObject(hcp), hcp)
		if err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("cannot get hosted control plane: %w", err)
		}
		if err == nil && hcp.Annotations[hyperv1.CleanupCloudResourcesAnnotation] != "true" {
			original := hcp.DeepCopy()
			if hcp.Annotations == nil {
				hcp.Annotations = map[string]string{}
			}
			hcp.Annotations[hyperv1.CleanupCloudResourcesAnnotation] = "true"
			if err := r.Patch(ctx, hcp, client.MergeFromWithOptions(original)); err != nil {
				return false, fmt.Errorf("cannot patch hosted control plane with cleanup annotation: %w", err)
			}
		}
	}

	err := r.deleteNodePools(ctx, r.Client, hc.Namespace, hc.Name)
	if err != nil {
		return false, err
	}

	p, err := platform.GetPlatform(ctx, hc, nil, "", nil)
	if err != nil {
		return false, err
	}
	if hc != nil && len(hc.Spec.InfraID) > 0 {
		exists, err := k8sutil.DeleteIfNeeded(ctx, r.Client, &capiv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      hc.Spec.InfraID,
				Namespace: controlPlaneNamespace,
			},
		})
		if err != nil {
			return false, err
		}

		if od, ok := p.(platform.OrphanDeleter); ok {
			if err = od.DeleteOrphanedMachines(ctx, r.Client, hc, controlPlaneNamespace); err != nil {
				return false, err
			}
		}

		if exists {
			log.Info("Waiting for cluster deletion", "clusterName", hc.Spec.InfraID, "controlPlaneNamespace", controlPlaneNamespace)
			return false, nil
		} else {
			// once infra is deleted remove finalizers.
			if err := r.reconcileCAPIFinalizers(ctx, hc, true); err != nil {
				return false, fmt.Errorf("failed to remove finalizer from managed deployments: %w", err)
			}
		}
	}

	if r.MonitoringDashboards {
		// Delete the monitoring dashboard cm
		monitoringDashboard := manifests.MonitoringDashboard(hc.Namespace, hc.Name)
		if err := r.Get(ctx, client.ObjectKeyFromObject(monitoringDashboard), monitoringDashboard); err != nil {
			if !apierrors.IsNotFound(err) {
				return false, fmt.Errorf("failed to get monitoring dashboard: %w", err)
			}
		} else {
			if err := r.Delete(ctx, monitoringDashboard); err != nil {
				if !apierrors.IsNotFound(err) {
					return false, fmt.Errorf("failed to delete monitoring dashboard: %w", err)
				}
			}
		}
	}

	// Cleanup Platform specifics.

	if err = p.DeleteCredentials(ctx, r.Client, hc,
		controlPlaneNamespace); err != nil {
		return false, err
	}

	if hc.Spec.Platform.Type == hyperv1.AWSPlatform {
		exists, err := deleteAWSEndpointServices(ctx, r.Client, hc, controlPlaneNamespace)
		if err != nil {
			return false, err
		}
		if exists {
			log.Info("Waiting for awsendpointservice deletion", "controlPlaneNamespace", controlPlaneNamespace)
			return false, nil
		}
	}

	if hc.Spec.Platform.Type == hyperv1.GCPPlatform {
		exists, err := deleteGCPPrivateServiceConnect(ctx, r.Client, hc, controlPlaneNamespace)
		if err != nil {
			return false, err
		}
		if exists {
			log.Info("Waiting for gcpprivateserviceconnect deletion", "controlPlaneNamespace", controlPlaneNamespace)
			return false, nil
		}
	}

	if hc.Spec.Platform.Type == hyperv1.OpenStackPlatform {
		exists, err := deleteOpenStackOrcImages(ctx, r.Client, controlPlaneNamespace)
		if err != nil {
			return false, err
		}
		if exists {
			log.Info("Waiting for ORC Image deletion", "controlPlaneNamespace", controlPlaneNamespace)
			return false, nil
		}

		if err := removeOpenStackOrcSecretFinalizers(ctx, r.Client, controlPlaneNamespace); err != nil {
			return false, err
		}

		exists, err = deleteOpenStackCAPOServers(ctx, r.Client, controlPlaneNamespace)
		if err != nil {
			return false, err
		}
		if exists {
			log.Info("Waiting for OpenStackServer deletion", "controlPlaneNamespace", controlPlaneNamespace)
			return false, nil
		}
	}

	if r.ManagementClusterCapabilities.Has(capabilities.CapabilityRoute) {
		err = deleteControlPlaneOperatorRBAC(ctx, r.Client, "openshift-ingress", controlPlaneNamespace)
		if err != nil {
			return false, fmt.Errorf("failed to clean up control plane operator ingress RBAC: %w", err)
		}

		err = deleteControlPlaneOperatorRBAC(ctx, r.Client, "openshift-ingress-operator", controlPlaneNamespace)
		if err != nil {
			return false, fmt.Errorf("failed to clean up control plane operator ingress operator RBAC: %w", err)
		}
	}

	_, err = k8sutil.DeleteIfNeeded(ctx, r.Client, clusterapi.CAPIManagerClusterRoleBinding(controlPlaneNamespace))
	if err != nil {
		return false, err
	}

	// There are scenarios where CAPI might not be operational e.g None Platform.
	// We want to ensure the HCP resource is deleted before deleting the Namespace.
	// Otherwise the CPO will be deleted leaving the HCP in a perpetual terminating state preventing further progress.
	// NOTE: The advancing case is when Get() or Delete() returns an error that the HCP is not found
	exists, err := k8sutil.DeleteIfNeeded(ctx, r.Client, controlplaneoperator.HostedControlPlane(controlPlaneNamespace, hc.Name))
	if err != nil {
		return false, err
	}
	if exists {
		log.Info("Waiting for hostedcontrolplane deletion", "controlPlaneNamespace", controlPlaneNamespace)
		return false, nil
	}

	if err := r.cleanupOIDCBucketData(ctx, log, hc); err != nil {
		return false, fmt.Errorf("failed to clean up OIDC bucket data: %w", err)
	}

	if err := r.cleanupGCPOIDCBucketData(ctx, log, hc); err != nil {
		return false, fmt.Errorf("failed to clean up GCP OIDC bucket data: %w", err)
	}

	r.KubevirtInfraClients.Delete(hc.Spec.InfraID)

	if skipNSDeletion := hc.Annotations[hyperv1.SkipControlPlaneNamespaceDeletionAnnotation]; skipNSDeletion == "true" {
		return true, nil
	}

	// Block until the namespace is deleted, so that if a hostedcluster is deleted and then re-created with the same name
	// we don't error initially because we can not create new content in a namespace that is being deleted.
	exists, err = k8sutil.DeleteIfNeeded(ctx, r.Client, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: controlPlaneNamespace},
	})
	if err != nil {
		return false, err
	}
	if exists {
		log.Info("Waiting for namespace deletion", "controlPlaneNamespace", controlPlaneNamespace)
		return false, nil
	}

	return true, nil
}

// hostedClusterIngressDefaultCertSecretIndex indexes HostedClusters by the name of
// the Secret referenced via spec.operatorConfiguration.ingressOperator.defaultCertificate.
// It lets the Secret watch map a referenced Secret back to its owner with an
// O(matches) cache lookup, independent of the referenced-resource annotation, which
// a freshly recreated Secret would not yet carry.
const hostedClusterIngressDefaultCertSecretIndex = "spec.operatorConfiguration.ingressOperator.defaultCertificate.name"

func indexHostedClusterByIngressDefaultCertSecret(o client.Object) []string {
	hc, ok := o.(*hyperv1.HostedCluster)
	if !ok {
		return nil
	}
	if hc.Spec.OperatorConfiguration != nil &&
		hc.Spec.OperatorConfiguration.IngressOperator != nil &&
		hc.Spec.OperatorConfiguration.IngressOperator.DefaultCertificate.Name != "" {
		return []string{hc.Spec.OperatorConfiguration.IngressOperator.DefaultCertificate.Name}
	}
	return nil
}

// hostedClustersReferencingSecret appends reconcile requests for HostedClusters
// that reference the given Secret by name through spec (via the field index),
// skipping any already present in requests. Unlike the referenced-resource
// annotation, a spec reference survives delete+recreate of the Secret (the
// recreated object carries no annotation yet). The field index keeps this an
// O(matches) cache lookup that returns nothing for unrelated Secrets.
func hostedClustersReferencingSecret(ctx context.Context, c client.Client, secret *corev1.Secret, requests []reconcile.Request) []reconcile.Request {
	hcList := &hyperv1.HostedClusterList{}
	if err := c.List(ctx, hcList,
		client.InNamespace(secret.Namespace),
		client.MatchingFields{hostedClusterIngressDefaultCertSecretIndex: secret.Name},
	); err != nil {
		ctrllog.Log.Error(err, "failed to list hosted clusters referencing secret", "secret", client.ObjectKeyFromObject(secret).String())
		return requests
	}
	for i := range hcList.Items {
		hc := &hcList.Items[i]
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: hc.Namespace, Name: hc.Name}}
		if !slices.Contains(requests, req) {
			requests = append(requests, req)
		}
	}
	return requests
}

// controlPlaneReleasePullSecretPredicate matches events for the control plane
// release pull secret at source, in the hypershift-operator's namespace. Create,
// update and delete events all match, so a rotation is picked up whether the
// provider updates the Secret in place or deletes and recreates it.
func controlPlaneReleasePullSecretPredicate(source types.NamespacedName) predicate.Predicate {
	return predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetNamespace() == source.Namespace && obj.GetName() == source.Name
	})
}

// enqueueHostedClustersPinningControlPlaneRelease enqueues every in-scope
// HostedCluster for which a control plane release is pinned, as decided by
// isControlPlaneReleasePinned. A change to the operator-namespace control plane
// release pull secret affects the credentials those clusters resolve their control
// plane release image with.
//
// That includes a cluster whose spec.controlPlaneRelease has been cleared while its
// HostedControlPlane still applies the pin, for example because the HostedCluster
// is paused. Its copy of the credential is still in use, so deleting the source
// Secret must reconcile it for the copy to be removed.
func enqueueHostedClustersPinningControlPlaneRelease(c client.Client) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		hcList := &hyperv1.HostedClusterList{}
		if err := c.List(ctx, hcList); err != nil {
			ctrllog.Log.Error(err, "failed to list hosted clusters while processing control plane release pull secret event")
			return nil
		}
		requests := make([]reconcile.Request, 0, len(hcList.Items))
		for i := range hcList.Items {
			hc := &hcList.Items[i]
			if !reconcilerpolicy.HostedClusterIsInScope(hc) {
				continue
			}
			if hc.Spec.ControlPlaneRelease == nil && !hostedControlPlaneMayApplyControlPlaneRelease(ctx, c, hc) {
				continue
			}
			requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: hc.Namespace, Name: hc.Name}})
		}
		return requests
	}
}

// hostedControlPlaneMayApplyControlPlaneRelease reports whether the
// HostedControlPlane of hc still applies a control plane release pin. When the
// HostedControlPlane cannot be read for a reason other than its absence, it
// reports true, so the cluster is reconciled and the reconcile decides.
func hostedControlPlaneMayApplyControlPlaneRelease(ctx context.Context, c client.Client, hc *hyperv1.HostedCluster) bool {
	hcp := controlplaneoperator.HostedControlPlane(pkgmanifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name), hc.Name)
	if err := c.Get(ctx, client.ObjectKeyFromObject(hcp), hcp); err != nil {
		if apierrors.IsNotFound(err) {
			return false
		}
		ctrllog.Log.Error(err, "failed to get hosted control plane while processing control plane release pull secret event", "hostedcluster", client.ObjectKeyFromObject(hc))
		return true
	}
	return isControlPlaneReleasePinned(hc, hcp)
}

// hostedClusterAuthProxyTrustedCAConfigMapIndex indexes HostedClusters by the
// name of the ConfigMap referenced via
// spec.operatorConfiguration.authentication.proxy.trustedCA. It lets the
// ConfigMap watch map a referenced ConfigMap back to its owner with an
// O(matches) cache lookup, independent of the referenced-resource annotation,
// which a missing or freshly created source would not carry: the auth proxy
// CA validation withholds the sync on a missing source before any annotation
// can exist, so the creation of the source must be matched by the spec
// reference instead.
const hostedClusterAuthProxyTrustedCAConfigMapIndex = "spec.operatorConfiguration.authentication.proxy.trustedCA.name"

func indexHostedClusterByAuthProxyTrustedCAConfigMap(o client.Object) []string {
	hc, ok := o.(*hyperv1.HostedCluster)
	if !ok {
		return nil
	}
	if hc.Spec.OperatorConfiguration != nil &&
		hc.Spec.OperatorConfiguration.Authentication.Proxy.TrustedCA.Name != "" {
		return []string{hc.Spec.OperatorConfiguration.Authentication.Proxy.TrustedCA.Name}
	}
	return nil
}

// hostedClustersReferencingConfigMap appends reconcile requests for
// HostedClusters that reference the given ConfigMap by name through spec (via
// the field index), skipping any already present in requests. Unlike the
// referenced-resource annotation, a spec reference survives the absence of the
// object: a source ConfigMap that was missing when the controller last
// reconciled carries no annotation, so its creation re-enqueues its owner only
// through the index.
func hostedClustersReferencingConfigMap(ctx context.Context, c client.Client, configMap *corev1.ConfigMap, requests []reconcile.Request) []reconcile.Request {
	hcList := &hyperv1.HostedClusterList{}
	if err := c.List(ctx, hcList,
		client.InNamespace(configMap.Namespace),
		client.MatchingFields{hostedClusterAuthProxyTrustedCAConfigMapIndex: configMap.Name},
	); err != nil {
		ctrllog.Log.Error(err, "failed to list hosted clusters referencing configmap", "configmap", client.ObjectKeyFromObject(configMap).String())
		return requests
	}
	for i := range hcList.Items {
		hc := &hcList.Items[i]
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: hc.Namespace, Name: hc.Name}}
		if !slices.Contains(requests, req) {
			requests = append(requests, req)
		}
	}
	return requests
}

func enqueueHostedClustersFunc(metricsSet metrics.MetricsSet, operatorNamespace string, c client.Client) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		log := ctrllog.Log

		handleDefault := func(obj client.Object) []reconcile.Request {
			requests := []reconcile.Request{}
			annotations := obj.GetAnnotations()
			if annotations != nil {
				hostedClusterName := obj.GetAnnotations()[k8sutil.HostedClusterAnnotation]
				if hostedClusterName != "" {
					return []reconcile.Request{
						{NamespacedName: hyperutil.ParseNamespacedName(hostedClusterName)},
					}
				}
				for k := range annotations {
					if strings.HasPrefix(k, k8sutil.ReferencedResourceAnnotationPrefix) {
						requests = append(requests, reconcile.Request{
							NamespacedName: types.NamespacedName{
								Name:      strings.TrimPrefix(k, k8sutil.ReferencedResourceAnnotationPrefix),
								Namespace: obj.GetNamespace(),
							},
						})
					}
				}
			}
			return requests
		}

		switch typedObj := obj.(type) {
		case *corev1.ConfigMap:
			if typedObj.Name == metrics.SREConfigurationConfigMapName && typedObj.Namespace == operatorNamespace {
				hcList := &hyperv1.HostedClusterList{}
				if err := c.List(ctx, hcList); err != nil {
					log.Error(err, "failed to list hosted clusters while processing SRE config event")
				}
				requests := make([]reconcile.Request, 0, len(hcList.Items))
				for _, hc := range hcList.Items {
					if metricsSet == metrics.MetricsSetSRE ||
						hc.Spec.Monitoring.MetricsSet == hyperv1.MetricsSetSRE ||
						hc.Spec.Monitoring.MetricsForwarding.MetricsSet == hyperv1.MetricsSetSRE {
						requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: hc.Name, Namespace: hc.Namespace}})
					}
				}
				return requests
			}
			// Enqueue via the referenced-resource annotation, and also via the spec
			// field index so a source ConfigMap that was missing (or recreated)
			// still re-enqueues its owner.
			return hostedClustersReferencingConfigMap(ctx, c, typedObj, handleDefault(typedObj))
		case *appsv1.StatefulSet:
			if typedObj.Name != "etcd" {
				return []reconcile.Request{}
			}
			return hostedClusterRequestFromHCPNamespace(ctx, c, typedObj.Namespace)
		case *hyperv1.ControlPlaneComponent:
			return hostedClusterRequestFromHCPNamespace(ctx, c, typedObj.Namespace)
		case *batchv1.Job:
			if typedObj.Name != pkgetcdrecovery.EtcdRecoveryJob("").Name {
				return []reconcile.Request{}
			}
			name := typedObj.Labels[jobHostedClusterNameLabel]
			namespace := typedObj.Labels[jobHostedClusterNamespaceLabel]
			if name != "" && namespace != "" {
				return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: name, Namespace: namespace}}}
			}
			return []reconcile.Request{}
		case *hyperv1.NodePool:
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: typedObj.Spec.ClusterName, Namespace: typedObj.Namespace}}}
		case *corev1.Secret:
			if typedObj.Name == manifests.KASServingCertSecret("").Name {
				for _, ownerRef := range typedObj.OwnerReferences {
					if ownerRef.Kind == "HostedControlPlane" {
						hcp := &hyperv1.HostedControlPlane{
							ObjectMeta: metav1.ObjectMeta{
								Namespace: typedObj.Namespace,
								Name:      ownerRef.Name,
							},
						}
						if err := c.Get(ctx, client.ObjectKeyFromObject(hcp), hcp); err != nil {
							log.Error(err, "failed to get hcp")
							return []reconcile.Request{}
						}
						if hcAnnotation := hcp.Annotations[k8sutil.HostedClusterAnnotation]; hcAnnotation != "" {
							return []reconcile.Request{{NamespacedName: hyperutil.ParseNamespacedName(hcAnnotation)}}
						}
						return []reconcile.Request{}
					}
				}
			}
			// Enqueue via the referenced-resource annotation, and also via the spec
			// field index so a delete+recreate of a referenced Secret (which drops the
			// annotation) still re-enqueues its owner.
			return hostedClustersReferencingSecret(ctx, c, typedObj, handleDefault(typedObj))
		default:
			return handleDefault(typedObj)
		}
	}
}

// hostedClusterRequestFromHCPNamespace resolves the HostedCluster reconcile request
// for a resource in a hosted control plane namespace by looking up the single HCP's
// HostedCluster annotation.
func hostedClusterRequestFromHCPNamespace(ctx context.Context, c client.Client, namespace string) []reconcile.Request {
	hcpList := &hyperv1.HostedControlPlaneList{}
	if err := c.List(ctx, hcpList, client.InNamespace(namespace)); err != nil {
		ctrllog.Log.Error(err, "failed to list hcp")
		return []reconcile.Request{}
	}
	if len(hcpList.Items) == 1 {
		hcAnnotation := hcpList.Items[0].Annotations[k8sutil.HostedClusterAnnotation]
		if hcAnnotation != "" {
			return []reconcile.Request{{NamespacedName: hyperutil.ParseNamespacedName(hcAnnotation)}}
		}
	}
	return []reconcile.Request{}
}

func (r *HostedClusterReconciler) reconcileClusterPrometheusRBAC(ctx context.Context, createOrUpdate upsert.CreateOrUpdateFN, namespace string) error {
	role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "openshift-prometheus"}}
	if _, err := createOrUpdate(ctx, r.Client, role, func() error {
		role.Rules = []rbacv1.PolicyRule{{
			APIGroups: []string{""},
			Resources: []string{
				"services",
				"endpoints",
				"pods",
			},
			Verbs: []string{
				"get",
				"list",
				"watch",
			},
		}}
		return nil
	}); err != nil {
		return fmt.Errorf("failed to ensure the %s role: %w", role.Name, err)
	}

	binding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "openshift-prometheus"}}
	if _, err := createOrUpdate(ctx, r.Client, binding, func() error {
		binding.RoleRef.APIGroup = "rbac.authorization.k8s.io"
		binding.RoleRef.Kind = "Role"
		binding.RoleRef.Name = role.Name
		binding.Subjects = []rbacv1.Subject{{
			Kind:      "ServiceAccount",
			Name:      "prometheus-k8s",
			Namespace: "openshift-monitoring",
		}}
		return nil
	}); err != nil {
		return fmt.Errorf("failed to ensure the %s rolebinding: %w", binding.Name, err)
	}

	return nil
}

func (r *HostedClusterReconciler) validateConfigAndClusterCapabilities(ctx context.Context, hc *hyperv1.HostedCluster) error {
	var errs []error
	for _, svc := range hc.Spec.Services {
		if svc.Type == hyperv1.Route && !r.ManagementClusterCapabilities.Has(capabilities.CapabilityRoute) {
			errs = append(errs, fmt.Errorf("cluster does not support Routes, but service %q is exposed via a Route", svc.Service))
		}
	}

	if err := r.validateServiceAccountSigningKey(ctx, hc); err != nil {
		errs = append(errs, fmt.Errorf("invalid service account signing key: %w", err))
	}

	if err := r.validateAWSConfig(hc); err != nil {
		errs = append(errs, err)
	}

	if err := r.validateKubevirtConfig(ctx, hc); err != nil {
		errs = append(errs, err)
	}

	if err := r.validateAzureConfig(hc); err != nil {
		errs = append(errs, err)
	}

	if err := r.validateAgentConfig(ctx, hc); err != nil {
		errs = append(errs, err)
	}

	if err := validateClusterID(hc); err != nil {
		errs = append(errs, err)
	}

	if err := r.validatePublishingStrategyMapping(hc); err != nil {
		errs = append(errs, err)
	}

	// TODO(IBM): Revisit after fleets no longer use conflicting network CIDRs
	if hc.Spec.Platform.Type != hyperv1.IBMCloudPlatform {
		if err := r.validateNetworks(hc); err != nil {
			errs = append(errs, err)
		}
	}

	if err := r.validateUserCAConfigMaps(ctx, hc); err != nil {
		errs = append(errs, err...)
	}

	// TODO: remove when API CEL validation is enabled.
	if err := validateLabels(hc); err != nil {
		errs = append(errs, err...)
	}

	if err := r.validateOCPConfigurations(ctx, hc, r.Client); err != nil {
		errs = append(errs, err)
	}

	return utilerrors.NewAggregate(errs)
}

func validateLabels(hc *hyperv1.HostedCluster) []error {
	var errs []error
	for key, value := range hc.Spec.Labels {
		if validationErrs := validation.IsQualifiedName(key); len(errs) != 0 {
			errs = append(errs, errors.New(strings.Join(validationErrs, ", ")))
		}

		if validationErrs := validation.IsValidLabelValue(value); len(errs) != 0 {
			errs = append(errs, errors.New(strings.Join(validationErrs, ", ")))
		}
	}

	return errs
}

func (r *HostedClusterReconciler) validateUserCAConfigMaps(ctx context.Context, hc *hyperv1.HostedCluster) []error {
	var userCABundles []client.ObjectKey
	if hc.Spec.AdditionalTrustBundle != nil {
		userCABundles = append(userCABundles, client.ObjectKey{Namespace: hc.Namespace, Name: hc.Spec.AdditionalTrustBundle.Name})
	}
	if hc.Spec.Configuration != nil && hc.Spec.Configuration.Proxy != nil && hc.Spec.Configuration.Proxy.TrustedCA.Name != "" {
		userCABundles = append(userCABundles, client.ObjectKey{Namespace: hc.Namespace, Name: hc.Spec.Configuration.Proxy.TrustedCA.Name})
	}

	var errs []error
	for _, key := range userCABundles {
		cm := &corev1.ConfigMap{}
		if err := r.Get(ctx, key, cm); err != nil {
			errs = append(errs, fmt.Errorf("failed to get configMap %s: %w", key.Name, err))
			continue
		}
		_, hasData := cm.Data[certs.UserCABundleMapKey]
		if !hasData {
			errs = append(errs, fmt.Errorf("configMap %s must have a %s key", cm.Name, certs.UserCABundleMapKey))
		}
	}

	return errs
}

func (r *HostedClusterReconciler) validateReleaseImage(ctx context.Context, hc *hyperv1.HostedCluster, releaseProvider releaseinfo.ProviderWithOpenShiftImageRegistryOverrides) error {
	if _, exists := hc.Annotations[hyperv1.SkipReleaseImageValidation]; exists {
		return nil
	}
	pullSecretBytes, err := hyperutil.GetPullSecretBytes(ctx, r.Client, hc)
	if err != nil {
		return err
	}

	releaseInfo, err := r.lookupReleaseImage(ctx, hc, releaseProvider)
	if err != nil {
		return fmt.Errorf("failed to lookup release image: %w", err)
	}
	version, err := semver.Parse(releaseInfo.Version())
	if err != nil {
		return err
	}

	var currentVersion *semver.Version
	if hc.Status.Version != nil && !sameReleaseImage(hc.Status.Version.Desired.Image, imageregistry.HCControlPlaneReleaseImage(hc)) {
		// Only the cluster pull secret is used here, never the provider credential.
		//
		// Both reconcile paths recompute Status.Version before validating, so when
		// this lookup runs, Desired.Image is the release reported by the guest CVO.
		// Until the guest reports, computeClusterVersionStatus sets Desired.Image to
		// the current control plane release, which the check above skips. The CVO
		// always runs the data plane release (hcp.Spec.ReleaseImage), so the image
		// looked up here is always a data plane release, including while the CVO
		// still reports the previous release during an upgrade.
		releaseInfo, err := releaseProvider.Lookup(ctx, hc.Status.Version.Desired.Image, pullSecretBytes)
		if err != nil {
			return fmt.Errorf("failed to lookup release image: %w", err)
		}
		version, err := semver.Parse(releaseInfo.Version())
		if err != nil {
			return err
		}
		currentVersion = &version
	}

	minSupportedVersion := supportedversion.GetMinSupportedVersion(hc)
	return supportedversion.IsValidReleaseVersion(&version, currentVersion, &supportedversion.LatestSupportedVersion, &minSupportedVersion, hc.Spec.Networking.NetworkType, hc.Spec.Platform.Type)
}

// sameReleaseImage reports whether two release image pull specs refer to the same
// release payload. Identical strings always match, which preserves the behavior for
// pull specs that cannot be parsed. Otherwise both pull specs must parse and pin the
// same digest, so a mirrored pull spec (for example one resolved through registry
// overrides or image content policies) matches its source when the digests are equal.
// Pull specs without a digest only match when the strings are identical.
func sameReleaseImage(a, b string) bool {
	if a == b {
		return true
	}
	refA, err := reference.Parse(a)
	if err != nil {
		return false
	}
	refB, err := reference.Parse(b)
	if err != nil {
		return false
	}
	return refA.ID != "" && refA.ID == refB.ID
}

func isProgressing(hc *hyperv1.HostedCluster, releaseImage *releaseinfo.ReleaseImage, refWithDigest func() (string, error)) (bool, error) {
	for _, condition := range hc.Status.Conditions {
		switch string(condition.Type) {
		case string(hyperv1.SupportedHostedCluster), string(hyperv1.ValidHostedClusterConfiguration), string(hyperv1.ValidReleaseImage), string(hyperv1.ReconciliationActive):
			if condition.Status == metav1.ConditionFalse {
				return false, fmt.Errorf("%s condition is false: %s", string(condition.Type), condition.Message)
			}
		case string(hyperv1.ClusterVersionUpgradeable):
			_, _, err := isUpgrading(hc, releaseImage)
			if err != nil {
				return false, fmt.Errorf("ClusterVersionUpgradeable condition is false: %w", err)
			}
		}
	}

	withDigest, err := refWithDigest()
	if err != nil {
		return false, err
	}

	if hc.Status.Version == nil || (!sameReleaseImage(hc.Spec.Release.Image, hc.Status.Version.Desired.Image) && !sameReleaseImage(withDigest, hc.Status.Version.Desired.Image)) {
		// cluster is doing initial rollout or upgrading
		return true, nil
	}

	// cluster is conditions are good and is at desired release
	return false, nil
}

// validateAWSConfig validates all serviceTypes have a supported servicePublishingStrategy.
// All endpoints but the KAS should be exposed as Routes. KAS can be Route or Load Balancer.
//
// Depending on the awsEndpointAccessType, the routes will be exposed through a HCP router exposed via load balancer external or internal,
// or through the management cluster ingress.
// 1 - When Public
//
//	If the HO has external DNS support:
//		All serviceTypes including KAS should be Routes (with RoutePublishingStrategy.hostname != "").
//		They will be exposed through a common HCP router exposed via Service type LB external.
//	If the HO has no external DNS support:
//		The KAS serviceType should be LoadBalancer. It will be exposed through a dedicated Service type LB external.
//		All other serviceTypes should be Routes. They will be exposed by the management cluster default ingress.
//
// 2 - When PublicAndPrivate
//
//	If the HO has external DNS support:
//		All serviceTypes including KAS should be Routes (with RoutePublishingStrategy.hostname != "").
//		They will be exposed through a common HCP router exposed via both Service type LB internal and external.
//	If the HO has no external DNS support:
//		The KAS serviceType should be LoadBalancer. It will be exposed through a dedicated Service type LB external.
//		All other serviceTypes should be Routes. They will be exposed by a common HCP router is exposed via Service type LB internal.
//
// 3 - When Private
//
//	The KAS serviceType should be Route or Load balancer. TODO (alberto): remove Load balancer choice for private.
//	All other serviceTypes should be Routes. They will be exposed by a common HCP router exposed via Service type LB internal.
func (r *HostedClusterReconciler) validateAWSConfig(hc *hyperv1.HostedCluster) error {
	if hc.Spec.Platform.Type != hyperv1.AWSPlatform {
		return nil
	}

	if hc.Spec.Platform.AWS == nil {
		return errors.New("aws cluster needs .spec.platform.aws to be filled")
	}

	var errs []error
	for _, serviceType := range []hyperv1.ServiceType{
		hyperv1.Konnectivity,
		hyperv1.OAuthServer,
		hyperv1.Ignition,
	} {
		servicePublishingStrategy := netutil.ServicePublishingStrategyByTypeByHC(hc, serviceType)
		if servicePublishingStrategy == nil {
			errs = append(errs, fmt.Errorf("service type %v not found", serviceType))
		}

		if servicePublishingStrategy != nil && servicePublishingStrategy.Type != hyperv1.Route {
			errs = append(errs, fmt.Errorf("service type %v with publishing strategy %v is not supported, use Route", serviceType, servicePublishingStrategy.Type))
		}
	}

	kasPublishingStrategy := netutil.ServicePublishingStrategyByTypeByHC(hc, hyperv1.APIServer)
	if kasPublishingStrategy == nil {
		errs = append(errs, fmt.Errorf("service type %v not found", hyperv1.APIServer))
		return utilerrors.NewAggregate(errs)
	}

	if kasPublishingStrategy.Type == hyperv1.Route && !netutil.UseDedicatedDNSForKASByHC(hc) {
		errs = append(errs, fmt.Errorf("if serviceType is 'APIServer' and publishing strategy is 'Route', then hostname must be set"))
		return utilerrors.NewAggregate(errs)
	}

	if hc.Spec.Platform.AWS.EndpointAccess == hyperv1.Private {
		if kasPublishingStrategy.Type != hyperv1.Route && kasPublishingStrategy.Type != hyperv1.LoadBalancer {
			errs = append(errs, fmt.Errorf("service type %v with publishing strategy %v is not supported, use Route", hyperv1.APIServer, kasPublishingStrategy.Type))
		}
	} else {
		if !netutil.UseDedicatedDNSForKASByHC(hc) && kasPublishingStrategy.Type != hyperv1.LoadBalancer {
			errs = append(errs, fmt.Errorf("service type %v with publishing strategy %v is not supported, use Route or LoadBalancer", hyperv1.APIServer, kasPublishingStrategy.Type))
		}
	}

	return utilerrors.NewAggregate(errs)
}

func (r *HostedClusterReconciler) validateKubevirtConfig(ctx context.Context, hc *hyperv1.HostedCluster) error {
	if hc.Spec.Platform.Type != hyperv1.KubevirtPlatform {
		return nil
	}

	val, exists := hc.Annotations[hyperv1.AllowUnsupportedKubeVirtRHCOSVariantsAnnotation]
	if exists {
		if isTrue, _ := strconv.ParseBool(val); isTrue {
			// This is an unsupported escape hatch annotation for internal use
			// Some HCP users are using the kubevirt platform in unconventional ways
			// and we need to maintain the ability to use unsupported versions
			return nil
		}
	}

	var creds *hyperv1.KubevirtPlatformCredentials

	if hc.Spec.Platform.Kubevirt != nil && hc.Spec.Platform.Kubevirt.Credentials != nil {
		creds = hc.Spec.Platform.Kubevirt.Credentials
	}

	kvInfraClient, err := r.KubevirtInfraClients.DiscoverKubevirtClusterClient(ctx,
		r.Client,
		hc.Spec.InfraID,
		creds,
		hc.Namespace,
		hc.Namespace)
	if err != nil {
		return err
	}

	return kvinfra.ValidateClusterVersions(ctx, kvInfraClient)
}

// validatePublishingStrategyMapping validates that each published serviceType has a unique hostname.
func (r *HostedClusterReconciler) validatePublishingStrategyMapping(hc *hyperv1.HostedCluster) error {
	hostnameServiceMap := make(map[string]string, len(hc.Spec.Services))
	for _, svc := range hc.Spec.Services {
		hostname := ""
		if svc.Type == hyperv1.LoadBalancer && svc.LoadBalancer != nil {
			hostname = svc.LoadBalancer.Hostname
		}
		if svc.Type == hyperv1.Route && svc.Route != nil {
			hostname = svc.Route.Hostname
		}

		if hostname == "" {
			continue
		}

		serviceType, exists := hostnameServiceMap[hostname]
		if exists {
			return fmt.Errorf("service type %s can't be published with the same hostname %s as service type %s", svc.Service, hostname, serviceType)
		}

		hostnameServiceMap[hostname] = string(svc.Service)
	}

	return nil
}

func (r *HostedClusterReconciler) validateAzureConfig(hc *hyperv1.HostedCluster) error {
	if hc.Spec.Platform.Type != hyperv1.AzurePlatform {
		return nil
	}

	// Verify the platform is at least initialized
	if hc.Spec.Platform.Azure == nil {
		return errors.New("azurecluster needs .spec.platform.azure to be filled")
	}

	// When topology is Private or PublicAndPrivate, the private field must be configured
	// to provide Azure Private Link Service settings for private API server access.
	// ARO HCP uses Swift networking, not Private Link Services.
	if !netutil.UseSwiftNetworkingHC(hc) &&
		hc.Spec.Platform.Azure.Topology != "" &&
		hc.Spec.Platform.Azure.Topology != hyperv1.AzureTopologyPublic &&
		hc.Spec.Platform.Azure.Private.Type == "" {
		return field.Invalid(
			field.NewPath("spec", "platform", "azure", "private", "type"),
			hc.Spec.Platform.Azure.Private.Type,
			fmt.Sprintf("private.type is required when topology is %q", hc.Spec.Platform.Azure.Topology),
		)
	}

	return nil
}

var minManagedHSMVersion = semver.MustParse("4.22.0")

func validateManagedHSMVersion(hc *hyperv1.HostedCluster, releaseVersion semver.Version) error {
	if hc.Spec.Platform.Type != hyperv1.AzurePlatform {
		return nil
	}
	if hc.Spec.SecretEncryption == nil ||
		hc.Spec.SecretEncryption.KMS == nil ||
		hc.Spec.SecretEncryption.KMS.Azure == nil {
		return nil
	}
	if hc.Spec.SecretEncryption.KMS.Azure.KeyVaultType != hyperv1.AzureKMSKeyVaultTypeManagedHSM {
		return nil
	}
	releaseVersion.Pre = nil
	if releaseVersion.LT(minManagedHSMVersion) {
		return fmt.Errorf("release image version %s does not support Azure Managed HSM, which requires version %s or newer", releaseVersion, minManagedHSMVersion)
	}
	return nil
}

func (r *HostedClusterReconciler) validateAgentConfig(ctx context.Context, hc *hyperv1.HostedCluster) error {
	if hc.Spec.Platform.Type != hyperv1.AgentPlatform {
		return nil
	}

	if hc.Spec.Platform.Agent == nil {
		return errors.New("agentcluster needs .spec.platform.agent to be filled")
	}

	// Validate that the agent namespace exists
	agentNamespace := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: hc.Spec.Platform.Agent.AgentNamespace,
		},
	}

	if err := r.Get(ctx, client.ObjectKeyFromObject(agentNamespace), agentNamespace); err != nil {
		return fmt.Errorf("failed to get agent namespace: %w", err)
	}

	return nil
}

func (r *HostedClusterReconciler) validateProxyConfiguration(ctx context.Context, hc *hyperv1.HostedCluster) error {
	return proxy.ValidateProxyCAValidity(ctx, r.Client, hc)
}

func (r *HostedClusterReconciler) validateAuthProxyCA(ctx context.Context, hc *hyperv1.HostedCluster) error {
	return proxy.ValidateAuthProxyCABundle(ctx, r.Client, hc)
}

// validProxyConfigurationCondition builds the ValidProxyConfiguration condition
// from the two CA bundle checks, the cluster-wide proxy and the auth-scoped
// proxy override, joining their errors.
//
// A HostedCluster that references no bundle is a third state, not a valid one:
// reporting "valid" there would assert something about a bundle that does not
// exist.
func (r *HostedClusterReconciler) validProxyConfigurationCondition(ctx context.Context, log logr.Logger, hcluster *hyperv1.HostedCluster) metav1.Condition {
	condition := metav1.Condition{
		Type:               string(hyperv1.ValidProxyConfiguration),
		ObservedGeneration: hcluster.Generation,
	}
	var caBundleErrs []error
	var referenced bool
	if hcluster.Spec.Configuration != nil && hcluster.Spec.Configuration.Proxy != nil && hcluster.Spec.Configuration.Proxy.TrustedCA.Name != "" {
		referenced = true
		if err := r.validateProxyConfiguration(ctx, hcluster); err != nil {
			caBundleErrs = append(caBundleErrs, err)
		}
	}
	if hcluster.Spec.OperatorConfiguration != nil && hcluster.Spec.OperatorConfiguration.Authentication.Proxy.TrustedCA.Name != "" {
		referenced = true
		if err := r.validateAuthProxyCA(ctx, hcluster); err != nil {
			caBundleErrs = append(caBundleErrs, err)
		}
	}
	switch {
	case len(caBundleErrs) > 0:
		err := errors.Join(caBundleErrs...)
		condition.Status = metav1.ConditionFalse
		condition.Message = fmt.Sprintf("Proxy CA bundle is invalid for HostedCluster %s/%s: %v", hcluster.Namespace, hcluster.Name, err)
		condition.Reason = hyperv1.ProxyCABundleInvalidReason
		log.Info("Proxy CA bundle validation failed", "namespace", hcluster.Namespace, "name", hcluster.Name, "error", err)
	case referenced:
		condition.Status = metav1.ConditionTrue
		condition.Message = "Proxy CA bundle is valid"
		condition.Reason = hyperv1.AsExpectedReason
	default:
		condition.Status = metav1.ConditionTrue
		condition.Message = "No proxy CA bundle configured"
		condition.Reason = hyperv1.AsExpectedReason
	}
	return condition
}

func (r *HostedClusterReconciler) validateHostedClusterSupport(hc *hyperv1.HostedCluster) error {
	switch hc.Spec.Platform.Type {
	case hyperv1.AWSPlatform:
		if hc.Spec.Platform.AWS == nil {
			return nil
		}
		if hc.Spec.Platform.AWS.EndpointAccess == hyperv1.Public {
			return nil
		}
		region := os.Getenv("AWS_REGION")
		if region == "" {
			return fmt.Errorf("AWS_REGION environment variable is not set for the operator")
		}
		credFile := os.Getenv("AWS_SHARED_CREDENTIALS_FILE")
		if credFile == "" {
			return fmt.Errorf("AWS_SHARED_CREDENTIALS_FILE environment variable is not set for the operator")
		}
		if hc.Spec.Platform.AWS.Region != region {
			return fmt.Errorf("operator only supports private clusters in region %s", region)
		}
	}
	return nil
}

func (r *HostedClusterReconciler) validateNetworks(hc *hyperv1.HostedCluster) error {
	var errs field.ErrorList
	errs = append(errs, validateNetworkStackAddresses(hc)...)
	errs = append(errs, validateSliceNetworkCIDRs(hc)...)
	errs = append(errs, checkAdvertiseAddressOverlapping(hc)...)
	errs = append(errs, validateNodePortVsServiceNetwork(hc)...)
	errs = append(errs, validateNodePortPortRange(hc)...)

	return errs.ToAggregate()
}

// validateOCPConfigurations validates OpenShift-specific configurations for a HostedCluster.
// It's worth to abstract this validation to a separate function per API to have them organized.
// Currently validates:
// - API Server configuration
//
// TODO: Add validation for other OpenShift components (e.g. OAuth, Ingress, etc.)
// Jira: https://issues.redhat.com/browse/CNTRLPLANE-382
func (r *HostedClusterReconciler) validateOCPConfigurations(ctx context.Context, hc *hyperv1.HostedCluster, client client.Client) error {
	var errs field.ErrorList
	errs = append(errs, validations.ValidateOCPAPIServerSANs(ctx, hc, client)...)

	if hc.Spec.Configuration != nil && hc.Spec.Configuration.Authentication != nil {
		err := supportvalidations.ValidateAuthenticationSpec(ctx, client, hc.Spec.Configuration.Authentication, hc.Namespace, hc.Spec.IssuerURL)
		if err != nil {
			fieldErr := &field.Error{
				Type:     field.ErrorTypeInvalid,
				Field:    field.NewPath("spec", "configuration", "authentication").String(),
				BadValue: hc.Spec.Configuration.Authentication,
				Detail:   err.Error(),
			}
			errs = append(errs, fieldErr)
		}
	}

	return errs.ToAggregate()
}

// findAdvertiseAddress function returns a string and an error indicating the AdvertiseAddress for the hostedcluster.
// if the advertise address is properly set, it will return that value and nil, otherwise will return an error.
// if the advertise address is not set, it will return the default one based on the network primary stack.
func findAdvertiseAddress(hc *hyperv1.HostedCluster) (netip.Addr, *field.Error) {
	var advertiseAddress netip.Addr
	if hc.Spec.Networking.APIServer != nil && hc.Spec.Networking.APIServer.AdvertiseAddress != nil {
		ipaddr, err := netip.ParseAddr(*hc.Spec.Networking.APIServer.AdvertiseAddress)
		if err != nil {
			return ipaddr, field.Invalid(field.NewPath("hc.Spec.Networking.APIServer.AdvertiseAddress"),
				ptr.To(ipaddr.String()),
				fmt.Sprintf("advertise address set in HostedCluster %s is not parseable", *hc.Spec.Networking.APIServer.AdvertiseAddress),
			)
		}

		return ipaddr, nil
	}

	ipaddr, err := netip.ParseAddr(hc.Spec.Networking.ClusterNetwork[0].CIDR.IP.String())
	if err != nil {
		return ipaddr, field.Invalid(field.NewPath("hc.Spec.Networking.ClusterNetwork[0].CIDR.IP"),
			ptr.To(ipaddr.String()),
			fmt.Sprintf("Cluster Network ip address %s is not parseable", hc.Spec.Networking.ClusterNetwork[0].CIDR.IP.String()),
		)
	}

	if strings.Contains(hc.Spec.Networking.ClusterNetwork[0].CIDR.IP.String(), ".") {
		advertiseAddress = netip.MustParseAddr(config.DefaultAdvertiseIPv4Address)
	}

	if strings.Contains(hc.Spec.Networking.ClusterNetwork[0].CIDR.IP.String(), ":") {
		advertiseAddress = netip.MustParseAddr(config.DefaultAdvertiseIPv6Address)
	}

	return advertiseAddress, nil
}

// validateNetworkStackAddresses validates that Networks defined in the HostedCluster are in the same network stack
// between each other against the primary IP using ClusterNetwork as a base.
func validateNetworkStackAddresses(hc *hyperv1.HostedCluster) field.ErrorList {
	var errs field.ErrorList
	ipv4 := make([]string, 0)
	ipv6 := make([]string, 0)

	networks := make(map[string]string, 0)

	if len(hc.Spec.Networking.ClusterNetwork) > 0 {
		networks["spec.networking.ClusterNetwork"] = hc.Spec.Networking.ClusterNetwork[0].CIDR.IP.String()
	}

	if len(hc.Spec.Networking.ServiceNetwork) > 0 {
		networks["spec.networking.ServiceNetwork"] = hc.Spec.Networking.ServiceNetwork[0].CIDR.IP.String()
	}

	if len(hc.Spec.Networking.MachineNetwork) > 0 {
		networks["spec.networking.MachineNetwork"] = hc.Spec.Networking.MachineNetwork[0].CIDR.IP.String()
	}

	advAddr, err := findAdvertiseAddress(hc)
	if err != nil {
		errs = append(errs, err)
	}

	networks["spec.networking.APIServerNetworking.AdvertiseAddress"] = advAddr.String()

	for fieldpath, ipaddr := range networks {
		checkIP := net.ParseIP(ipaddr)

		if checkIP != nil && strings.Contains(ipaddr, ".") {
			ipv4 = append(ipv4, ipaddr)
		}

		if checkIP != nil && strings.Contains(ipaddr, ":") {
			ipv6 = append(ipv6, ipaddr)
		}

		// This check ensures that the IPv6 and IPv4 is a valid ip
		if checkIP == nil {
			errs = append(errs, field.Invalid(field.NewPath(fieldpath),
				ptr.To(ipaddr),
				fmt.Sprintf("error checking network stack of %s with ip %s", fieldpath, ipaddr),
			))
		}
	}

	if len(ipv4) > 0 && len(ipv6) > 0 {
		// Invalid result, means that there are mixed stacks in the primary position of the stack
		errs = append(errs, field.Forbidden(field.NewPath("spec.networking"),
			fmt.Sprintf("declare multiple network stacks as primary network in the cluster definition is not allowed, ipv4: %v, ipv6: %v", ipv4, ipv6),
		))
	}

	return errs
}

// checkAdvertiseAddressOverlapping validates that the AdvertiseAddress defined does not overlap with
// the ClusterNetwork, ServiceNetwork and MachineNetwork
func checkAdvertiseAddressOverlapping(hc *hyperv1.HostedCluster) field.ErrorList {
	var errs field.ErrorList

	networks := make(map[string]string, 0)

	if len(hc.Spec.Networking.ClusterNetwork) > 0 {
		networks["spec.networking.ClusterNetwork"] = hc.Spec.Networking.ClusterNetwork[0].CIDR.String()
	}

	if len(hc.Spec.Networking.ServiceNetwork) > 0 {
		networks["spec.networking.ServiceNetwork"] = hc.Spec.Networking.ServiceNetwork[0].CIDR.String()
	}

	if len(hc.Spec.Networking.MachineNetwork) > 0 {
		networks["spec.networking.MachineNetwork"] = hc.Spec.Networking.MachineNetwork[0].CIDR.String()
	}

	advAddr, fieldErr := findAdvertiseAddress(hc)
	if fieldErr != nil {
		errs = append(errs, fieldErr)
		return errs
	}

	for fieldPath, cidr := range networks {
		network, err := netip.ParsePrefix(cidr)
		if err != nil {
			errs = append(errs, field.Invalid(field.NewPath(fieldPath),
				ptr.To(cidr),
				fmt.Sprintf("error parsing field %s prefix: %v", fieldPath, err),
			))
		}

		if network.Contains(advAddr) {
			errs = append(errs, field.Invalid(field.NewPath(fieldPath),
				ptr.To(cidr),
				fmt.Sprintf("the field %s with content %s overlaps with the defined AdvertiseAddress %s prefix: %v", fieldPath, cidr, advAddr.String(), err),
			))
		}
	}
	return errs
}

// Validate that the nodeport IP is not within the ServiceNetwork CIDR.
func validateNodePortVsServiceNetwork(hc *hyperv1.HostedCluster) field.ErrorList {
	var errs field.ErrorList

	ip, err := getNodePortIP(hc)
	if err != nil {
		errs = append(errs, err)
	}
	if ip != nil {
		// Validate that the nodeport IP is not within the ServiceNetwork CIDR.
		for _, cidr := range hc.Spec.Networking.ServiceNetwork {
			netCIDR := (net.IPNet)(cidr.CIDR)
			if netCIDR.Contains(ip) {
				errs = append(errs, field.Invalid(field.NewPath("spec.networking.ServiceNetwork"), cidr.CIDR.String(), fmt.Sprintf("Nodeport IP is within the service network range: %s is within %s", ip, cidr.CIDR.String())))
			}
		}
	}
	return errs
}

// parseNodePortRange parses a ServiceNodePortRange string like "30000-32767" into min/max values.
// This range defines which ports on worker nodes are available for NodePort services.
// The range is configurable per cluster via spec.configuration.network.serviceNodePortRange,
// with a default of 30000-32767 (following Kubernetes standard).
func parseNodePortRange(rangeStr string) (min, max int32, err error) {
	if rangeStr == "" {
		return 30000, 32767, nil // Default range
	}

	parts := strings.Split(rangeStr, "-")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid range format: %s", rangeStr)
	}

	minVal, err := strconv.ParseInt(parts[0], 10, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid minimum port: %s", parts[0])
	}

	maxVal, err := strconv.ParseInt(parts[1], 10, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid maximum port: %s", parts[1])
	}

	minPort, maxPort := int32(minVal), int32(maxVal)
	if minPort > maxPort {
		return 0, 0, fmt.Errorf("invalid range: minimum port %d must be less than or equal to maximum port %d", minPort, maxPort)
	}
	return minPort, maxPort, nil
}

// validateNodePortPortRange validates that NodePort.Port is within the configured ServiceNodePortRange.
//
// NodePort services expose applications on worker nodes using a specific port. The available port range
// is controlled by the kube-apiserver's --service-node-port-range flag, which prevents conflicts with
// system services and other applications running on nodes.
//
// This validation ensures:
// 1. Specified ports fall within the cluster's configured range (preventing kube-apiserver rejection)
// 2. Port 0 (dynamic assignment) is always allowed (kube-apiserver will auto-assign from valid range)
// 3. Early feedback to users instead of late failure during cluster provisioning
//
// The range is configurable via spec.configuration.network.serviceNodePortRange, defaulting to
// the Kubernetes standard of 30000-32767.
func validateNodePortPortRange(hc *hyperv1.HostedCluster) field.ErrorList {
	var errs field.ErrorList

	// Get the configured NodePort range for this cluster
	nodePortRange := ""
	if hc.Spec.Configuration != nil && hc.Spec.Configuration.Network != nil {
		nodePortRange = hc.Spec.Configuration.Network.ServiceNodePortRange
	}
	if nodePortRange == "" {
		nodePortRange = config.DefaultServiceNodePortRange
	}

	// Parse the range
	minPort, maxPort, err := parseNodePortRange(nodePortRange)
	if err != nil {
		errs = append(errs, field.Invalid(
			field.NewPath("spec.configuration.network.serviceNodePortRange"),
			nodePortRange,
			fmt.Sprintf("invalid ServiceNodePortRange format: %v", err)))
		return errs
	}

	// Validate NodePort.Port against the configured range
	for idx, svc := range hc.Spec.Services {
		if svc.Service == hyperv1.APIServer && svc.Type == hyperv1.NodePort && svc.NodePort != nil {
			port := svc.NodePort.Port
			if port > 0 && (port < minPort || port > maxPort) {
				errs = append(errs, field.Invalid(
					field.NewPath(fmt.Sprintf("spec.services[%d].nodePort.port", idx)),
					port,
					fmt.Sprintf("port must be within the configured range %d-%d, or omitted for dynamic assignment", minPort, maxPort)))
			}
		}
	}
	return errs
}

func validateSliceNetworkCIDRs(hc *hyperv1.HostedCluster) field.ErrorList {
	var cidrEntries []cidrEntry

	for _, cidr := range hc.Spec.Networking.MachineNetwork {
		ce := cidrEntry{(net.IPNet)(cidr.CIDR), *field.NewPath("spec.networking.MachineNetwork")}
		cidrEntries = append(cidrEntries, ce)
	}
	for _, cidr := range hc.Spec.Networking.ServiceNetwork {
		ce := cidrEntry{(net.IPNet)(cidr.CIDR), *field.NewPath("spec.networking.ServiceNetwork")}
		cidrEntries = append(cidrEntries, ce)
	}
	for _, cidr := range hc.Spec.Networking.ClusterNetwork {
		ce := cidrEntry{(net.IPNet)(cidr.CIDR), *field.NewPath("spec.networking.ClusterNetwork")}
		cidrEntries = append(cidrEntries, ce)
	}

	if hc.Spec.Networking.NetworkType == hyperv1.OVNKubernetes &&
		hc.Spec.OperatorConfiguration != nil && hc.Spec.OperatorConfiguration.ClusterNetworkOperator != nil &&
		hc.Spec.OperatorConfiguration.ClusterNetworkOperator.OVNKubernetesConfig != nil {
		ovnKubeConfig := hc.Spec.OperatorConfiguration.ClusterNetworkOperator.OVNKubernetesConfig
		ovnBasePath := []string{"spec", "operatorConfiguration", "clusterNetworkOperator", "ovnKubernetesConfig"}
		if ovnKubeConfig.IPv4 != nil {
			cidrEntries = appendCIDREntry(cidrEntries, ovnKubeConfig.IPv4.InternalJoinSubnet, append(ovnBasePath, "ipv4", "internalJoinSubnet")...)
			cidrEntries = appendCIDREntry(cidrEntries, ovnKubeConfig.IPv4.InternalTransitSwitchSubnet, append(ovnBasePath, "ipv4", "internalTransitSwitchSubnet")...)
		}
		cidrEntries = appendCIDREntry(cidrEntries, ovnKubeConfig.V4InternalSubnet, append(ovnBasePath, "v4InternalSubnet")...)
		cidrEntries = appendCIDREntry(cidrEntries, ovnKubeConfig.V6InternalSubnet, append(ovnBasePath, "v6InternalSubnet")...)
	}

	if hc.Spec.Networking.NetworkType == hyperv1.OVNKubernetes {
		var ipv4JoinSubnet string
		if hc.Spec.OperatorConfiguration != nil && hc.Spec.OperatorConfiguration.ClusterNetworkOperator != nil &&
			hc.Spec.OperatorConfiguration.ClusterNetworkOperator.OVNKubernetesConfig != nil &&
			hc.Spec.OperatorConfiguration.ClusterNetworkOperator.OVNKubernetesConfig.IPv4 != nil {
			ipv4JoinSubnet = hc.Spec.OperatorConfiguration.ClusterNetworkOperator.OVNKubernetesConfig.IPv4.InternalJoinSubnet
		}
		// The reconciler defaults KubeVirt IPv4 internal subnet to avoid collision
		// with the management cluster; include the effective value so overlaps are caught at admission time.
		if ipv4JoinSubnet == "" && hc.Spec.Platform.Type == hyperv1.KubevirtPlatform {
			_, cidr, err := net.ParseCIDR(hyperv1.KubevirtDefaultV4InternalSubnet)
			if err == nil {
				ce := cidrEntry{*cidr, *field.NewPath("spec", "operatorConfiguration", "clusterNetworkOperator", "ovnKubernetesConfig", "ipv4", "v4InternalSubnet (default)")}
				cidrEntries = append(cidrEntries, ce)
			}
		}

		var ipv6JoinSubnet, ipv6TransitSubnet string
		if hc.Spec.OperatorConfiguration != nil && hc.Spec.OperatorConfiguration.ClusterNetworkOperator != nil &&
			hc.Spec.OperatorConfiguration.ClusterNetworkOperator.OVNKubernetesConfig != nil {
			ipv6JoinSubnet = hc.Spec.OperatorConfiguration.ClusterNetworkOperator.OVNKubernetesConfig.IPv6.InternalJoinSubnet
			ipv6TransitSubnet = hc.Spec.OperatorConfiguration.ClusterNetworkOperator.OVNKubernetesConfig.IPv6.InternalTransitSwitchSubnet
		}
		// The reconciler defaults KubeVirt IPv6 join subnet to avoid collision with the
		// management cluster; include the effective value so overlaps are caught at admission time.
		if ipv6JoinSubnet == "" && hc.Spec.Platform.Type == hyperv1.KubevirtPlatform {
			ipv6JoinSubnet = hyperv1.KubevirtDefaultV6InternalJoinSubnet
		}
		if ipv6JoinSubnet != "" {
			_, cidr, err := net.ParseCIDR(ipv6JoinSubnet)
			if err == nil {
				ce := cidrEntry{*cidr, *field.NewPath("spec", "operatorConfiguration", "clusterNetworkOperator", "ovnKubernetesConfig", "ipv6", "internalJoinSubnet")}
				cidrEntries = append(cidrEntries, ce)
			}
		}
		if ipv6TransitSubnet != "" {
			_, cidr, err := net.ParseCIDR(ipv6TransitSubnet)
			if err == nil {
				ce := cidrEntry{*cidr, *field.NewPath("spec", "operatorConfiguration", "clusterNetworkOperator", "ovnKubernetesConfig", "ipv6", "internalTransitSwitchSubnet")}
				cidrEntries = append(cidrEntries, ce)
			}
		}
	}
	return compareCIDREntries(cidrEntries)
}

func appendCIDREntry(entries []cidrEntry, cidrStr string, pathElements ...string) []cidrEntry {
	if cidrStr == "" || len(pathElements) == 0 {
		return entries
	}
	_, cidr, err := net.ParseCIDR(cidrStr)
	if err != nil {
		return entries
	}
	return append(entries, cidrEntry{*cidr, *field.NewPath(pathElements[0], pathElements[1:]...)})
}

type cidrEntry struct {
	net  net.IPNet
	path field.Path
}

func cidrsOverlap(net1 *net.IPNet, net2 *net.IPNet) error {
	if net1.Contains(net2.IP) || net2.Contains(net1.IP) {
		return fmt.Errorf("%s and %s", net1.String(), net2.String())
	}
	return nil
}

func compareCIDREntries(ce []cidrEntry) field.ErrorList {
	var errs field.ErrorList

	for o := range ce {
		for i := o + 1; i < len(ce); i++ {
			if err := cidrsOverlap(&ce[o].net, &ce[i].net); err != nil {
				errs = append(errs, field.Invalid(&ce[o].path, ce[o].net.String(), fmt.Sprintf("%s and %s overlap: %s", ce[o].path.String(), ce[i].path.String(), err)))
			}
		}
	}
	return errs
}

const (
	oidcDocumentsFinalizer         = "hypershift.io/aws-oidc-discovery"
	serviceAccountSigningKeySecret = "sa-signing-key"
	serviceSignerPublicKey         = "service-account.pub"
)

func (r *HostedClusterReconciler) reconcileOIDCDocumentsWithStatus(ctx context.Context, hcluster *hyperv1.HostedCluster, reconcileFunc func() error) error {
	if err := reconcileFunc(); err != nil {
		meta.SetStatusCondition(&hcluster.Status.Conditions, metav1.Condition{
			Type:               string(hyperv1.ValidOIDCConfiguration),
			Status:             metav1.ConditionFalse,
			Reason:             hyperv1.OIDCConfigurationInvalidReason,
			ObservedGeneration: hcluster.Generation,
			Message:            err.Error(),
		})
		if statusErr := r.Client.Status().Update(ctx, hcluster); statusErr != nil {
			return fmt.Errorf("failed to reconcile OIDC documents: %w, failed to update status: %w", err, statusErr)
		}
		return fmt.Errorf("failed to reconcile OIDC documents: %w", err)
	}
	meta.SetStatusCondition(&hcluster.Status.Conditions, metav1.Condition{
		Type:               string(hyperv1.ValidOIDCConfiguration),
		Status:             metav1.ConditionTrue,
		Reason:             hyperv1.AsExpectedReason,
		ObservedGeneration: hcluster.Generation,
		Message:            "OIDC configuration is valid",
	})
	if err := r.Client.Status().Update(ctx, hcluster); err != nil {
		return fmt.Errorf("failed to update OIDC status: %w", err)
	}
	return nil
}

func oidcDocumentGenerators() map[string]oidc.OIDCDocumentGeneratorFunc {
	return map[string]oidc.OIDCDocumentGeneratorFunc{
		"/.well-known/openid-configuration": oidc.GenerateConfigurationDocument,
		oidc.JWKSURI:                        oidc.GenerateJWKSDocument,
	}
}

func (r *HostedClusterReconciler) reconcileAWSOIDCDocuments(ctx context.Context, log logr.Logger, hcluster *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane) error {
	if hcp.Status.KubeConfig == nil {
		return nil
	}

	// Skip creating documents if a service account signer key was set. Although technically it is possible for us
	// to use a specified service account signing key and still create discovery documents, the presence of the
	// signing key is what will indicate that the documents are generated and stored elsewhere.
	if hcluster.Spec.ServiceAccountSigningKey != nil && hcluster.Spec.ServiceAccountSigningKey.Name != "" {
		return nil
	}

	// We use the presence of the finalizer to short-circuit the document upload to avoid
	// constantly re-uploading it.
	if controllerutil.ContainsFinalizer(hcluster, oidcDocumentsFinalizer) {
		return nil
	}

	if r.OIDCStorageProviderS3BucketName == "" || r.S3Client == nil {
		return errors.New("hypershift wasn't configured with a S3 bucket or credentials, this makes it unable to set up OIDC for AWS clusters. Please install hypershift with the --oidc-storage-provider-s3-bucket-name, --oidc-storage-provider-s3-region and --oidc-storage-provider-s3-credentials flags set. The bucket must pre-exist and the credentials must be authorized to write into it")
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: hcp.Namespace,
			Name:      serviceAccountSigningKeySecret,
		},
	}
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(secret), secret); err != nil {
		return fmt.Errorf("failed to get controlplane service account signing key %q: %w", client.ObjectKeyFromObject(secret), err)
	}

	if !sets.StringKeySet(secret.Data).HasAll(serviceSignerPublicKey) {
		return fmt.Errorf("controlplane service account signing key secret %q missing required key %s", client.ObjectKeyFromObject(secret), serviceSignerPublicKey)
	}

	params := oidc.OIDCGeneratorParams{
		IssuerURL: hcp.Spec.IssuerURL,
		PubKey:    secret.Data[serviceSignerPublicKey],
	}

	for path, generator := range oidcDocumentGenerators() {
		bodyReader, err := generator(params)
		if err != nil {
			return fmt.Errorf("failed to generate OIDC document %s: %w", path, err)
		}
		_, err = r.S3Client.PutObject(ctx, &s3.PutObjectInput{
			Body:   bodyReader,
			Bucket: aws.String(r.OIDCStorageProviderS3BucketName),
			Key:    aws.String(hcluster.Spec.InfraID + path),
		})
		if err != nil {
			wrapped := fmt.Errorf("failed to upload %s to the %s s3 bucket", path, r.OIDCStorageProviderS3BucketName)
			var nsbErr *s3types.NoSuchBucket
			if errors.As(err, &nsbErr) {
				wrapped = fmt.Errorf("%w: NoSuchBucket: this could be a misconfiguration of the hypershift operator; check the --oidc-storage-provider-s3-bucket-name flag", wrapped)
			} else {
				// Generally, the underlying message from AWS has unique per-request
				// info not suitable for publishing as condition messages, so just
				// return the code. If other specific error types can be handled, add
				// new switch cases and try to provide more actionable info to the
				// user.
				log.Error(err, "failed to upload OIDC document to S3", "path", path, "bucket", r.OIDCStorageProviderS3BucketName)
				wrapped = fmt.Errorf("%w: aws returned an error", wrapped)
			}
			return wrapped
		}
	}

	hcluster.Finalizers = append(hcluster.Finalizers, oidcDocumentsFinalizer)
	if err := r.Client.Update(ctx, hcluster); err != nil {
		return fmt.Errorf("failed to update the hosted cluster after adding the %s finalizer: %w", oidcDocumentsFinalizer, err)
	}

	log.Info("Successfully uploaded the OIDC documents to the S3 bucket")

	return nil
}

func (r *HostedClusterReconciler) cleanupOIDCBucketData(ctx context.Context, log logr.Logger, hcluster *hyperv1.HostedCluster) error {
	if !controllerutil.ContainsFinalizer(hcluster, oidcDocumentsFinalizer) {
		return nil
	}

	if r.OIDCStorageProviderS3BucketName == "" || r.S3Client == nil {
		return fmt.Errorf("hypershift wasn't configured with AWS credentials and a bucket, can not clean up OIDC documents from bucket. Please either set those up or clean up manually and then remove the %s finalizer from the hosted cluster", oidcDocumentsFinalizer)
	}

	var objectsToDelete []s3types.ObjectIdentifier
	for path := range oidcDocumentGenerators() {
		objectsToDelete = append(objectsToDelete, s3types.ObjectIdentifier{
			Key: aws.String(hcluster.Spec.InfraID + path),
		})
	}

	if _, err := r.S3Client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
		Bucket: aws.String(r.OIDCStorageProviderS3BucketName),
		Delete: &s3types.Delete{Objects: objectsToDelete},
	}); err != nil {
		var nsbErr *s3types.NoSuchBucket
		if !errors.As(err, &nsbErr) {
			return fmt.Errorf("failed to delete OIDC objects from %s S3 bucket: %w", r.OIDCStorageProviderS3BucketName, err)
		}
	}

	controllerutil.RemoveFinalizer(hcluster, oidcDocumentsFinalizer)
	if err := r.Client.Update(ctx, hcluster); err != nil {
		return fmt.Errorf("failed to update hostedcluster after removing %s finalizer: %w", oidcDocumentsFinalizer, err)
	}

	log.Info("Successfully deleted the OIDC documents from the S3 bucket")
	return nil
}

func (r *HostedClusterReconciler) reconcileAWSResourceTags(ctx context.Context, hcluster *hyperv1.HostedCluster) error {
	if hcluster.Spec.Platform.AWS == nil {
		return nil
	}
	if hcluster.Spec.InfraID == "" {
		return nil
	}

	var existing *hyperv1.AWSClusterResourceTag
	for idx, tag := range hcluster.Spec.Platform.AWS.ResourceTags {
		if tag.Key == "kubernetes.io/cluster/"+hcluster.Spec.InfraID {
			existing = &hcluster.Spec.Platform.AWS.ResourceTags[idx]
			break
		}
	}
	if existing != nil && existing.Value == "owned" {
		return nil
	}

	if existing != nil {
		existing.Value = "owned"
	} else {
		hcluster.Spec.Platform.AWS.ResourceTags = append(hcluster.Spec.Platform.AWS.ResourceTags, hyperv1.AWSClusterResourceTag{
			Key:   "kubernetes.io/cluster/" + hcluster.Spec.InfraID,
			Value: "owned",
		})
	}

	if err := r.Client.Update(ctx, hcluster); err != nil {
		return fmt.Errorf("failed to update AWS resource tags: %w", err)
	}

	return nil
}

func (r *HostedClusterReconciler) lookupReleaseImage(ctx context.Context, hcluster *hyperv1.HostedCluster, releaseProvider releaseinfo.ProviderWithOpenShiftImageRegistryOverrides) (*releaseinfo.ReleaseImage, error) {
	pullSecretBytes, err := hyperutil.GetPullSecretBytes(ctx, r.Client, hcluster)
	if err != nil {
		return nil, err
	}
	// This resolves the control plane release, which may live in a private registry
	// the cluster pull secret does not cover.
	cpPullSecretBytes, err := pullsecret.ForHostedCluster(ctx, r.Client, hcluster, r.controlPlaneReleasePullSecretSourceKey(), pullSecretBytes)
	if err != nil {
		return nil, err
	}
	return releaseProvider.Lookup(ctx, imageregistry.HCControlPlaneReleaseImage(hcluster), cpPullSecretBytes)
}

func (r *HostedClusterReconciler) isAutoscalingNeeded(ctx context.Context, hcluster *hyperv1.HostedCluster) (bool, error) {
	nodePools, err := listNodePools(ctx, r.Client, hcluster.Namespace, hcluster.Name)
	if err != nil {
		return false, fmt.Errorf("failed to get nodePools by cluster name for cluster %q: %w", hcluster.Name, err)
	}
	for _, nodePool := range nodePools {
		if nodePool.Spec.AutoScaling != nil {
			return true, nil
		}
	}
	return false, nil
}

// isAWSNodeTerminationHandlerNeeded returns true if any NodePool has spot instances enabled.
// The AWS Node Termination Handler is needed to handle spot interruption events.
func (r *HostedClusterReconciler) isAWSNodeTerminationHandlerNeeded(ctx context.Context, hcluster *hyperv1.HostedCluster) (bool, error) {
	// Only needed for AWS platform
	if hcluster.Spec.Platform.Type != hyperv1.AWSPlatform {
		return false, nil
	}

	nodePools, err := listNodePools(ctx, r.Client, hcluster.Namespace, hcluster.Name)
	if err != nil {
		return false, fmt.Errorf("failed to get nodePools by cluster name for cluster %q: %w", hcluster.Name, err)
	}

	for _, nodePool := range nodePools {
		// Check API spec first - marketType: Spot
		if nodePool.Spec.Platform.AWS != nil &&
			nodePool.Spec.Platform.AWS.Placement != nil &&
			nodePool.Spec.Platform.AWS.Placement.MarketType == hyperv1.MarketTypeSpot {
			return true, nil
		}
		// Check annotation for backward compatibility (used for e2e testing)
		if nodePool.Annotations != nil {
			if _, ok := nodePool.Annotations["hypershift.openshift.io/enable-spot"]; ok {
				return true, nil
			}
		}
	}
	return false, nil
}

func (r *HostedClusterReconciler) syncKVLiveMigratableCondition(ctx context.Context, hcluster *hyperv1.HostedCluster) error {
	if hcluster.Spec.Platform.Type != hyperv1.KubevirtPlatform {
		return nil
	}
	nodePools, err := listNodePools(ctx, r.Client, hcluster.Namespace, hcluster.Name)
	if err != nil {
		return fmt.Errorf("failed to get node pools by cluster name for cluster %q: %w", hcluster.Name, err)
	}
	var nonMigratableNodePools []string
	for _, nodePool := range nodePools {
		lmNpCondition := FindNodePoolStatusCondition(nodePool.Status.Conditions, string(hyperv1.KubeVirtNodesLiveMigratable))
		if lmNpCondition != nil && lmNpCondition.Status == corev1.ConditionFalse {
			nonMigratableNodePools = append(nonMigratableNodePools, nodePool.Name)
		}
	}

	var lmHcCondition metav1.Condition

	if len(nonMigratableNodePools) == 0 {
		lmHcCondition = metav1.Condition{
			Type:               string(hyperv1.KubeVirtNodesLiveMigratable),
			Status:             metav1.ConditionTrue,
			Reason:             hyperv1.AsExpectedReason,
			Message:            hyperv1.AllIsWellMessage,
			ObservedGeneration: hcluster.Generation,
		}
	} else {
		lmHcCondition = metav1.Condition{
			Type:   string(hyperv1.KubeVirtNodesLiveMigratable),
			Status: metav1.ConditionFalse,
			Reason: hyperv1.KubeVirtNodesLiveMigratableReason,
			Message: fmt.Sprintf("Non-live-migratable node(s) have been found on the following NodePool(s) attached to "+
				"this Hosted Cluster: %s. It is recommended to use live-migratable nodes in order to improve cluster stability "+
				"and downtime. Check the reason for the non-live-migratability in the corresponding NodePool(s).",
				strings.Join(nonMigratableNodePools, ", ")),
			ObservedGeneration: hcluster.Generation,
		}
	}
	meta.SetStatusCondition(&hcluster.Status.Conditions, lmHcCondition)

	return nil
}

// isUpgrading returns
// 1) bool indicating whether the HostedCluster is upgrading
// 2) non-error message about the condition of the upgrade
// 3) error indicating that the upgrade is not allowed or we were not able to determine
func isUpgrading(hcluster *hyperv1.HostedCluster, releaseImage *releaseinfo.ReleaseImage) (bool, string, error) {
	if hcluster.Status.Version == nil || sameReleaseImage(hcluster.Status.Version.Desired.Image, imageregistry.HCControlPlaneReleaseImage(hcluster)) {
		// cluster is either installing or at the version requested by the spec, no upgrade in progress
		return false, "", nil
	}
	upgradeable := meta.FindStatusCondition(hcluster.Status.Conditions, string(hyperv1.ClusterVersionUpgradeable))
	if upgradeable == nil || upgradeable.Status == metav1.ConditionTrue {
		// CVO reports Upgradeable is true, upgrade is allowed to proceed
		return true, "", nil
	}

	// Check if the upgrade is being forced
	upgradeImage, exists := hcluster.Annotations[hyperv1.ForceUpgradeToAnnotation]
	if exists {
		if upgradeImage != imageregistry.HCControlPlaneReleaseImage(hcluster) {
			return true, "", fmt.Errorf("force upgrade annotation is present but does not match desired release image")
		} else {
			return true, "upgrade is forced by annotation", nil
		}
	}

	// Check if ControlPlaneRelease is set.  ControlPlaneRelease should be considered a forced upgrade.
	// No message is returned: the guest reports the data plane release, so a pinned
	// cluster takes this branch on every reconcile, and callers log the message.
	if hcluster.Spec.ControlPlaneRelease != nil {
		return true, "", nil
	}

	// Check if upgrade is a z-stream upgrade.  These are allowed even when Upgradeable is false
	currentTargetVersion, err := semver.Parse(hcluster.Status.Version.Desired.Version)
	if err != nil {
		return true, "", fmt.Errorf("cluster is %s=%s (%s: %s), and failed to parse the current target %s as a Semantic Version: %w", upgradeable.Type, upgradeable.Status, upgradeable.Reason, upgradeable.Message, hcluster.Status.Version.Desired.Version, err)
	}
	requestedVersion, err := semver.Parse(releaseImage.Version())
	if err != nil {
		return true, "", fmt.Errorf("failed to parse release image version: %w", err)
	}
	if requestedVersion.Major == currentTargetVersion.Major && requestedVersion.Minor == currentTargetVersion.Minor {
		// z-stream upgrades should be allowed even when ClusterVersionUpgradeable is false
		return true, "", nil
	}

	// Upgradeable is false and no exception criteria were met, cluster is not upgradable
	return true, "", fmt.Errorf("cluster version is not upgradeable")
}

func (r *HostedClusterReconciler) defaultIngressDomain(ctx context.Context) (string, error) {
	if !r.ManagementClusterCapabilities.Has(capabilities.CapabilityIngress) {
		return "", nil
	}
	ingress := &configv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cluster",
		},
	}
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(ingress), ingress); err != nil {
		return "", fmt.Errorf("failed to retrieve ingress: %w", err)
	}
	return ingress.Spec.Domain, nil
}

func (r *HostedClusterReconciler) defaultClusterIDsIfNeeded(ctx context.Context, hcluster *hyperv1.HostedCluster) error {
	// Default the ClusterID if unset
	needsUpdate := false
	if hcluster.Spec.ClusterID == "" {
		hcluster.Spec.ClusterID = uuid.NewString()
		needsUpdate = true
	}

	// Default the infraID if unset
	if hcluster.Spec.InfraID == "" {
		hcluster.Spec.InfraID = infraid.New(hcluster.Name)
		needsUpdate = true
	}

	if needsUpdate {
		if err := r.Update(ctx, hcluster); err != nil {
			return fmt.Errorf("failed to update hostedcluster after defaulting IDs: %w", err)
		}
	}
	return nil
}

func validateClusterID(hc *hyperv1.HostedCluster) error {
	if len(hc.Spec.ClusterID) > 0 {
		_, err := uuid.Parse(hc.Spec.ClusterID)
		if err != nil {
			return fmt.Errorf("cannot parse cluster ID %q: %w", hc.Spec.ClusterID, err)
		}
	}
	return nil
}

func (r *HostedClusterReconciler) reconcileServiceAccountSigningKey(ctx context.Context, hc *hyperv1.HostedCluster, targetNamespace string, createOrUpdate upsert.CreateOrUpdateFN) error {
	privateBytes, publicBytes, err := r.serviceAccountSigningKeyBytes(ctx, hc)
	if err != nil {
		return err
	}
	cpSigningKeySecret := controlplaneoperator.ServiceAccountSigningKeySecret(targetNamespace)
	_, err = createOrUpdate(ctx, r.Client, cpSigningKeySecret, func() error {
		// If the private and public keys are the same as the existing ones, do nothing
		if bytes.Equal(cpSigningKeySecret.Data[controlplaneoperator.ServiceSignerPrivateKey], privateBytes) &&
			bytes.Equal(cpSigningKeySecret.Data[controlplaneoperator.ServiceSignerPublicKey], publicBytes) {
			return nil
		}

		if cpSigningKeySecret.Data == nil {
			cpSigningKeySecret.Data = map[string][]byte{}
		}
		cpSigningKeySecret.Data[controlplaneoperator.ServiceSignerPrivateKey] = privateBytes
		cpSigningKeySecret.Data[controlplaneoperator.ServiceSignerPublicKey] = publicBytes
		return nil
	})
	return err
}

func (r *HostedClusterReconciler) validateServiceAccountSigningKey(ctx context.Context, hc *hyperv1.HostedCluster) error {
	// Skip if service account signing key is not set
	if hc.Spec.ServiceAccountSigningKey == nil || hc.Spec.ServiceAccountSigningKey.Name == "" {
		return nil
	}
	if hc.Spec.IssuerURL == "" {
		return fmt.Errorf("the IssuerURL must be set when specifying a service account signing key")
	}

	// Validate the service account signing key secret has a valid private key
	_, _, err := r.serviceAccountSigningKeyBytes(ctx, hc)
	return err
}

func (r *HostedClusterReconciler) serviceAccountSigningKeyBytes(ctx context.Context, hc *hyperv1.HostedCluster) ([]byte, []byte, error) {
	signingKeySecret := &corev1.Secret{}
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: hc.Namespace, Name: hc.Spec.ServiceAccountSigningKey.Name}, signingKeySecret); err != nil {
		return nil, nil, fmt.Errorf("failed to get hostedcluster ServiceAccountSigningKey secret %s: %w", hc.Spec.ServiceAccountSigningKey.Name, err)
	}
	if err := ensureReferencedResourceAnnotation(ctx, r.Client, hc.Name, signingKeySecret); err != nil {
		return nil, nil, fmt.Errorf("failed to set referenced resource annotation: %w", err)
	}
	privateKeyPEMBytes, hasKey := signingKeySecret.Data[hyperv1.ServiceAccountSigningKeySecretKey]
	if !hasKey {
		return nil, nil, fmt.Errorf("cannot find service account key %q in secret %s", hyperv1.ServiceAccountSigningKeySecretKey, signingKeySecret.Name)
	}
	privateKey, err := certs.PemToPrivateKey(privateKeyPEMBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot decode private key in secret %s: %w", signingKeySecret.Name, err)
	}
	publicKeyPEMBytes, err := certs.PublicKeyToPem(&privateKey.PublicKey)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot serialize public key from private key %s: %w", signingKeySecret.Name, err)
	}

	// Combine all public keys into a single PEM file.
	// kube-apiserver accepts multiple PEM-encoded keys in one file for token verification,
	// which enables key rotation by allowing tokens signed with the old key to still validate.
	combinedPublicKeys := publicKeyPEMBytes
	if oldPublicKeyPEMBytes, hasOldPublicKey := signingKeySecret.Data[hyperv1.ServiceAccountOldPublicKeySecretKey]; hasOldPublicKey {
		combinedPublicKeys = append(combinedPublicKeys, oldPublicKeyPEMBytes...)
	}

	return privateKeyPEMBytes, combinedPublicKeys, nil
}

func (r *HostedClusterReconciler) reconcileKubevirtPlatformDefaultSettings(ctx context.Context, hc *hyperv1.HostedCluster, createOrUpdate upsert.CreateOrUpdateFN, logger logr.Logger) error {
	if hc.Spec.Platform.Kubevirt == nil {
		hc.Spec.Platform.Kubevirt = &hyperv1.KubevirtPlatformSpec{}
	}

	if hc.Spec.Platform.Kubevirt.GenerateID == "" {
		hc.Spec.Platform.Kubevirt.GenerateID = utilrand.String(10)
	}
	// auto generate the basedomain by retrieving the default ingress *.apps dns.
	if hc.Spec.Platform.Kubevirt.BaseDomainPassthrough != nil && *hc.Spec.Platform.Kubevirt.BaseDomainPassthrough {
		if hc.Spec.DNS.BaseDomain == "" {
			kvInfraClient, err := r.KubevirtInfraClients.DiscoverKubevirtClusterClient(ctx, r.Client, hc.Spec.InfraID, hc.Spec.Platform.Kubevirt.Credentials, hc.Namespace, hc.Namespace)
			if err != nil {
				return err
			}
			// kubevirtInfraTempRoute is used to resolve the base domain of the infra cluster without accessing IngressController
			kubevirtInfraTempRoute := manifests.KubevirtInfraTempRoute(kvInfraClient.GetInfraNamespace())

			createOrUpdateProvider := upsert.New(r.EnableCIDebugOutput)
			_, err = createOrUpdateProvider.CreateOrUpdate(ctx, kvInfraClient.GetInfraClient(), kubevirtInfraTempRoute, func() error {
				return manifests.ReconcileKubevirtInfraTempRoute(kubevirtInfraTempRoute)
			})
			if err != nil {
				return fmt.Errorf("unable to create a temporary route to detect kubevirt platform base domain: %w", err)
			}

			host := kubevirtInfraTempRoute.Spec.Host
			if host != "" {
				hostParts := strings.Split(host, ".")
				baseDomain := strings.Join(hostParts[1:], ".")

				// For the KubeVirt platform, the basedomain can be autogenerated using
				// the *.apps domain of the management/infra hosting cluster
				// This makes the guest cluster's base domain a subdomain of the
				// hypershift infra/mgmt cluster's base domain.
				//
				// Example:
				//   Infra/Mgmt cluster's DNS
				//     Base: example.com
				//     Cluster: mgmt-cluster.example.com
				//     Apps:    *.apps.mgmt-cluster.example.com
				//   KubeVirt Guest cluster's DNS
				//     Base: apps.mgmt-cluster.example.com
				//     Cluster: guest.apps.mgmt-cluster.example.com
				//     Apps: *.apps.guest.apps.mgmt-cluster.example.com
				//
				// This is possible using OCP wildcard routes
				hc.Spec.DNS.BaseDomain = baseDomain

				if err := kvInfraClient.GetInfraClient().Delete(ctx, kubevirtInfraTempRoute); err != nil {
					return err
				}
			} else {
				return fmt.Errorf("unable to autodetect kubevirt platform base domain, temporary route is not giving a host value")
			}
		}
	}

	if hc.Spec.SecretEncryption == nil ||
		len(hc.Spec.SecretEncryption.Type) == 0 ||
		(hc.Spec.SecretEncryption.Type == hyperv1.AESCBC &&
			(hc.Spec.SecretEncryption.AESCBC == nil || len(hc.Spec.SecretEncryption.AESCBC.ActiveKey.Name) == 0)) {

		logger.Info("no etcd encryption key configuration found; adding", "hostedCluster name", hc.Name, "hostedCluster namespace", hc.Namespace)
		etcdEncSec := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: hc.Namespace,
				Name:      hc.Name + etcdEncKeyPostfix,
			},
		}

		_, err := createOrUpdate(ctx, r.Client, etcdEncSec, func() error {
			// don't override existing key just in case something weird happened
			_, exists := etcdEncSec.Data[hyperv1.AESCBCKeySecretKey]
			if exists {
				return nil
			}

			generatedKey := make([]byte, 32)
			_, err := rand.Read(generatedKey)
			if err != nil {
				return fmt.Errorf("failed to generate the etcd encryption key; %w", err)
			}

			if etcdEncSec.Data == nil {
				etcdEncSec.Data = map[string][]byte{}
			}
			etcdEncSec.Data[hyperv1.AESCBCKeySecretKey] = generatedKey
			etcdEncSec.Type = corev1.SecretTypeOpaque

			ownerRef := config.OwnerRefFrom(hc)
			ownerRef.ApplyTo(etcdEncSec)
			return nil
		})
		if err != nil {
			return fmt.Errorf("failed to create ETCD SecretEncryption key for KubeVirt platform HostedCluster: %w", err)
		}

		hc.Spec.SecretEncryption = &hyperv1.SecretEncryptionSpec{
			Type: hyperv1.AESCBC,
			AESCBC: &hyperv1.AESCBCSpec{
				ActiveKey: corev1.LocalObjectReference{
					Name: etcdEncSec.Name,
				},
			},
		}
	}

	// Reconcile management infrastructure annotation
	if _, exists := hc.Annotations[hyperv1.ManagementPlatformAnnotation]; !exists {
		if hc.Annotations == nil {
			hc.Annotations = map[string]string{}
		}
		mgmtInfraKey := client.ObjectKey{Name: "cluster"}
		mgmtInfra := &configv1.Infrastructure{}

		if err := r.Get(ctx, mgmtInfraKey, mgmtInfra); err != nil {
			return fmt.Errorf("failed to get infrastructure.config.openshift.io status: %w", err)
		}
		if mgmtInfra.Status.PlatformStatus != nil {
			mgmtPlatformType := mgmtInfra.Status.PlatformStatus.Type
			hc.Annotations[hyperv1.ManagementPlatformAnnotation] = string(mgmtPlatformType)
			if err := r.Client.Update(ctx, hc); err != nil {
				return fmt.Errorf("failed to update hostedcluster %s annotation: %w", hc.Name, err)
			}
		}
	}

	return nil
}

func (r *HostedClusterReconciler) reconcilePlatformDefaultSettings(ctx context.Context, hc *hyperv1.HostedCluster, createOrUpdate upsert.CreateOrUpdateFN, logger logr.Logger) error {
	switch hc.Spec.Platform.Type {
	case hyperv1.KubevirtPlatform:
		return r.reconcileKubevirtPlatformDefaultSettings(ctx, hc, createOrUpdate, logger)
	}
	return nil
}

func (r *HostedClusterReconciler) getARNFromSecret(ctx context.Context, hcName, name, namespace string) (string, error) {
	creds := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(creds), creds); err != nil {
		return "", fmt.Errorf("failed to get secret: %w", err)
	}
	if err := ensureReferencedResourceAnnotation(ctx, r.Client, hcName, creds); err != nil {
		return "", fmt.Errorf("failed to set referenced resource annotation: %w", err)
	}
	credContent, err := ini.Load(creds.Data["credentials"])
	if err != nil {
		return "", fmt.Errorf("cannot parse credentials: %w", err)
	}
	return credContent.Section("default").Key("role_arn").String(), nil
}

func (r *HostedClusterReconciler) dereferenceAWSRoles(ctx context.Context, hcName string, rolesRef *hyperv1.AWSRolesRef, ns string) error {
	if strings.HasPrefix(rolesRef.NodePoolManagementARN, "arn-from-secret::") {
		secretName := strings.TrimPrefix(rolesRef.NodePoolManagementARN, "arn-from-secret::")
		arn, err := r.getARNFromSecret(ctx, hcName, secretName, ns)
		if err != nil {
			return fmt.Errorf("failed to get ARN from secret %s/%s: %w", ns, secretName, err)
		}
		rolesRef.NodePoolManagementARN = arn
	}

	if strings.HasPrefix(rolesRef.ControlPlaneOperatorARN, "arn-from-secret::") {
		secretName := strings.TrimPrefix(rolesRef.ControlPlaneOperatorARN, "arn-from-secret::")
		arn, err := r.getARNFromSecret(ctx, hcName, secretName, ns)
		if err != nil {
			return fmt.Errorf("failed to get ARN from secret %s/%s: %w", ns, secretName, err)
		}
		rolesRef.ControlPlaneOperatorARN = arn
	}

	if strings.HasPrefix(rolesRef.KubeCloudControllerARN, "arn-from-secret::") {
		secretName := strings.TrimPrefix(rolesRef.KubeCloudControllerARN, "arn-from-secret::")
		arn, err := r.getARNFromSecret(ctx, hcName, secretName, ns)
		if err != nil {
			return fmt.Errorf("failed to get ARN from secret %s/%s: %w", ns, secretName, err)
		}
		rolesRef.KubeCloudControllerARN = arn
	}

	return nil
}

type DashboardTemplateData struct {
	Name                  string
	Namespace             string
	ID                    string
	ControlPlaneNamespace string
}

func (r *HostedClusterReconciler) reconcileMonitoringDashboard(ctx context.Context, createOrUpdate upsert.CreateOrUpdateFN, hc *hyperv1.HostedCluster) error {
	log := ctrl.LoggerFrom(ctx)
	dashboardTemplate := manifests.MonitoringDashboardTemplate(r.OperatorNamespace)
	if err := r.Get(ctx, client.ObjectKeyFromObject(dashboardTemplate), dashboardTemplate); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("WARNING: monitoring dashboard template is not found. No dashboard will be generated")
			return nil
		}
		return fmt.Errorf("failed to read monitoring dashboard template: %w", err)
	}
	dashboard := dashboardTemplate.Data["template"]
	varsToReplace := map[string]string{
		"__NAME__":                    hc.Name,
		"__NAMESPACE__":               hc.Namespace,
		"__CONTROL_PLANE_NAMESPACE__": pkgmanifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name),
		"__CLUSTER_ID__":              hc.Spec.ClusterID,
	}
	for k, v := range varsToReplace {
		dashboard = strings.ReplaceAll(dashboard, k, v)
	}

	dashboardCM := manifests.MonitoringDashboard(hc.Namespace, hc.Name)
	if _, err := createOrUpdate(ctx, r.Client, dashboardCM, func() error {
		if dashboardCM.Labels == nil {
			dashboardCM.Labels = map[string]string{}
		}
		dashboardCM.Labels["console.openshift.io/dashboard"] = "true"

		if dashboardCM.Data == nil {
			dashboardCM.Data = map[string]string{}
		}
		dashboardCM.Data["hostedcluster-dashboard.json"] = dashboard
		return nil
	}); err != nil {
		return fmt.Errorf("failed to reconcile monitoring dashboard: %w", err)
	}
	return nil
}

func (r *HostedClusterReconciler) effectiveMetricsSet(monitoring hyperv1.MonitoringSpec) metrics.MetricsSet {
	if monitoring.MetricsSet != "" {
		return metrics.MetricsSet(monitoring.MetricsSet)
	}
	return r.MetricsSet
}

// effectiveGMPMonitoring returns whether a hosted control plane should use GMP monitoring. GMP is only
// used when the CPO image declares support, so the components rendered by the hypershift-operator and
// the CPO always emit monitors for the same API group. EnableGMPMonitoring is a management-cluster-wide
// operator flag, not derived from the HostedCluster spec, so the platform is checked here as well: GMP
// is GCP-only, and without this check the flag would also apply to non-GCP platforms sharing the
// management cluster.
func (r *HostedClusterReconciler) effectiveGMPMonitoring(log logr.Logger, platform hyperv1.PlatformType, controlPlaneOperatorImageLabels map[string]string, controlPlaneOperatorImageLabelsResolved bool) bool {
	if !r.EnableGMPMonitoring {
		return false
	}
	if platform != hyperv1.GCPPlatform {
		return false
	}
	// controlPlaneOperatorImageLabels normally reflects what the resolved CPO image actually
	// declares, but hyperv1.ControlPlaneOperatorImageLabelsAnnotation lets a HostedCluster
	// override it, bypassing this image-derived support check entirely. An old/pre-GMP CPO
	// handed --enable-gmp-monitoring through that escape hatch would reject the unknown flag
	// and crash-loop; acceptable for a deliberate test override, but worth knowing before using it.
	if _, supported := controlPlaneOperatorImageLabels[controlPlaneOperatorSupportsGMPMonitoringLabel]; !supported {
		// controlPlaneOperatorImageLabelsResolved is false when the image lookup itself failed
		// (e.g. a pull secret outage); operator deployments are blocked in that case, so the log
		// would be noise. A resolved-but-nil/empty map means the image was fetched successfully
		// and genuinely declares no labels, which is worth logging like any other unsupported case.
		// V(1): this fires every reconcile per HostedCluster, which would be noisy at fleet scale
		// during the rollout window before a HostedCluster's CPO image carries the label.
		if controlPlaneOperatorImageLabelsResolved {
			log.V(1).Info("GMP monitoring is enabled but the control plane operator image does not support it, using monitoring.coreos.com resources")
		}
		return false
	}
	return true
}

// reconcileSREMetricsConfig loads the SRE metrics configuration (avoids parsing if the content is the same)
// and ensures that it is synced to the hosted control plane
func (r *HostedClusterReconciler) reconcileSREMetricsConfig(ctx context.Context, createOrUpdate upsert.CreateOrUpdateFN, hcp *hyperv1.HostedControlPlane) error {
	log := ctrl.LoggerFrom(ctx)
	if r.effectiveMetricsSet(hcp.Spec.Monitoring) != metrics.MetricsSetSRE {
		return nil
	}
	log.Info("Reconciling SRE metrics configuration")
	cm := metrics.SREMetricsSetConfigurationConfigMap(r.OperatorNamespace)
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
	destinationCM := metrics.SREMetricsSetConfigurationConfigMap(hcp.Namespace)
	ownerRef := config.OwnerRefFrom(hcp)
	if _, err := createOrUpdate(ctx, r.Client, destinationCM, func() error {
		ownerRef.ApplyTo(destinationCM)
		destinationCM.Data = cm.Data
		return nil
	}); err != nil {
		return fmt.Errorf("failed to update hosted cluster SRE metrics configuration: %w", err)
	}
	return nil
}

func getNodePortIP(hcluster *hyperv1.HostedCluster) (net.IP, *field.Error) {
	for idx, svc := range hcluster.Spec.Services {
		if svc.Service == hyperv1.APIServer && svc.Type == hyperv1.NodePort {
			if svc.NodePort == nil {
				return nil, field.Required(field.NewPath(fmt.Sprintf("spec.Services[%v].NodePort", idx)), "Nodeport can not be empty")
			}
			return net.ParseIP(svc.NodePort.Address), nil
		}
	}
	return nil, nil
}

func ensureReferencedResourceAnnotation(ctx context.Context, client client.Client, hcName string, obj client.Object) error {
	if obj.GetNamespace() == "" {
		panic("program error: ensureReferencedResourceAnnotation called on cluster-scoped object")
	}
	existing := obj.GetAnnotations()
	if existing == nil {
		existing = map[string]string{}
	}
	key := k8sutil.ReferencedResourceAnnotationPrefix + hcName
	if _, ok := existing[key]; ok {
		return nil
	}
	existing[key] = "true"
	obj.SetAnnotations(existing)
	if err := client.Update(ctx, obj); err != nil {
		return err
	}
	return nil
}

func ensureHostedResourcesAreEmpty(ctx context.Context, crclient client.Client, hcluster *hyperv1.HostedCluster, obj client.Object) error {
	if !azureutil.IsAroHCPByHC(hcluster) || !k8sutil.HasAnnotationWithValue(obj, hyperv1.HostedClusterSourcedAnnotation, "true") {
		return nil
	}
	var cm corev1.Secret
	if err := crclient.Get(ctx, client.ObjectKey{Namespace: hcluster.Namespace, Name: obj.GetName()}, &cm); err != nil {
		return fmt.Errorf("failed to retrieve secret %s: %w", obj.GetName(), err)
	}
	if len(cm.Data) != 0 || len(cm.StringData) != 0 {
		return fmt.Errorf("secret %s is not empty. Secrets annotated with %s must be empty", cm.GetName(), hyperv1.HostedClusterSourcedAnnotation)
	}
	return nil
}

func isAPIServerRoute(hcluster *hyperv1.HostedCluster) bool {
	for _, svc := range hcluster.Spec.Services {
		if svc.Service == hyperv1.APIServer {
			return svc.Type == hyperv1.Route
		}
	}
	return false
}

// FindStatusCondition finds the conditionType in conditions.
func FindNodePoolStatusCondition(conditions []hyperv1.NodePoolCondition, conditionType string) *hyperv1.NodePoolCondition {
	for i := range conditions {
		if conditions[i].Type == conditionType {
			return &conditions[i]
		}
	}

	return nil
}

// reconcileAdditionalTrustBundle reconciles the HostedControlPlane AdditionalTrustBundle ConfigMap by resolving
// the source reference from the HostedCluster and syncing the CM in the control plane namespace.
func (r *HostedClusterReconciler) reconcileAdditionalTrustBundle(ctx context.Context, hcluster *hyperv1.HostedCluster, createOrUpdate upsert.CreateOrUpdateFN, controlPlaneNamespace string) error {
	dest := controlplaneoperator.UserCABundle(controlPlaneNamespace)
	if hcluster.Spec.AdditionalTrustBundle == nil {
		// If the HostedCluster has no additional trust bundle, delete the destination ConfigMap if it exists
		if _, err := k8sutil.DeleteIfNeeded(ctx, r.Client, dest); err != nil {
			return fmt.Errorf("failed to delete unused additionalTrustBundle: %w", err)
		}
		return nil
	}

	var src corev1.ConfigMap
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: hcluster.Namespace, Name: hcluster.Spec.AdditionalTrustBundle.Name}, &src)
	if err != nil {
		return fmt.Errorf("failed to get hostedcluster AdditionalTrustBundle ConfigMap %s: %w", hcluster.Spec.AdditionalTrustBundle.Name, err)
	}
	if err := ensureReferencedResourceAnnotation(ctx, r.Client, hcluster.Name, &src); err != nil {
		return fmt.Errorf("failed to set referenced resource annotation: %w", err)
	}
	_, err = createOrUpdate(ctx, r.Client, dest, func() error {
		srcData, srcHasData := src.Data["ca-bundle.crt"]
		if !srcHasData {
			return fmt.Errorf("hostedcluster AdditionalTrustBundle configmap %q must have a ca-bundle.crt key", src.Name)
		}
		if dest.Data == nil {
			dest.Data = map[string]string{}
		}
		dest.Data["ca-bundle.crt"] = srcData
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to reconcile controlplane AdditionalTrustBundle configmap: %w", err)
	}

	return nil
}

// reconcileCAPIFinalizers adds or removes finalizers from CAPI deployments managed by the controller.
func (r *HostedClusterReconciler) reconcileCAPIFinalizers(ctx context.Context, hc *hyperv1.HostedCluster, remove bool) error {
	log := ctrl.LoggerFrom(ctx)

	if _, exists := hc.Annotations[hyperv1.DisableMachineManagement]; exists {
		log.Info("hosted cluster has machine management disabled, skipping CAPI finalizers")
		return nil
	}

	namespace := pkgmanifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name)

	for _, name := range cpconst.CAPIComponents {
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
			},
		}

		if err := r.Get(ctx, client.ObjectKeyFromObject(deployment), deployment); err != nil {
			if !apierrors.IsNotFound(err) {
				return fmt.Errorf("failed to get CAPI deployment: %w", err)
			}
			// if the deployment is not found, skip it.
			continue
		}

		update := false
		if remove {
			if controllerutil.ContainsFinalizer(deployment, cpconst.ControlPlaneComponentFinalizer) {
				log.Info("Removing finalizer from CAPI deployment", "deployment", deployment.Name)
				update = controllerutil.RemoveFinalizer(deployment, cpconst.ControlPlaneComponentFinalizer)
			}
		} else {
			if !controllerutil.ContainsFinalizer(deployment, cpconst.ControlPlaneComponentFinalizer) {
				log.Info("adding finalizer to CAPI deployment")
				update = controllerutil.AddFinalizer(deployment, cpconst.ControlPlaneComponentFinalizer)
			}
		}

		if update {
			if err := r.Update(ctx, deployment); err != nil {
				return fmt.Errorf("error adding finalizer to CAPI deployment: %w", err)
			}
		}
	}

	return nil
}

// computeEndpointServiceCondition is a platform-agnostic helper that aggregates conditions
// from endpoint service resources. It iterates over the provided conditions, finds matching
// conditions by type, and returns a summary condition. This can be used by any platform
// (e.g., GCP PSC, Azure Private Link Service) that follows the same pattern.
func computeEndpointServiceCondition(resourceConditions [][]metav1.Condition, conditionType hyperv1.ConditionType, errorReason, successReason, notFoundMessage string) metav1.Condition {
	var messages []string
	var matched []metav1.Condition

	for _, conditions := range resourceConditions {
		condition := meta.FindStatusCondition(conditions, string(conditionType))
		if condition != nil {
			matched = append(matched, *condition)

			if condition.Status == metav1.ConditionFalse {
				messages = append(messages, condition.Message)
			}
		}
	}

	if len(matched) == 0 {
		return metav1.Condition{
			Type:    string(conditionType),
			Status:  metav1.ConditionUnknown,
			Reason:  hyperv1.StatusUnknownReason,
			Message: notFoundMessage,
		}
	}

	if len(messages) > 0 {
		return metav1.Condition{
			Type:    string(conditionType),
			Status:  metav1.ConditionFalse,
			Reason:  errorReason,
			Message: strings.Join(messages, "; "),
		}
	}

	return metav1.Condition{
		Type:    string(conditionType),
		Status:  metav1.ConditionTrue,
		Reason:  successReason,
		Message: hyperv1.AllIsWellMessage,
	}
}

// propagateControlPlaneVersion copies the ControlPlaneVersion status from the
// HostedControlPlane to the HostedCluster using DeepCopy for value safety.
// When HCP is nil (not yet created) the existing HC value is preserved.
func propagateControlPlaneVersion(hcluster *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane) {
	if hcp == nil {
		return
	}
	hcluster.Status.ControlPlaneVersion = *hcp.Status.ControlPlaneVersion.DeepCopy()
}

func computeGCPPSCCondition(gcpPSCList hyperv1.GCPPrivateServiceConnectList, conditionType hyperv1.ConditionType) metav1.Condition {
	resourceConditions := make([][]metav1.Condition, len(gcpPSCList.Items))
	for i, psc := range gcpPSCList.Items {
		resourceConditions[i] = psc.Status.Conditions
	}
	return computeEndpointServiceCondition(resourceConditions, conditionType, hyperv1.GCPErrorReason, hyperv1.GCPSuccessReason, "GCPPrivateServiceConnect conditions not found")
}

// propagateGCPPSCACMECNAMECondition copies the GCPACMECNAMEAvailable condition
// from the GCPPrivateServiceConnect resources to the HostedCluster, preserving
// its status, reason and message. Unlike the conditions aggregated by
// computeGCPPSCCondition, this condition is only maintained when the cluster
// sets spec.platform.gcp.delegation.acmeChallengeTarget, so when no PSC reports
// it the condition is left unset (and removed if it was previously set) rather
// than reported as Unknown.
func propagateGCPPSCACMECNAMECondition(hcluster *hyperv1.HostedCluster, gcpPSCList hyperv1.GCPPrivateServiceConnectList) {
	for _, psc := range gcpPSCList.Items {
		condition := meta.FindStatusCondition(psc.Status.Conditions, string(hyperv1.GCPACMECNAMEAvailable))
		if condition == nil {
			continue
		}
		meta.SetStatusCondition(&hcluster.Status.Conditions, metav1.Condition{
			Type:    string(hyperv1.GCPACMECNAMEAvailable),
			Status:  condition.Status,
			Reason:  condition.Reason,
			Message: condition.Message,
		})
		return
	}
	meta.RemoveStatusCondition(&hcluster.Status.Conditions, string(hyperv1.GCPACMECNAMEAvailable))
}

// propagateAzureResourceIDAnnotation copies the Azure resource ID annotation set by Cluster Service
// on the HostedCluster CR to the control plane namespace, or removes it if no longer present.
// This annotation is consumed by ARO-HCP logging and observability components to correlate the
// HostedCluster with the corresponding Azure resources.
func propagateAzureResourceIDAnnotation(hcluster *hyperv1.HostedCluster, ns *corev1.Namespace) {
	resourceID := hcluster.Annotations[hyperv1.ManagedAzureResourceIDAnnotation]
	if azureutil.IsAroHCP() && resourceID != "" {
		if ns.Annotations == nil {
			ns.Annotations = make(map[string]string)
		}
		ns.Annotations[hyperv1.ManagedAzureResourceIDAnnotation] = resourceID
	} else {
		delete(ns.Annotations, hyperv1.ManagedAzureResourceIDAnnotation)
	}
}

func computeAzurePLSCondition(azPLSList hyperv1.AzurePrivateLinkServiceList, conditionType hyperv1.ConditionType) metav1.Condition {
	resourceConditions := make([][]metav1.Condition, len(azPLSList.Items))
	for i, pls := range azPLSList.Items {
		resourceConditions[i] = pls.Status.Conditions
	}
	return computeEndpointServiceCondition(resourceConditions, conditionType, hyperv1.AzurePLSErrorReason, hyperv1.AzurePLSSuccessReason, "AzurePrivateLinkService conditions not found")
}

const publicEndpointProbeTimeout = 3 * time.Second

func (r *HostedClusterReconciler) reconcilePublicEndpointExposedCondition(ctx context.Context, hc *hyperv1.HostedCluster) (*time.Duration, error) {
	if !netutil.UseSwiftNetworkingHC(hc) {
		return nil, nil
	}

	kasStrategy := netutil.ServicePublishingStrategyByTypeByHC(hc, hyperv1.APIServer)
	if kasStrategy == nil || kasStrategy.Route == nil || kasStrategy.Route.Hostname == "" {
		return nil, nil
	}
	kasHostname := kasStrategy.Route.Hostname

	svc := &corev1.Service{}
	svcKey := client.ObjectKey{Namespace: "hypershift-sharedingress", Name: "router"}
	if err := r.Client.Get(ctx, svcKey, svc); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get shared ingress service: %w", err)
	}
	if svc.Spec.ClusterIP == "" || svc.Spec.ClusterIP == "None" {
		return nil, nil
	}

	lbReady := len(svc.Status.LoadBalancer.Ingress) > 0 &&
		(svc.Status.LoadBalancer.Ingress[0].Hostname != "" || svc.Status.LoadBalancer.Ingress[0].IP != "")
	usesSharedIngress := netutil.UseSharedIngressHC(hc)

	if !lbReady && usesSharedIngress {
		condition := metav1.Condition{
			Type:               string(hyperv1.PublicEndpointExposed),
			Status:             metav1.ConditionFalse,
			Reason:             hyperv1.PublicEndpointConvergenceInProgressReason,
			Message:            "Shared ingress LoadBalancer is not ready",
			ObservedGeneration: hc.Generation,
		}
		if meta.SetStatusCondition(&hc.Status.Conditions, condition) {
			if err := r.Client.Status().Update(ctx, hc); err != nil {
				return nil, fmt.Errorf("failed to update PublicEndpointExposed condition: %w", err)
			}
		}
		d := 10 * time.Second
		return &d, nil
	}

	probeFn := r.ProbeSharedIngressEndpoint
	if probeFn == nil {
		probeFn = probeSharedIngressEndpoint
	}
	exposed := probeFn(ctx, svc.Spec.ClusterIP, 443, kasHostname)

	var condition metav1.Condition
	condition.Type = string(hyperv1.PublicEndpointExposed)
	condition.ObservedGeneration = hc.Generation
	var requeue *time.Duration

	switch {
	case exposed && usesSharedIngress:
		condition.Status = metav1.ConditionTrue
		condition.Reason = hyperv1.PublicEndpointSharedIngressConfiguredReason
		condition.Message = "Public API server endpoint is reachable via shared ingress"

	case !exposed && usesSharedIngress:
		condition.Status = metav1.ConditionFalse
		condition.Reason = hyperv1.PublicEndpointConvergenceInProgressReason
		condition.Message = "Public endpoint configuration in progress"
		d := 10 * time.Second
		requeue = &d

	case exposed && !usesSharedIngress:
		condition.Status = metav1.ConditionTrue
		condition.Reason = hyperv1.PublicEndpointConvergenceInProgressReason
		condition.Message = "Public endpoint removal in progress"
		d := 10 * time.Second
		requeue = &d

	case !exposed && !usesSharedIngress:
		condition.Status = metav1.ConditionFalse
		condition.Reason = hyperv1.PublicEndpointTopologyPrivateReason
		condition.Message = "Public API server endpoint is not exposed via shared ingress"
	}

	if meta.SetStatusCondition(&hc.Status.Conditions, condition) {
		if err := r.Client.Status().Update(ctx, hc); err != nil {
			return nil, fmt.Errorf("failed to update PublicEndpointExposed condition: %w", err)
		}
	}
	return requeue, nil
}

func probeSharedIngressEndpoint(context context.Context, serviceIP string, servicePort int, kasHostname string) bool {
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: publicEndpointProbeTimeout},
		Config: &tls.Config{
			ServerName:         kasHostname,
			InsecureSkipVerify: true, //nolint:gosec
		},
	}
	conn, err := dialer.DialContext(context, "tcp", net.JoinHostPort(serviceIP, strconv.Itoa(servicePort)))
	if err != nil {
		return false
	}
	conn.Close()
	return true
}
