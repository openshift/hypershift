package consoleoperator

import (
	oapiv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/oapi"
	"github.com/openshift/hypershift/support/capabilities"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/podspec"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	ComponentName = "console-operator"
)

var _ component.ComponentOptions = &consoleOperator{}

type consoleOperator struct{}

// IsRequestServing implements controlplanecomponent.ComponentOptions.
func (c *consoleOperator) IsRequestServing() bool {
	return false
}

// MultiZoneSpread implements controlplanecomponent.ComponentOptions.
func (c *consoleOperator) MultiZoneSpread() bool {
	return false
}

// NeedsManagementKASAccess implements controlplanecomponent.ComponentOptions.
// The operator's deployment-side client talks to the management cluster
// kube-apiserver with its own service account token (the rewrite-config init
// container builds /configs/management from it), so the token must be
// automounted.
func (c *consoleOperator) NeedsManagementKASAccess() bool {
	return true
}

func NewComponent() component.ControlPlaneComponent {
	return component.NewDeploymentComponent(ComponentName, &consoleOperator{}).
		WithAdaptFunction(adaptDeployment).
		WithPredicate(isConsoleCapabilityEnabled).
		WithDependencies(oapiv2.ComponentName).
		InjectAvailabilityProberContainer(podspec.AvailabilityProberOpts{
			KubeconfigVolumeName: "hosted-etc-kube",
			RequiredAPIs: []schema.GroupVersionKind{
				{Group: "operator.openshift.io", Version: "v1", Kind: "Console"},
				{Group: "config.openshift.io", Version: "v1", Kind: "OAuth"},
				{Group: "config.openshift.io", Version: "v1", Kind: "Infrastructure"},
				{Group: "config.openshift.io", Version: "v1", Kind: "Ingress"},
				{Group: "console.openshift.io", Version: "v1", Kind: "ConsolePlugin"},
			},
			WaitForClusterRolebinding:     "console-operator",
			WaitForInfrastructureResource: true,
		}).
		Build()
}

func isConsoleCapabilityEnabled(cpContext component.WorkloadContext) (bool, error) {
	return capabilities.IsConsoleCapabilityEnabled(
		cpContext.HCP.Spec.Capabilities,
	), nil
}
