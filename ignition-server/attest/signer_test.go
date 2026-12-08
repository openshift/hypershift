package attest

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	"github.com/openshift/hypershift/support/certs"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestParseAndVerifyCSR(t *testing.T) {
	ecdsaCSR := mustCreateECDSACSR(t, pkix.Name{CommonName: "ignored"}, nil, nil)
	rsaCSR := mustCreateRSACSR(t, 2048)
	weakRSACSR := mustCreateRSACSR(t, 1024)

	tamperedCSR := append([]byte(nil), ecdsaCSR...)
	block, _ := pem.Decode(tamperedCSR)
	block.Bytes[len(block.Bytes)-1] ^= 0xff
	tamperedCSR = pem.EncodeToMemory(block)

	tests := []struct {
		name      string
		csrPEM    []byte
		expectErr error
	}{
		{
			name:   "When CSR uses ECDSA P-256 with a valid self-signature, it should parse successfully",
			csrPEM: ecdsaCSR,
		},
		{
			name:   "When CSR uses 2048-bit RSA with a valid self-signature, it should parse successfully",
			csrPEM: rsaCSR,
		},
		{
			name:      "When CSR has a weak 1024-bit RSA key, it should reject with ErrInvalidCSR",
			csrPEM:    weakRSACSR,
			expectErr: ErrInvalidCSR,
		},
		{
			name:      "When CSR signature is tampered, it should reject with ErrInvalidCSR",
			csrPEM:    tamperedCSR,
			expectErr: ErrInvalidCSR,
		},
		{
			name:      "When CSR is not valid PEM, it should reject with ErrInvalidCSR",
			csrPEM:    []byte("not-a-pem"),
			expectErr: ErrInvalidCSR,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			csr, err := ParseAndVerifyCSR(tc.csrPEM)
			if tc.expectErr != nil {
				g.Expect(err).To(HaveOccurred())
				g.Expect(errors.Is(err, tc.expectErr)).To(BeTrue(), "expected %v, got %v", tc.expectErr, err)
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(csr).ToNot(BeNil())
			g.Expect(csr.PublicKey).ToNot(BeNil())
		})
	}
}

func TestSecretCertSigner_SignKubeletClientCert(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	caCert, caCertPEM, caKeyPEM := mustCreateTestCA(t, now)

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)

	validCASecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      CSRSignerSecretName,
			Namespace: "clusters-test",
		},
		Data: map[string][]byte{
			certs.CASignerCertMapKey: caCertPEM,
			certs.CASignerKeyMapKey:  caKeyPEM,
		},
	}

	ecdsaCSR, err := ParseAndVerifyCSR(mustCreateECDSACSR(t, pkix.Name{
		CommonName:   "system:admin",
		Organization: []string{"system:masters"},
	}, []string{"evil.example.com"}, []net.IP{net.ParseIP("10.0.0.1")}))
	if err != nil {
		t.Fatalf("failed to parse test ECDSA CSR: %v", err)
	}

	rsaCSR, err := ParseAndVerifyCSR(mustCreateRSACSR(t, 2048))
	if err != nil {
		t.Fatalf("failed to parse test RSA CSR: %v", err)
	}

	tests := []struct {
		name      string
		objects   []runtime.Object
		csr       *x509.CertificateRequest
		nodeName  string
		validity  time.Duration
		nowTime   time.Time
		expectErr error
		verify    func(g Gomega, certPEM []byte, expiresAt time.Time)
	}{
		{
			name:     "When given a valid ECDSA CSR with forged admin subject and SANs, it should stamp system:node identity and ignore forged fields",
			objects:  []runtime.Object{validCASecret},
			csr:      ecdsaCSR,
			nodeName: "ip-10-0-1-42.ec2.internal",
			validity: 12 * time.Hour,
			verify: func(g Gomega, certPEM []byte, expiresAt time.Time) {
				pemBlock, _ := pem.Decode(certPEM)
				g.Expect(pemBlock).ToNot(BeNil())
				g.Expect(pemBlock.Type).To(Equal("CERTIFICATE"))

				leaf, err := x509.ParseCertificate(pemBlock.Bytes)
				g.Expect(err).ToNot(HaveOccurred())

				// Verify chain against cluster-signer-ca
				roots := x509.NewCertPool()
				roots.AddCert(caCert)
				_, err = leaf.Verify(x509.VerifyOptions{
					Roots:       roots,
					CurrentTime: now,
					KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
				})
				g.Expect(err).ToNot(HaveOccurred())

				// Authoritative identity enforced; forged fields stripped
				g.Expect(leaf.Subject.CommonName).To(Equal("system:node:ip-10-0-1-42.ec2.internal"))
				g.Expect(leaf.Subject.Organization).To(Equal([]string{"system:nodes"}))
				g.Expect(leaf.DNSNames).To(BeEmpty())
				g.Expect(leaf.IPAddresses).To(BeEmpty())
				g.Expect(leaf.IsCA).To(BeFalse())
				g.Expect(leaf.ExtKeyUsage).To(Equal([]x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}))
				g.Expect(leaf.NotAfter).To(Equal(now.Add(12 * time.Hour)))
				g.Expect(expiresAt).To(Equal(leaf.NotAfter))
			},
		},
		{
			name:     "When given a valid 2048-bit RSA CSR and zero validity, it should default to 24h validity",
			objects:  []runtime.Object{validCASecret},
			csr:      rsaCSR,
			nodeName: "worker-rsa-0",
			validity: 0,
			verify: func(g Gomega, certPEM []byte, expiresAt time.Time) {
				pemBlock, _ := pem.Decode(certPEM)
				g.Expect(pemBlock).ToNot(BeNil())
				leaf, err := x509.ParseCertificate(pemBlock.Bytes)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(leaf.Subject.CommonName).To(Equal("system:node:worker-rsa-0"))
				g.Expect(leaf.NotAfter).To(Equal(now.Add(DefaultCertValidity)))
				g.Expect(leaf.KeyUsage & x509.KeyUsageKeyEncipherment).ToNot(BeZero())
				g.Expect(expiresAt).To(Equal(now.Add(DefaultCertValidity)))
			},
		},
		{
			name:      "When CSR is nil, it should reject with ErrInvalidCSR",
			objects:   []runtime.Object{validCASecret},
			csr:       nil,
			nodeName:  "worker-nil-csr",
			expectErr: ErrInvalidCSR,
		},
		{
			name:      "When nodeName is empty, it should reject with ErrNodeNameMismatch",
			objects:   []runtime.Object{validCASecret},
			csr:       ecdsaCSR,
			nodeName:  "",
			expectErr: ErrNodeNameMismatch,
		},
		{
			name:      "When nodeName contains Unicode homoglyph or non-DNS-1123 characters, it should reject with ErrNodeNameMismatch",
			objects:   []runtime.Object{validCASecret},
			csr:       ecdsaCSR,
			nodeName:  "wor\u212aer-0",
			expectErr: ErrNodeNameMismatch,
		},
		{
			name:      "When nodeName contains uppercase letters, it should reject with ErrNodeNameMismatch",
			objects:   []runtime.Object{validCASecret},
			csr:       ecdsaCSR,
			nodeName:  "Worker-0",
			expectErr: ErrNodeNameMismatch,
		},
		{
			name:     "When cluster-signer-ca secret is missing, it should return an error",
			objects:  nil,
			csr:      ecdsaCSR,
			nodeName: "worker-missing-ca",
		},
		{
			name: "When signing CA is already expired, it should reject signing",
			objects: []runtime.Object{
				mustCreateTestCASecret(t, "clusters-test", now.Add(-48*time.Hour), now.Add(-1*time.Minute)),
			},
			csr:      ecdsaCSR,
			nodeName: "worker-expired-ca",
		},
		{
			name: "When signing CA is not yet valid, it should reject signing",
			objects: []runtime.Object{
				mustCreateTestCASecret(t, "clusters-test", now.Add(10*time.Minute), now.Add(48*time.Hour)),
			},
			csr:      ecdsaCSR,
			nodeName: "worker-future-ca",
		},
		{
			name: "When signing CA expires sooner than requested validity, it should cap leaf NotAfter to CA NotAfter",
			objects: []runtime.Object{
				mustCreateTestCASecret(t, "clusters-test", now.Add(-1*time.Hour), now.Add(10*time.Minute)),
			},
			csr:      ecdsaCSR,
			nodeName: "worker-short-ca",
			validity: 24 * time.Hour,
			verify: func(g Gomega, certPEM []byte, expiresAt time.Time) {
				pemBlock, _ := pem.Decode(certPEM)
				g.Expect(pemBlock).ToNot(BeNil())
				leaf, err := x509.ParseCertificate(pemBlock.Bytes)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(leaf.NotAfter).To(Equal(now.Add(10 * time.Minute)))
				g.Expect(expiresAt).To(Equal(now.Add(10 * time.Minute)))
			},
		},
		{
			name:     "When clock has sub-second precision, returned expiresAt should match encoded leaf NotAfter",
			objects:  []runtime.Object{validCASecret},
			csr:      ecdsaCSR,
			nodeName: "worker-subsec-clock",
			validity: 2 * time.Hour,
			nowTime:  now.Add(750 * time.Millisecond),
			verify: func(g Gomega, certPEM []byte, expiresAt time.Time) {
				pemBlock, _ := pem.Decode(certPEM)
				g.Expect(pemBlock).ToNot(BeNil())
				leaf, err := x509.ParseCertificate(pemBlock.Bytes)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(expiresAt).To(Equal(leaf.NotAfter))
				g.Expect(expiresAt.Nanosecond()).To(Equal(0))
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			c := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(tc.objects...).Build()
			signer := NewSecretCertSigner(c, "clusters-test")
			testNow := now
			if !tc.nowTime.IsZero() {
				testNow = tc.nowTime
			}
			signer.now = func() time.Time { return testNow }

			certPEM, expiresAt, err := signer.SignKubeletClientCert(context.Background(), tc.csr, tc.nodeName, tc.validity)
			if tc.expectErr != nil {
				g.Expect(err).To(HaveOccurred())
				g.Expect(errors.Is(err, tc.expectErr)).To(BeTrue(), "expected %v, got %v", tc.expectErr, err)
				return
			}
			if tc.verify == nil {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			tc.verify(g, certPEM, expiresAt)
		})
	}
}

func mustCreateTestCA(t *testing.T, now time.Time) (*x509.Certificate, []byte, []byte) {
	t.Helper()
	return mustCreateTestCAWithWindow(t, now.Add(-time.Hour), now.Add(365*24*time.Hour))
}

func mustCreateTestCAWithWindow(t *testing.T, notBefore, notAfter time.Time) (*x509.Certificate, []byte, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("failed to generate CA key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject: pkix.Name{
			CommonName:   "kube-csr-signer",
			Organization: []string{"openshift"},
		},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("failed to create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("failed to parse CA cert: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	return caCert, certPEM, keyPEM
}

func mustCreateTestCASecret(t *testing.T, namespace string, notBefore, notAfter time.Time) *corev1.Secret {
	t.Helper()
	_, certPEM, keyPEM := mustCreateTestCAWithWindow(t, notBefore, notAfter)
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: CSRSignerSecretName, Namespace: namespace},
		Data: map[string][]byte{
			certs.CASignerCertMapKey: certPEM,
			certs.CASignerKeyMapKey:  keyPEM,
		},
	}
}

func mustCreateECDSACSR(t *testing.T, subject pkix.Name, dnsNames []string, ips []net.IP) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate ecdsa key: %v", err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject:     subject,
		DNSNames:    dnsNames,
		IPAddresses: ips,
	}, key)
	if err != nil {
		t.Fatalf("failed to create CSR: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

func mustCreateRSACSR(t *testing.T, bits int) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatalf("failed to generate rsa key: %v", err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: "ignored"},
	}, key)
	if err != nil {
		t.Fatalf("failed to create CSR: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}
