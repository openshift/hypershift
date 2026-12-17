package controlplanecomponent

import (
	"context"
	"fmt"
	"sync"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/common"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/imageprovider"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/infra"
	assets "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/assets"
	"github.com/openshift/hypershift/support/config"
	"github.com/openshift/hypershift/support/imageregistry"
	"github.com/openshift/hypershift/support/k8sutil"
	"github.com/openshift/hypershift/support/metrics"
	"github.com/openshift/hypershift/support/podspec"
	"github.com/openshift/hypershift/support/upsert"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type NamedComponent interface {
	Name() string
}

// PreconditionGate decides whether a group of preconditions is enforced on a given
// reconcile. Returning true enforces the preconditions; returning false skips them
// (treats them as met). An error aborts the reconcile and is retried.
type PreconditionGate func(cpContext WorkloadContext) (bool, error)

// preconditionGroup is a set of HCP status condition types that must be True
// before a component proceeds with reconciliation, together with the gate that
// decides whether they are enforced on a given reconcile. A component with unmet
// preconditions does not create its workload and reports RolloutComplete=False.
type preconditionGroup struct {
	gate       PreconditionGate
	conditions []hyperv1.ConditionType
}

type ControlPlaneComponent interface {
	NamedComponent
	Reconcile(cpContext ControlPlaneContext) error
}

type ControlPlaneContext struct {
	context.Context

	// ApplyProvider knows how to create/update manifest based resources.
	upsert.ApplyProvider
	// Client knows how to perform CRUD operations on Kubernetes objects in the HCP namespace.
	Client client.Client
	// HCP is the HostedControlPlane object
	HCP *hyperv1.HostedControlPlane
	// ReleaseImageProvider contains the version and component images related to control-plane release image.
	ReleaseImageProvider imageprovider.ReleaseImageProvider
	// UserReleaseImageProvider contains the version and component images related to data-plane release image.
	UserReleaseImageProvider imageprovider.ReleaseImageProvider
	// ImageMetadataProvider returns metadata for a given release image using the given pull secret.
	ImageMetadataProvider imageregistry.ImageMetadataProvider

	// InfraStatus contains all the information about the Hosted cluster's infra services.
	InfraStatus infra.InfrastructureStatus
	// SetDefaultSecurityContext is used to configure Security Context for containers.
	SetDefaultSecurityContext bool
	DefaultSecurityContextUID int64
	// EnableCIDebugOutput enable extra debug logs.
	EnableCIDebugOutput bool
	// MetricsSet specifies which metrics to use in the service/pod-monitors.
	MetricsSet metrics.MetricsSet
	// EnableGMPMonitoring selects Google Managed Prometheus monitoring resources instead of monitoring.coreos.com resources.
	EnableGMPMonitoring bool
	// OmitOwnerReference determines whether the HCP OwnerReference should be omitted from resources deployed by this component.
	// This is useful when the component is not managed by the same HostedControlPlane controller like capi and the CPO itself.
	OmitOwnerReference bool

	// GVKAccessChecker caches GVK accessibility to avoid repeated probes.
	// It uses an uncached reader internally to probe without creating informers.
	GVKAccessChecker GVKAccessChecker

	// SkipPredicate is used for the generic unit test, so we can always generate a fixture for the components deployment/statefulset.
	SkipPredicate bool
	// SkipCertificateSigning is used for the generic unit test to skip the signing of certificates and maintain a stable output.
	SkipCertificateSigning bool

	// NativeSidecarContainersEnabled indicates whether the management cluster supports native sidecar containers
	// (K8s >= 1.29 with SidecarContainers feature gate enabled by default).
	NativeSidecarContainersEnabled bool

	// TokenMinterOfflineBootstrapEnabled indicates that the token-minter image supports offline
	// bootstrap JWT signing flags (--bootstrap-signing-key-secret-name, --bootstrap-signing-key-secret-namespace,
	// --bootstrap-issuer-url) to mint cloud identity tokens before the guest KAS is available.
	TokenMinterOfflineBootstrapEnabled bool

	// reconciledSecrets and reconciledConfigMaps record Secrets and ConfigMaps
	// created or updated during the current component reconcile pass so that
	// applyWatchedResourcesAnnotation hashes their latest data immediately
	// rather than reading stale/NotFound entries from the informer cache.
	reconciledSecrets    map[string]*corev1.Secret
	reconciledConfigMaps map[string]*corev1.ConfigMap

	// SharedReconciledSecrets and SharedReconciledConfigMaps optionally carry
	// Secrets and ConfigMaps written by earlier reconcile waves (e.g. KAS
	// kubeconfigs) across concurrent component reconciles so downstream
	// components do not hash stale/NotFound entries from the informer cache.
	SharedReconciledSecrets    *sync.Map
	SharedReconciledConfigMaps *sync.Map
}

// WorkloadContext is what we pass to the components(adapt, predicate functions, etc..).
// It is mostly like ControlPlaneContext, but WorkloadContext hides some fields that the component should not know about
// and has only a Reader client so components can't create resources outside of the framework.
type WorkloadContext struct {
	reconciledSecrets map[string]*corev1.Secret
	context.Context

	// reader client, as workloads should not be creating resources.
	Client                   client.Reader
	HCP                      *hyperv1.HostedControlPlane
	ReleaseImageProvider     imageprovider.ReleaseImageProvider
	UserReleaseImageProvider imageprovider.ReleaseImageProvider
	ImageMetadataProvider    imageregistry.ImageMetadataProvider

	InfraStatus                        infra.InfrastructureStatus
	SetDefaultSecurityContext          bool
	DefaultSecurityContextUID          int64
	EnableCIDebugOutput                bool
	MetricsSet                         metrics.MetricsSet
	EnableGMPMonitoring                bool
	TokenMinterOfflineBootstrapEnabled bool

	// skip generation of certificates for unit tests
	SkipCertificateSigning bool
}

// ReconciledSecret returns a copy of a Secret written by this component in
// the current pass, before the informer cache necessarily reflects the write.
func (w WorkloadContext) ReconciledSecret(name string) *corev1.Secret {
	return w.reconciledSecrets[name].DeepCopy()
}

func (cp *ControlPlaneContext) recordReconciledResource(obj client.Object) {
	switch typed := obj.(type) {
	case *corev1.Secret:
		if cp.reconciledSecrets != nil {
			cp.reconciledSecrets[typed.Name] = typed
		}
		if cp.SharedReconciledSecrets != nil {
			cp.SharedReconciledSecrets.Store(typed.Name, typed.DeepCopy())
		}
	case *corev1.ConfigMap:
		if cp.reconciledConfigMaps != nil {
			cp.reconciledConfigMaps[typed.Name] = typed
		}
		if cp.SharedReconciledConfigMaps != nil {
			cp.SharedReconciledConfigMaps.Store(typed.Name, typed.DeepCopy())
		}
	}
}

func (cp *ControlPlaneContext) workloadContext() WorkloadContext {
	return WorkloadContext{
		reconciledSecrets:                  cp.reconciledSecrets,
		Context:                            cp.Context,
		Client:                             cp.Client,
		HCP:                                cp.HCP,
		ReleaseImageProvider:               cp.ReleaseImageProvider,
		UserReleaseImageProvider:           cp.UserReleaseImageProvider,
		InfraStatus:                        cp.InfraStatus,
		SetDefaultSecurityContext:          cp.SetDefaultSecurityContext,
		DefaultSecurityContextUID:          cp.DefaultSecurityContextUID,
		EnableCIDebugOutput:                cp.EnableCIDebugOutput,
		MetricsSet:                         cp.MetricsSet,
		EnableGMPMonitoring:                cp.EnableGMPMonitoring,
		TokenMinterOfflineBootstrapEnabled: cp.TokenMinterOfflineBootstrapEnabled,
		ImageMetadataProvider:              cp.ImageMetadataProvider,
		SkipCertificateSigning:             cp.SkipCertificateSigning,
	}
}

var _ ControlPlaneComponent = &controlPlaneWorkload[client.Object]{}

type ComponentOptions interface {
	IsRequestServing() bool
	MultiZoneSpread() bool
	NeedsManagementKASAccess() bool
}

// TODO: add unit test
type controlPlaneWorkload[T client.Object] struct {
	ComponentOptions

	name             string
	assetDir         string
	workloadProvider WorkloadProvider[T]

	// list of component names that this component depends on.
	// reconciliation will be blocked until all dependencies are available.
	dependencies []string

	// list of component names that this component depends on only after its
	// initial rollout has completed (Status.Version != ""). During initial
	// cluster install these dependencies are skipped so components can start
	// and pre-pull images in parallel while waiting on their own
	// availability-prober checks; on all subsequent upgrades and steady-state
	// reconciles they are enforced identically to dependencies.
	upgradeOnlyDependencies []string

	// list of precondition groups: each group is a set of HCP conditions that must
	// be True before this component reconciles, together with a gate deciding
	// whether the group is enforced on a given reconcile.
	// reconciliation will be blocked until all enforced preconditions are satisfied.
	preconditionGroups []preconditionGroup

	adapt func(cpContext WorkloadContext, obj T) error

	// adapters for Secret, ConfigMap, Service, ServiceMonitor, etc.
	manifestsAdapters map[string]genericAdapter
	// predicate is called at the beginning, the component is disabled if it returns false.
	predicate func(cpContext WorkloadContext) (bool, error)

	// templateData, when non-nil, causes asset YAMLs to be rendered as Go templates before decoding.
	templateData map[string]string

	// if provided, konnectivity proxy container and required volumes will be injected into the deployment/statefulset.
	konnectivityContainerOpts *KonnectivityContainerOptions
	// if provided, availabilityProber container and required volumes will be injected into the deployment/statefulset.
	availabilityProberOpts *podspec.AvailabilityProberOpts
	// if provided, token-minter container and required volumes will be injected into the deployment/statefulset.
	tokenMinterContainerOpts *TokenMinterContainerOptions
	// serviceAccountKubeConfigOpts will cause the generation of a secret with a kubeconfig using certificates for the given named service account
	// and the volume mounts for that secret within the given mountPath.
	serviceAccountKubeConfigOpts *ServiceAccountKubeConfigOpts

	// excludedSecretsFromHash lists Secret volume names to exclude from the
	// component.hypershift.openshift.io/config-hash pod template annotation.
	excludedSecretsFromHash []string

	// prePullContainerImages lists container names from the workload PodSpec
	// whose images should be pre-pulled by lightweight init containers placed
	// before availability-prober and all other init containers.
	prePullContainerImages []string

	customOperandsRolloutCheck   func(cpContext WorkloadContext) (bool, error)
	monitorOperandsRolloutStatus bool
}

// AssetDirName returns the asset directory name for loading manifests.
// If assetDir is set, it overrides the component name for asset loading.
func (c *controlPlaneWorkload[T]) AssetDirName() string {
	if c.assetDir != "" {
		return c.assetDir
	}
	return c.name
}

// Name implements ControlPlaneComponent.
func (c *controlPlaneWorkload[T]) Name() string {
	return c.name
}

// Reconcile implements ControlPlaneComponent.
func (c *controlPlaneWorkload[T]) Reconcile(cpContext ControlPlaneContext) error {
	workloadContext := cpContext.workloadContext()

	if !cpContext.SkipPredicate && c.predicate != nil {
		isEnabled, err := c.predicate(workloadContext)
		if err != nil {
			return err
		}
		if !isEnabled {
			return c.delete(cpContext)
		}
	}

	unmetPreconditions, err := c.checkPreconditions(cpContext)
	if err != nil {
		return fmt.Errorf("failed checking preconditions: %w", err)
	}

	unavailableDependencies, err := c.checkDependencies(cpContext)
	if err != nil {
		return fmt.Errorf("failed checking for dependencies availability: %w", err)
	}
	var reconcilationError error
	if len(unmetPreconditions) == 0 && len(unavailableDependencies) == 0 {
		// reconcile only when all preconditions are satisfied and all dependencies are available,
		// and don't return error immediately so it can be included in the status condition first.
		reconcilationError = c.update(cpContext)
	}

	component := &hyperv1.ControlPlaneComponent{
		ObjectMeta: metav1.ObjectMeta{
			Name:      c.Name(),
			Namespace: cpContext.HCP.Namespace,
		},
	}

	if _, err := controllerutil.CreateOrPatch(cpContext, cpContext.Client, component, func() error {
		// Propagate HostedClusterAnnotation from the HCP so that annotation-based
		// scoping predicates can resolve the owning HostedCluster without listing HCPs.
		if hcRef, ok := cpContext.HCP.Annotations[k8sutil.HostedClusterAnnotation]; ok {
			if component.Annotations == nil {
				component.Annotations = make(map[string]string, 1)
			}
			component.Annotations[k8sutil.HostedClusterAnnotation] = hcRef
		}
		return c.reconcileComponentStatus(cpContext, component, unmetPreconditions, unavailableDependencies, reconcilationError)
	}); err != nil {
		return err
	}
	return reconcilationError
}

// loadManifest loads a manifest, applying template rendering if templateData is set.
func (c *controlPlaneWorkload[T]) loadManifest(fileName string) (client.Object, *schema.GroupVersionKind, error) {
	return assets.LoadManifestTemplated(c.AssetDirName(), fileName, c.templateData)
}

func (c *controlPlaneWorkload[T]) delete(cpContext ControlPlaneContext) error {
	workloadObj := c.workloadProvider.NewObject()
	// make sure that the Deployment/Statefulset name matches the component name.
	workloadObj.SetName(c.Name())
	workloadObj.SetNamespace(cpContext.HCP.Namespace)

	_, err := k8sutil.DeleteIfNeeded(cpContext, cpContext.Client, workloadObj)
	if err != nil {
		return err
	}

	// delete all resources.
	// When using WithAssetDir, the raw manifest names may not match the
	// When using WithTemplateData, template rendering produces correctly-named
	// objects at load time. Do NOT call adapt functions during delete — the
	// delete path runs when a component's predicate returns false (e.g. Azure
	// CCM on an AWS cluster), and adapt functions may assume platform-specific
	// config exists, causing nil pointer panics.
	if err := assets.ForEachManifest(c.AssetDirName(), func(manifestName string) error {
		obj, _, err := c.loadManifest(manifestName)
		if err != nil {
			return err
		}
		obj.SetNamespace(cpContext.HCP.Namespace)

		if cpContext.GVKAccessChecker != nil {
			accessible, err := cpContext.GVKAccessChecker.GetOrProbe(cpContext, obj)
			if err != nil {
				return err
			}
			if !accessible {
				return nil
			}
		}

		_, err = k8sutil.DeleteIfNeeded(cpContext, cpContext.Client, obj)
		return err
	}); err != nil {
		return err
	}

	component := &hyperv1.ControlPlaneComponent{
		ObjectMeta: metav1.ObjectMeta{
			Name:      c.Name(),
			Namespace: cpContext.HCP.Namespace,
		},
	}
	_, err = k8sutil.DeleteIfNeeded(cpContext, cpContext.Client, component)
	return err
}

// update reconciles component workload and related manifests
func (c *controlPlaneWorkload[T]) update(cpContext ControlPlaneContext) error {
	hcp := cpContext.HCP
	ownerRef := config.OwnerRefFrom(hcp)
	cpContext.reconciledSecrets = make(map[string]*corev1.Secret)
	cpContext.reconciledConfigMaps = make(map[string]*corev1.ConfigMap)
	// reconcile resources such as ConfigMaps and Secrets first, as the deployment might depend on them.
	if err := assets.ForEachManifest(c.AssetDirName(), func(manifestName string) error {
		obj, _, err := c.loadManifest(manifestName)
		if err != nil {
			return err
		}
		obj.SetNamespace(hcp.Namespace)
		if !cpContext.OmitOwnerReference {
			ownerRef.ApplyTo(obj)
		}

		switch typedObj := obj.(type) {
		case *rbacv1.RoleBinding:
			for i := range typedObj.Subjects {
				if typedObj.Subjects[i].Kind == "ServiceAccount" {
					typedObj.Subjects[i].Namespace = hcp.Namespace
				}
			}
		case *corev1.ServiceAccount:
			k8sutil.EnsurePullSecret(typedObj, common.PullSecret("").Name)
		}

		adapter, exist := c.manifestsAdapters[manifestName]
		if exist {
			return adapter.reconcile(cpContext, obj)
		}

		op, err := cpContext.ApplyManifest(cpContext, cpContext.Client, obj)
		if err != nil {
			return err
		}
		if op != controllerutil.OperationResultNone {
			cpContext.recordReconciledResource(obj)
		}

		return nil
	}); err != nil {
		return err
	}

	if c.serviceAccountKubeConfigOpts != nil {
		_, disablePKIReconciliationAnnotation := cpContext.HCP.Annotations[hyperv1.DisablePKIReconciliationAnnotation]
		if !disablePKIReconciliationAnnotation {
			kubeconfigSecret := c.serviceAccountKubeconfigSecret(cpContext.HCP.Namespace)
			if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(kubeconfigSecret), kubeconfigSecret); err != nil {
				if !apierrors.IsNotFound(err) {
					return err
				}
			}
			if !cpContext.SkipCertificateSigning {
				if err := c.adaptServiceAccountKubeconfigSecret(cpContext.workloadContext(), kubeconfigSecret); err != nil {
					return err
				}
			}
			op, err := cpContext.ApplyManifest(cpContext, cpContext.Client, kubeconfigSecret)
			if err != nil {
				return err
			}
			if op != controllerutil.OperationResultNone {
				cpContext.recordReconciledResource(kubeconfigSecret)
			}
		}
	}

	return c.reconcileWorkload(cpContext)
}

func (c *controlPlaneWorkload[T]) reconcileWorkload(cpContext ControlPlaneContext) error {
	workloadObj, err := c.workloadProvider.LoadManifestTemplated(c.AssetDirName(), c.templateData)
	if err != nil {
		return fmt.Errorf("failed loading workload manifest: %w", err)
	}
	// make sure that the Deployment/Statefulset name matches the component name.
	workloadObj.SetName(c.Name())
	workloadObj.SetNamespace(cpContext.HCP.Namespace)

	oldWorkloadObj := c.workloadProvider.NewObject()
	if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(workloadObj), oldWorkloadObj); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get old workload object: %w", err)
		}
	}

	if !cpContext.OmitOwnerReference {
		ownerRef := config.OwnerRefFrom(cpContext.HCP)
		ownerRef.ApplyTo(workloadObj)
	}

	if c.adapt != nil {
		if err := c.adapt(cpContext.workloadContext(), workloadObj); err != nil {
			return err
		}
	}

	// preserve existing resource requirements.
	oldPodTemplateSpec := c.workloadProvider.PodTemplateSpec(oldWorkloadObj)
	existingResources := make(map[string]corev1.ResourceRequirements)
	for _, container := range oldPodTemplateSpec.Spec.Containers {
		existingResources[container.Name] = container.Resources
	}

	if err := c.setDefaultOptions(cpContext, workloadObj, existingResources); err != nil {
		return err
	}

	if _, err := cpContext.ApplyManifest(cpContext, cpContext.Client, workloadObj); err != nil {
		return err
	}
	return nil
}
