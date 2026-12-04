package consoleoperator

import (
	"crypto/x509"
	"fmt"
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	"github.com/openshift/hypershift/support/certs"
	component "github.com/openshift/hypershift/support/controlplane-component"

	corev1 "k8s.io/api/core/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ConsoleServingCertSecretName is the name of the secret the component
// reconciles the console serving certificate into when
// spec.console.servingCertSecretName is not set. The name is deliberately
// distinct from anything a user would provide: a user-provided secret must
// never collide with it, because the component cleans this secret up by
// name when it stops being the resolved serving certificate source.
const ConsoleServingCertSecretName = "cpo-console-serving-cert"

// DownloadsServingCertSecretName is the name of the secret the component
// reconciles the CLI downloads serving certificate into when
// spec.console.downloadsCertSecretName is not set. The name is deliberately
// distinct from anything a user would provide (and from the console fallback):
// a user-provided secret must never collide with it, because the component
// cleans this secret up by name when it stops being the resolved downloads
// certificate source. The downloads certificate must also never share the
// console certificate's secret: the two hostnames resolve to the same
// router LB IP behind an SNI-routed passthrough, and a certificate valid
// for both origins lets browsers coalesce the console and downloads HTTP/2
// connections onto the console backend.
const DownloadsServingCertSecretName = "cpo-downloads-serving-cert"

// consoleConfig is the resolved console placement configuration. It is only
// populated when every value has a source; the component never starts the
// operator half-configured (control-plane placement validation is fail-fast).
type consoleConfig struct {
	// ConsoleHostname is the externally visible console hostname.
	ConsoleHostname string
	// DownloadsHostname is the externally visible CLI downloads hostname.
	DownloadsHostname string
	// ServingCertSecretName is the name of the kubernetes.io/tls secret in
	// the HCP namespace providing the console serving certificate.
	ServingCertSecretName string
	// DownloadsCertSecretName is the name of the kubernetes.io/tls secret
	// in the HCP namespace providing the CLI downloads serving certificate.
	DownloadsCertSecretName string
}

// resolveConsoleConfig resolves the console placement configuration from the
// HCP spec and status. It returns nil when the console hostname cannot be
// derived yet (the API endpoint is not known or does not start with the
// "api" label), which gates the component until the configuration resolves.
func resolveConsoleConfig(cpContext component.WorkloadContext) (*consoleConfig, error) {
	consoleHostname, err := ResolveConsoleHostname(cpContext.HCP)
	if err != nil {
		return nil, err
	}
	if consoleHostname == "" {
		return nil, nil
	}

	servingCertSecretName, err := resolveServingCertSecretName(cpContext)
	if err != nil {
		return nil, err
	}

	downloadsCertSecretName, err := resolveDownloadsCertSecretName(cpContext)
	if err != nil {
		return nil, err
	}

	return &consoleConfig{
		ConsoleHostname:         consoleHostname,
		DownloadsHostname:       ResolveDownloadsHostname(cpContext.HCP, consoleHostname),
		ServingCertSecretName:   servingCertSecretName,
		DownloadsCertSecretName: downloadsCertSecretName,
	}, nil
}

// ResolveConsoleHostname resolves the externally visible console hostname:
// spec.console.hostname when set, else the API endpoint hostname with its
// leading "api" label replaced by "console" (api.example.com ->
// console.example.com). It returns an empty string when the API endpoint is
// not known yet or does not start with the "api" label, in which case the
// console hostname must be set explicitly via spec.console.hostname.
//
// It is shared by everything that must agree on the console hostname: the
// console-operator component (which passes it to the operator as
// --console-url) and the HCP private router (which proxies it as an SNI
// match).
func ResolveConsoleHostname(hcp *hyperv1.HostedControlPlane) (string, error) {
	if cfg := hcp.Spec.Console; cfg.Hostname != "" {
		return cfg.Hostname, nil
	}

	apiHostname := hcp.Status.ControlPlaneEndpoint.Host
	if apiHostname == "" {
		return "", nil
	}
	labels := strings.Split(apiHostname, ".")
	if labels[0] != "api" {
		return "", fmt.Errorf(
			"cannot derive the console hostname from the API endpoint hostname %s: it does not start with the \"api\" label; set spec.console.hostname explicitly",
			apiHostname,
		)
	}
	if len(labels) < 2 {
		// A single-label "api" endpoint has no domain to derive from:
		// replacing the label would yield the bare hostname "console", not
		// an FQDN. The console hostname must be set explicitly then.
		return "", fmt.Errorf(
			"cannot derive the console hostname from the API endpoint hostname %s: it is a single-label hostname; set spec.console.hostname explicitly",
			apiHostname,
		)
	}
	labels[0] = "console"
	return strings.Join(labels, "."), nil
}

// ResolveDownloadsHostname resolves the externally visible CLI downloads
// hostname: spec.console.downloadsHostname when set, else the console
// hostname with its leading label replaced by "downloads"
// (console.example.com -> downloads.example.com).
//
// It is shared by everything that must agree on the platform downloads
// hostname: the console-operator component (which passes it to the operator
// as --downloads-url) and the DNS publishers that must keep the platform
// hostname record stable (the GCP PSC ExternalName services and the
// external-dns annotation on the downloads Route).
func ResolveDownloadsHostname(hcp *hyperv1.HostedControlPlane, consoleHostname string) string {
	if cfg := hcp.Spec.Console; cfg.DownloadsHostname != "" {
		return cfg.DownloadsHostname
	}
	labels := strings.Split(consoleHostname, ".")
	labels[0] = "downloads"
	return strings.Join(labels, ".")
}

// ResolveConsoleOperandHostnames resolves the platform hostnames of the
// console operand Routes, keyed by Route name (console, downloads). It is
// the DNS-side counterpart of the operator's --console-url/--downloads-url
// flags: everything that must publish the platform console or downloads
// hostname (the GCP PSC ExternalName services on private HCPs, the platform
// DNS services on public HCPs with an active custom hostname) resolves it
// through here. The platform never publishes a custom hostname — the
// customer owns the custom record and CNAMEs it to the platform hostname —
// so these are the only console hostnames the platform publishes. It
// returns nil when the console hostname does not resolve: the
// console-operator then cannot be running in placement mode (the placement
// gate requires a resolvable hostname), so no console Routes exist to
// publish hostnames for.
func ResolveConsoleOperandHostnames(hcp *hyperv1.HostedControlPlane) map[string]string {
	consoleHostname, err := ResolveConsoleHostname(hcp)
	if err != nil || consoleHostname == "" {
		return nil
	}
	return map[string]string{
		manifests.ConsoleRouteName:   consoleHostname,
		manifests.DownloadsRouteName: ResolveDownloadsHostname(hcp, consoleHostname),
	}
}

// resolveServingCertSecretName resolves the secret providing the console
// serving certificate: spec.console.servingCertSecretName when set, else the
// component-managed cpo-console-serving-cert secret reconciled from the control
// plane root CA. The fallback certificate is signed by the control plane root
// CA and is not trusted by browsers; users who need a publicly trusted
// certificate must provide servingCertSecretName. The
// DisablePKIReconciliation annotation opts out of the fallback: the component
// never signs certificates then, so the user must set servingCertSecretName.
func resolveServingCertSecretName(cpContext component.WorkloadContext) (string, error) {
	if cfg := cpContext.HCP.Spec.Console; cfg.ServingCertSecretName != "" {
		return cfg.ServingCertSecretName, nil
	}

	if _, disabled := cpContext.HCP.Annotations[hyperv1.DisablePKIReconciliationAnnotation]; disabled {
		return "", fmt.Errorf(
			"spec.console.servingCertSecretName must be set when the %s annotation is set",
			hyperv1.DisablePKIReconciliationAnnotation,
		)
	}

	return ConsoleServingCertSecretName, nil
}

// resolveDownloadsCertSecretName resolves the secret providing the CLI
// downloads serving certificate: spec.console.downloadsCertSecretName when
// set, else the component-managed cpo-downloads-serving-cert secret
// reconciled from the control plane root CA. The fallback certificate is
// signed by the control plane root CA and is not trusted by browsers; users
// who need a publicly trusted certificate must provide
// downloadsCertSecretName. The DisablePKIReconciliation annotation opts out
// of the fallback: the component never signs certificates then, so the user
// must set downloadsCertSecretName.
func resolveDownloadsCertSecretName(cpContext component.WorkloadContext) (string, error) {
	if cfg := cpContext.HCP.Spec.Console; cfg.DownloadsCertSecretName != "" {
		return cfg.DownloadsCertSecretName, nil
	}

	if _, disabled := cpContext.HCP.Annotations[hyperv1.DisablePKIReconciliationAnnotation]; disabled {
		return "", fmt.Errorf(
			"spec.console.downloadsCertSecretName must be set when the %s annotation is set",
			hyperv1.DisablePKIReconciliationAnnotation,
		)
	}

	return DownloadsServingCertSecretName, nil
}

// isConsoleServingCertReconciled reports whether the component-managed
// cpo-console-serving-cert secret is the resolved serving certificate source and
// must be reconciled: no user-provided servingCertSecretName and a resolvable
// console hostname. The DisablePKIReconciliation annotation disables it too:
// the component never signs certificates then, so the user must set
// servingCertSecretName. When the predicate is false the framework deletes
// an existing secret it owns (see isConsoleServingCertReconciled and the
// DeleteOnlyIfApplied option on the manifest adapter), so a transition to a
// user-provided certificate cleans up after itself without touching a
// secret that merely shares the name.
func isConsoleServingCertReconciled(cpContext component.WorkloadContext) bool {
	if _, disabled := cpContext.HCP.Annotations[hyperv1.DisablePKIReconciliationAnnotation]; disabled {
		return false
	}
	if cpContext.HCP.Spec.Console.ServingCertSecretName != "" {
		return false
	}

	consoleHostname, err := ResolveConsoleHostname(cpContext.HCP)
	return err == nil && consoleHostname != ""
}

// adaptConsoleServingCertSecret reconciles the console serving certificate
// into the cpo-console-serving-cert secret: a certificate signed by the
// control plane root CA covering the console hostname ONLY. It must never
// cover the downloads hostname too: behind the SNI-routed passthrough router
// both hostnames resolve to the same LB IP, and a certificate valid for both
// origins lets browsers coalesce the downloads requests onto the console
// HTTP/2 connection (which lands them on the console bridge auth flow
// instead of the downloads server). The downloads certificate lives in its
// own secret (see adaptDownloadsServingCertSecret). It is only called when
// the manifest predicate says the secret is the resolved source (see
// isConsoleServingCertReconciled).
func adaptConsoleServingCertSecret(cpContext component.WorkloadContext, secret *corev1.Secret) error {
	if cpContext.SkipCertificateSigning {
		return nil
	}

	consoleHostname, err := ResolveConsoleHostname(cpContext.HCP)
	if err != nil {
		return err
	}

	caSecret := manifests.RootCASecret(cpContext.HCP.Namespace)
	if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(caSecret), caSecret); err != nil {
		return fmt.Errorf("failed to get the root CA secret: %w", err)
	}

	secret.Type = corev1.SecretTypeTLS
	return certs.ReconcileSignedCert(
		secret,
		caSecret,
		"console",
		[]string{"openshift"},
		[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		corev1.TLSCertKey,
		corev1.TLSPrivateKeyKey,
		"",
		[]string{consoleHostname},
		nil,
	)
}

// isDownloadsServingCertReconciled reports whether the component-managed
// cpo-downloads-serving-cert secret is the resolved downloads certificate
// source and must be reconciled: no user-provided downloadsCertSecretName and
// a resolvable console hostname (the downloads hostname is derived from it).
// The DisablePKIReconciliation annotation disables it too: the component
// never signs certificates then, so the user must set downloadsCertSecretName.
// When the predicate is false the framework deletes an existing secret it
// owns (see DeleteOnlyIfApplied on the manifest adapter), so a transition to
// a user-provided certificate cleans up after itself without touching a
// secret that merely shares the name.
func isDownloadsServingCertReconciled(cpContext component.WorkloadContext) bool {
	if _, disabled := cpContext.HCP.Annotations[hyperv1.DisablePKIReconciliationAnnotation]; disabled {
		return false
	}
	if cpContext.HCP.Spec.Console.DownloadsCertSecretName != "" {
		return false
	}

	consoleHostname, err := ResolveConsoleHostname(cpContext.HCP)
	return err == nil && consoleHostname != ""
}

// adaptDownloadsServingCertSecret reconciles the CLI downloads serving
// certificate into the cpo-downloads-serving-cert secret: a certificate
// signed by the control plane root CA covering the downloads hostname ONLY —
// never the console hostname (see adaptConsoleServingCertSecret for why the
// two certificates must stay separate). It is only called when the manifest
// predicate says the secret is the resolved source (see
// isDownloadsServingCertReconciled).
func adaptDownloadsServingCertSecret(cpContext component.WorkloadContext, secret *corev1.Secret) error {
	if cpContext.SkipCertificateSigning {
		return nil
	}

	consoleHostname, err := ResolveConsoleHostname(cpContext.HCP)
	if err != nil {
		return err
	}
	downloadsHostname := ResolveDownloadsHostname(cpContext.HCP, consoleHostname)

	caSecret := manifests.RootCASecret(cpContext.HCP.Namespace)
	if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(caSecret), caSecret); err != nil {
		return fmt.Errorf("failed to get the root CA secret: %w", err)
	}

	secret.Type = corev1.SecretTypeTLS
	return certs.ReconcileSignedCert(
		secret,
		caSecret,
		"downloads",
		[]string{"openshift"},
		[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		corev1.TLSCertKey,
		corev1.TLSPrivateKeyKey,
		"",
		[]string{downloadsHostname},
		nil,
	)
}
