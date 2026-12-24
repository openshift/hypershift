package pki

import (
	"fmt"

	"github.com/openshift/hypershift/support/config"

	corev1 "k8s.io/api/core/v1"
)

// olmCollectProfilesClientCommonName identifies olm-collect-profiles to the olm-operator and catalog-operator
// pprof endpoints, which accept any client certificate that chains to their client CA. It is deliberately
// distinct from the metrics client identity, carries no organization (and therefore no group membership),
// and avoids the service account and node user prefixes. HyperShift grants it no RBAC bindings, so where the
// signer is trusted for authentication it only receives the default permissions of authenticated users.
const olmCollectProfilesClientCommonName = "system:hypershift:olm-collect-profiles"

// ReconcileOLMCollectProfilesClientCertSecret issues the olm-collect-profiles client certificate. It must be
// signed by the same CA that signs the metrics client certificate, because the OLM operators verify client
// certificates against the CA bundle of the metrics client secret.
func ReconcileOLMCollectProfilesClientCertSecret(secret, ca *corev1.Secret, ownerRef config.OwnerRef) error {
	return reconcileSignedCert(secret, ca, ownerRef, olmCollectProfilesClientCommonName, nil, X509UsageClientAuth)
}

func ReconcileOLMPackageServerCertSecret(secret, ca *corev1.Secret, ownerRef config.OwnerRef) error {
	dnsNames := []string{
		"packageserver",
		fmt.Sprintf("packageserver.%s.svc", secret.Namespace),
		fmt.Sprintf("packageserver.%s.svc.cluster.local", secret.Namespace),
		"packageserver.default.svc",
		"packageserver.default.svc.cluster.local",
	}
	return reconcileSignedCertWithAddresses(secret, ca, ownerRef, "packageserver", []string{"openshift"}, X509UsageClientServerAuth, dnsNames, nil)
}

func ReconcileOLMCatalogOperatorServingCertSecret(secret, ca *corev1.Secret, ownerRef config.OwnerRef) error {
	dnsNames := []string{
		"catalog-operator-metrics",
		fmt.Sprintf("catalog-operator-metrics.%s.svc", secret.Namespace),
		fmt.Sprintf("catalog-operator-metrics.%s.svc.cluster.local", secret.Namespace),
	}
	return reconcileSignedCertWithAddresses(secret, ca, ownerRef, "catalog-operator-metrics", []string{"openshift"}, X509UsageClientServerAuth, dnsNames, nil)
}

func ReconcileOLMOperatorServingCertSecret(secret, ca *corev1.Secret, ownerRef config.OwnerRef) error {
	dnsNames := []string{
		"olm-operator-metrics",
		fmt.Sprintf("olm-operator-metrics.%s.svc", secret.Namespace),
		fmt.Sprintf("olm-operator-metrics.%s.svc.cluster.local", secret.Namespace),
	}
	return reconcileSignedCertWithAddresses(secret, ca, ownerRef, "olm-operator-metrics", []string{"openshift"}, X509UsageClientServerAuth, dnsNames, nil)
}
