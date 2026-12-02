package consoleoperator

import (
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	"github.com/openshift/hypershift/support/certs"
	component "github.com/openshift/hypershift/support/controlplane-component"
	supportpki "github.com/openshift/hypershift/support/pki"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ConsoleServingCertSecretName is the name of the secret the component
// reconciles the console serving certificate into when neither
// spec.console.servingCertSecretName nor a covering API server certificate
// provides one.
const ConsoleServingCertSecretName = "console-serving-cert"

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

	servingCertSecretName, err := resolveServingCertSecretName(cpContext, consoleHostname)
	if err != nil {
		return nil, err
	}

	return &consoleConfig{
		ConsoleHostname:       consoleHostname,
		DownloadsHostname:     resolveDownloadsHostname(cpContext.HCP, consoleHostname),
		ServingCertSecretName: servingCertSecretName,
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
// --console-route-hostname) and the HCP private router (which proxies it as
// an SNI match).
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
	labels[0] = "console"
	return strings.Join(labels, "."), nil
}

// resolveDownloadsHostname resolves the externally visible CLI downloads
// hostname: spec.console.downloadsHostname when set, else the console
// hostname with its leading label replaced by "downloads"
// (console.example.com -> downloads.example.com).
func resolveDownloadsHostname(hcp *hyperv1.HostedControlPlane, consoleHostname string) string {
	if cfg := hcp.Spec.Console; cfg.DownloadsHostname != "" {
		return cfg.DownloadsHostname
	}
	labels := strings.Split(consoleHostname, ".")
	labels[0] = "downloads"
	return strings.Join(labels, ".")
}

// resolveServingCertSecretName resolves the secret providing the console
// serving certificate: spec.console.servingCertSecretName when set, else the
// API server serving certificate secret if its certificate actually covers
// the console hostname (an api.example.com certificate does not cover
// console.example.com unless it is a wildcard), else the component-managed
// console-serving-cert secret reconciled from the control plane root CA.
// The DisablePKIReconciliation annotation opts out of the last fallback: the
// component never signs certificates then, so the user must set
// servingCertSecretName.
func resolveServingCertSecretName(cpContext component.WorkloadContext, consoleHostname string) (string, error) {
	if cfg := cpContext.HCP.Spec.Console; cfg.ServingCertSecretName != "" {
		return cfg.ServingCertSecretName, nil
	}

	if covers, err := apiServerCertCoversHostname(cpContext, consoleHostname); err != nil {
		return "", err
	} else if covers {
		return manifests.KASServerCertSecret(cpContext.HCP.Namespace).Name, nil
	}

	if _, disabled := cpContext.HCP.Annotations[hyperv1.DisablePKIReconciliationAnnotation]; disabled {
		return "", fmt.Errorf(
			"spec.console.servingCertSecretName must be set when the %s annotation is set and the API server serving certificate does not cover the console hostname",
			hyperv1.DisablePKIReconciliationAnnotation,
		)
	}

	return ConsoleServingCertSecretName, nil
}

// apiServerCertCoversHostname reports whether the API server serving
// certificate covers the given hostname. Coverage is determined by the
// certificate's DNS SANs (exact or single-leading-label wildcard match), not
// by name equality with the API endpoint hostname.
func apiServerCertCoversHostname(cpContext component.WorkloadContext, hostname string) (bool, error) {
	kasServerCert := manifests.KASServerCertSecret(cpContext.HCP.Namespace)
	if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(kasServerCert), kasServerCert); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to get the API server serving certificate secret: %w", err)
	}

	// GetSANsFromCertificate expects DER bytes, so the PEM envelope must be
	// decoded first.
	block, _ := pem.Decode(kasServerCert.Data[corev1.TLSCertKey])
	if block == nil {
		// An unparsable certificate cannot be trusted to cover the hostname.
		return false, nil
	}
	dnsNames, _, err := supportpki.GetSANsFromCertificate(block.Bytes)
	if err == nil {
		return certificateCoversHostname(dnsNames, hostname), nil
	}
	// An unparsable certificate cannot be trusted to cover the hostname; fall
	// back to the component-managed certificate.
	return false, nil
}

// certificateCoversHostname reports whether any DNS SAN covers the hostname.
// A wildcard SAN (*.example.com) covers any single leading label
// (console.example.com), per RFC 6125; it never covers the empty label or a
// multi-label prefix. Matching is case-insensitive and ignores a single
// trailing dot, matching how TLS clients compare names.
func certificateCoversHostname(dnsNames []string, hostname string) bool {
	hostname = strings.ToLower(strings.TrimSuffix(hostname, "."))
	for _, san := range dnsNames {
		san = strings.ToLower(strings.TrimSuffix(san, "."))
		if san == hostname {
			return true
		}
		if wildcard, ok := strings.CutPrefix(san, "*."); ok {
			if _, rest, found := strings.Cut(hostname, "."); found && rest == wildcard {
				return true
			}
		}
	}
	return false
}

// isConsoleServingCertReconciled reports whether the component-managed
// console-serving-cert secret is the resolved serving certificate source and
// must be reconciled: no user-provided servingCertSecretName, a resolvable
// console hostname, and no covering API server certificate. The
// DisablePKIReconciliation annotation disables it too: the component never
// signs certificates then, so the user must set servingCertSecretName.
// When the predicate is false the framework deletes an existing
// HCP-owned secret, so a transition to a user-provided or covering
// certificate cleans up after itself.
func isConsoleServingCertReconciled(cpContext component.WorkloadContext) bool {
	if _, disabled := cpContext.HCP.Annotations[hyperv1.DisablePKIReconciliationAnnotation]; disabled {
		return false
	}
	if cpContext.HCP.Spec.Console.ServingCertSecretName != "" {
		return false
	}

	consoleHostname, err := ResolveConsoleHostname(cpContext.HCP)
	if err != nil || consoleHostname == "" {
		return false
	}

	covers, err := apiServerCertCoversHostname(cpContext, consoleHostname)
	if err != nil {
		// A lookup error must not delete the secret; keep reconciling it and
		// let the adapter surface the error for a retry.
		return true
	}
	return !covers
}

// adaptConsoleServingCertSecret reconciles the console serving certificate
// into the console-serving-cert secret: a certificate for the console
// hostname signed by the control plane root CA. It is only called when the
// manifest predicate says the secret is the resolved source (see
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
