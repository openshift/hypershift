package pkioperator

import (
	"time"

	component "github.com/openshift/hypershift/support/controlplane-component"
	supportpki "github.com/openshift/hypershift/support/pki"
)

const (
	ComponentName = "control-plane-pki-operator"
)

var _ component.ComponentOptions = &pkiOperator{}

type pkiOperator struct {
	certRotationScale time.Duration
}

// IsRequestServing implements controlplanecomponent.ComponentOptions.
func (c *pkiOperator) IsRequestServing() bool {
	return false
}

// MultiZoneSpread implements controlplanecomponent.ComponentOptions.
func (c *pkiOperator) MultiZoneSpread() bool {
	return false
}

// NeedsManagementKASAccess implements controlplanecomponent.ComponentOptions.
func (c *pkiOperator) NeedsManagementKASAccess() bool {
	return true
}

func NewComponent(certRotationScale time.Duration) component.ControlPlaneComponent {
	operator := &pkiOperator{
		certRotationScale: certRotationScale,
	}
	return component.NewDeploymentComponent(ComponentName, operator).
		WithAdaptFunction(operator.adaptDeployment).
		WithManifestAdapter(
			"controller-config.yaml",
			component.WithAdaptFunction(component.NewGenericControllerConfigAdapter("0.0.0.0:8443", "tcp4")),
		).
		WithPredicate(predicate).
		Build()
}

func predicate(cpContext component.WorkloadContext) (bool, error) {
	return !supportpki.IsControlPlanePKIUnmanaged(cpContext.HCP.Annotations, cpContext.HCP.Spec.PKI), nil
}
