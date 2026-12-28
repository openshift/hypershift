package certs_test

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha512"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/pki"
	"github.com/openshift/hypershift/support/certs"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/google/go-cmp/cmp"
	fuzz "github.com/google/gofuzz"
)

func TestValidateKeyPair(t *testing.T) {
	t.Parallel()

	caCfg := certs.CertCfg{IsCA: true, Subject: pkix.Name{CommonName: "root-ca", OrganizationalUnit: []string{"ou"}}}
	caKey, caCert, err := certs.GenerateSelfSignedCertificate(&caCfg)
	if err != nil {
		t.Fatalf("failed to generate CA: %v", err)
	}

	t.Run("When any CertCfg field changes after signing, it should fail validation", func(t *testing.T) {
		t.Parallel()

		f := fuzzer()
		cfgReflectType := reflect.TypeOf(certs.CertCfg{})
		for i := 0; i < cfgReflectType.NumField(); i++ {
			// The Validity field is not checked by comparing config and cert so it doesn't fit this test.
			if cfgReflectType.Field(i).Name == "Validity" {
				continue
			}

			fieldName := cfgReflectType.Field(i).Name
			t.Run("When "+fieldName+" changes, it should fail validation", func(t *testing.T) {
				cfg := &certs.CertCfg{}
				f.Fuzz(&cfg)
				key, cert, err := certs.GenerateSignedCertificate(caKey, caCert, cfg)
				if err != nil {
					t.Fatalf("GenerateSignedCertificate failed: %v", err)
				}

				val := reflect.ValueOf(cfg).Elem()
				// Some fields have a very limited set of inputs so there is a chance we get the same value again
				// and cause testflakes. Hence, repeat the fuzzing until we get a new value.
				for current := val.Field(i).Interface(); reflect.DeepEqual(current, val.Field(i).Interface()); f.Fuzz(val.Field(i).Addr().Interface()) {
				}

				keyPEM, err := certs.PrivateKeyToPem(key)
				if err != nil {
					t.Fatalf("PrivateKeyToPem failed: %v", err)
				}
				if err := certs.ValidateKeyPair(keyPEM, certs.CertToPem(cert), cfg, 0); err == nil {
					t.Error("ValidateKeyPair returned a nil error, should have detected the change")
				}
			})
		}
	})

	expirationCases := []struct {
		name        string
		validity    time.Duration
		expectValid bool
	}{
		{
			name:        "When certificate has remaining validity above threshold, it should pass validation",
			validity:    time.Hour,
			expectValid: true,
		},
		{
			name:        "When certificate is expired, it should fail validation",
			validity:    0,
			expectValid: false,
		},
	}
	for _, tc := range expirationCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := &certs.CertCfg{Validity: tc.validity}
			key, cert, err := certs.GenerateSignedCertificate(caKey, caCert, cfg)
			if err != nil {
				t.Fatalf("GenerateSignedCertificate failed: %v", err)
			}
			keyPEM, err := certs.PrivateKeyToPem(key)
			if err != nil {
				t.Fatalf("PrivateKeyToPem failed: %v", err)
			}
			err = certs.ValidateKeyPair(keyPEM, certs.CertToPem(cert), cfg, time.Minute)
			isValid := err == nil
			if isValid != tc.expectValid {
				t.Errorf("expected valid: %t, actual valid: %t, error from ValidateKeyPair: %v", tc.expectValid, isValid, err)
			}
		})
	}

	t.Run("When config has a malformed IP address, it should fail validation", func(t *testing.T) {
		t.Parallel()

		cfg := &certs.CertCfg{
			Subject:     pkix.Name{CommonName: "test", OrganizationalUnit: []string{"ou"}},
			IPAddresses: []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("10.0.0.1")},
		}
		key, cert, err := certs.GenerateSignedCertificate(caKey, caCert, cfg)
		if err != nil {
			t.Fatalf("GenerateSignedCertificate failed: %v", err)
		}

		cfg.IPAddresses = append(cfg.IPAddresses, net.IP{1, 2, 3})

		keyPEM, err := certs.PrivateKeyToPem(key)
		if err != nil {
			t.Fatalf("PrivateKeyToPem failed: %v", err)
		}
		err = certs.ValidateKeyPair(keyPEM, certs.CertToPem(cert), cfg, 0)
		if err == nil {
			t.Fatal("ValidateKeyPair returned a nil error, should have detected the malformed IP")
		}
		if !strings.Contains(err.Error(), "ip addresses") {
			t.Fatalf("expected error about ip addresses, got: %v", err)
		}
	})

	t.Run("When config is unchanged after signing, it should pass idempotency validation", func(t *testing.T) {
		t.Parallel()

		f := fuzzer()
		cfg := &certs.CertCfg{}
		f.Fuzz(cfg)

		key, cert, err := certs.GenerateSignedCertificate(caKey, caCert, cfg)
		if err != nil {
			t.Fatalf("GenerateSignedCertificate failed: %v", err)
		}
		keyPEM, err := certs.PrivateKeyToPem(key)
		if err != nil {
			t.Fatalf("PrivateKeyToPem failed: %v", err)
		}
		if err := certs.ValidateKeyPair(keyPEM, certs.CertToPem(cert), cfg, 0); err != nil {
			t.Errorf("validation failed when config was unchanged: %v", err)
		}
	})

	makeLeaf := func(kc certs.KeyConfig) ([]byte, []byte, *certs.CertCfg) {
		t.Helper()
		cfg := &certs.CertCfg{
			Subject:      pkix.Name{CommonName: "leaf", Organization: []string{"openshift"}},
			DNSNames:     []string{"leaf.example.com"},
			KeyUsages:    x509.KeyUsageDigitalSignature,
			ExtKeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			Validity:     time.Hour,
			KeyConfig:    kc,
		}
		key, cert, err := certs.GenerateSignedCertificate(caKey, caCert, cfg)
		if err != nil {
			t.Fatalf("GenerateSignedCertificate(%+v) error = %v", kc, err)
		}
		keyPEM, err := certs.PrivateKeyToPem(key)
		if err != nil {
			t.Fatalf("PrivateKeyToPem(%+v) error = %v", kc, err)
		}
		return keyPEM, certs.CertToPem(cert), cfg
	}

	rsa2048KeyPEM, rsa2048CertPEM, rsa2048Cfg := makeLeaf(certs.KeyConfig{Algorithm: certs.KeyAlgorithmRSA, RSABits: 2048})
	otherRSAKeyPEM, _, _ := makeLeaf(certs.KeyConfig{Algorithm: certs.KeyAlgorithmRSA, RSABits: 2048})
	ecP256KeyPEM, ecP256CertPEM, ecP256Cfg := makeLeaf(certs.KeyConfig{Algorithm: certs.KeyAlgorithmECDSA, ECDSACurve: certs.ECDSACurveP256})
	otherECP256KeyPEM, _, _ := makeLeaf(certs.KeyConfig{Algorithm: certs.KeyAlgorithmECDSA, ECDSACurve: certs.ECDSACurveP256})
	mldsa44KeyPEM, mldsa44CertPEM, mldsa44Cfg := makeLeaf(certs.KeyConfig{Algorithm: certs.KeyAlgorithmMLDSA, MLDSAParameterSet: certs.MLDSAParameterSet44})
	otherMLDSA44KeyPEM, _, _ := makeLeaf(certs.KeyConfig{Algorithm: certs.KeyAlgorithmMLDSA, MLDSAParameterSet: certs.MLDSAParameterSet44})

	// Construct a certificate whose RSA public key has the same modulus N as rsa2048KeyPEM
	// but a different public exponent E, verifying full public-key equality (not just N).
	rsaSigner, err := certs.PemToPrivateKey(rsa2048KeyPEM)
	if err != nil {
		t.Fatalf("parse RSA key: %v", err)
	}
	rsaPriv := rsaSigner.(*rsa.PrivateKey)
	differentExponentPub := &rsa.PublicKey{
		N: new(big.Int).Set(rsaPriv.N),
		E: rsaPriv.E + 2,
	}
	diffExpCertDER, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber:          big.NewInt(42),
		Subject:               rsa2048Cfg.Subject,
		DNSNames:              rsa2048Cfg.DNSNames,
		KeyUsage:              rsa2048Cfg.KeyUsages,
		ExtKeyUsage:           rsa2048Cfg.ExtKeyUsages,
		NotBefore:             time.Now(),
		NotAfter:              time.Now().Add(time.Hour),
		BasicConstraintsValid: true,
	}, caCert, differentExponentPub, caKey)
	if err != nil {
		t.Fatalf("create different-exponent cert: %v", err)
	}
	diffExpCert, err := x509.ParseCertificate(diffExpCertDER)
	if err != nil {
		t.Fatalf("parse different-exponent cert: %v", err)
	}
	diffExpCertPEM := certs.CertToPem(diffExpCert)

	withKeyConfig := func(base *certs.CertCfg, kc certs.KeyConfig) *certs.CertCfg {
		cp := *base
		cp.KeyConfig = kc
		return &cp
	}

	algorithmCases := []struct {
		name    string
		keyPEM  []byte
		certPEM []byte
		cfg     *certs.CertCfg
		wantErr bool
	}{
		{
			name:    "When RSA-2048 pair matches explicit RSA-2048 config, it should pass",
			keyPEM:  rsa2048KeyPEM,
			certPEM: rsa2048CertPEM,
			cfg:     rsa2048Cfg,
		},
		{
			name:    "When RSA-2048 pair is validated with zero KeyConfig, it should pass",
			keyPEM:  rsa2048KeyPEM,
			certPEM: rsa2048CertPEM,
			cfg:     withKeyConfig(rsa2048Cfg, certs.KeyConfig{}),
		},
		{
			name:    "When ECDSA P-256 pair matches explicit P-256 config, it should pass",
			keyPEM:  ecP256KeyPEM,
			certPEM: ecP256CertPEM,
			cfg:     ecP256Cfg,
		},
		{
			name:    "When ECDSA P-256 pair is validated with zero KeyConfig, it should pass",
			keyPEM:  ecP256KeyPEM,
			certPEM: ecP256CertPEM,
			cfg:     withKeyConfig(ecP256Cfg, certs.KeyConfig{}),
		},
		{
			name:    "When ML-DSA-44 pair matches explicit ML-DSA-44 config, it should pass",
			keyPEM:  mldsa44KeyPEM,
			certPEM: mldsa44CertPEM,
			cfg:     mldsa44Cfg,
		},
		{
			name:    "When RSA private key does not match RSA certificate, it should fail",
			keyPEM:  otherRSAKeyPEM,
			certPEM: rsa2048CertPEM,
			cfg:     rsa2048Cfg,
			wantErr: true,
		},
		{
			name:    "When RSA certificate shares modulus N but differs in exponent E, it should fail full public key comparison",
			keyPEM:  rsa2048KeyPEM,
			certPEM: diffExpCertPEM,
			cfg:     rsa2048Cfg,
			wantErr: true,
		},
		{
			name:    "When ECDSA private key does not match ECDSA certificate, it should fail",
			keyPEM:  otherECP256KeyPEM,
			certPEM: ecP256CertPEM,
			cfg:     ecP256Cfg,
			wantErr: true,
		},
		{
			name:    "When ML-DSA private key does not match ML-DSA certificate, it should fail",
			keyPEM:  otherMLDSA44KeyPEM,
			certPEM: mldsa44CertPEM,
			cfg:     mldsa44Cfg,
			wantErr: true,
		},
		{
			name:    "When ECDSA private key is paired with RSA certificate, it should fail",
			keyPEM:  ecP256KeyPEM,
			certPEM: rsa2048CertPEM,
			cfg:     withKeyConfig(rsa2048Cfg, certs.KeyConfig{}),
			wantErr: true,
		},
		{
			name:    "When ML-DSA private key is paired with ECDSA certificate, it should fail",
			keyPEM:  mldsa44KeyPEM,
			certPEM: ecP256CertPEM,
			cfg:     withKeyConfig(ecP256Cfg, certs.KeyConfig{}),
			wantErr: true,
		},
		{
			name:    "When RSA-2048 cert is validated against requested RSA-3072 config, it should fail parameter mismatch",
			keyPEM:  rsa2048KeyPEM,
			certPEM: rsa2048CertPEM,
			cfg:     withKeyConfig(rsa2048Cfg, certs.KeyConfig{Algorithm: certs.KeyAlgorithmRSA, RSABits: 3072}),
			wantErr: true,
		},
		{
			name:    "When RSA-2048 cert is validated against requested ECDSA config, it should fail algorithm mismatch",
			keyPEM:  rsa2048KeyPEM,
			certPEM: rsa2048CertPEM,
			cfg:     withKeyConfig(rsa2048Cfg, certs.KeyConfig{Algorithm: certs.KeyAlgorithmECDSA, ECDSACurve: certs.ECDSACurveP256}),
			wantErr: true,
		},
		{
			name:    "When ECDSA P-256 cert is validated against requested P-384 config, it should fail curve mismatch",
			keyPEM:  ecP256KeyPEM,
			certPEM: ecP256CertPEM,
			cfg:     withKeyConfig(ecP256Cfg, certs.KeyConfig{Algorithm: certs.KeyAlgorithmECDSA, ECDSACurve: certs.ECDSACurveP384}),
			wantErr: true,
		},
		{
			name:    "When ECDSA P-256 cert is validated against requested ML-DSA config, it should fail algorithm mismatch",
			keyPEM:  ecP256KeyPEM,
			certPEM: ecP256CertPEM,
			cfg:     withKeyConfig(ecP256Cfg, certs.KeyConfig{Algorithm: certs.KeyAlgorithmMLDSA, MLDSAParameterSet: certs.MLDSAParameterSet65}),
			wantErr: true,
		},
		{
			name:    "When ML-DSA-44 cert is validated against requested ML-DSA-65 config, it should fail parameter mismatch",
			keyPEM:  mldsa44KeyPEM,
			certPEM: mldsa44CertPEM,
			cfg:     withKeyConfig(mldsa44Cfg, certs.KeyConfig{Algorithm: certs.KeyAlgorithmMLDSA, MLDSAParameterSet: certs.MLDSAParameterSet65}),
			wantErr: true,
		},
		{
			name:    "When ML-DSA-44 cert is validated against requested RSA config, it should fail algorithm mismatch",
			keyPEM:  mldsa44KeyPEM,
			certPEM: mldsa44CertPEM,
			cfg:     withKeyConfig(mldsa44Cfg, certs.KeyConfig{Algorithm: certs.KeyAlgorithmRSA, RSABits: 2048}),
			wantErr: true,
		},
		{
			name:    "When requested key config is invalid, it should fail validation",
			keyPEM:  ecP256KeyPEM,
			certPEM: ecP256CertPEM,
			cfg:     withKeyConfig(ecP256Cfg, certs.KeyConfig{Algorithm: certs.KeyAlgorithmECDSA}),
			wantErr: true,
		},
	}

	for _, tc := range algorithmCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := certs.ValidateKeyPair(tc.keyPEM, tc.certPEM, tc.cfg, 0)
			if tc.wantErr && err == nil {
				t.Fatal("ValidateKeyPair() expected error, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("ValidateKeyPair() unexpected error = %v", err)
			}
		})
	}
}

func fuzzer() *fuzz.Fuzzer {
	return fuzz.New().NilChance(0).
		Funcs(
			// pkix.AttributeTypeAndValue has a nested interface field which the fuzzer can't fill.
			// just leave them empty, it is sufficient to test that changes in the parent struct cause
			// a diff.
			func(_ *[]pkix.AttributeTypeAndValue, _ fuzz.Continue) {},
			func(s *string, c fuzz.Continue) { c.FuzzNoCustom(s); *s = certs.Base64([]byte(*s)) },
			func(ip *net.IP, c fuzz.Continue) {
				var segments []byte
				for segment := 0; segment < 4; segment++ {
					var b byte
					c.Fuzz(&b)
					segments = append(segments, b)
				}
				*ip = net.IPv4(segments[0], segments[1], segments[2], segments[3])
			},
			// x509.ExtKeyUsage, needs to be a random positive integer < 13
			func(e *x509.ExtKeyUsage, c fuzz.Continue) {
				c.FuzzNoCustom(e)
				*e = x509.ExtKeyUsage(abs(int(*e)) % 13)
			},
			// x509.KeyUsage, needs to be a random positive integer < 8
			func(e *x509.KeyUsage, c fuzz.Continue) {
				c.FuzzNoCustom(e)
				*e = x509.KeyUsage(abs(int(*e)) % 8)
			},
			// Make sure durations are positive
			func(d *time.Duration, c fuzz.Continue) { c.FuzzNoCustom(d); *d = time.Duration(abs(int(*d))) },
			func(k *certs.KeyConfig, c fuzz.Continue) {
				validConfigs := []certs.KeyConfig{
					{Algorithm: certs.KeyAlgorithmRSA, RSABits: 2048},
					{Algorithm: certs.KeyAlgorithmRSA, RSABits: 3072},
					{Algorithm: certs.KeyAlgorithmECDSA, ECDSACurve: certs.ECDSACurveP256},
					{Algorithm: certs.KeyAlgorithmECDSA, ECDSACurve: certs.ECDSACurveP384},
					{Algorithm: certs.KeyAlgorithmECDSA, ECDSACurve: certs.ECDSACurveP521},
					{Algorithm: certs.KeyAlgorithmMLDSA, MLDSAParameterSet: certs.MLDSAParameterSet44},
					{Algorithm: certs.KeyAlgorithmMLDSA, MLDSAParameterSet: certs.MLDSAParameterSet65},
					{Algorithm: certs.KeyAlgorithmMLDSA, MLDSAParameterSet: certs.MLDSAParameterSet87},
				}
				*k = validConfigs[c.Intn(len(validConfigs))]
			},
		)
}

func abs(i int) int {
	if i < 0 {
		return -i
	}
	return i
}

func assertReconcileSignedCertDualStackIdempotent(t *testing.T, ca *corev1.Secret, dnsNames, ips []string) {
	t.Helper()

	secret := &corev1.Secret{Type: corev1.SecretTypeTLS}
	var firstCert, firstKey []byte

	for i := 0; i < 2; i++ {
		if err := certs.ReconcileSignedCert(
			secret,
			ca,
			"kubernetes",
			[]string{"kubernetes"},
			pki.X509UsageServerAuth,
			corev1.TLSCertKey,
			corev1.TLSPrivateKeyKey,
			"",
			dnsNames,
			ips,
		); err != nil {
			t.Fatalf("ReconcileSignedCert iteration %d failed: %v", i, err)
		}

		cert := secret.Data[corev1.TLSCertKey]
		key := secret.Data[corev1.TLSPrivateKeyKey]
		if len(cert) == 0 || len(key) == 0 {
			t.Fatalf("iteration %d did not populate tls.crt/tls.key", i)
		}

		if i == 0 {
			firstCert = append([]byte(nil), cert...)
			firstKey = append([]byte(nil), key...)
			continue
		}

		// Later iterations revalidate; they must be a no-op.
		if !bytes.Equal(firstCert, cert) {
			t.Fatalf("iteration %d regenerated tls.crt (revalidation should have been a no-op)", i)
		}
		if !bytes.Equal(firstKey, key) {
			t.Fatalf("iteration %d regenerated tls.key (revalidation should have been a no-op)", i)
		}
	}
}

func assertReconcileSignedCertLegacyRSAUnchanged(t *testing.T) {
	t.Helper()

	legacyCA := &corev1.Secret{}
	if err := certs.ReconcileSelfSignedCA(legacyCA, "legacy-ca", "openshift"); err != nil {
		t.Fatalf("initial ReconcileSelfSignedCA() error = %v", err)
	}
	leaf := &corev1.Secret{}
	reconcileLeaf := func() error {
		return certs.ReconcileSignedCert(
			leaf,
			legacyCA,
			"legacy-leaf",
			[]string{"openshift"},
			[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			corev1.TLSCertKey,
			corev1.TLSPrivateKeyKey,
			certs.CASignerCertMapKey,
			[]string{"legacy-leaf.svc.local"},
			[]string{"127.0.0.1"},
		)
	}
	if err := reconcileLeaf(); err != nil {
		t.Fatalf("initial ReconcileSignedCert() error = %v", err)
	}

	origLeafCert := append([]byte(nil), leaf.Data[corev1.TLSCertKey]...)
	origLeafKey := append([]byte(nil), leaf.Data[corev1.TLSPrivateKeyKey]...)
	origLeafCA := append([]byte(nil), leaf.Data[certs.CASignerCertMapKey]...)
	origCAHash := leaf.Annotations[certs.CAHashAnnotation]
	assertPEMBlockType(t, origLeafKey, "RSA PRIVATE KEY")

	if err := reconcileLeaf(); err != nil {
		t.Fatalf("second ReconcileSignedCert() error = %v", err)
	}
	if !bytes.Equal(leaf.Data[corev1.TLSCertKey], origLeafCert) || !bytes.Equal(leaf.Data[corev1.TLSPrivateKeyKey], origLeafKey) {
		t.Error("ReconcileSignedCert modified existing valid RSA leaf secret")
	}
	if !bytes.Equal(leaf.Data[certs.CASignerCertMapKey], origLeafCA) {
		t.Error("ReconcileSignedCert modified existing CA cert entry in leaf secret")
	}
	if leaf.Annotations[certs.CAHashAnnotation] != origCAHash {
		t.Error("ReconcileSignedCert modified existing CA hash annotation")
	}

	// Even if CA hash annotation differs (thumbprint change), a still-valid leaf must NOT be rotated on its own.
	leaf.Annotations[certs.CAHashAnnotation] = "different-thumbprint"
	if err := reconcileLeaf(); err != nil {
		t.Fatalf("ReconcileSignedCert after annotation change error = %v", err)
	}
	if !bytes.Equal(leaf.Data[corev1.TLSCertKey], origLeafCert) || !bytes.Equal(leaf.Data[corev1.TLSPrivateKeyKey], origLeafKey) {
		t.Error("ReconcileSignedCert rotated valid RSA leaf merely due to CA hash annotation mismatch")
	}
}

func TestReconcileSignedCert(t *testing.T) {
	t.Parallel()

	ca := &corev1.Secret{Type: corev1.SecretTypeTLS}
	if err := certs.ReconcileSelfSignedCA(ca, "root-ca", "ou"); err != nil {
		t.Fatalf("failed to reconcile CA: %v", err)
	}

	dnsNames := []string{
		"localhost",
		"kubernetes",
		"kubernetes.default",
		"kubernetes.default.svc",
		"kubernetes.default.svc.cluster.local",
	}

	dualStackCases := []struct {
		name string
		ips  []string
	}{
		{
			name: "When IPs are IPv4-only, it should not regenerate the certificate",
			ips:  []string{"127.0.0.1", "172.31.0.1", "172.20.0.1"},
		},
		{
			// Mirrors dual-stack serviceNetwork SANs that trigger KAS cert churn.
			name: "When IPs are dual-stack, it should not regenerate the certificate",
			ips:  []string{"127.0.0.1", "0:0:0:0:0:0:0:1", "172.31.0.1", "2001:780:1c6:601::1", "172.20.0.1"},
		},
	}

	for _, tc := range dualStackCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertReconcileSignedCertDualStackIdempotent(t, ca, dnsNames, tc.ips)
		})
	}

	t.Run("When CA secret uses custom map keys, it should reconcile signed cert without changing secret type", func(t *testing.T) {
		t.Parallel()

		customCA := &corev1.Secret{Type: corev1.SecretTypeTLS}
		if err := certs.ReconcileSelfSignedCA(customCA, "some-cn", "some-ou", func(o *certs.CAOpts) {
			o.CASignerCertMapKey = "ca-signer-cert"
			o.CASignerKeyMapKey = "ca-signer-key"
		}); err != nil {
			t.Fatalf("failed to reconcile CA: %v", err)
		}

		if customCA.Type != corev1.SecretTypeTLS {
			t.Error("ReconcileSelfSignedCA changed ca secret type")
		}

		certSecret := &corev1.Secret{Type: corev1.SecretTypeTLS}
		if err := certs.ReconcileSignedCert(
			certSecret,
			customCA,
			"some-cn",
			[]string{"some-ou"},
			nil,
			corev1.TLSCertKey,
			corev1.TLSPrivateKeyKey,
			"",
			nil,
			nil,
			func(o *certs.CAOpts) {
				o.CASignerCertMapKey = "ca-signer-cert"
				o.CASignerKeyMapKey = "ca-signer-key"
			},
		); err != nil {
			t.Fatalf("failed to reconcile cert: %v", err)
		}

		if certSecret.Type != corev1.SecretTypeTLS {
			t.Error("ReconcileSignedCert changed cert secret type")
		}

		// Needed because validation of tls certs only allows these two keys
		expectedKeys, actualKeys := sets.NewString(corev1.TLSCertKey, corev1.TLSPrivateKeyKey), sets.StringKeySet(certSecret.Data)
		if diff := cmp.Diff(expectedKeys, actualKeys); diff != "" {
			t.Errorf("unexpected keys in cert secret: %s", diff)
		}
	})

	t.Run("When reconciling existing valid RSA secrets under default config, it should leave them unchanged", func(t *testing.T) {
		t.Parallel()
		assertReconcileSignedCertLegacyRSAUnchanged(t)
	})

	mixedCases := []struct {
		name           string
		caConfig       certs.KeyConfig
		leafConfig     certs.KeyConfig
		wantCAKeyPEM   string
		wantLeafKeyPEM string
		wantCAKeyUsage x509.KeyUsage
		wantLeafUsage  x509.KeyUsage
	}{
		{
			name:           "When RSA CA signs ML-DSA-65 leaf, it should generate verifiable idempotent secrets",
			caConfig:       certs.KeyConfig{Algorithm: certs.KeyAlgorithmRSA, RSABits: 2048},
			leafConfig:     certs.KeyConfig{Algorithm: certs.KeyAlgorithmMLDSA, MLDSAParameterSet: certs.MLDSAParameterSet65},
			wantCAKeyPEM:   "RSA PRIVATE KEY",
			wantLeafKeyPEM: "PRIVATE KEY",
			wantCAKeyUsage: x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
			wantLeafUsage:  x509.KeyUsageDigitalSignature,
		},
		{
			name:           "When ML-DSA-65 CA signs ECDSA P-384 leaf, it should generate verifiable idempotent secrets",
			caConfig:       certs.KeyConfig{Algorithm: certs.KeyAlgorithmMLDSA, MLDSAParameterSet: certs.MLDSAParameterSet65},
			leafConfig:     certs.KeyConfig{Algorithm: certs.KeyAlgorithmECDSA, ECDSACurve: certs.ECDSACurveP384},
			wantCAKeyPEM:   "PRIVATE KEY",
			wantLeafKeyPEM: "PRIVATE KEY",
			wantCAKeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
			wantLeafUsage:  x509.KeyUsageDigitalSignature,
		},
		{
			name:           "When ECDSA P-256 CA signs RSA-2048 leaf, it should generate verifiable idempotent secrets",
			caConfig:       certs.KeyConfig{Algorithm: certs.KeyAlgorithmECDSA, ECDSACurve: certs.ECDSACurveP256},
			leafConfig:     certs.KeyConfig{Algorithm: certs.KeyAlgorithmRSA, RSABits: 2048},
			wantCAKeyPEM:   "PRIVATE KEY",
			wantLeafKeyPEM: "RSA PRIVATE KEY",
			wantCAKeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
			wantLeafUsage:  x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		},
	}

	for _, tc := range mixedCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			assertMixedAlgorithmReconciliation(
				t,
				tc.caConfig,
				tc.leafConfig,
				tc.wantCAKeyPEM,
				tc.wantLeafKeyPEM,
				tc.wantCAKeyUsage,
				tc.wantLeafUsage,
			)
		})
	}

	t.Run("When ReconcileSignedCert is called with a different explicit KeyConfig, it should rotate to the requested algorithm", func(t *testing.T) {
		t.Parallel()

		rotateCA := &corev1.Secret{}
		if err := certs.ReconcileSelfSignedCA(rotateCA, "rotate-ca", "openshift"); err != nil {
			t.Fatalf("ReconcileSelfSignedCA() error = %v", err)
		}
		leaf := &corev1.Secret{}
		if err := certs.ReconcileSignedCert(
			leaf,
			rotateCA,
			"rotate-leaf",
			[]string{"openshift"},
			[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			corev1.TLSCertKey,
			corev1.TLSPrivateKeyKey,
			certs.CASignerCertMapKey,
			[]string{"rotate-leaf.svc.local"},
			nil,
		); err != nil {
			t.Fatalf("initial ReconcileSignedCert() error = %v", err)
		}

		if err := certs.ReconcileSignedCert(
			leaf,
			rotateCA,
			"rotate-leaf",
			[]string{"openshift"},
			[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			corev1.TLSCertKey,
			corev1.TLSPrivateKeyKey,
			certs.CASignerCertMapKey,
			[]string{"rotate-leaf.svc.local"},
			nil,
			func(o *certs.CAOpts) {
				o.KeyConfig = certs.KeyConfig{Algorithm: certs.KeyAlgorithmECDSA, ECDSACurve: certs.ECDSACurveP256}
			},
		); err != nil {
			t.Fatalf("rotated ReconcileSignedCert() error = %v", err)
		}

		leafCert, err := certs.PemToCertificate(leaf.Data[corev1.TLSCertKey])
		if err != nil {
			t.Fatalf("PemToCertificate() error = %v", err)
		}
		if _, ok := leafCert.PublicKey.(*ecdsa.PublicKey); !ok {
			t.Fatalf("expected rotated leaf to be *ecdsa.PublicKey, got %T", leafCert.PublicKey)
		}
	})

	t.Run("When ReconcileSignedCert receives invalid KeyConfig, it should fail without mutating the secret", func(t *testing.T) {
		t.Parallel()

		validCA := &corev1.Secret{}
		if err := certs.ReconcileSelfSignedCA(validCA, "good-ca", "openshift"); err != nil {
			t.Fatalf("ReconcileSelfSignedCA() error = %v", err)
		}
		leaf := &corev1.Secret{}
		if err := certs.ReconcileSignedCert(
			leaf,
			validCA,
			"bad-leaf",
			[]string{"openshift"},
			[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			corev1.TLSCertKey,
			corev1.TLSPrivateKeyKey,
			certs.CASignerCertMapKey,
			nil,
			nil,
			func(o *certs.CAOpts) {
				o.KeyConfig = certs.KeyConfig{Algorithm: certs.KeyAlgorithmECDSA}
			},
		); err == nil {
			t.Fatal("ReconcileSignedCert() with invalid KeyConfig expected error, got nil")
		}
		if len(leaf.Data) != 0 || len(leaf.Annotations) != 0 {
			t.Errorf("ReconcileSignedCert() mutated secret on invalid KeyConfig: data=%v annotations=%v", leaf.Data, leaf.Annotations)
		}
	})
	t.Run("When CA secret is invalid, it should fail without mutating the leaf secret", func(t *testing.T) {
		t.Parallel()
		assertReconcileSignedCertRejectsInvalidCA(t)
	})
}

func assertReconcileSignedCertRejectsInvalidCA(t *testing.T) {
	t.Helper()

	validCA := &corev1.Secret{}
	if err := certs.ReconcileSelfSignedCA(validCA, "valid-ca", "openshift"); err != nil {
		t.Fatalf("ReconcileSelfSignedCA(validCA) error = %v", err)
	}
	otherCA := &corev1.Secret{}
	if err := certs.ReconcileSelfSignedCA(otherCA, "other-ca", "openshift"); err != nil {
		t.Fatalf("ReconcileSelfSignedCA(otherCA) error = %v", err)
	}

	existingLeaf := &corev1.Secret{}
	if err := certs.ReconcileSignedCert(
		existingLeaf,
		validCA,
		"existing-leaf",
		[]string{"openshift"},
		[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		corev1.TLSCertKey,
		corev1.TLSPrivateKeyKey,
		certs.CASignerCertMapKey,
		[]string{"existing-leaf.svc.local"},
		nil,
	); err != nil {
		t.Fatalf("initial ReconcileSignedCert() error = %v", err)
	}

	cases := []struct {
		name string
		ca   *corev1.Secret
	}{
		{
			name: "nil CA secret",
			ca:   nil,
		},
		{
			name: "missing CA cert",
			ca: &corev1.Secret{
				Data: map[string][]byte{
					certs.CASignerKeyMapKey: append([]byte(nil), validCA.Data[certs.CASignerKeyMapKey]...),
				},
			},
		},
		{
			name: "missing CA key",
			ca: &corev1.Secret{
				Data: map[string][]byte{
					certs.CASignerCertMapKey: append([]byte(nil), validCA.Data[certs.CASignerCertMapKey]...),
				},
			},
		},
		{
			name: "corrupt CA cert",
			ca: &corev1.Secret{
				Data: map[string][]byte{
					certs.CASignerCertMapKey: []byte("corrupt-cert-data"),
					certs.CASignerKeyMapKey:  append([]byte(nil), validCA.Data[certs.CASignerKeyMapKey]...),
				},
			},
		},
		{
			name: "corrupt CA key",
			ca: &corev1.Secret{
				Data: map[string][]byte{
					certs.CASignerCertMapKey: append([]byte(nil), validCA.Data[certs.CASignerCertMapKey]...),
					certs.CASignerKeyMapKey:  []byte("corrupt-key-data"),
				},
			},
		},
		{
			name: "mismatched CA cert and key",
			ca: &corev1.Secret{
				Data: map[string][]byte{
					certs.CASignerCertMapKey: append([]byte(nil), validCA.Data[certs.CASignerCertMapKey]...),
					certs.CASignerKeyMapKey:  append([]byte(nil), otherCA.Data[certs.CASignerKeyMapKey]...),
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Empty leaf secret should fail without mutation.
			emptyLeaf := &corev1.Secret{}
			err := certs.ReconcileSignedCert(
				emptyLeaf,
				tc.ca,
				"existing-leaf",
				[]string{"openshift"},
				[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
				corev1.TLSCertKey,
				corev1.TLSPrivateKeyKey,
				certs.CASignerCertMapKey,
				[]string{"existing-leaf.svc.local"},
				nil,
			)
			if err == nil || !strings.Contains(err.Error(), "invalid CA signer secret") {
				t.Fatalf("expected invalid CA signer secret error for empty leaf, got: %v", err)
			}
			if len(emptyLeaf.Data) != 0 || len(emptyLeaf.Annotations) != 0 {
				t.Errorf("ReconcileSignedCert() mutated empty leaf secret on invalid CA: data=%v annotations=%v", emptyLeaf.Data, emptyLeaf.Annotations)
			}

			// Pre-existing valid leaf secret should also fail without mutation.
			preExisting := existingLeaf.DeepCopy()
			err = certs.ReconcileSignedCert(
				preExisting,
				tc.ca,
				"existing-leaf",
				[]string{"openshift"},
				[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
				corev1.TLSCertKey,
				corev1.TLSPrivateKeyKey,
				certs.CASignerCertMapKey,
				[]string{"existing-leaf.svc.local"},
				nil,
			)
			if err == nil || !strings.Contains(err.Error(), "invalid CA signer secret") {
				t.Fatalf("expected invalid CA signer secret error for existing leaf, got: %v", err)
			}
			if !reflect.DeepEqual(preExisting.Data, existingLeaf.Data) || !reflect.DeepEqual(preExisting.Annotations, existingLeaf.Annotations) {
				t.Errorf("ReconcileSignedCert() mutated existing leaf secret on invalid CA")
			}
		})
	}
}

func TestGenerateSignedCertificate(t *testing.T) {
	t.Parallel()

	t.Run("When generating leaf and sub-CA certificates, it should set distinct keys and chaining SKID/AKID attributes", func(t *testing.T) {
		t.Parallel()

		caKey, caCert, err := certs.GenerateSelfSignedCertificate(&certs.CertCfg{
			Subject:   pkix.Name{CommonName: "testca", OrganizationalUnit: []string{"randomorg"}},
			KeyUsages: x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
			Validity:  certs.ValidityTenYears,
			IsCA:      true,
		})
		if err != nil {
			t.Fatalf("failed to generate CA cert: %v", err)
		}

		// The root CA only needs SKID
		caSKID := caCert.SubjectKeyId
		if len(caSKID) == 0 {
			t.Errorf("CA is missing SKID")
		}

		key, cert, err := certs.GenerateSignedCertificate(caKey, caCert, &certs.CertCfg{
			Subject:      pkix.Name{CommonName: "server cert", OrganizationalUnit: []string{"testorg"}},
			KeyUsages:    x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
			ExtKeyUsages: pki.X509UsageServerAuth,
			Validity:     certs.ValidityOneYear,
			DNSNames:     []string{"distant.lands.far"},
		})
		if err != nil {
			t.Fatalf("failed to generate server cert: %v", err)
		}

		if privateKeysEqual(caKey, key) {
			t.Errorf("DANGEROUS!!! The CA private key matches the private key of the certificate it signed!")
		}
		if !bytes.Equal(cert.AuthorityKeyId, caSKID) {
			t.Errorf("the server cert AKID does not match the CA SKID")
		}
		if bytes.Equal(cert.SubjectKeyId, cert.AuthorityKeyId) {
			t.Errorf("The leaf certificate SKID and AKID matches. This should never happen!")
		}

		caSubKey, caSubCert, err := certs.GenerateSignedCertificate(caKey, caCert, &certs.CertCfg{
			Subject:   pkix.Name{CommonName: "testca-sub", OrganizationalUnit: []string{"randomorg"}},
			KeyUsages: x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
			Validity:  certs.ValidityTenYears,
			IsCA:      true,
		})
		if err != nil {
			t.Fatalf("failed to generate sub CA cert: %v", err)
		}

		if privateKeysEqual(caSubKey, caKey) {
			t.Errorf("DANGEROUS!!! The CA private key matches the private key of the sub-CA certificate it signed!")
		}
		subSKID := caSubCert.SubjectKeyId
		subAKID := caSubCert.AuthorityKeyId
		if len(subSKID) == 0 {
			t.Errorf("subCA cert is missing SKID")
		}
		if !bytes.Equal(subAKID, caSKID) {
			t.Errorf("the subCA AKID does not equal root CA SKID!")
		}
		if bytes.Equal(subSKID, subAKID) {
			t.Errorf("The sub-CA certificate SKID and AKID matches. This should never happen!")
		}
	})

	algorithms := []struct {
		label     string
		keyConfig certs.KeyConfig
	}{
		{label: "RSA-2048", keyConfig: certs.KeyConfig{Algorithm: certs.KeyAlgorithmRSA, RSABits: 2048}},
		{label: "ECDSA-P256", keyConfig: certs.KeyConfig{Algorithm: certs.KeyAlgorithmECDSA, ECDSACurve: certs.ECDSACurveP256}},
		{label: "ECDSA-P384", keyConfig: certs.KeyConfig{Algorithm: certs.KeyAlgorithmECDSA, ECDSACurve: certs.ECDSACurveP384}},
		{label: "ECDSA-P521", keyConfig: certs.KeyConfig{Algorithm: certs.KeyAlgorithmECDSA, ECDSACurve: certs.ECDSACurveP521}},
		{label: "ML-DSA-44", keyConfig: certs.KeyConfig{Algorithm: certs.KeyAlgorithmMLDSA, MLDSAParameterSet: certs.MLDSAParameterSet44}},
		{label: "ML-DSA-65", keyConfig: certs.KeyConfig{Algorithm: certs.KeyAlgorithmMLDSA, MLDSAParameterSet: certs.MLDSAParameterSet65}},
		{label: "ML-DSA-87", keyConfig: certs.KeyConfig{Algorithm: certs.KeyAlgorithmMLDSA, MLDSAParameterSet: certs.MLDSAParameterSet87}},
	}

	type caFixture struct {
		label string
		key   crypto.Signer
		cert  *x509.Certificate
	}
	cas := make([]caFixture, 0, len(algorithms))
	for _, alg := range algorithms {
		caKey, caCert, err := certs.GenerateSelfSignedCertificate(&certs.CertCfg{
			Subject:   pkix.Name{CommonName: "ca-" + alg.label, OrganizationalUnit: []string{"openshift"}},
			KeyUsages: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
			Validity:  time.Hour,
			IsCA:      true,
			KeyConfig: alg.keyConfig,
		})
		if err != nil {
			t.Fatalf("GenerateSelfSignedCertificate(%s) error = %v", alg.label, err)
		}
		cas = append(cas, caFixture{label: alg.label, key: caKey, cert: caCert})
	}

	t.Run("When CA private key is a typed nil pointer, it should return an error", func(t *testing.T) {
		t.Parallel()

		if _, _, err := certs.GenerateSignedCertificate((*ecdsa.PrivateKey)(nil), cas[0].cert, &certs.CertCfg{
			Subject:   pkix.Name{CommonName: "leaf.example.com", Organization: []string{"openshift"}},
			KeyUsages: x509.KeyUsageDigitalSignature,
			Validity:  time.Hour,
		}); err == nil {
			t.Fatal("GenerateSignedCertificate() with typed nil *ecdsa.PrivateKey expected error, got nil")
		}
	})

	for _, ca := range cas {
		for _, leafAlg := range algorithms {
			name := "When CA is " + ca.label + " and leaf is " + leafAlg.label + ", it should sign and verify leaf certificate"
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				leafKey, leafCert, err := certs.GenerateSignedCertificate(ca.key, ca.cert, &certs.CertCfg{
					Subject:      pkix.Name{CommonName: "leaf.example.com", Organization: []string{"openshift"}},
					DNSNames:     []string{"leaf.example.com"},
					KeyUsages:    x509.KeyUsageDigitalSignature,
					ExtKeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
					Validity:     time.Hour,
					KeyConfig:    leafAlg.keyConfig,
				})
				if err != nil {
					t.Fatalf("GenerateSignedCertificate(%s -> %s) error = %v", ca.label, leafAlg.label, err)
				}

				if err := leafCert.CheckSignatureFrom(ca.cert); err != nil {
					t.Fatalf("CheckSignatureFrom(%s -> %s) error = %v", ca.label, leafAlg.label, err)
				}

				roots := x509.NewCertPool()
				roots.AddCert(ca.cert)
				if _, err := leafCert.Verify(x509.VerifyOptions{
					Roots:     roots,
					DNSName:   "leaf.example.com",
					KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
				}); err != nil {
					t.Fatalf("Verify(%s -> %s) error = %v", ca.label, leafAlg.label, err)
				}

				if len(leafCert.SubjectKeyId) == 0 {
					t.Fatal("expected non-empty leaf SubjectKeyId")
				}
				if !bytes.Equal(leafCert.AuthorityKeyId, ca.cert.SubjectKeyId) {
					t.Errorf("leaf AuthorityKeyId %x does not match CA SubjectKeyId %x", leafCert.AuthorityKeyId, ca.cert.SubjectKeyId)
				}
				if bytes.Equal(leafCert.SubjectKeyId, leafCert.AuthorityKeyId) {
					t.Error("leaf SubjectKeyId must differ from AuthorityKeyId")
				}

				equalPub, ok := leafKey.Public().(interface{ Equal(crypto.PublicKey) bool })
				if !ok || !equalPub.Equal(leafCert.PublicKey) {
					t.Error("leaf private key public key does not match certificate public key")
				}

				if rsaPub, ok := leafKey.Public().(*rsa.PublicKey); ok {
					wantSKID := sha512.Sum512(rsaPub.N.Bytes())
					if !bytes.Equal(leafCert.SubjectKeyId, wantSKID[:]) {
						t.Errorf("RSA leaf SubjectKeyId = %x, want sha512(N.Bytes()) = %x", leafCert.SubjectKeyId, wantSKID)
					}
				}
			})
		}
	}
}

func privateKeysEqual(a, b crypto.Signer) bool {
	eq, ok := a.(interface{ Equal(crypto.PrivateKey) bool })
	if !ok {
		return false
	}
	return eq.Equal(b)
}
