package controlplanecomponent

import (
	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/podspec"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

type controlPlaneWorkloadBuilder[T client.Object] struct {
	workload *controlPlaneWorkload[T]
}

func NewDeploymentComponent(name string, opts ComponentOptions) *controlPlaneWorkloadBuilder[*appsv1.Deployment] {
	return &controlPlaneWorkloadBuilder[*appsv1.Deployment]{
		workload: &controlPlaneWorkload[*appsv1.Deployment]{
			name:             name,
			workloadProvider: &deploymentProvider{},
			ComponentOptions: opts,
		},
	}
}

func NewStatefulSetComponent(name string, opts ComponentOptions) *controlPlaneWorkloadBuilder[*appsv1.StatefulSet] {
	return &controlPlaneWorkloadBuilder[*appsv1.StatefulSet]{
		workload: &controlPlaneWorkload[*appsv1.StatefulSet]{
			name:             name,
			workloadProvider: &statefulSetProvider{},
			ComponentOptions: opts,
		},
	}
}

func NewCronJobComponent(name string, opts ComponentOptions) *controlPlaneWorkloadBuilder[*batchv1.CronJob] {
	return &controlPlaneWorkloadBuilder[*batchv1.CronJob]{
		workload: &controlPlaneWorkload[*batchv1.CronJob]{
			name:             name,
			workloadProvider: &cronJobProvider{},
			ComponentOptions: opts,
		},
	}
}

func NewJobComponent(name string, opts ComponentOptions) *controlPlaneWorkloadBuilder[*batchv1.Job] {
	return &controlPlaneWorkloadBuilder[*batchv1.Job]{
		workload: &controlPlaneWorkload[*batchv1.Job]{
			name:             name,
			workloadProvider: &jobProvider{},
			ComponentOptions: opts,
		},
	}
}

func (b *controlPlaneWorkloadBuilder[T]) WithAssetDir(dir string) *controlPlaneWorkloadBuilder[T] {
	b.workload.assetDir = dir
	return b
}

// WithTemplateData sets template data that will be used to render asset YAMLs as Go templates
// before decoding. When set, all manifest loading (update, delete, status) will process YAMLs
// through text/template with the provided data map. When nil, manifests are loaded as raw YAML.
func (b *controlPlaneWorkloadBuilder[T]) WithTemplateData(data map[string]string) *controlPlaneWorkloadBuilder[T] {
	b.workload.templateData = data
	return b
}

func (b *controlPlaneWorkloadBuilder[T]) WithAdaptFunction(adapt func(cpContext WorkloadContext, obj T) error) *controlPlaneWorkloadBuilder[T] {
	b.workload.adapt = adapt
	return b
}

func (b *controlPlaneWorkloadBuilder[T]) WithPredicate(predicate func(cpContext WorkloadContext) (bool, error)) *controlPlaneWorkloadBuilder[T] {
	b.workload.predicate = predicate
	return b
}

func (b *controlPlaneWorkloadBuilder[T]) WithManifestAdapter(manifestName string, opts ...option) *controlPlaneWorkloadBuilder[T] {
	adapter := &genericAdapter{}
	for _, opt := range opts {
		opt(adapter)
	}

	if b.workload.manifestsAdapters == nil {
		b.workload.manifestsAdapters = make(map[string]genericAdapter)
	}
	b.workload.manifestsAdapters[manifestName] = *adapter
	return b
}

func (b *controlPlaneWorkloadBuilder[T]) WithDependencies(dependencies ...string) *controlPlaneWorkloadBuilder[T] {
	b.workload.dependencies = append(b.workload.dependencies, dependencies...)
	return b
}

// WithUpgradeOnlyDependencies registers dependencies that are enforced once
// this component has completed its initial rollout (Status.Version != ""),
// preserving strict upgrade ordering while allowing initial cluster install to
// proceed in parallel with the listed components.
func (b *controlPlaneWorkloadBuilder[T]) WithUpgradeOnlyDependencies(dependencies ...string) *controlPlaneWorkloadBuilder[T] {
	b.workload.upgradeOnlyDependencies = append(b.workload.upgradeOnlyDependencies, dependencies...)
	return b
}

func (b *controlPlaneWorkloadBuilder[T]) InjectKonnectivityContainer(opts KonnectivityContainerOptions) *controlPlaneWorkloadBuilder[T] {
	b.workload.konnectivityContainerOpts = &opts
	return b
}

func (b *controlPlaneWorkloadBuilder[T]) InjectAvailabilityProberContainer(opts podspec.AvailabilityProberOpts) *controlPlaneWorkloadBuilder[T] {
	b.workload.availabilityProberOpts = &opts
	return b
}

// InjectTokenMinterContainer will injecta sidecar container which mints ServiceAccount tokens in the tenant cluster for the given named service account,
// and then make it available for the main container with a volume mount.
func (b *controlPlaneWorkloadBuilder[T]) InjectTokenMinterContainer(opts TokenMinterContainerOptions) *controlPlaneWorkloadBuilder[T] {
	b.workload.tokenMinterContainerOpts = &opts
	return b
}

// InjectServiceAccountKubeConfig will cause the generation of a secret with a kubeconfig using certificates for the given named service account
// and the volume mounts for that secret within the given mountPath.
func (b *controlPlaneWorkloadBuilder[T]) InjectServiceAccountKubeConfig(opts ServiceAccountKubeConfigOpts) *controlPlaneWorkloadBuilder[T] {
	b.workload.serviceAccountKubeConfigOpts = &opts
	return b
}

// WithExcludedSecretsFromHash excludes the named Secret volumes from the
// component.hypershift.openshift.io/config-hash pod template annotation.
// Use this only for Secrets that the workload hot-reloads from disk so their
// creation or rotation does not trigger unnecessary pod rollouts.
func (b *controlPlaneWorkloadBuilder[T]) WithExcludedSecretsFromHash(secretNames ...string) *controlPlaneWorkloadBuilder[T] {
	b.workload.excludedSecretsFromHash = append(b.workload.excludedSecretsFromHash, secretNames...)
	return b
}

// WithPrePullContainerImages registers workload container names whose images
// should be pre-pulled by lightweight init containers placed before
// availability-prober and other init containers. This overlaps container image
// pulls with API/CRD readiness waits so the image is already cached on the node
// when the workload starts.
func (b *controlPlaneWorkloadBuilder[T]) WithPrePullContainerImages(containerNames ...string) *controlPlaneWorkloadBuilder[T] {
	b.workload.prePullContainerImages = append(b.workload.prePullContainerImages, containerNames...)
	return b
}

// WithGatedPreconditions gates component reconciliation on the specified HCP
// conditions, with a gate that decides whether the conditions are enforced on a
// given reconcile. When the gate returns true, the component does not create its
// workload or report RolloutComplete=True until all listed conditions are True on
// the HostedControlPlane. When the gate returns false, the conditions are skipped
// (treated as met). A gate error aborts the reconcile and is retried. Use this
// when a component depends on cluster-level state (an HCP condition) rather than
// another component's operand readiness, and that dependency only applies under
// conditions the component decides at runtime.
func (b *controlPlaneWorkloadBuilder[T]) WithGatedPreconditions(gate PreconditionGate, preconditions ...hyperv1.ConditionType) *controlPlaneWorkloadBuilder[T] {
	b.workload.preconditionGroups = append(b.workload.preconditionGroups, preconditionGroup{
		gate:       gate,
		conditions: preconditions,
	})
	return b
}

// WithCustomOperandsRolloutCheckFunc allows to set a custom function to check the rollout status of operands.
// This function should return true if the operands are ready, false otherwise.
// TODO: This is a temporary solution, should be replaced by MonitorOperandsRolloutStatus() once we enforce a common label/annotation on all operands to provide more generic rollout check.
// https://issues.redhat.com/browse/CORENET-6230
// https://issues.redhat.com/browse/STOR-2523
func (b *controlPlaneWorkloadBuilder[T]) WithCustomOperandsRolloutCheckFunc(fn func(cpContext WorkloadContext) (bool, error)) *controlPlaneWorkloadBuilder[T] {
	b.workload.customOperandsRolloutCheck = fn
	return b
}

// MonitorOperandsRolloutStatus will enable monitoring of the rollout status of all operands(deployments) with the label "hypershift.openshift.io/managed-by: <component-name>".
// Operands must also have the annotation "release.openshift.io/version" with their release image version.
// The component will be marked as ready only when all operands are ready.
func (b *controlPlaneWorkloadBuilder[T]) MonitorOperandsRolloutStatus() *controlPlaneWorkloadBuilder[T] {
	b.workload.monitorOperandsRolloutStatus = true
	return b
}

type ServiceAccountKubeConfigOpts struct {
	Name, Namespace, MountPath, ContainerName string
}

func (b *controlPlaneWorkloadBuilder[T]) Build() ControlPlaneComponent {
	b.validate()
	return b.workload
}

func (b *controlPlaneWorkloadBuilder[T]) validate() {
	if b.workload.name == "" {
		panic("name is required")
	}
}
