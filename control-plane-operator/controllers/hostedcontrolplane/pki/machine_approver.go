package pki

import (
	"fmt"

	"github.com/openshift/hypershift/support/config"

	corev1 "k8s.io/api/core/v1"
)

func ReconcileMachineApproverMetricsServingCertSecret(secret, ca *corev1.Secret, ownerRef config.OwnerRef) error {
	dnsNames := []string{
		"machine-approver-metrics",
		fmt.Sprintf("machine-approver-metrics.%s.svc", secret.Namespace),
		fmt.Sprintf("machine-approver-metrics.%s.svc.cluster.local", secret.Namespace),
	}
	return reconcileSignedCertWithAddresses(secret, ca, ownerRef, "machine-approver-metrics", []string{"openshift"}, X509UsageServerAuth, dnsNames, nil)
}
