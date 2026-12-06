package consoleoperator

import (
	"fmt"
	"slices"

	oapiv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/oapi"
	"github.com/openshift/hypershift/control-plane-operator/featuregates"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/podspec"

	rbacv1 "k8s.io/api/rbac/v1"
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
			"cpo-console-serving-cert.yaml",
			component.WithAdaptFunction(adaptConsoleServingCertSecret),
			component.WithPredicate(isConsoleServingCertReconciled),
			component.ReconcileExisting(),
			// A secret that merely shares the fallback's name (e.g. provided by
			// an external secret manager) must never be deleted: only clean up
			// a secret the apply machinery itself wrote.
			component.DeleteOnlyIfApplied(),
		).
		WithManifestAdapter(
			"cpo-downloads-serving-cert.yaml",
			component.WithAdaptFunction(adaptDownloadsServingCertSecret),
			component.WithPredicate(isDownloadsServingCertReconciled),
			component.ReconcileExisting(),
			// Same ownership-safe cleanup as the console fallback secret.
			component.DeleteOnlyIfApplied(),
		).
		WithManifestAdapter(
			"console-scheduling.yaml",
			component.WithAdaptFunction(adaptConsoleSchedulingConfigMap),
			component.WithPredicate(consoleSchedulingPredicate),
		).
		WithManifestAdapter(
			"role.yaml",
			component.WithAdaptFunction(adaptRole),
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

// adaptRole rewrites the shipped Role's serving-cert secrets rule to the
// resolved console placement configuration: its resourceNames become the
// secrets the operator is actually pointed at (--serving-cert-secret and
// --downloads-serving-cert-secret, the user-provided names or the
// component-managed fallbacks), so a user-provided certificate secret is
// covered by the rule while the write verbs on the operand's own objects
// stay scoped to their names.
func adaptRole(cpContext component.WorkloadContext, role *rbacv1.Role) error {
	servingCertSecretName, err := resolveServingCertSecretName(cpContext)
	if err != nil {
		return err
	}
	downloadsCertSecretName, err := resolveDownloadsCertSecretName(cpContext)
	if err != nil {
		return err
	}

	// The serving-cert secrets rule is the only secrets rule naming the
	// console fallback (see role.yaml).
	for i, rule := range role.Rules {
		if len(rule.Resources) != 1 || rule.Resources[0] != "secrets" {
			continue
		}
		if !slices.Contains(rule.ResourceNames, ConsoleServingCertSecretName) {
			continue
		}
		role.Rules[i].ResourceNames = []string{servingCertSecretName, downloadsCertSecretName}
		return nil
	}
	return fmt.Errorf("the console-operator Role has no serving-cert secrets rule to scope to the resolved certificate secrets")
}

// isConsoleComponentEnabled gates the component on the shared console
// placement gate (see EvaluateConsolePlacement): the ConsolePlacement
// feature gate must be enabled in this operator (learned from
// HYPERSHIFT_FEATURESET), the control plane must run on GCP, and console
// placement must be requested via spec.console with a resolvable hostname.
// A console hostname that cannot be derived disables the component (the
// gate surfaces a condition telling the user to set spec.console.hostname)
// instead of erroring the reconciliation.
func isConsoleComponentEnabled(cpContext component.WorkloadContext) (bool, error) {
	gateEnabled := featuregates.Gate().Enabled(featuregates.ConsolePlacement)
	return EvaluateConsolePlacement(cpContext.HCP, cpContext.UserReleaseImageProvider.Version(), gateEnabled, cpContext.ImageOverrides).Enabled, nil
}
