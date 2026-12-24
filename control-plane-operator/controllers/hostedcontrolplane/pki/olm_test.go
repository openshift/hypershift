package pki

import (
	"bytes"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	"github.com/openshift/hypershift/support/certs"
	"github.com/openshift/hypershift/support/config"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
)

func TestReconcileOLMCollectProfilesClientCertSecret(t *testing.T) {
	t.Parallel()

	ownerRef := config.OwnerRef{
		Reference: &metav1.OwnerReference{
			APIVersion: "hypershift.openshift.io/v1beta1",
			Kind:       "HostedControlPlane",
			Name:       "test-hcp",
			UID:        types.UID("test-hcp-uid"),
			Controller: ptr.To(true),
		},
	}
	newClientSecret := func() *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "clusters-test", Name: "olm-collect-profiles-client"}}
	}
	signerPool := func(t *testing.T, signer *corev1.Secret) *x509.CertPool {
		t.Helper()
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(signer.Data[certs.CASignerCertMapKey]) {
			t.Fatal("failed to parse the signer certificate")
		}
		return pool
	}

	testCases := []struct {
		name     string
		validate func(t *testing.T, g Gomega, signer *corev1.Secret)
	}{
		{
			name: "When the CSR signer is valid, it should issue an unprivileged client certificate that verifies against the signer",
			validate: func(t *testing.T, g Gomega, signer *corev1.Secret) {
				secret := newClientSecret()
				g.Expect(ReconcileOLMCollectProfilesClientCertSecret(secret, signer, ownerRef)).To(Succeed())

				g.Expect(secret.OwnerReferences).To(Equal([]metav1.OwnerReference{*ownerRef.Reference}))
				g.Expect(secret.Type).To(Equal(corev1.SecretTypeOpaque))
				g.Expect(slices.Sorted(maps.Keys(secret.Data))).To(Equal([]string{
					certs.CASignerCertMapKey, corev1.TLSCertKey, corev1.TLSPrivateKeyKey,
				}))
				g.Expect(secret.Data[certs.CASignerCertMapKey]).To(Equal(signer.Data[certs.CASignerCertMapKey]),
					"ca.crt should be the signer certificate")
				g.Expect(len(secret.Data[corev1.TLSPrivateKeyKey])).To(BeNumerically(">", 0), "tls.key should be populated")

				cert, err := certs.PemToCertificate(secret.Data[corev1.TLSCertKey])
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(cert.Subject.CommonName).To(Equal(olmCollectProfilesClientCommonName))
				g.Expect(cert.Subject.CommonName).ToNot(Equal(config.MetricsClientCommonName))
				g.Expect(strings.HasPrefix(cert.Subject.CommonName, "system:serviceaccount:")).To(BeFalse(),
					"the identity should not be interpreted as a service account")
				g.Expect(strings.HasPrefix(cert.Subject.CommonName, "system:node:")).To(BeFalse(),
					"the identity should not be interpreted as a node")
				g.Expect(cert.Subject.Organization).To(BeEmpty(), "the identity should not belong to any group")
				g.Expect(cert.ExtKeyUsage).To(Equal([]x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}))
				g.Expect(cert.IsCA).To(BeFalse())

				_, err = cert.Verify(x509.VerifyOptions{
					Roots:     signerPool(t, signer),
					KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
				})
				g.Expect(err).ToNot(HaveOccurred(), "the certificate should verify as a client certificate against the signer")
			},
		},
		{
			name: "When the metrics client certificate is issued by the same signer, it should have a distinct identity and key pair",
			validate: func(t *testing.T, g Gomega, signer *corev1.Secret) {
				secret := newClientSecret()
				g.Expect(ReconcileOLMCollectProfilesClientCertSecret(secret, signer, ownerRef)).To(Succeed())
				metricsClient := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "clusters-test", Name: "metrics-client"}}
				g.Expect(ReconcileMetricsSAClientCertSecret(metricsClient, signer, ownerRef)).To(Succeed())

				cert, err := certs.PemToCertificate(secret.Data[corev1.TLSCertKey])
				g.Expect(err).ToNot(HaveOccurred())
				metricsCert, err := certs.PemToCertificate(metricsClient.Data[corev1.TLSCertKey])
				g.Expect(err).ToNot(HaveOccurred())

				g.Expect(cert.Subject.CommonName).ToNot(Equal(metricsCert.Subject.CommonName))
				publicKey, ok := cert.PublicKey.(interface{ Equal(crypto.PublicKey) bool })
				g.Expect(ok).To(BeTrue(), "the public key type should support comparison")
				g.Expect(publicKey.Equal(metricsCert.PublicKey)).To(BeFalse(), "the key pairs should be independent")
				g.Expect(secret.Data[certs.CASignerCertMapKey]).To(Equal(metricsClient.Data[certs.CASignerCertMapKey]),
					"both secrets should carry the same CA certificate")
				for _, c := range []*x509.Certificate{cert, metricsCert} {
					_, err := c.Verify(x509.VerifyOptions{
						Roots:     signerPool(t, signer),
						KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
					})
					g.Expect(err).ToNot(HaveOccurred(), "%s should verify against the shared signer", c.Subject.CommonName)
				}
			},
		},
		{
			name: "When reconciled again with the same signer, it should keep the issued certificate and key",
			validate: func(t *testing.T, g Gomega, signer *corev1.Secret) {
				secret := newClientSecret()
				g.Expect(ReconcileOLMCollectProfilesClientCertSecret(secret, signer, ownerRef)).To(Succeed())
				firstCert := bytes.Clone(secret.Data[corev1.TLSCertKey])
				firstKey := bytes.Clone(secret.Data[corev1.TLSPrivateKeyKey])

				g.Expect(ReconcileOLMCollectProfilesClientCertSecret(secret, signer, ownerRef)).To(Succeed())
				g.Expect(bytes.Equal(firstCert, secret.Data[corev1.TLSCertKey])).To(BeTrue(), "tls.crt should not be reissued")
				g.Expect(bytes.Equal(firstKey, secret.Data[corev1.TLSPrivateKeyKey])).To(BeTrue(), "tls.key should not be regenerated")
				g.Expect(secret.OwnerReferences).To(HaveLen(1))
			},
		},
		{
			name: "When the signer secret has no private key, it should return an error",
			validate: func(t *testing.T, g Gomega, signer *corev1.Secret) {
				incomplete := signer.DeepCopy()
				delete(incomplete.Data, certs.CASignerKeyMapKey)
				secret := newClientSecret()
				g.Expect(ReconcileOLMCollectProfilesClientCertSecret(secret, incomplete, ownerRef)).
					To(MatchError(ContainSubstring("invalid CA signer secret")))
				_, hasKey := secret.Data[corev1.TLSPrivateKeyKey]
				g.Expect(hasKey).To(BeFalse(), "no key should be issued without a valid signer")
			},
		},
		{
			name: "When presented to a TLS server that trusts the signer, it should complete a verified mutual TLS handshake",
			validate: func(t *testing.T, g Gomega, signer *corev1.Secret) {
				secret := newClientSecret()
				g.Expect(ReconcileOLMCollectProfilesClientCertSecret(secret, signer, ownerRef)).To(Succeed())

				// The server mirrors the OLM pprof endpoints: client certificates are verified against the
				// metrics client CA when given, and requests without a verified chain are rejected.
				server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					w.WriteHeader(http.StatusOK)
				}))
				server.TLS = &tls.Config{
					ClientCAs:  signerPool(t, signer),
					ClientAuth: tls.VerifyClientCertIfGiven,
					MinVersion: tls.VersionTLS12,
				}
				server.StartTLS()
				t.Cleanup(server.Close)

				// Each request uses its own transport, which trusts only the test server certificate, so that
				// a TLS connection is never reused across client identities.
				get := func(clientCerts []tls.Certificate) int {
					baseTransport, ok := server.Client().Transport.(*http.Transport)
					g.Expect(ok).To(BeTrue())
					transport := baseTransport.Clone()
					defer transport.CloseIdleConnections()
					transport.TLSClientConfig.Certificates = clientCerts
					httpClient := &http.Client{Transport: transport}
					req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/debug/pprof/heap", nil)
					g.Expect(err).ToNot(HaveOccurred())
					resp, err := httpClient.Do(req)
					g.Expect(err).ToNot(HaveOccurred())
					defer resp.Body.Close()
					return resp.StatusCode
				}

				g.Expect(get(nil)).To(Equal(http.StatusForbidden), "a request without a client certificate should be rejected")
				clientCert, err := tls.X509KeyPair(secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey])
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(get([]tls.Certificate{clientCert})).To(Equal(http.StatusOK))
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			tc.validate(t, g, reconcileTestSigner(t, ReconcileKubeCSRSigner))
		})
	}
}
