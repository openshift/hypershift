package scheduler

import (
	kasv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/kas"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/podspec"
)

const (
	ComponentName = "kube-scheduler"
)

var _ component.ComponentOptions = &kubeScheduler{}

type kubeScheduler struct {
}

// IsRequestServing implements controlplanecomponent.ComponentOptions.
func (r *kubeScheduler) IsRequestServing() bool {
	return false
}

// MultiZoneSpread implements controlplanecomponent.ComponentOptions.
func (r *kubeScheduler) MultiZoneSpread() bool {
	return true
}

// NeedsManagementKASAccess implements controlplanecomponent.ComponentOptions.
func (r *kubeScheduler) NeedsManagementKASAccess() bool {
	return false
}

func NewComponent() component.ControlPlaneComponent {
	return component.NewDeploymentComponent(ComponentName, &kubeScheduler{}).
		WithAdaptFunction(adaptDeployment).
		WithManifestAdapter(
			"config.yaml",
			component.WithAdaptFunction(adaptConfigMap),
		).
		WithManifestAdapter(
			"kubeconfig.yaml",
			component.WithAdaptFunction(adaptKubeconfig),
		).
		WithManifestAdapter(
			"servicemonitor.yaml",
			component.WithAdaptFunction(adaptServiceMonitor),
		).
		WithUpgradeOnlyDependencies(kasv2.ComponentName).
		WithPrePullContainerImages(ComponentName).
		InjectAvailabilityProberContainer(podspec.AvailabilityProberOpts{}).
		Build()
}
