package capiprovider

import (
	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	component "github.com/openshift/hypershift/support/controlplane-component"

	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
)

const (
	ComponentName = "capi-provider"
)

var _ component.ComponentOptions = &CAPIProviderOptions{}

type CAPIProviderOptions struct {
	deploymentSpec      *appsv1.DeploymentSpec
	platformPolicyRules []rbacv1.PolicyRule
}

// IsRequestServing implements controlplanecomponent.ComponentOptions.
func (c *CAPIProviderOptions) IsRequestServing() bool {
	return false
}

// MultiZoneSpread implements controlplanecomponent.ComponentOptions.
func (c *CAPIProviderOptions) MultiZoneSpread() bool {
	return false
}

// NeedsManagementKASAccess implements controlplanecomponent.ComponentOptions.
func (c *CAPIProviderOptions) NeedsManagementKASAccess() bool {
	return true
}

func NewComponent(deploymentSpec *appsv1.DeploymentSpec, platformPolicyRules []rbacv1.PolicyRule, platformType hyperv1.PlatformType) component.ControlPlaneComponent {
	capi := &CAPIProviderOptions{
		deploymentSpec:      deploymentSpec,
		platformPolicyRules: platformPolicyRules,
	}

	builder := component.NewDeploymentComponent(ComponentName, capi).
		WithAdaptFunction(capi.adaptDeployment).
		WithPredicate(predicate).
		// capi-provider starts in parallel with KAS bootstrap before
		// service-network-admin-kubeconfig exists; its token-minter sidecar
		// hot-reloads the optional kubeconfig from disk on each mint attempt,
		// so creating or rotating the Secret does not require a pod rollout.
		WithExcludedSecretsFromHash("service-network-admin-kubeconfig").
		WithManifestAdapter(
			"role.yaml",
			component.WithAdaptFunction(capi.adaptRole),
		).
		WithManifestAdapter(
			"rolebinding.yaml",
			component.SetHostedClusterAnnotation(),
		).
		WithManifestAdapter(
			"serviceaccount.yaml",
			component.SetHostedClusterAnnotation(),
		)

	switch platformType {
	case hyperv1.AWSPlatform:
		// Mint the web identity token that the manager's AWS credentials file points to, using the
		// service network kubeconfig volume from the AWS provider deployment spec.
		builder = builder.InjectTokenMinterContainer(component.TokenMinterContainerOptions{
			TokenType:               component.CloudToken,
			ServiceAccountName:      "capa-controller-manager",
			ServiceAccountNameSpace: "kube-system",
			KubeconfingVolumeName:   "svc-kubeconfig",
			EnableOfflineBootstrap:  true,
		})
	case hyperv1.GCPPlatform:
		// Inject token minter for GCP platform to support Workload Identity Federation
		builder = builder.InjectTokenMinterContainer(component.TokenMinterContainerOptions{
			TokenType:               component.CloudToken,
			ServiceAccountName:      "capi-gcp-controller-manager",
			ServiceAccountNameSpace: "kube-system",
			KubeconfigSecretName:    "service-network-admin-kubeconfig",
			EnableOfflineBootstrap:  true,
		})
	}

	return builder.Build()
}

func predicate(cpContext component.WorkloadContext) (bool, error) {
	_, disable := cpContext.HCP.Annotations[hyperv1.DisableMachineManagement]
	return !disable, nil
}
