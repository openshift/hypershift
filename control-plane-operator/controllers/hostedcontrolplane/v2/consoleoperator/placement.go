package consoleoperator

import (
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/capabilities"

	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/blang/semver"
)

// consoleComponent is the release payload component name of the console
// operand the console-operator deploys.
const consoleComponent = "console"

// MinUserReleaseWithConsolePlacement is the minimum user (data plane) OCP
// release that can run the console control-plane-side. It requires a
// console bridge with openshift/console#17185 (off-cluster k8s resource
// proxy CA trust), which first shipped in 5.1.0-ec.3 and was NOT
// backported to any 5.0.x payload — 5.0 consoles cannot reach the guest
// API through the control-plane-side trust chain.
//
// The floor does not apply when the console operand image is overridden
// via the HostedCluster's hypershift.openshift.io/image-overrides
// annotation (a "console=" entry): such a deployment supplies its own
// console, so the payload's console is irrelevant and must not block it.
//
// Note on semver: the floor is the ec.3 pre-release so the dev payload
// passes; 5.1.0 GA and later satisfy it, while 5.1.0 nightlies sort
// below "ec.3" and are rejected. Revisit at PR time: the real floor is
// the first GA release shipping both the console bridge fix and the
// console-operator placement PRs.
var MinUserReleaseWithConsolePlacement = semver.MustParse("5.1.0-ec.3")

// ConsolePlacement is the result of evaluating the shared console placement
// gate. It is consumed by everything that must agree on whether the
// console-operator runs as a control-plane component: the component
// predicate, the CVO payload omit/removal and the HCP private router.
type ConsolePlacement struct {
	// Enabled is true when the console-operator must run as a control-plane
	// component for the HostedControlPlane.
	Enabled bool
	// ConsoleHostname is the externally visible console hostname. It is set
	// only when Enabled is true.
	ConsoleHostname string
	// DisabledReason and DisabledMessage are set when console placement was
	// requested via spec.console but cannot be enabled; they are surfaced as
	// a condition on the HostedControlPlane. They are empty when placement
	// was not requested at all.
	DisabledReason  string
	DisabledMessage string
}

// ConsolePlacementRequested reports whether console placement is explicitly
// requested: spec.console.placement is control-plane. An absent console
// object or an absent placement field means guest, the default. placement is
// the explicit opt-in because the presence of the other optional fields
// alone is a fragile intent signal - a future defaulting rule could
// silently opt clusters in (CEL rejects the other fields without it).
func ConsolePlacementRequested(hcp *hyperv1.HostedControlPlane) bool {
	return hcp.Spec.Console.Placement == hyperv1.ConsolePlacementControlPlane
}

// EvaluateConsolePlacement evaluates the shared console placement gate.
// The caller passes the state of the ConsolePlacement feature gate in this
// operator process (the CPO learns it from HYPERSHIFT_FEATURESET, which the
// HO propagates) and the set of component names whose images this operator
// overrides through --image-overrides (the HostedCluster's
// hypershift.openshift.io/image-overrides annotation). Placement is enabled
// only when all of the following hold:
//   - the ConsolePlacement feature gate is enabled,
//   - the hosted control plane runs on GCP, the only platform whose private
//     router can serve the console for now,
//   - spec.console.placement is control-plane (the explicit opt-in; the
//     capability helpers alone cannot gate this because they default to
//     enabled),
//   - the Console capability is not disabled,
//   - the user release meets MinUserReleaseWithConsolePlacement, unless the
//     console operand image is overridden (the payload console is then not
//     used),
//   - both serving certificate secrets are set when the
//     DisablePKIReconciliation annotation is present (it disables the
//     component's certificate fallbacks), and
//   - the console hostname resolves: spec.console.hostname when set, else
//     derived from the API endpoint hostname, and distinct from the CLI
//     downloads hostname.
//
// A hostname that cannot be derived (the API endpoint does not start with
// the "api" label, e.g. a load balancer or IP host) disables placement
// instead of erroring, so a pre-existing cluster degrades to its in-guest
// console rather than failing reconciliation. An explicitly set but invalid
// hostname is rejected by CEL validation at admission instead.
func EvaluateConsolePlacement(hcp *hyperv1.HostedControlPlane, userReleaseVersion string, featureGateEnabled bool, imageOverrides sets.Set[string]) ConsolePlacement {
	if !ConsolePlacementRequested(hcp) {
		return ConsolePlacement{}
	}

	if !featureGateEnabled {
		return consolePlacementDisabled("ConsoleFeatureGateDisabled",
			"the ConsolePlacement feature gate is disabled in the HyperShift operator, so console placement is disabled; run the operator with the TechPreviewNoUpgrade feature set to use it")
	}

	if hcp.Spec.Platform.Type != hyperv1.GCPPlatform {
		platform := string(hcp.Spec.Platform.Type)
		if platform == "" {
			platform = "unknown"
		}
		return consolePlacementDisabled("ConsolePlatformUnsupported",
			"console placement requires a GCP hosted control plane; "+platform+" hosted control planes keep the in-guest console-operator")
	}

	if !capabilities.IsConsoleCapabilityEnabled(hcp.Spec.Capabilities) {
		return consolePlacementDisabled("ConsoleCapabilityDisabled",
			"the Console capability is disabled, so console placement is disabled; enable the Console capability to run the console-operator as a control-plane component")
	}

	// The DisablePKIReconciliation annotation turns off the component's
	// serving-certificate fallbacks, so both certificate secrets must be
	// user-provided then. Check it here (not only in the component's config
	// resolution) so every consumer of the gate agrees: the component is
	// disabled, the CVO keeps the in-guest operator, and the condition says
	// why, instead of the component erroring on every reconcile.
	if _, disabled := hcp.Annotations[hyperv1.DisablePKIReconciliationAnnotation]; disabled {
		if hcp.Spec.Console.ServingCertSecretName == "" || hcp.Spec.Console.DownloadsCertSecretName == "" {
			return consolePlacementDisabled("ConsoleCertificatesRequired",
				"the "+hyperv1.DisablePKIReconciliationAnnotation+" annotation disables the control plane PKI reconciliation, so spec.console.servingCertSecretName and spec.console.downloadsCertSecretName must both be set when console placement is requested")
		}
	}

	// The floor exists because consoles in older payloads lack
	// openshift/console#17185, the console bridge's off-cluster CA trust: an
	// older bridge cannot reach the guest API through the control-plane-side
	// trust chain. An overridden console operand image supplies its own
	// console, so the floor must not block it.
	if !imageOverrides.Has(consoleComponent) {
		version, err := semver.ParseTolerant(userReleaseVersion)
		if err != nil || version.LT(MinUserReleaseWithConsolePlacement) {
			return consolePlacementDisabled("ConsoleReleaseUnsupported",
				"console placement requires a user release of "+MinUserReleaseWithConsolePlacement.String()+" or newer, because older console bridge images lack off-cluster CA trust (openshift/console#17185)")
		}
	}

	hostname, err := ResolveConsoleHostname(hcp)
	if err != nil {
		return consolePlacementDisabled("ConsoleHostnameNotDerivable", err.Error())
	}
	if hostname == "" {
		// The API endpoint is not known yet; the hostname will be derived
		// once it is. This is normal bootstrap progression, not a user error.
		return consolePlacementDisabled("ConsoleHostnamePending",
			"the console hostname will be derived from the API endpoint hostname once the API endpoint is known")
	}

	// The console and downloads hostnames must never collide: both resolve
	// to the same router IP behind the SNI-routed passthrough, and sharing a
	// host would put both Routes on one backend. An explicit collision is
	// rejected by CEL at admission; this guards the derived case (a console
	// hostname whose leading label is "downloads").
	if downloadsHostname := ResolveDownloadsHostname(hcp, hostname); strings.EqualFold(downloadsHostname, hostname) {
		return consolePlacementDisabled("ConsoleHostnameCollision",
			"the console hostname "+hostname+" and the CLI downloads hostname "+downloadsHostname+" must differ: both resolve to the same load balancer IP behind an SNI-routed passthrough router")
	}

	return ConsolePlacement{
		Enabled:         true,
		ConsoleHostname: hostname,
	}
}

func consolePlacementDisabled(reason, message string) ConsolePlacement {
	return ConsolePlacement{
		DisabledReason:  reason,
		DisabledMessage: message,
	}
}
