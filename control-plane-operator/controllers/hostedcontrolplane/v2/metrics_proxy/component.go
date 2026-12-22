package metricsproxy

import (
	endpointresolverv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/endpoint_resolver"
	component "github.com/openshift/hypershift/support/controlplane-component"
)

const (
	ComponentName = "metrics-proxy"
)

var _ component.ComponentOptions = &metricsProxy{}

type metricsProxy struct {
	defaultIngressDomain string
}

// IsRequestServing implements controlplanecomponent.ComponentOptions.
func (r *metricsProxy) IsRequestServing() bool {
	return true
}

// MultiZoneSpread implements controlplanecomponent.ComponentOptions.
func (r *metricsProxy) MultiZoneSpread() bool {
	return true
}

// NeedsManagementKASAccess implements controlplanecomponent.ComponentOptions.
func (r *metricsProxy) NeedsManagementKASAccess() bool {
	return false
}

func NewComponent(defaultIngressDomain string) component.ControlPlaneComponent {
	mp := &metricsProxy{
		defaultIngressDomain: defaultIngressDomain,
	}

	return component.NewDeploymentComponent(ComponentName, mp).
		WithAdaptFunction(adaptDeployment).
		WithPredicate(endpointresolverv2.Predicate).
		WithManifestAdapter(
			"service.yaml",
		).
		WithManifestAdapter(
			"scrape-config.yaml",
			component.WithAdaptFunction(adaptScrapeConfig),
		).
		WithManifestAdapter(
			"route.yaml",
			component.WithAdaptFunction(mp.adaptRoute),
		).
		WithManifestAdapter(
			"ca-cert.yaml",
			component.WithAdaptFunction(adaptCACertSecret),
			component.DisableIfControlPlanePKIUnmanaged(),
			component.ReconcileExisting(),
		).
		WithManifestAdapter(
			"serving-cert.yaml",
			component.WithAdaptFunction(adaptServingCertSecret),
			component.DisableIfControlPlanePKIUnmanaged(),
			component.ReconcileExisting(),
		).
		WithDependencies(endpointresolverv2.ComponentName).
		Build()
}
