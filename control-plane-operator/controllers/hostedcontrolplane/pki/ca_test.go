package pki

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openshift/hypershift/support/certs"
	"github.com/openshift/hypershift/support/config"

	"github.com/openshift/library-go/pkg/crypto"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
)

func generateSelfSignedCA(cn string, notBefore, notAfter time.Time) ([]byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: cn, OrganizationalUnit: []string{"openshift"}},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}

func mustGenerateCA(t *testing.T, cn string, notBefore, notAfter time.Time) []byte {
	t.Helper()
	data, err := generateSelfSignedCA(cn, notBefore, notAfter)
	if err != nil {
		t.Fatalf("failed to generate CA %q: %v", cn, err)
	}
	return data
}

func countCertsInPEM(data string) int {
	return len(parsePEMCertificates([]byte(data)))
}

func certCNsInPEM(data string) []string {
	certs := parsePEMCertificates([]byte(data))
	names := make([]string, len(certs))
	for i, c := range certs {
		names[i] = c.Subject.CommonName
	}
	return names
}

func newOwnerRef() config.OwnerRef {
	return config.OwnerRef{
		Reference: &metav1.OwnerReference{
			APIVersion: "v1",
			Kind:       "ConfigMap",
			Name:       "test",
			UID:        "test-uid",
		},
	}
}

// generateTestCert creates a PEM-encoded certificate signed by the given parent.
// If parent and parentKey are nil, the certificate is self-signed.
func generateTestCert(t *testing.T, cn string, isCA bool, parent *x509.Certificate, parentKey *ecdsa.PrivateKey) (certPEM []byte, key *ecdsa.PrivateKey, cert *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-1 * time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		IsCA:         isCA,
	}
	if isCA {
		template.KeyUsage = x509.KeyUsageCertSign
		template.BasicConstraintsValid = true
	}
	signer := key
	signerCert := template
	if parent != nil {
		signerCert = parent
		signer = parentKey
	}
	certDER, err := x509.CreateCertificate(rand.Reader, template, signerCert, &key.PublicKey, signer)
	if err != nil {
		t.Fatalf("failed to create certificate: %v", err)
	}
	cert, err = x509.ParseCertificate(certDER)
	if err != nil {
		t.Fatalf("failed to parse certificate: %v", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	return certPEM, key, cert
}

// buildChain concatenates PEM blocks into a single chain.
func buildChain(parts ...[]byte) []byte {
	var chain []byte
	for _, p := range parts {
		chain = append(chain, p...)
	}
	return chain
}

// withoutTrailingNewline returns a copy of PEM data without its final newline.
func withoutTrailingNewline(data []byte) []byte {
	return bytes.TrimRight(append([]byte{}, data...), "\n")
}

// libraryGoServerChain returns a serving certificate chain (leaf followed by
// its CA) and the CA alone, both generated and PEM encoded by library-go.
func libraryGoServerChain(t *testing.T, caName, hostname string) (chainPEM, caPEM []byte) {
	t.Helper()
	caConfig, err := crypto.MakeSelfSignedCAConfigForDuration(caName, 24*time.Hour)
	if err != nil {
		t.Fatalf("failed to generate library-go CA: %v", err)
	}
	ca := &crypto.CA{Config: caConfig, SerialGenerator: &crypto.RandomSerialGenerator{}}
	serving, err := ca.MakeServerCert(sets.New(hostname), 24*time.Hour)
	if err != nil {
		t.Fatalf("failed to generate library-go serving certificate: %v", err)
	}
	if chainPEM, _, err = serving.GetPEMBytes(); err != nil {
		t.Fatalf("failed to encode library-go serving chain: %v", err)
	}
	if caPEM, _, err = caConfig.GetPEMBytes(); err != nil {
		t.Fatalf("failed to encode library-go CA: %v", err)
	}
	return chainPEM, caPEM
}

// requireCleanPEMBundle fails the test unless bundle consists solely of want
// newline-terminated CERTIFICATE blocks, each with its BEGIN and END markers on
// lines of their own, no headers and parseable DER.
func requireCleanPEMBundle(t *testing.T, bundle string, want int) {
	t.Helper()
	if !strings.HasSuffix(bundle, "\n") {
		t.Fatalf("bundle does not end with a newline: %q", bundle)
	}
	for _, line := range strings.Split(strings.TrimSuffix(bundle, "\n"), "\n") {
		if strings.HasPrefix(line, "-----") && line != "-----BEGIN CERTIFICATE-----" && line != "-----END CERTIFICATE-----" {
			t.Fatalf("bundle has a malformed PEM boundary line %q", line)
		}
	}
	rest := []byte(bundle)
	got := 0
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" || len(block.Headers) != 0 {
			t.Fatalf("bundle has an unexpected PEM block of type %q with headers %v", block.Type, block.Headers)
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			t.Fatalf("bundle has an unparsable certificate: %v", err)
		}
		got++
	}
	if len(bytes.TrimSpace(rest)) != 0 {
		t.Fatalf("bundle has data after its last PEM block: %q", rest)
	}
	if got != want {
		t.Fatalf("expected %d certificates in bundle, got %d", want, got)
	}
}

// requireErrorContains fails the test unless err is non-nil and its message
// contains every wanted substring.
func requireErrorContains(t *testing.T, err error, want ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	for _, substring := range want {
		if !strings.Contains(err.Error(), substring) {
			t.Errorf("expected error to contain %q, got: %v", substring, err)
		}
	}
}

func TestFilterCACertificates(t *testing.T) {
	rootCAPEM, rootKey, rootCert := generateTestCert(t, "root-ca", true, nil, nil)
	intermediatePEM, _, _ := generateTestCert(t, "intermediate-ca", true, rootCert, rootKey)
	leafPEM, _, _ := generateTestCert(t, "api.example.com", false, nil, nil)

	tests := []struct {
		name           string
		certPEM        []byte
		expectNonEmpty bool
		expectContains []string
	}{
		{
			name:           "When input is nil, it should return nil",
			certPEM:        nil,
			expectNonEmpty: false,
		},
		{
			name:           "When input contains a single CA, it should return it",
			certPEM:        rootCAPEM,
			expectNonEmpty: true,
			expectContains: []string{"root-ca"},
		},
		{
			name:           "When input contains multiple CAs, it should return all of them",
			certPEM:        buildChain(rootCAPEM, intermediatePEM),
			expectNonEmpty: true,
			expectContains: []string{"root-ca", "intermediate-ca"},
		},
		{
			name:           "When input contains only a non-CA certificate, it should return nil",
			certPEM:        leafPEM,
			expectNonEmpty: false,
		},
		{
			name:           "When input mixes CA and non-CA certificates, it should return only CAs",
			certPEM:        buildChain(leafPEM, rootCAPEM),
			expectNonEmpty: true,
			expectContains: []string{"root-ca"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := FilterCACertificates(tc.certPEM)
			if tc.expectNonEmpty && len(result) == 0 {
				t.Fatal("expected non-empty CA bundle, got empty")
			}
			if !tc.expectNonEmpty && len(result) != 0 {
				t.Fatalf("expected empty CA bundle, got %d bytes", len(result))
			}
			for _, cn := range tc.expectContains {
				rest := result
				found := false
				for {
					var block *pem.Block
					block, rest = pem.Decode(rest)
					if block == nil {
						break
					}
					cert, err := x509.ParseCertificate(block.Bytes)
					if err != nil {
						t.Fatalf("failed to parse certificate: %v", err)
					}
					if cert.Subject.CommonName == cn {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("expected CA with CN=%q in result, not found", cn)
				}
			}
		})
	}
}

func TestExtractCACertificatesFromChain(t *testing.T) {
	rootCAPEM, rootKey, rootCert := generateTestCert(t, "root-ca", true, nil, nil)
	intermediatePEM, intermediateKey, intermediateCert := generateTestCert(t, "intermediate-ca", true, rootCert, rootKey)
	leafPEM, _, _ := generateTestCert(t, "api.example.com", false, intermediateCert, intermediateKey)
	nonCAPEM, _, _ := generateTestCert(t, "not-a-ca", false, rootCert, rootKey)

	tests := []struct {
		name           string
		certPEM        []byte
		expectNonEmpty bool
		expectContains []string
	}{
		{
			name:           "When input is nil, it should return nil",
			certPEM:        nil,
			expectNonEmpty: false,
		},
		{
			name:           "When input is empty, it should return nil",
			certPEM:        []byte{},
			expectNonEmpty: false,
		},
		{
			name:           "When chain has only a single self-signed cert, it should return nil",
			certPEM:        leafPEM,
			expectNonEmpty: false,
		},
		{
			name:           "When chain has a leaf and intermediate CA, it should return the intermediate CA",
			certPEM:        buildChain(leafPEM, intermediatePEM),
			expectNonEmpty: true,
			expectContains: []string{"intermediate-ca"},
		},
		{
			name:           "When chain has leaf, intermediate, and root CA, it should return both CAs",
			certPEM:        buildChain(leafPEM, intermediatePEM, rootCAPEM),
			expectNonEmpty: true,
			expectContains: []string{"intermediate-ca", "root-ca"},
		},
		{
			name:           "When chain contains non-CERTIFICATE PEM blocks, it should skip them",
			certPEM:        buildChain(leafPEM, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: []byte("fake")}), intermediatePEM),
			expectNonEmpty: true,
			expectContains: []string{"intermediate-ca"},
		},
		{
			name:           "When chain contains a non-CA certificate after the leaf, it should skip it",
			certPEM:        buildChain(leafPEM, nonCAPEM, intermediatePEM),
			expectNonEmpty: true,
			expectContains: []string{"intermediate-ca"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := ExtractCACertificatesFromChain(tc.certPEM)
			if tc.expectNonEmpty && len(result) == 0 {
				t.Fatal("expected non-empty CA bundle, got empty")
			}
			if !tc.expectNonEmpty && len(result) != 0 {
				t.Fatalf("expected empty CA bundle, got %d bytes", len(result))
			}
			for _, cn := range tc.expectContains {
				rest := result
				found := false
				for {
					var block *pem.Block
					block, rest = pem.Decode(rest)
					if block == nil {
						break
					}
					cert, err := x509.ParseCertificate(block.Bytes)
					if err != nil {
						t.Fatalf("failed to parse certificate: %v", err)
					}
					if cert.Subject.CommonName == cn {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("expected CA with CN=%q in result, not found", cn)
				}
			}
		})
	}
}

func TestReconcileAggregateCA(t *testing.T) {
	t.Parallel()
	now := time.Now()

	caA := mustGenerateCA(t, "ca-a", now.Add(-1*time.Hour), now.Add(24*time.Hour))
	caB := mustGenerateCA(t, "ca-b", now.Add(-1*time.Hour), now.Add(24*time.Hour))
	caC := mustGenerateCA(t, "ca-c", now.Add(-1*time.Hour), now.Add(24*time.Hour))
	expiredCA := mustGenerateCA(t, "expired-ca", now.Add(-48*time.Hour), now.Add(-1*time.Hour))
	leafPEM, _, _ := generateTestCert(t, "leaf.example.com", false, nil, nil)
	keyBlock := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: []byte("not a key")})
	corruptCertBlock := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("not a certificate")})
	crlfWithText := append([]byte("Subject: CN=ca-a\r\n"), bytes.ReplaceAll(caA, []byte("\n"), []byte("\r\n"))...)

	source := func(name string, parts ...[]byte) *corev1.Secret {
		secret := &corev1.Secret{Data: map[string][]byte{certs.CASignerCertMapKey: buildChain(parts...)}}
		if name != "" {
			secret.Namespace = "test-ns"
			secret.Name = name
		}
		return secret
	}

	testCases := []struct {
		name       string
		sources    []*corev1.Secret
		wantBundle []byte
		wantCount  int
		wantErr    []string
	}{
		{
			name:       "When a source lacks a trailing newline, it should emit every certificate as a separate PEM block",
			sources:    []*corev1.Secret{source("a", withoutTrailingNewline(caA)), source("b", caB), source("c", caC)},
			wantBundle: buildChain(caA, caB, caC),
			wantCount:  3,
		},
		{
			name:       "When the same certificate appears in several sources, it should keep only its first appearance",
			sources:    []*corev1.Secret{source("a", caA), source("b", caB, caA), source("c", caC, caB)},
			wantBundle: buildChain(caA, caB, caC),
			wantCount:  3,
		},
		{
			name:       "When a source holds a non-CA or an expired certificate, it should keep both in source order",
			sources:    []*corev1.Secret{source("root", caA), source("ingress", leafPEM), source("old", expiredCA)},
			wantBundle: buildChain(caA, leafPEM, expiredCA),
			wantCount:  3,
		},
		{
			name:       "When a source has CRLF line endings and text around its block, it should re-encode it canonically",
			sources:    []*corev1.Secret{source("a", crlfWithText), source("b", caB)},
			wantBundle: buildChain(caA, caB),
			wantCount:  2,
		},
		{
			name:       "When a source holds non-certificate PEM blocks, it should leave them out",
			sources:    []*corev1.Secret{source("a", caA, keyBlock)},
			wantBundle: caA,
			wantCount:  1,
		},
		{
			name:       "When one source has no parseable certificate, it should skip it and keep the others",
			sources:    []*corev1.Secret{source("bad", []byte("not a certificate")), nil, source("a", caA)},
			wantBundle: caA,
			wantCount:  1,
		},
		{
			name:       "When a source holds an unparsable certificate block next to a valid one, it should keep the valid certificate",
			sources:    []*corev1.Secret{source("partial", corruptCertBlock, caA), source("b", caB)},
			wantBundle: buildChain(caA, caB),
			wantCount:  2,
		},
		{
			name:    "When no source has a parseable certificate, it should return an error naming the sources",
			sources: []*corev1.Secret{source("empty"), source("bad", []byte("not a certificate")), source("")},
			wantErr: []string{
				"refusing to write empty CA bundle to ConfigMap test-ns/bundle",
				"[test-ns/empty: no parseable certificate, test-ns/bad: no parseable certificate, source 3: no parseable certificate]",
			},
		},
		{
			name:    "When there are no sources, it should return an error",
			wantErr: []string{"refusing to write empty CA bundle"},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "bundle",
					Namespace:   "test-ns",
					Labels:      map[string]string{"app": "test"},
					Annotations: map[string]string{"keep": "me"},
				},
				Data: map[string]string{
					certs.CASignerCertMapKey: "previous",
					"other":                  "value",
				},
			}
			original := cm.DeepCopy()

			err := reconcileAggregateCA(cm, newOwnerRef(), tc.sources...)
			if len(tc.wantErr) > 0 {
				requireErrorContains(t, err, tc.wantErr...)
				if !reflect.DeepEqual(original, cm) {
					t.Errorf("expected the ConfigMap to be left unchanged on error, got: %+v", cm)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			got := cm.Data[certs.CASignerCertMapKey]
			if got != string(tc.wantBundle) {
				t.Errorf("unexpected bundle:\ngot:  %q\nwant: %q", got, tc.wantBundle)
			}
			requireCleanPEMBundle(t, got, tc.wantCount)
			if cm.Data["other"] != "value" {
				t.Errorf("expected unrelated data to be preserved, got %q", cm.Data["other"])
			}
			if !reflect.DeepEqual(cm.Labels, original.Labels) || !reflect.DeepEqual(cm.Annotations, original.Annotations) {
				t.Errorf("expected labels and annotations to be preserved, got labels %v annotations %v", cm.Labels, cm.Annotations)
			}
			if len(cm.OwnerReferences) != 1 || cm.OwnerReferences[0].UID != "test-uid" {
				t.Errorf("expected the owner reference to be applied, got %v", cm.OwnerReferences)
			}
		})
	}

	t.Run("When production signers are aggregated by each generic caller, it should equal the concatenated signer certificates byte for byte", func(t *testing.T) {
		t.Parallel()
		aggregatorSigner := reconcileTestSigner(t, ReconcileAggregatorClientSigner)
		kasToKubeletSigner := reconcileTestSigner(t, ReconcileKASToKubeletSigner)
		csrSigner := reconcileTestSigner(t, ReconcileKubeCSRSigner)
		etcdSigner := reconcileTestSigner(t, ReconcileEtcdSignerSecret)
		etcdMetricsSigner := reconcileTestSigner(t, ReconcileEtcdMetricsSignerSecret)
		konnectivitySigners := []*corev1.Secret{
			reconcileTestSigner(t, ReconcileKonnectivitySignerSecret),
			reconcileTestSigner(t, ReconcileKonnectivityServerServingSignerSecret),
			reconcileTestSigner(t, ReconcileKonnectivityClusterServingSignerSecret),
			reconcileTestSigner(t, ReconcileKonnectivityServerAuthSignerSecret),
			reconcileTestSigner(t, ReconcileKonnectivityClientAuthSignerSecret),
		}

		callers := []struct {
			name      string
			sources   []*corev1.Secret
			reconcile func(*corev1.ConfigMap) error
		}{
			{
				name:    "ReconcileAggregatorClientCA",
				sources: []*corev1.Secret{aggregatorSigner},
				reconcile: func(cm *corev1.ConfigMap) error {
					return ReconcileAggregatorClientCA(cm, config.OwnerRef{}, aggregatorSigner)
				},
			},
			{
				name:    "ReconcileKubeletClientCA",
				sources: []*corev1.Secret{kasToKubeletSigner, csrSigner},
				reconcile: func(cm *corev1.ConfigMap) error {
					return ReconcileKubeletClientCA(cm, config.OwnerRef{}, kasToKubeletSigner, csrSigner)
				},
			},
			{
				name:    "ReconcileEtcdSignerConfigMap",
				sources: []*corev1.Secret{etcdSigner},
				reconcile: func(cm *corev1.ConfigMap) error {
					return ReconcileEtcdSignerConfigMap(cm, config.OwnerRef{}, etcdSigner)
				},
			},
			{
				name:    "ReconcileEtcdMetricsSignerConfigMap",
				sources: []*corev1.Secret{etcdMetricsSigner},
				reconcile: func(cm *corev1.ConfigMap) error {
					return ReconcileEtcdMetricsSignerConfigMap(cm, config.OwnerRef{}, etcdMetricsSigner)
				},
			},
			{
				name:    "ReconcileKonnectivityConfigMap",
				sources: konnectivitySigners,
				reconcile: func(cm *corev1.ConfigMap) error {
					return ReconcileKonnectivityConfigMap(cm, config.OwnerRef{}, konnectivitySigners...)
				},
			},
		}
		for _, caller := range callers {
			cm := &corev1.ConfigMap{}
			if err := caller.reconcile(cm); err != nil {
				t.Fatalf("%s failed: %v", caller.name, err)
			}
			var want []byte
			for _, signer := range caller.sources {
				want = append(want, signer.Data[certs.CASignerCertMapKey]...)
			}
			got := cm.Data[certs.CASignerCertMapKey]
			if got != string(want) {
				t.Errorf("%s: bundle differs from the concatenated signer certificates:\ngot:  %q\nwant: %q", caller.name, got, want)
			}
			requireCleanPEMBundle(t, got, len(caller.sources))
		}
	})

	t.Run("When a library-go generated CA is the only source, it should return its bytes unchanged", func(t *testing.T) {
		t.Parallel()
		_, caPEM := libraryGoServerChain(t, "library-go-signer", "service.example.com")
		cm := &corev1.ConfigMap{}
		if err := reconcileAggregateCA(cm, config.OwnerRef{}, &corev1.Secret{Data: map[string][]byte{certs.CASignerCertMapKey: caPEM}}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := cm.Data[certs.CASignerCertMapKey]; got != string(caPEM) {
			t.Errorf("unexpected bundle:\ngot:  %q\nwant: %q", got, caPEM)
		}
	})
}

func TestParseCASecrets(t *testing.T) {
	t.Parallel()
	now := time.Now()
	caA := mustGenerateCA(t, "ca-a", now.Add(-1*time.Hour), now.Add(24*time.Hour))
	caB := mustGenerateCA(t, "ca-b", now.Add(-1*time.Hour), now.Add(24*time.Hour))
	caC := mustGenerateCA(t, "ca-c", now.Add(-1*time.Hour), now.Add(24*time.Hour))

	named := func(name string, data []byte) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: "test-ns", Name: name},
			Data:       map[string][]byte{certs.CASignerCertMapKey: data},
		}
	}

	testCases := []struct {
		name         string
		sources      []*corev1.Secret
		wantCNs      []string
		wantUnparsed []string
	}{
		{
			name:    "When sources hold valid certificates, it should return them in source order with duplicates",
			sources: []*corev1.Secret{named("a", buildChain(caA, caB)), named("b", caA)},
			wantCNs: []string{"ca-a", "ca-b", "ca-a"},
		},
		{
			name:    "When a source lacks a trailing newline, it should not affect the certificates of the next source",
			sources: []*corev1.Secret{named("a", withoutTrailingNewline(caA)), named("b", caB)},
			wantCNs: []string{"ca-a", "ca-b"},
		},
		{
			name: "When sources contribute no certificate, it should identify them by name or by position",
			sources: []*corev1.Secret{
				named("empty", nil),
				named("bad", []byte("not a certificate")),
				{Data: map[string][]byte{}},
				nil,
				named("a", caA),
			},
			wantCNs: []string{"ca-a"},
			wantUnparsed: []string{
				"test-ns/empty: no parseable certificate",
				"test-ns/bad: no parseable certificate",
				"source 3: no parseable certificate",
				"source 4: no parseable certificate",
			},
		},
		{
			name: "When a source holds an unparsable certificate block next to valid ones, it should keep the valid certificates and report the source",
			sources: []*corev1.Secret{
				named("partial", buildChain(caA, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("not a certificate")}), caB)),
			},
			wantCNs:      []string{"ca-a", "ca-b"},
			wantUnparsed: []string{"test-ns/partial: 1 of 3 certificates could not be parsed"},
		},
		{
			name:         "When certificates inside one source are joined without a newline, it should report the certificates it cannot parse",
			sources:      []*corev1.Secret{named("joined", buildChain(withoutTrailingNewline(caA), caB, caC))},
			wantCNs:      []string{"ca-c"},
			wantUnparsed: []string{"test-ns/joined: 2 of 3 certificates could not be parsed"},
		},
		{
			name: "When a source holds non-certificate PEM blocks next to a certificate, it should not report the source",
			sources: []*corev1.Secret{
				named("with-key", buildChain(caA, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: []byte("not a key")}))),
			},
			wantCNs: []string{"ca-a"},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parsed, unparsed := parseCASecrets(tc.sources)
			gotCNs := make([]string, 0, len(parsed))
			for _, cert := range parsed {
				gotCNs = append(gotCNs, cert.Subject.CommonName)
			}
			if !slices.Equal(gotCNs, tc.wantCNs) {
				t.Errorf("unexpected certificates: got %v, want %v", gotCNs, tc.wantCNs)
			}
			if !slices.Equal(unparsed, tc.wantUnparsed) {
				t.Errorf("unexpected unparsed sources: got %v, want %v", unparsed, tc.wantUnparsed)
			}
		})
	}
}

func TestReconcileRootCAConfigMap(t *testing.T) {
	t.Parallel()

	rootCA := reconcileTestSigner(t, ReconcileRootCA)
	rootCA.Namespace, rootCA.Name = "test", "root-ca"
	rootPEM := rootCA.Data[certs.CASignerCertMapKey]
	ingressChain, ingressCAPEM := libraryGoServerChain(t, "ingress-operator", "*.apps.example.com")
	namedCA1, _, _ := generateTestCert(t, "external-ca-1", true, nil, nil)
	namedCA2, _, _ := generateTestCert(t, "external-ca-2", true, nil, nil)

	ingressCert := func(data []byte) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "observed-default-ingress-cert"},
			Data:       map[string]string{certs.CASignerCertMapKey: string(data)},
		}
	}
	namedCA := func(data []byte) *corev1.Secret {
		return &corev1.Secret{Data: map[string][]byte{certs.CASignerCertMapKey: data}}
	}

	tests := []struct {
		name        string
		rootCA      *corev1.Secret
		ingressCert *corev1.ConfigMap
		namedCAs    []*corev1.Secret
		expected    []byte
		wantErr     []string
	}{
		{
			name:        "When no named certs are configured, it should contain only root CA and ingress cert",
			rootCA:      rootCA,
			ingressCert: ingressCert(ingressChain),
			expected:    buildChain(rootPEM, ingressChain),
		},
		{
			name:     "When ingress cert is nil, it should contain only root CA",
			rootCA:   rootCA,
			expected: rootPEM,
		},
		{
			name:        "When named cert CAs are provided, it should include them after root CA and ingress cert",
			rootCA:      rootCA,
			ingressCert: ingressCert(ingressChain),
			namedCAs:    []*corev1.Secret{namedCA(namedCA1), namedCA(namedCA2)},
			expected:    buildChain(rootPEM, ingressChain, namedCA1, namedCA2),
		},
		{
			name:     "When ingress cert is nil and named cert CAs are provided, it should include root CA and named CAs",
			rootCA:   rootCA,
			namedCAs: []*corev1.Secret{namedCA(namedCA1)},
			expected: buildChain(rootPEM, namedCA1),
		},
		{
			name:        "When the ingress cert lacks a trailing newline, it should keep every certificate in its own PEM block",
			rootCA:      rootCA,
			ingressCert: ingressCert(withoutTrailingNewline(ingressChain)),
			namedCAs:    []*corev1.Secret{namedCA(namedCA1)},
			expected:    buildChain(rootPEM, ingressChain, namedCA1),
		},
		{
			name:        "When a named cert CA repeats an ingress chain certificate, it should keep only its first appearance",
			rootCA:      rootCA,
			ingressCert: ingressCert(ingressChain),
			namedCAs:    []*corev1.Secret{namedCA(ingressCAPEM), namedCA(namedCA1)},
			expected:    buildChain(rootPEM, ingressChain, namedCA1),
		},
		{
			name:        "When the ingress cert has no parseable certificate, it should keep the root CA and named CAs",
			rootCA:      rootCA,
			ingressCert: ingressCert(nil),
			namedCAs:    []*corev1.Secret{namedCA(namedCA1)},
			expected:    buildChain(rootPEM, namedCA1),
		},
		{
			name:        "When neither the root CA nor the ingress cert has a parseable certificate, it should return an error naming both",
			rootCA:      &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "root-ca"}},
			ingressCert: ingressCert([]byte("not a certificate")),
			wantErr: []string{
				"refusing to write empty CA bundle to ConfigMap test/root-ca",
				"[test/root-ca: no parseable certificate, test/observed-default-ingress-cert: no parseable certificate]",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "root-ca", Namespace: "test"}}
			original := cm.DeepCopy()

			err := ReconcileRootCAConfigMap(cm, newOwnerRef(), tc.rootCA, tc.ingressCert, tc.namedCAs...)
			if len(tc.wantErr) > 0 {
				requireErrorContains(t, err, tc.wantErr...)
				if !reflect.DeepEqual(original, cm) {
					t.Errorf("expected the ConfigMap to be left unchanged on error, got: %+v", cm)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			got := cm.Data[certs.CASignerCertMapKey]
			if got != string(tc.expected) {
				t.Errorf("unexpected configmap data:\ngot:  %q\nwant: %q", got, tc.expected)
			}
			requireCleanPEMBundle(t, got, countCertsInPEM(string(tc.expected)))
		})
	}
}

func TestReconcileTotalClientCA_PreservesPreviousCAsOnRotation(t *testing.T) {
	t.Parallel()
	now := time.Now()

	oldCA := mustGenerateCA(t, "kube-csr-signer", now.Add(-24*time.Hour), now.Add(8760*time.Hour))
	newCA := mustGenerateCA(t, "kube-csr-signer", now.Add(-1*time.Hour), now.Add(8760*time.Hour))
	controlPlaneSigner := mustGenerateCA(t, "kube-control-plane-signer", now.Add(-24*time.Hour), now.Add(8760*time.Hour))

	cm := &corev1.ConfigMap{
		Data: map[string]string{
			certs.CASignerCertMapKey: string(controlPlaneSigner) + string(oldCA),
		},
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
			totalClientCADirectCertsAnnotation: encodeCertificateIdentities(parsePEMCertificates(append(append([]byte{}, controlPlaneSigner...), oldCA...))),
		}},
	}

	signerWithNewCA := &corev1.Secret{
		Data: map[string][]byte{
			certs.CASignerCertMapKey: append(controlPlaneSigner, newCA...),
		},
	}

	err := ReconcileTotalClientCA(cm, newOwnerRef(), nil, signerWithNewCA)
	if err != nil {
		t.Fatalf("ReconcileTotalClientCA failed: %v", err)
	}

	bundle := cm.Data[certs.CASignerCertMapKey]
	cns := certCNsInPEM(bundle)

	wantCNs := map[string]bool{
		"kube-control-plane-signer": false,
		"kube-csr-signer":           false,
	}
	for _, cn := range cns {
		if _, ok := wantCNs[cn]; ok {
			wantCNs[cn] = true
		}
	}
	for cn, found := range wantCNs {
		if !found {
			t.Errorf("expected CA %q in bundle but it was missing; got CNs: %v", cn, cns)
		}
	}
	if countCertsInPEM(bundle) != 3 {
		t.Errorf("expected both same-subject direct CAs and the control-plane CA, got %d: %v", countCertsInPEM(bundle), cns)
	}
}

func TestReconcileTotalClientCA_EvictsExpiredCAs(t *testing.T) {
	t.Parallel()
	now := time.Now()

	expiredCA := mustGenerateCA(t, "kube-csr-signer-expired", now.Add(-48*time.Hour), now.Add(-1*time.Hour))
	currentCA := mustGenerateCA(t, "kube-csr-signer-current", now.Add(-1*time.Hour), now.Add(8760*time.Hour))

	cm := &corev1.ConfigMap{
		Data: map[string]string{
			certs.CASignerCertMapKey: string(expiredCA) + string(currentCA),
		},
	}

	signerWithCurrentCA := &corev1.Secret{
		Data: map[string][]byte{
			certs.CASignerCertMapKey: currentCA,
		},
	}

	err := ReconcileTotalClientCA(cm, newOwnerRef(), nil, signerWithCurrentCA)
	if err != nil {
		t.Fatalf("ReconcileTotalClientCA failed: %v", err)
	}

	bundle := cm.Data[certs.CASignerCertMapKey]
	cns := certCNsInPEM(bundle)

	if countCertsInPEM(bundle) != 1 {
		t.Errorf("expected 1 cert in bundle (expired should be evicted), got %d: %v", countCertsInPEM(bundle), cns)
	}
	for _, cn := range cns {
		if strings.Contains(cn, "expired") {
			t.Errorf("expired CA %q should have been evicted from bundle", cn)
		}
	}
}

func TestReconcileTotalClientCA_NoDuplicatesOnSteadyState(t *testing.T) {
	t.Parallel()
	now := time.Now()

	ca1 := mustGenerateCA(t, "kube-csr-signer", now.Add(-24*time.Hour), now.Add(8760*time.Hour))
	ca2 := mustGenerateCA(t, "kube-control-plane-signer", now.Add(-24*time.Hour), now.Add(8760*time.Hour))

	initialBundle := string(ca1) + string(ca2)
	cm := &corev1.ConfigMap{
		Data: map[string]string{
			certs.CASignerCertMapKey: initialBundle,
		},
	}

	signer := &corev1.Secret{
		Data: map[string][]byte{
			certs.CASignerCertMapKey: append(ca1, ca2...),
		},
	}

	// Run reconcile multiple times
	var annotation, bundle string
	for i := 0; i < 5; i++ {
		err := ReconcileTotalClientCA(cm, newOwnerRef(), nil, signer)
		if err != nil {
			t.Fatalf("iteration %d: ReconcileTotalClientCA failed: %v", i, err)
		}
		currentBundle := cm.Data[certs.CASignerCertMapKey]
		currentAnnotation := cm.Annotations[totalClientCADirectCertsAnnotation]
		if i == 0 {
			annotation = currentAnnotation
			bundle = currentBundle
		} else if currentAnnotation != annotation {
			t.Errorf("iteration %d changed direct certificate provenance annotation", i)
		} else if currentBundle != bundle {
			t.Errorf("iteration %d changed serialized CA bundle", i)
		}
	}

	bundle = cm.Data[certs.CASignerCertMapKey]
	if countCertsInPEM(bundle) != 2 {
		t.Errorf("expected 2 certs in bundle after repeated reconcile, got %d: %v",
			countCertsInPEM(bundle), certCNsInPEM(bundle))
	}
}

func TestReconcileTotalClientCA_EmptyPreviousBundle(t *testing.T) {
	t.Parallel()
	now := time.Now()

	ca := mustGenerateCA(t, "kube-csr-signer", now.Add(-1*time.Hour), now.Add(8760*time.Hour))

	cm := &corev1.ConfigMap{
		Data: map[string]string{},
	}

	signer := &corev1.Secret{
		Data: map[string][]byte{
			certs.CASignerCertMapKey: ca,
		},
	}

	err := ReconcileTotalClientCA(cm, newOwnerRef(), nil, signer)
	if err != nil {
		t.Fatalf("ReconcileTotalClientCA failed: %v", err)
	}

	bundle := cm.Data[certs.CASignerCertMapKey]
	if countCertsInPEM(bundle) != 1 {
		t.Errorf("expected 1 cert in bundle for fresh ConfigMap, got %d", countCertsInPEM(bundle))
	}
}

func TestReconcileTotalClientCA_SkipsMalformedPreviousCertificate(t *testing.T) {
	t.Parallel()
	now := time.Now()

	malformedCA := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("not a certificate")})
	currentCA := mustGenerateCA(t, "kube-csr-signer", now.Add(-1*time.Hour), now.Add(8760*time.Hour))
	cm := &corev1.ConfigMap{
		Data: map[string]string{
			certs.CASignerCertMapKey: string(malformedCA),
		},
	}
	signer := &corev1.Secret{
		Data: map[string][]byte{
			certs.CASignerCertMapKey: currentCA,
		},
	}

	if err := ReconcileTotalClientCA(cm, newOwnerRef(), nil, signer); err != nil {
		t.Fatalf("reconcile with malformed previous certificate failed: %v", err)
	}
	if got := countCertsInPEM(cm.Data[certs.CASignerCertMapKey]); got != 1 {
		t.Fatalf("expected only the valid current certificate, got %d: %v", got, certCNsInPEM(cm.Data[certs.CASignerCertMapKey]))
	}
}

func TestReconcileTotalClientCA_EmptyAdditionalSource(t *testing.T) {
	t.Parallel()
	now := time.Now()

	currentCA := mustGenerateCA(t, "kube-csr-signer", now.Add(-1*time.Hour), now.Add(8760*time.Hour))
	cm := &corev1.ConfigMap{}
	signer := &corev1.Secret{
		Data: map[string][]byte{
			certs.CASignerCertMapKey: currentCA,
		},
	}
	additional := []*corev1.ConfigMap{{}}

	if err := ReconcileTotalClientCA(cm, newOwnerRef(), additional, signer); err != nil {
		t.Fatalf("reconcile with empty additional source failed: %v", err)
	}
	if got := countCertsInPEM(cm.Data[certs.CASignerCertMapKey]); got != 1 {
		t.Fatalf("expected only the current direct certificate, got %d: %v", got, certCNsInPEM(cm.Data[certs.CASignerCertMapKey]))
	}
}

func TestReconcileTotalClientCA_WithAdditionalConfigMaps(t *testing.T) {
	t.Parallel()
	now := time.Now()

	signerCA := mustGenerateCA(t, "kube-csr-signer", now.Add(-1*time.Hour), now.Add(8760*time.Hour))
	additionalCA := mustGenerateCA(t, "ocp-additional-ca", now.Add(-1*time.Hour), now.Add(8760*time.Hour))
	oldSignerCA := mustGenerateCA(t, "kube-csr-signer", now.Add(-48*time.Hour), now.Add(8760*time.Hour))

	cm := &corev1.ConfigMap{
		Data: map[string]string{
			certs.CASignerCertMapKey: string(oldSignerCA) + string(additionalCA),
		},
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
			totalClientCADirectCertsAnnotation: encodeCertificateIdentities(parsePEMCertificates(oldSignerCA)),
		}},
	}

	signer := &corev1.Secret{
		Data: map[string][]byte{
			certs.CASignerCertMapKey: signerCA,
		},
	}

	additional := []*corev1.ConfigMap{
		{Data: map[string]string{certs.OCPCASignerCertMapKey: string(additionalCA)}},
	}

	err := ReconcileTotalClientCA(cm, newOwnerRef(), additional, signer)
	if err != nil {
		t.Fatalf("ReconcileTotalClientCA failed: %v", err)
	}

	bundle := cm.Data[certs.CASignerCertMapKey]
	cns := certCNsInPEM(bundle)

	wantCNs := map[string]bool{
		"kube-csr-signer":   false,
		"ocp-additional-ca": false,
	}
	for _, cn := range cns {
		if _, ok := wantCNs[cn]; ok {
			wantCNs[cn] = true
		}
	}
	for cn, found := range wantCNs {
		if !found {
			t.Errorf("expected CA %q in bundle but it was missing; got CNs: %v", cn, cns)
		}
	}

	if countCertsInPEM(bundle) != 3 {
		t.Errorf("expected 3 certs in bundle, got %d: %v", countCertsInPEM(bundle), cns)
	}

	t.Run("When a signer or additional source lacks a trailing newline, it should keep every distinct certificate", func(t *testing.T) {
		t.Parallel()
		controlPlaneSigner := mustGenerateCA(t, "kube-control-plane-signer", now.Add(-1*time.Hour), now.Add(8760*time.Hour))
		csrSigner := mustGenerateCA(t, "kube-csr-signer", now.Add(-1*time.Hour), now.Add(8760*time.Hour))
		customerCA := mustGenerateCA(t, "customer-break-glass-signer", now.Add(-1*time.Hour), now.Add(8760*time.Hour))
		sreCA := mustGenerateCA(t, "sre-break-glass-signer", now.Add(-1*time.Hour), now.Add(8760*time.Hour))

		cm := &corev1.ConfigMap{}
		signers := []*corev1.Secret{
			{Data: map[string][]byte{certs.CASignerCertMapKey: withoutTrailingNewline(controlPlaneSigner)}},
			{Data: map[string][]byte{certs.CASignerCertMapKey: csrSigner}},
		}
		additional := []*corev1.ConfigMap{
			{Data: map[string]string{certs.OCPCASignerCertMapKey: string(withoutTrailingNewline(customerCA))}},
			{Data: map[string]string{certs.OCPCASignerCertMapKey: string(sreCA)}},
		}
		if err := ReconcileTotalClientCA(cm, newOwnerRef(), additional, signers...); err != nil {
			t.Fatalf("ReconcileTotalClientCA failed: %v", err)
		}

		bundle := cm.Data[certs.CASignerCertMapKey]
		requireCleanPEMBundle(t, bundle, 4)
		parsed := parsePEMCertificates([]byte(bundle))
		for i := 1; i < len(parsed); i++ {
			if bytes.Compare(parsed[i-1].Raw, parsed[i].Raw) > 0 {
				t.Errorf("expected the bundle to be sorted by raw certificate bytes")
			}
		}
		inBundle := sets.New[string]()
		for _, cert := range parsed {
			inBundle.Insert(certificateIdentity(cert))
		}
		for name, ca := range map[string][]byte{
			"control plane signer": controlPlaneSigner,
			"csr signer":           csrSigner,
			"customer CA":          customerCA,
			"sre CA":               sreCA,
		} {
			if !inBundle.Has(certificateIdentity(parsePEMCertificates(ca)[0])) {
				t.Errorf("expected %s in bundle", name)
			}
		}
		wantDirect := encodeCertificateIdentities(parsePEMCertificates(buildChain(controlPlaneSigner, csrSigner)))
		if got := cm.Annotations[totalClientCADirectCertsAnnotation]; got != wantDirect {
			t.Errorf("expected direct provenance for both signers only, got %q, want %q", got, wantDirect)
		}
		if len(cm.OwnerReferences) != 1 || cm.OwnerReferences[0].UID != "test-uid" {
			t.Errorf("expected the owner reference to be applied, got %v", cm.OwnerReferences)
		}
	})

	t.Run("When no signer yields a certificate but an additional source does, it should write the additional certificates", func(t *testing.T) {
		t.Parallel()
		additionalCA := mustGenerateCA(t, "ocp-additional-ca", now.Add(-1*time.Hour), now.Add(8760*time.Hour))
		unrelatedCA := mustGenerateCA(t, "unrelated-ca", now.Add(-1*time.Hour), now.Add(8760*time.Hour))

		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
				totalClientCADirectCertsAnnotation: encodeCertificateIdentities(parsePEMCertificates(unrelatedCA)),
			}},
		}
		signer := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "test-ns", Name: "kube-csr-signer"}}
		additional := []*corev1.ConfigMap{{Data: map[string]string{certs.OCPCASignerCertMapKey: string(additionalCA)}}}

		if err := ReconcileTotalClientCA(cm, newOwnerRef(), additional, signer); err != nil {
			t.Fatalf("ReconcileTotalClientCA failed: %v", err)
		}
		if got := cm.Data[certs.CASignerCertMapKey]; got != string(additionalCA) {
			t.Errorf("expected only the additional CA in bundle, got: %v", certCNsInPEM(got))
		}
		if _, ok := cm.Annotations[totalClientCADirectCertsAnnotation]; ok {
			t.Errorf("expected direct provenance annotation to be removed when there is no direct certificate")
		}
	})

	t.Run("When no signer yields a certificate but provenance retains a previous direct CA, it should keep the retained CA", func(t *testing.T) {
		t.Parallel()
		previousDirectCA := mustGenerateCA(t, "kube-csr-signer", now.Add(-24*time.Hour), now.Add(8760*time.Hour))
		previousIdentity := encodeCertificateIdentities(parsePEMCertificates(previousDirectCA))

		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
				totalClientCADirectCertsAnnotation: previousIdentity,
			}},
			Data: map[string]string{certs.CASignerCertMapKey: string(previousDirectCA)},
		}
		signer := &corev1.Secret{Data: map[string][]byte{certs.CASignerCertMapKey: []byte("not a certificate")}}

		if err := ReconcileTotalClientCA(cm, newOwnerRef(), nil, signer); err != nil {
			t.Fatalf("ReconcileTotalClientCA failed: %v", err)
		}
		if got := cm.Data[certs.CASignerCertMapKey]; got != string(previousDirectCA) {
			t.Errorf("expected only the retained direct CA in bundle, got: %v", certCNsInPEM(got))
		}
		if got := cm.Annotations[totalClientCADirectCertsAnnotation]; got != previousIdentity {
			t.Errorf("expected retained direct provenance %q, got %q", previousIdentity, got)
		}
	})
}

func TestReconcileTotalClientCA_DoesNotRetainRemovedAdditionalCAs(t *testing.T) {
	t.Parallel()
	now := time.Now()

	directCA := mustGenerateCA(t, "kube-csr-signer", now.Add(-1*time.Hour), now.Add(8760*time.Hour))
	additionalCA := mustGenerateCA(t, "break-glass-signer", now.Add(-1*time.Hour), now.Add(8760*time.Hour))

	cm := &corev1.ConfigMap{}
	signer := &corev1.Secret{
		Data: map[string][]byte{
			certs.CASignerCertMapKey: directCA,
		},
	}
	additional := []*corev1.ConfigMap{{
		Data: map[string]string{
			certs.OCPCASignerCertMapKey: string(additionalCA),
		},
	}}

	if err := ReconcileTotalClientCA(cm, newOwnerRef(), additional, signer); err != nil {
		t.Fatalf("initial ReconcileTotalClientCA failed: %v", err)
	}
	if countCertsInPEM(cm.Data[certs.CASignerCertMapKey]) != 2 {
		t.Fatalf("expected direct and additional CAs after initial reconcile, got: %v", certCNsInPEM(cm.Data[certs.CASignerCertMapKey]))
	}

	delete(additional[0].Data, certs.OCPCASignerCertMapKey)
	if err := ReconcileTotalClientCA(cm, newOwnerRef(), additional, signer); err != nil {
		t.Fatalf("reconcile after additional CA removal failed: %v", err)
	}

	bundle := cm.Data[certs.CASignerCertMapKey]
	if countCertsInPEM(bundle) != 1 {
		t.Fatalf("expected only the direct CA after the additional source was pruned, got: %v", certCNsInPEM(bundle))
	}
	if got := certCNsInPEM(bundle); len(got) != 1 || got[0] != "kube-csr-signer" {
		t.Errorf("expected the direct CA to remain after pruning the additional source, got: %v", got)
	}
}

func TestReconcileTotalClientCA_LegacyAggregateRetainsUnambiguousDirectCA(t *testing.T) {
	t.Parallel()
	now := time.Now()

	oldDirectCA := mustGenerateCA(t, "kube-csr-signer", now.Add(-48*time.Hour), now.Add(8760*time.Hour))
	oldAdditionalCA := mustGenerateCA(t, "old-additional-ca", now.Add(-24*time.Hour), now.Add(8760*time.Hour))
	newDirectCA := mustGenerateCA(t, "kube-csr-signer", now.Add(-1*time.Hour), now.Add(8760*time.Hour))

	cm := &corev1.ConfigMap{
		Data: map[string]string{
			certs.CASignerCertMapKey: string(oldDirectCA) + string(oldAdditionalCA),
		},
	}
	directSigner := &corev1.Secret{
		Data: map[string][]byte{
			certs.CASignerCertMapKey: newDirectCA,
		},
	}

	if err := ReconcileTotalClientCA(cm, newOwnerRef(), nil, directSigner); err != nil {
		t.Fatalf("legacy direct rotation reconcile failed: %v", err)
	}

	parsed := parsePEMCertificates([]byte(cm.Data[certs.CASignerCertMapKey]))
	if len(parsed) != 2 {
		t.Fatalf("expected current and unambiguous historical direct CAs, got %d: %v", len(parsed), certCNsInPEM(cm.Data[certs.CASignerCertMapKey]))
	}
	identities := make(map[string]struct{}, len(parsed))
	for _, cert := range parsed {
		identities[certificateIdentity(cert)] = struct{}{}
	}
	if _, ok := identities[certificateIdentity(parsePEMCertificates(oldDirectCA)[0])]; !ok {
		t.Errorf("expected unambiguous historical direct CA to be retained")
	}
	if _, ok := identities[certificateIdentity(parsePEMCertificates(oldAdditionalCA)[0])]; ok {
		t.Errorf("did not expect unrelated historical additional CA to be retained")
	}
}

func TestReconcileTotalClientCA_ProvenanceDisambiguatesSameSubjectSources(t *testing.T) {
	t.Parallel()
	now := time.Now()

	oldDirectCA := mustGenerateCA(t, "shared-signer", now.Add(-48*time.Hour), now.Add(8760*time.Hour))
	newDirectCA := mustGenerateCA(t, "shared-signer", now.Add(-1*time.Hour), now.Add(8760*time.Hour))
	additionalCA := mustGenerateCA(t, "shared-signer", now.Add(-24*time.Hour), now.Add(8760*time.Hour))

	cm := &corev1.ConfigMap{}
	directSigner := &corev1.Secret{
		Data: map[string][]byte{
			certs.CASignerCertMapKey: oldDirectCA,
		},
	}
	additional := []*corev1.ConfigMap{{
		Data: map[string]string{
			certs.OCPCASignerCertMapKey: string(additionalCA),
		},
	}}

	if err := ReconcileTotalClientCA(cm, newOwnerRef(), additional, directSigner); err != nil {
		t.Fatalf("initial ReconcileTotalClientCA failed: %v", err)
	}
	if cm.Annotations[totalClientCADirectCertsAnnotation] == "" {
		t.Fatal("expected direct certificate provenance annotation after initial reconcile")
	}

	directSigner.Data[certs.CASignerCertMapKey] = newDirectCA
	delete(additional[0].Data, certs.OCPCASignerCertMapKey)
	if err := ReconcileTotalClientCA(cm, newOwnerRef(), additional, directSigner); err != nil {
		t.Fatalf("reconcile after additional CA removal failed: %v", err)
	}

	bundle := cm.Data[certs.CASignerCertMapKey]
	parsed := parsePEMCertificates([]byte(bundle))
	if len(parsed) != 2 {
		t.Fatalf("expected both direct same-subject CAs and no removed additional CA, got: %v", certCNsInPEM(bundle))
	}
	identities := make(map[string]struct{}, len(parsed))
	for _, cert := range parsed {
		identities[certificateIdentity(cert)] = struct{}{}
	}
	for name, ca := range map[string][]byte{
		"old direct": oldDirectCA,
		"new direct": newDirectCA,
	} {
		if _, ok := identities[certificateIdentity(parsePEMCertificates(ca)[0])]; !ok {
			t.Errorf("expected %s certificate in bundle", name)
		}
	}
	if _, ok := identities[certificateIdentity(parsePEMCertificates(additionalCA)[0])]; ok {
		t.Errorf("did not expect removed additional certificate in bundle")
	}
}

func TestReconcileTotalClientCA_ProvenanceMetadata(t *testing.T) {
	t.Parallel()
	now := time.Now()
	oldCA := mustGenerateCA(t, "kube-csr-signer", now.Add(-24*time.Hour), now.Add(8760*time.Hour))
	newCA := mustGenerateCA(t, "kube-csr-signer", now.Add(-1*time.Hour), now.Add(8760*time.Hour))
	oldCert := parsePEMCertificates(oldCA)[0]
	newCert := parsePEMCertificates(newCA)[0]

	testCases := []struct {
		name       string
		annotation string
		wantCount  int
	}{
		{name: "empty", annotation: "", wantCount: 1},
		{name: "malformed", annotation: "not-a-fingerprint", wantCount: 1},
		{name: "unknown", annotation: strings.Repeat("0", 64), wantCount: 1},
		{name: "known direct certificate", annotation: certificateIdentity(oldCert), wantCount: 2},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
					totalClientCADirectCertsAnnotation: testCase.annotation,
				}},
				Data: map[string]string{
					certs.CASignerCertMapKey: string(oldCA),
				},
			}
			signer := &corev1.Secret{
				Data: map[string][]byte{
					certs.CASignerCertMapKey: newCA,
				},
			}

			if err := ReconcileTotalClientCA(cm, newOwnerRef(), nil, signer); err != nil {
				t.Fatalf("ReconcileTotalClientCA failed: %v", err)
			}
			if got := countCertsInPEM(cm.Data[certs.CASignerCertMapKey]); got != testCase.wantCount {
				t.Fatalf("expected %d certificates, got %d: %v", testCase.wantCount, got, certCNsInPEM(cm.Data[certs.CASignerCertMapKey]))
			}

			identities := parseCertificateIdentities(cm.Annotations[totalClientCADirectCertsAnnotation])
			if _, ok := identities[certificateIdentity(newCert)]; !ok {
				t.Errorf("expected current direct certificate identity in updated annotation")
			}
			if testCase.wantCount == 2 {
				if _, ok := identities[certificateIdentity(oldCert)]; !ok {
					t.Errorf("expected known historical direct certificate identity in updated annotation")
				}
			}
		})
	}
}

func TestReconcileTotalClientCA_LegacyAggregateFailsClosedAfterAdditionalRemoval(t *testing.T) {
	t.Parallel()
	now := time.Now()

	oldDirectCA := mustGenerateCA(t, "shared-signer", now.Add(-48*time.Hour), now.Add(8760*time.Hour))
	oldAdditionalCA := mustGenerateCA(t, "shared-signer", now.Add(-24*time.Hour), now.Add(8760*time.Hour))
	newDirectCA := mustGenerateCA(t, "shared-signer", now.Add(-1*time.Hour), now.Add(8760*time.Hour))

	cm := &corev1.ConfigMap{
		Data: map[string]string{
			certs.CASignerCertMapKey: string(oldDirectCA) + string(oldAdditionalCA),
		},
	}
	directSigner := &corev1.Secret{
		Data: map[string][]byte{
			certs.CASignerCertMapKey: newDirectCA,
		},
	}

	if err := ReconcileTotalClientCA(cm, newOwnerRef(), nil, directSigner); err != nil {
		t.Fatalf("legacy collision reconcile failed: %v", err)
	}
	if got := countCertsInPEM(cm.Data[certs.CASignerCertMapKey]); got != 1 {
		t.Fatalf("expected only the current direct CA for ambiguous legacy history, got %d: %v", got, certCNsInPEM(cm.Data[certs.CASignerCertMapKey]))
	}
}

func TestReconcileTotalClientCA_RefusesEmptyBundle(t *testing.T) {
	t.Parallel()
	now := time.Now()

	expiredCA := mustGenerateCA(t, "kube-csr-signer-expired", now.Add(-48*time.Hour), now.Add(-1*time.Hour))

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Labels:      map[string]string{"app": "test"},
			Annotations: map[string]string{"keep": "me"},
		},
		Data: map[string]string{
			certs.CASignerCertMapKey: string(expiredCA),
			"other":                  "value",
		},
	}
	original := cm.DeepCopy()

	signer := &corev1.Secret{
		Data: map[string][]byte{
			certs.CASignerCertMapKey: expiredCA,
		},
	}

	err := ReconcileTotalClientCA(cm, newOwnerRef(), nil, signer)
	if err == nil {
		t.Fatal("expected error when all certificates are expired, got nil")
	}
	if !strings.Contains(err.Error(), "refusing to write empty CA bundle") {
		t.Errorf("expected empty bundle error, got: %v", err)
	}
	if !reflect.DeepEqual(original, cm) {
		t.Errorf("expected the ConfigMap to be left unchanged on error, got: %+v", cm)
	}
}

func TestReconcileTotalClientCA_SequentialRotation(t *testing.T) {
	t.Parallel()
	now := time.Now()

	caA := mustGenerateCA(t, "kube-csr-signer", now.Add(-72*time.Hour), now.Add(8760*time.Hour))
	caB := mustGenerateCA(t, "kube-csr-signer", now.Add(-48*time.Hour), now.Add(8760*time.Hour))
	caC := mustGenerateCA(t, "kube-csr-signer", now.Add(-1*time.Hour), now.Add(8760*time.Hour))
	controlPlane := mustGenerateCA(t, "kube-control-plane-signer", now.Add(-72*time.Hour), now.Add(8760*time.Hour))

	// Start with CA_A as the active signer
	cm := &corev1.ConfigMap{
		Data: map[string]string{
			certs.CASignerCertMapKey: string(controlPlane) + string(caA),
		},
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
			totalClientCADirectCertsAnnotation: encodeCertificateIdentities(parsePEMCertificates(append(append([]byte{}, controlPlane...), caA...))),
		}},
	}

	// Rotation 1: CA_A → CA_B
	signerB := &corev1.Secret{
		Data: map[string][]byte{
			certs.CASignerCertMapKey: append(controlPlane, caB...),
		},
	}
	if err := ReconcileTotalClientCA(cm, newOwnerRef(), nil, signerB); err != nil {
		t.Fatalf("rotation A→B failed: %v", err)
	}

	bundleAfterB := cm.Data[certs.CASignerCertMapKey]
	cnsAfterB := certCNsInPEM(bundleAfterB)
	for _, want := range []string{"kube-csr-signer", "kube-control-plane-signer"} {
		found := false
		for _, cn := range cnsAfterB {
			if cn == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("after A→B rotation: expected %q in bundle, got: %v", want, cnsAfterB)
		}
	}
	if countCertsInPEM(bundleAfterB) != 3 {
		t.Errorf("after A→B rotation: expected 3 certificates, got %d: %v", countCertsInPEM(bundleAfterB), cnsAfterB)
	}

	// Rotation 2: CA_B → CA_C (CA_A should still be preserved from prior bundle)
	signerC := &corev1.Secret{
		Data: map[string][]byte{
			certs.CASignerCertMapKey: append(controlPlane, caC...),
		},
	}
	if err := ReconcileTotalClientCA(cm, newOwnerRef(), nil, signerC); err != nil {
		t.Fatalf("rotation B→C failed: %v", err)
	}

	bundleAfterC := cm.Data[certs.CASignerCertMapKey]
	cnsAfterC := certCNsInPEM(bundleAfterC)
	for _, want := range []string{"kube-csr-signer", "kube-control-plane-signer"} {
		found := false
		for _, cn := range cnsAfterC {
			if cn == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("after B→C rotation: expected %q in bundle, got: %v", want, cnsAfterC)
		}
	}

	if countCertsInPEM(bundleAfterC) != 4 {
		t.Errorf("expected 4 certs after sequential rotation, got %d: %v", countCertsInPEM(bundleAfterC), cnsAfterC)
	}
}
