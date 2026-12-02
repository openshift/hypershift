package consoleoperator

import (
	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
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
		WithPredicate(isConsoleComponentEnabled).
		WithManifestAdapter(
			"console-serving-cert.yaml",
			component.WithAdaptFunction(adaptConsoleServingCertSecret),
			component.DisableIfAnnotationExist(hyperv1.DisablePKIReconciliationAnnotation),
			component.ReconcileExisting(),
		).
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

// isConsoleComponentEnabled gates the component on the Console capability
// and on the console placement configuration resolving. Until the API
// endpoint is known the console hostname cannot be derived and the operator
// is not started; an API endpoint hostname that cannot be mapped (does not
// start with the "api" label) surfaces as a reconciliation error so the
// user sets spec.console.hostname explicitly.
func isConsoleComponentEnabled(cpContext component.WorkloadContext) (bool, error) {
	if !capabilities.IsConsoleCapabilityEnabled(cpContext.HCP.Spec.Capabilities) {
		return false, nil
	}
	consoleCfg, err := resolveConsoleConfig(cpContext)
	if err != nil {
		return false, err
	}
	return consoleCfg != nil, nil
}
