package hostedcontrolplane

import (
	"bytes"
	"context"
	"crypto"
	"crypto/x509"
	"errors"
	"maps"
	"slices"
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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestHostedControlPlaneReconciler_SetupKASClientSigners(t *testing.T) {
	t.Parallel()

	writeErr := errors.New("collect-profiles client secret write failed")
	testCases := []struct {
		name     string
		writeErr error
	}{
		{
			name: "When the client signers are reconciled, it should issue independent metrics and collect-profiles client certificates from the CSR signer",
		},
		{
			name:     "When writing the collect-profiles client secret fails, it should return the wrapped error",
			writeErr: writeErr,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcp := &hyperv1.HostedControlPlane{ObjectMeta: metav1.ObjectMeta{Namespace: "clusters-test", Name: "test", UID: "test-hcp-uid"}}
			collectProfilesKey := client.ObjectKeyFromObject(manifests.OLMCollectProfilesClientCertSecret(hcp.Namespace))
			c := fake.NewClientBuilder().WithScheme(api.Scheme).WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*corev1.Secret); ok && tc.writeErr != nil && client.ObjectKeyFromObject(obj) == collectProfilesKey {
						return tc.writeErr
					}
					return c.Create(ctx, obj, opts...)
				},
			}).Build()
			r := &HostedControlPlaneReconciler{Client: c}
			r.setup(upsert.New(false).CreateOrUpdate)
			p := &pki.PKIParams{OwnerRef: config.OwnerRefFrom(hcp)}

			err := r.setupKASClientSigners(t.Context(), hcp, p, r.createOrUpdate(hcp), nil)

			metricsClient := manifests.MetricsClientCertSecret(hcp.Namespace)
			collectProfilesClient := manifests.OLMCollectProfilesClientCertSecret(hcp.Namespace)
			if tc.writeErr != nil {
				g.Expect(err).To(MatchError(ContainSubstring("failed to reconcile olm collect-profiles client cert secret")))
				g.Expect(err).To(MatchError(tc.writeErr), "it should preserve the underlying error")
				g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(metricsClient), metricsClient)).To(Succeed(),
					"the metrics client certificate should be reconciled before the collect-profiles client certificate")
				g.Expect(apierrors.IsNotFound(c.Get(t.Context(), collectProfilesKey, collectProfilesClient))).To(BeTrue())
				return
			}
			g.Expect(err).ToNot(HaveOccurred())

			csrSigner := manifests.CSRSignerCASecret(hcp.Namespace)
			g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(csrSigner), csrSigner)).To(Succeed())
			signerPool := x509.NewCertPool()
			g.Expect(signerPool.AppendCertsFromPEM(csrSigner.Data[certs.CASignerCertMapKey])).To(BeTrue())

			var issued []*x509.Certificate
			for _, secret := range []*corev1.Secret{metricsClient, collectProfilesClient} {
				g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(secret), secret)).To(Succeed())
				g.Expect(secret.OwnerReferences).To(Equal([]metav1.OwnerReference{*config.ControllerOwnerRef(hcp)}),
					"%s should be owned by the hosted control plane", secret.Name)
				g.Expect(slices.Sorted(maps.Keys(secret.Data))).To(Equal([]string{
					certs.CASignerCertMapKey, corev1.TLSCertKey, corev1.TLSPrivateKeyKey,
				}), "%s should contain the CA certificate and a client key pair", secret.Name)
				g.Expect(secret.Data[certs.CASignerCertMapKey]).To(Equal(csrSigner.Data[certs.CASignerCertMapKey]),
					"%s should carry the CSR signer certificate", secret.Name)

				cert, err := certs.PemToCertificate(secret.Data[corev1.TLSCertKey])
				g.Expect(err).ToNot(HaveOccurred())
				_, err = cert.Verify(x509.VerifyOptions{
					Roots:     signerPool,
					KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
				})
				g.Expect(err).ToNot(HaveOccurred(), "%s should verify as a client certificate against the CSR signer", secret.Name)
				issued = append(issued, cert)
			}

			metricsCert, collectProfilesCert := issued[0], issued[1]
			g.Expect(collectProfilesCert.Subject.CommonName).ToNot(Equal(metricsCert.Subject.CommonName))
			g.Expect(collectProfilesCert.Subject.Organization).To(BeEmpty())
			publicKey, ok := collectProfilesCert.PublicKey.(interface{ Equal(crypto.PublicKey) bool })
			g.Expect(ok).To(BeTrue(), "the public key type should support comparison")
			g.Expect(publicKey.Equal(metricsCert.PublicKey)).To(BeFalse(), "the key pairs should be independent")

			issuedCert := bytes.Clone(collectProfilesClient.Data[corev1.TLSCertKey])
			issuedKey := bytes.Clone(collectProfilesClient.Data[corev1.TLSPrivateKeyKey])
			g.Expect(r.setupKASClientSigners(t.Context(), hcp, p, r.createOrUpdate(hcp), nil)).To(Succeed())
			g.Expect(c.Get(t.Context(), collectProfilesKey, collectProfilesClient)).To(Succeed())
			g.Expect(bytes.Equal(issuedCert, collectProfilesClient.Data[corev1.TLSCertKey])).To(BeTrue(),
				"a second reconciliation should not reissue the collect-profiles client certificate")
			g.Expect(bytes.Equal(issuedKey, collectProfilesClient.Data[corev1.TLSPrivateKeyKey])).To(BeTrue(),
				"a second reconciliation should not regenerate the collect-profiles client key")
		})
	}
}
