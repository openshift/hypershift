package nto

import (
	oapiv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/oapi"
	"github.com/openshift/hypershift/support/capabilities"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/podspec"
)

const (
	ComponentName = "cluster-node-tuning-operator"
)

var _ component.ComponentOptions = &clusterNodeTuningOperator{}

type clusterNodeTuningOperator struct {
}

// IsRequestServing implements controlplanecomponent.ComponentOptions.
func (r *clusterNodeTuningOperator) IsRequestServing() bool {
	return false
}

// MultiZoneSpread implements controlplanecomponent.ComponentOptions.
func (r *clusterNodeTuningOperator) MultiZoneSpread() bool {
	return false
}

// NeedsManagementKASAccess implements controlplanecomponent.ComponentOptions.
func (r *clusterNodeTuningOperator) NeedsManagementKASAccess() bool {
	return true
}

func NewComponent() component.ControlPlaneComponent {
	return component.NewDeploymentComponent(ComponentName, &clusterNodeTuningOperator{}).
		WithAdaptFunction(adaptDeployment).
		WithPredicate(isNodeTuningCapabilityEnabled).
		WithManifestAdapter(
			"servicemonitor.yaml",
			component.WithAdaptFunction(adaptServiceMonitor),
		).
		WithUpgradeOnlyDependencies(oapiv2.ComponentName).
		WithPrePullContainerImages(ComponentName).
		InjectAvailabilityProberContainer(podspec.AvailabilityProberOpts{
			KubeconfigVolumeName: "hosted-kubeconfig",
		}).
		Build()
}

func isNodeTuningCapabilityEnabled(cpContext component.WorkloadContext) (bool, error) {
	return capabilities.IsNodeTuningCapabilityEnabled(
		cpContext.HCP.Spec.Capabilities,
	), nil
}
