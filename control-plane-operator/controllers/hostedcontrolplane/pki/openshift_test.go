package pki

import (
	"bytes"
	"crypto/x509"
	"errors"
	"testing"

	. "github.com/onsi/gomega"

	"github.com/openshift/hypershift/support/certs"
	"github.com/openshift/hypershift/support/config"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	openShiftCertTestNamespace = "clusters-test"

	openShiftControllerManagerName      = "openshift-controller-manager"
	openShiftRouteControllerManagerName = "openshift-route-controller-manager"
	clusterPolicyControllerName         = "cluster-policy-controller"
)

type servingCertReconcileFunc func(secret, ca *corev1.Secret, ownerRef config.OwnerRef) error

func TestReconcileOpenShiftControllerManagerCertSecret(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name string
		test func(g Gomega, secret, ca *corev1.Secret)
	}{
		{
			name: "When the secret is empty, it should issue the openshift-controller-manager identity signed by the root CA",
			test: func(g Gomega, secret, ca *corev1.Secret) {
				g.Expect(ReconcileOpenShiftControllerManagerCertSecret(secret, ca, config.OwnerRef{})).To(Succeed())

				cert := expectServingCertIdentity(g, secret, ca, openShiftControllerManagerName)
				g.Expect(verifyServerName(cert, ca, openShiftRouteControllerManagerName)).ToNot(Succeed())
				g.Expect(verifyServerName(cert, ca, clusterPolicyControllerName)).ToNot(Succeed())
			},
		},
		{
			name: "When the secret already holds a valid certificate, it should keep the existing certificate and key",
			test: func(g Gomega, secret, ca *corev1.Secret) {
				g.Expect(ReconcileOpenShiftControllerManagerCertSecret(secret, ca, config.OwnerRef{})).To(Succeed())
				existingCert := bytes.Clone(secret.Data[corev1.TLSCertKey])
				existingKey := bytes.Clone(secret.Data[corev1.TLSPrivateKeyKey])

				g.Expect(ReconcileOpenShiftControllerManagerCertSecret(secret, ca, config.OwnerRef{})).To(Succeed())
				g.Expect(secret.Data[corev1.TLSCertKey]).To(Equal(existingCert))
				g.Expect(secret.Data[corev1.TLSPrivateKeyKey]).To(Equal(existingKey))
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			tc.test(g, newServingCertTestSecret("openshift-controller-manager-cert"), createTestCA(t))
		})
	}
}

func TestReconcileOpenShiftRouteControllerManagerCertSecret(t *testing.T) {
	t.Parallel()
	testServiceServingCertSecret(t, ReconcileOpenShiftRouteControllerManagerCertSecret, "openshift-route-controller-manager-cert", openShiftRouteControllerManagerName)
}

func TestReconcileClusterPolicyControllerCertSecret(t *testing.T) {
	t.Parallel()
	testServiceServingCertSecret(t, ReconcileClusterPolicyControllerCertSecret, "cluster-policy-controller-cert", clusterPolicyControllerName)
}

// testServiceServingCertSecret runs the shared scenarios for a serving
// certificate that must carry its own component service identity instead of
// the openshift-controller-manager identity it was previously issued with.
func testServiceServingCertSecret(t *testing.T, reconcile servingCertReconcileFunc, secretName, serviceName string) {
	t.Helper()

	testCases := []struct {
		name string
		test func(g Gomega, secret, ca *corev1.Secret)
	}{
		{
			name: "When the secret is empty, it should issue the component service identity signed by the root CA",
			test: func(g Gomega, secret, ca *corev1.Secret) {
				g.Expect(reconcile(secret, ca, config.OwnerRef{})).To(Succeed())

				cert := expectServingCertIdentity(g, secret, ca, serviceName)
				g.Expect(verifyServerName(cert, ca, openShiftControllerManagerName)).ToNot(Succeed(),
					"the certificate must not present the openshift-controller-manager identity")
			},
		},
		{
			name: "When the secret holds a legacy openshift-controller-manager certificate, it should re-sign it in place with the component service identity",
			test: func(g Gomega, secret, ca *corev1.Secret) {
				g.Expect(ReconcileOpenShiftControllerManagerCertSecret(secret, ca, config.OwnerRef{})).To(Succeed())
				expectServingCertIdentity(g, secret, ca, openShiftControllerManagerName)
				legacyCert := bytes.Clone(secret.Data[corev1.TLSCertKey])
				legacyKey := bytes.Clone(secret.Data[corev1.TLSPrivateKeyKey])

				g.Expect(reconcile(secret, ca, config.OwnerRef{})).To(Succeed())

				g.Expect(secret.Name).To(Equal(secretName))
				g.Expect(secret.Data[corev1.TLSCertKey]).ToNot(Equal(legacyCert))
				g.Expect(secret.Data[corev1.TLSPrivateKeyKey]).ToNot(Equal(legacyKey))
				expectServingCertIdentity(g, secret, ca, serviceName)
			},
		},
		{
			name: "When the secret already holds a valid component certificate, it should keep the existing certificate and key",
			test: func(g Gomega, secret, ca *corev1.Secret) {
				g.Expect(reconcile(secret, ca, config.OwnerRef{})).To(Succeed())
				existingCert := bytes.Clone(secret.Data[corev1.TLSCertKey])
				existingKey := bytes.Clone(secret.Data[corev1.TLSPrivateKeyKey])

				g.Expect(reconcile(secret, ca, config.OwnerRef{})).To(Succeed())
				g.Expect(secret.Data[corev1.TLSCertKey]).To(Equal(existingCert))
				g.Expect(secret.Data[corev1.TLSPrivateKeyKey]).To(Equal(existingKey))
			},
		},
		{
			name: "When the CA secret has no signing key, it should return an error without issuing a certificate",
			test: func(g Gomega, secret, ca *corev1.Secret) {
				caWithoutKey := ca.DeepCopy()
				delete(caWithoutKey.Data, certs.CASignerKeyMapKey)

				err := reconcile(secret, caWithoutKey, config.OwnerRef{})
				g.Expect(err).To(MatchError(ContainSubstring("invalid CA signer secret")))
				g.Expect(secret.Data[corev1.TLSCertKey]).To(BeEmpty())
				g.Expect(secret.Data[corev1.TLSPrivateKeyKey]).To(BeEmpty())
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			tc.test(g, newServingCertTestSecret(secretName), createTestCA(t))
		})
	}
}

func newServingCertTestSecret(name string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: openShiftCertTestNamespace,
		},
	}
}

// expectServingCertIdentity asserts that the secret holds a certificate signed by
// ca that carries exactly the service identity of serviceName in the secret's
// namespace, and returns the parsed certificate.
func expectServingCertIdentity(g Gomega, secret, ca *corev1.Secret, serviceName string) *x509.Certificate {
	g.Expect(secret.Data[corev1.TLSPrivateKeyKey]).ToNot(BeEmpty())
	cert, err := certs.PemToCertificate(secret.Data[corev1.TLSCertKey])
	g.Expect(err).ToNot(HaveOccurred())

	g.Expect(cert.Subject.CommonName).To(Equal(serviceName))
	g.Expect(cert.Subject.Organization).To(Equal([]string{"openshift"}))
	g.Expect(cert.Subject.OrganizationalUnit).To(BeEmpty())
	g.Expect(cert.DNSNames).To(ConsistOf(
		serviceName,
		serviceName+"."+secret.Namespace+".svc",
		serviceName+"."+secret.Namespace+".svc.cluster.local",
	))
	g.Expect(cert.IPAddresses).To(BeEmpty())
	g.Expect(cert.ExtKeyUsage).To(ConsistOf(x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth))
	g.Expect(secret.Data[certs.CASignerCertMapKey]).To(Equal(ca.Data[certs.CASignerCertMapKey]))
	g.Expect(verifyServerName(cert, ca, serviceName)).To(Succeed())
	return cert
}

// verifyServerName verifies cert as a TLS server certificate for serverName
// against the CA certificate in the ca secret.
func verifyServerName(cert *x509.Certificate, ca *corev1.Secret, serverName string) error {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca.Data[certs.CASignerCertMapKey]) {
		return errors.New("failed to parse CA certificate")
	}
	_, err := cert.Verify(x509.VerifyOptions{
		Roots:     roots,
		DNSName:   serverName,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	return err
}
