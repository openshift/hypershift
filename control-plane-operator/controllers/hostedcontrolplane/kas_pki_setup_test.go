package hostedcontrolplane

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"sort"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/pki"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/certs"
	"github.com/openshift/hypershift/support/config"
	"github.com/openshift/hypershift/support/upsert"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const kasClientSignersNamespace = "clusters-example"

// kasClientSignersFixture is the result of one setupKASClientSigners call, together with the
// fake client holding the generated key material.
type kasClientSignersFixture struct {
	ctx    context.Context
	client client.Client
	rootCA *x509.Certificate
}

// newKASClientSignersFixture reconciles the root CA and then the KAS client signers against a
// fresh fake client, so that each fixture is fully isolated from every other one.
//
// setupKASClientSigners generates fresh key material on every call, which is expensive, so
// prefer sharing a fixture across assertions that do not change its inputs.
func newKASClientSignersFixture(t *testing.T, additionalClientCAs ...*corev1.ConfigMap) *kasClientSignersFixture {
	t.Helper()

	ctx := context.Background()
	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: kasClientSignersNamespace},
	}
	c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcp.DeepCopy()).Build()
	r := &HostedControlPlaneReconciler{Client: c}
	p := &pki.PKIParams{Namespace: kasClientSignersNamespace, OwnerRef: config.OwnerRefFrom(hcp)}

	rootCASecret := manifests.RootCASecret(kasClientSignersNamespace)
	if err := pki.ReconcileRootCA(rootCASecret, p.OwnerRef); err != nil {
		t.Fatalf("failed to reconcile root CA: %v", err)
	}
	if err := c.Create(ctx, rootCASecret); err != nil {
		t.Fatalf("failed to create root CA secret: %v", err)
	}

	if err := r.setupKASClientSigners(ctx, hcp, p, upsert.New(false).CreateOrUpdate, rootCASecret, additionalClientCAs...); err != nil {
		t.Fatalf("failed to set up KAS client signers: %v", err)
	}

	rootCA := parseTestCertificates(t, rootCASecret.Data[certs.CASignerCertMapKey])
	if len(rootCA) != 1 {
		t.Fatalf("expected a single root CA certificate, got %d", len(rootCA))
	}

	return &kasClientSignersFixture{ctx: ctx, client: c, rootCA: rootCA[0]}
}

func (f *kasClientSignersFixture) bundle(t *testing.T, cm *corev1.ConfigMap) []*x509.Certificate {
	t.Helper()
	g := NewWithT(t)
	g.Expect(f.client.Get(f.ctx, client.ObjectKeyFromObject(cm), cm)).To(Succeed())
	parsed := parseTestCertificates(t, []byte(cm.Data[certs.CASignerCertMapKey]))
	g.Expect(parsed).ToNot(BeEmpty(), "bundle %s is empty", cm.Name)
	return parsed
}

func (f *kasClientSignersFixture) clientCert(t *testing.T, secret *corev1.Secret) *x509.Certificate {
	t.Helper()
	g := NewWithT(t)
	g.Expect(f.client.Get(f.ctx, client.ObjectKeyFromObject(secret), secret)).To(Succeed())
	parsed := parseTestCertificates(t, secret.Data[corev1.TLSCertKey])
	g.Expect(parsed).To(HaveLen(1), "secret %s should hold a single leaf certificate", secret.Name)
	return parsed[0]
}

// TestHostedControlPlaneReconciler_SetupKASClientSigners asserts that client certificate
// trust is kept separate from the global HyperShift CA: the kube-apiserver --client-ca-file
// bundle is assembled exclusively from dedicated per-purpose client signers, so a client
// certificate such as system:admin can never be validated against the root CA that the
// guest cluster distributes as kube-root-ca.crt (and vice versa).
func TestHostedControlPlaneReconciler_SetupKASClientSigners(t *testing.T) {
	f := newKASClientSignersFixture(t)

	t.Run("When the KAS client CA bundle is reconciled, it should contain only the dedicated client signers and not the global root CA", func(t *testing.T) {
		g := NewWithT(t)

		g.Expect(subjectCommonNames(f.bundle(t, manifests.TotalClientCABundle(kasClientSignersNamespace)))).To(Equal([]string{
			"admin-kubeconfig-signer",
			"hcco-signer",
			"kas-bootstrap-container-signer",
			"kube-apiserver-to-kubelet-signer",
			"kube-control-plane-signer",
			"kube-csr-signer",
		}), "the --client-ca-file bundle must be built from the per-purpose client signers only")
	})

	t.Run("When the aggregator client CA is reconciled, it should be separate from the KAS client CA bundle", func(t *testing.T) {
		g := NewWithT(t)

		// --requestheader-client-ca-file carries its own trust root so that a front-proxy
		// certificate cannot be used as an ordinary client certificate.
		g.Expect(subjectCommonNames(f.bundle(t, manifests.AggregatorClientCAConfigMap(kasClientSignersNamespace)))).To(Equal([]string{"aggregator-signer"}))
		g.Expect(subjectCommonNames(f.bundle(t, manifests.TotalClientCABundle(kasClientSignersNamespace)))).ToNot(ContainElement("aggregator-signer"))
	})

	t.Run("When the kubelet client CA bundle is reconciled, it should contain only the signers kubelets must trust", func(t *testing.T) {
		g := NewWithT(t)

		g.Expect(subjectCommonNames(f.bundle(t, manifests.KubeletClientCABundle(kasClientSignersNamespace)))).To(Equal([]string{
			"kube-apiserver-to-kubelet-signer",
			"kube-csr-signer",
		}))
	})

	t.Run("When a client certificate is verified against the global root CA, it should fail", func(t *testing.T) {
		g := NewWithT(t)

		rootCAPool := x509.NewCertPool()
		rootCAPool.AddCert(f.rootCA)
		clientCAPool := x509.NewCertPool()
		for _, cert := range f.bundle(t, manifests.TotalClientCABundle(kasClientSignersNamespace)) {
			clientCAPool.AddCert(cert)
		}

		for _, tc := range []struct {
			name   string
			secret *corev1.Secret
		}{
			{name: "system:admin", secret: manifests.SystemAdminClientCertSecret(kasClientSignersNamespace)},
			{name: "system:hosted-cluster-config", secret: manifests.HCCOClientCertSecret(kasClientSignersNamespace)},
			{name: "system:kas-bootstrap-container", secret: manifests.KASBootstrapContainerClientCertSecret(kasClientSignersNamespace)},
			{name: "system:kube-controller-manager", secret: manifests.KubeControllerManagerClientCertSecret(kasClientSignersNamespace)},
			{name: "system:kube-scheduler", secret: manifests.KubeSchedulerClientCertSecret(kasClientSignersNamespace)},
		} {
			clientCert := f.clientCert(t, tc.secret)
			verifyOpts := x509.VerifyOptions{
				CurrentTime: clientCert.NotBefore,
				KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
			}

			verifyOpts.Roots = rootCAPool
			_, err := clientCert.Verify(verifyOpts)
			g.Expect(err).To(MatchError(ContainSubstring("x509: certificate signed by unknown authority")),
				"the %s client certificate must not chain up to the global root CA", tc.name)

			verifyOpts.Roots = clientCAPool
			_, err = clientCert.Verify(verifyOpts)
			g.Expect(err).ToNot(HaveOccurred(),
				"the %s client certificate must chain up to the KAS client CA bundle", tc.name)
		}
	})

	t.Run("When an additional client CA is supplied, it should be trusted for clients without being added to the root CA", func(t *testing.T) {
		g := NewWithT(t)

		// Break-glass credentials minted by the control-plane-pki-operator reach the KAS
		// through the additional client CA bundle, which must widen client trust only.
		breakGlassSigner := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "customer-system-admin-signer", Namespace: kasClientSignersNamespace}}
		g.Expect(certs.ReconcileSelfSignedCA(breakGlassSigner, "customer-break-glass-signer", "openshift")).To(Succeed())
		additional := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "total-client-ca", Namespace: kasClientSignersNamespace},
			Data:       map[string]string{certs.OCPCASignerCertMapKey: string(breakGlassSigner.Data[certs.CASignerCertMapKey])},
		}

		// Reconciled into its own fixture so that the bundles asserted above are left intact.
		withAdditionalCA := newKASClientSignersFixture(t, additional)

		g.Expect(subjectCommonNames(withAdditionalCA.bundle(t, manifests.TotalClientCABundle(kasClientSignersNamespace)))).To(ContainElement("customer-break-glass-signer"))
		g.Expect(subjectCommonNames(withAdditionalCA.bundle(t, manifests.TotalClientCABundle(kasClientSignersNamespace)))).ToNot(ContainElement("root-ca"))
		g.Expect(subjectCommonNames(withAdditionalCA.bundle(t, manifests.KubeletClientCABundle(kasClientSignersNamespace)))).ToNot(ContainElement("customer-break-glass-signer"))
	})
}

func parseTestCertificates(t *testing.T, pemBytes []byte) []*x509.Certificate {
	t.Helper()
	var parsed []*x509.Certificate
	for rest := pemBytes; len(rest) > 0; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			t.Fatalf("failed to decode PEM block from %q", string(pemBytes))
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatalf("failed to parse certificate: %v", err)
		}
		parsed = append(parsed, cert)
	}
	return parsed
}

func subjectCommonNames(certificates []*x509.Certificate) []string {
	names := make([]string, 0, len(certificates))
	for _, cert := range certificates {
		names = append(names, cert.Subject.CommonName)
	}
	sort.Strings(names)
	return names
}
