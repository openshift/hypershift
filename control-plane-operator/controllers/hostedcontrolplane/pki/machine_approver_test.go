package pki

import (
	"crypto/x509"
	"slices"
	"testing"

	"github.com/openshift/hypershift/support/certs"
	"github.com/openshift/hypershift/support/config"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestReconcileMachineApproverMetricsServingCertSecret(t *testing.T) {
	owner := config.OwnerRef{Reference: &metav1.OwnerReference{APIVersion: "hypershift.openshift.io/v1beta1", Kind: "HostedControlPlane", Name: "example", UID: types.UID("hcp-uid")}}
	ca := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "root-ca", Namespace: "hcp"}}
	if err := reconcileSelfSignedCA(ca, owner, "openshift", "root-ca"); err != nil {
		t.Fatal(err)
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "machine-approver-metrics-serving-cert", Namespace: "hcp"}}
	if err := ReconcileMachineApproverMetricsServingCertSecret(secret, ca, owner); err != nil {
		t.Fatal(err)
	}
	cert, err := certs.PemToCertificate(secret.Data[corev1.TLSCertKey])
	if err != nil {
		t.Fatal(err)
	}
	root, err := certs.PemToCertificate(ca.Data[certs.CASignerCertMapKey])
	if err != nil {
		t.Fatal(err)
	}
	if err := cert.CheckSignatureFrom(root); err != nil {
		t.Fatalf("serving certificate not signed by HCP root-ca: %v", err)
	}
	for _, name := range []string{"machine-approver-metrics", "machine-approver-metrics.hcp.svc", "machine-approver-metrics.hcp.svc.cluster.local"} {
		if !slices.Contains(cert.DNSNames, name) {
			t.Errorf("serving certificate missing DNS name %s: %v", name, cert.DNSNames)
		}
	}
	if !slices.Contains(cert.ExtKeyUsage, x509.ExtKeyUsageServerAuth) {
		t.Errorf("serving certificate lacks server authentication usage: %v", cert.ExtKeyUsage)
	}
	if len(secret.OwnerReferences) != 1 || secret.OwnerReferences[0].UID != owner.Reference.UID {
		t.Errorf("serving secret has wrong owner: %+v", secret.OwnerReferences)
	}
}
