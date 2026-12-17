package capimanager

import (
	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/podspec"

	appsv1 "k8s.io/api/apps/v1"
)

const (
	ComponentName = "cluster-api"
)

var _ component.ComponentOptions = &CAPIManagerOptions{}

type CAPIManagerOptions struct {
	imageOverride string
	// usesBackwardCompatibleImage is set when imageOverride is the
	// backward-compatible image pinned by the HyperShift Operator (as opposed
	// to a user-provided override), so the deployment args can be adapted to
	// the pinned image's capabilities.
	usesBackwardCompatibleImage bool
}

// IsRequestServing implements controlplanecomponent.ComponentOptions.
func (c *CAPIManagerOptions) IsRequestServing() bool {
	return false
}

// MultiZoneSpread implements controlplanecomponent.ComponentOptions.
func (c *CAPIManagerOptions) MultiZoneSpread() bool {
	return false
}

// NeedsManagementKASAccess implements controlplanecomponent.ComponentOptions.
func (c *CAPIManagerOptions) NeedsManagementKASAccess() bool {
	return true
}

func NewComponent(imageOverride string, usesBackwardCompatibleImage bool) component.ControlPlaneComponent {
	capi := &CAPIManagerOptions{
		imageOverride:               imageOverride,
		usesBackwardCompatibleImage: usesBackwardCompatibleImage,
	}

	return component.NewDeploymentComponent(ComponentName, capi).
		WithTemplateData(map[string]string{"MetricsClientCommonName": config.MetricsClientCommonName}).
		WithAdaptFunction(capi.adaptDeployment).
		WithWorkloadCreationPredicate(canCreateDeployment).
		WithPredicate(predicate).
		WithManifestAdapter(
			"role.yaml",
			component.SetHostedClusterAnnotation(),
		).
		WithManifestAdapter(
			"rolebinding.yaml",
			component.SetHostedClusterAnnotation(),
		).
		WithManifestAdapter(
			"serviceaccount.yaml",
			component.SetHostedClusterAnnotation(),
		).
		WithManifestAdapter(
			"webhook-tls-secret.yaml",
			component.WithAdaptFunction(adaptWebhookTLSSecret),
			component.ReconcileExisting(),
		).
		WithManifestAdapter(
			"metrics-tls-secret.yaml",
			component.WithAdaptFunction(adaptMetricsTLSSecret),
			component.DisableIfAnnotationExist(hyperv1.DisablePKIReconciliationAnnotation),
			component.ReconcileExisting(),
		).
		WithManifestAdapter(
			"kube-rbac-proxy-config.yaml",
			component.SetHostedClusterAnnotation(),
		).
		WithManifestAdapter(
			"podmonitor.yaml",
			component.WithAdaptFunction(adaptPodMonitor),
		).
		Build()
}

func predicate(cpContext component.WorkloadContext) (bool, error) {
	_, disable := cpContext.HCP.Annotations[hyperv1.DisableMachineManagement]
	return !disable, nil
}

// Wait for managed PKI before starting the first manager. Adding the proxy later
// would replace the pod while it still holds the leader-election lease.
func canCreateDeployment(cpContext component.WorkloadContext, deployment *appsv1.Deployment) bool {
	_, externalPKI := cpContext.HCP.Annotations[hyperv1.DisablePKIReconciliationAnnotation]
	return externalPKI || cpContext.SkipCertificateSigning || podspec.FindContainer(metricsProxyContainerName, deployment.Spec.Template.Spec.Containers) != nil
}
