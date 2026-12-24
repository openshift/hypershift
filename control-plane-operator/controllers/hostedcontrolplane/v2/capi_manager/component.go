package capimanager

import (
	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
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

// NewComponent builds the CAPI manager and defers its PodMonitor until the scrape credentials exist.
func NewComponent(imageOverride string, usesBackwardCompatibleImage bool) component.ControlPlaneComponent {
	capi := &CAPIManagerOptions{
		imageOverride:               imageOverride,
		usesBackwardCompatibleImage: usesBackwardCompatibleImage,
	}

	return component.NewDeploymentComponent(ComponentName, capi).
		WithTemplateData(map[string]string{"MetricsClientCommonName": config.MetricsClientCommonName}).
		WithAdaptFunction(capi.adaptDeployment).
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
			component.WithManifestReadiness(podMonitorTLSReady),
		).
		Build()
}

func predicate(cpContext component.WorkloadContext) (bool, error) {
	_, disable := cpContext.HCP.Annotations[hyperv1.DisableMachineManagement]
	return !disable, nil
}
