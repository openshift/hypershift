package ignitionserverproxy

import (
	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	ignitionserverv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/ignitionserver"
	component "github.com/openshift/hypershift/support/controlplane-component"

	appsv1 "k8s.io/api/apps/v1"
)

const (
	ComponentName = "ignition-server-proxy"
)

var _ component.ComponentOptions = &ignitionServerProxy{}

type ignitionServerProxy struct {
	defaultIngressDomain string
}

// IsRequestServing implements controlplanecomponent.ComponentOptions.
func (r *ignitionServerProxy) IsRequestServing() bool {
	return true
}

// MultiZoneSpread implements controlplanecomponent.ComponentOptions.
func (r *ignitionServerProxy) MultiZoneSpread() bool {
	return true
}

// NeedsManagementKASAccess implements controlplanecomponent.ComponentOptions.
func (r *ignitionServerProxy) NeedsManagementKASAccess() bool {
	return false
}

// NewComponent builds the CPO-reconciled proxy of the legacy ignition system, fronting the
// kube-apiserver's ignition endpoint. The HyperShift Operator does not watch it, so the Deployment
// carries no HostedCluster annotation.
func NewComponent(defaultIngressDomain string) component.ControlPlaneComponent {
	return newComponent(defaultIngressDomain, adaptDeployment)
}

// NewComponentForHyperShiftOperator builds the proxy instance the HyperShift Operator reconciles for
// the re-architected ignition system, fronting the stateless payload server. Its Deployment is
// stamped with the owning HostedCluster annotation, connecting it to the HO's managed-resource watch.
func NewComponentForHyperShiftOperator(defaultIngressDomain string) component.ControlPlaneComponent {
	return newComponent(defaultIngressDomain, adaptDeploymentWithHostedClusterWatch)
}

func newComponent(defaultIngressDomain string, adaptDeployment func(component.WorkloadContext, *appsv1.Deployment) error) component.ControlPlaneComponent {
	ignition := &ignitionServerProxy{
		defaultIngressDomain: defaultIngressDomain,
	}

	return component.NewDeploymentComponent(ComponentName, ignition).
		WithAdaptFunction(adaptDeployment).
		WithPredicate(predicate).
		WithManifestAdapter(
			"haproxy-config.yaml",
			component.WithAdaptFunction(adaptHAProxyConfig),
		).
		WithManifestAdapter(
			"service.yaml",
			component.WithAdaptFunction(adaptService),
		).
		WithDependencies(ignitionserverv2.ComponentName).
		Build()
}

func predicate(cpContext component.WorkloadContext) (bool, error) {
	_, disableIgnition := cpContext.HCP.Annotations[hyperv1.DisableIgnitionServerAnnotation]
	return !disableIgnition && cpContext.HCP.Spec.Platform.Type != hyperv1.IBMCloudPlatform, nil
}
