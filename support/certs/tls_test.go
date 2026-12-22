package certs_test

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"reflect"
	"strconv"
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

// TestValidateKeyPairConsidersAllFields does what the name suggests.
// It works by:
// * Fuzzing an existing config
// * Iterating over all fields in the config through `reflect`
// * Generating a cert
// * Re-fuzzing the field
// * Ensuring `ValidateKeyPair` returns an error
func TestValidateKeyPairConsidersAllFields(t *testing.T) {
	t.Parallel()

	fuzzer := fuzzer()
	caCfg := certs.CertCfg{IsCA: true, Subject: pkix.Name{CommonName: "root-ca", OrganizationalUnit: []string{"ou"}}}
	caKey, caCert, err := certs.GenerateSelfSignedCertificate(&caCfg)
	if err != nil {
		t.Fatalf("failed go generate CA: %v", err)
	}

	cfgReflectType := reflect.TypeOf(certs.CertCfg{})
	for i := 0; i < cfgReflectType.NumField(); i++ {

		// The Validity field is not checked by comparing config and cert so it doesn't fit this test.
		// It has its own test below.
		if cfgReflectType.Field(i).Name == "Validity" {
			continue
		}

		t.Run(cfgReflectType.Field(i).Name, func(t *testing.T) {
			cfg := &certs.CertCfg{}
			fuzzer.Fuzz(&cfg)
			key, cert, err := certs.GenerateSignedCertificate(caKey, caCert, cfg)
			if err != nil {
				t.Fatalf("GenerateSelfSignedCertificate failed: %v", err)
			}

			val := reflect.ValueOf(cfg).Elem()
			// Some fields have a very limited set of inputs so there is a chance we get the same value again
			// and cause testflakes. Hence, repeat the fuzzing until we get a new value.
			for current := val.Field(i).Interface(); reflect.DeepEqual(current, val.Field(i).Interface()); fuzzer.Fuzz(val.Field(i).Addr().Interface()) {
			}

			err = certs.ValidateKeyPair(certs.PrivateKeyToPem(key), certs.CertToPem(cert), cfg, 0)
			if err == nil {
				t.Error("ValidateKeyPair returned a nil error, should have detected the change")
			}
		})
	}
}

func TestValidateKeyPairConsidersExpiration(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		validity    time.Duration
		expectValid bool
	}{
		{
			name:        "Still valid",
			validity:    time.Hour,
			expectValid: true,
		},
		{
			name:        "Expired",
			validity:    0,
			expectValid: false,
		},
	}

	caCfg := certs.CertCfg{IsCA: true, Subject: pkix.Name{CommonName: "root-ca", OrganizationalUnit: []string{"ou"}}}
	caKey, caCert, err := certs.GenerateSelfSignedCertificate(&caCfg)
	if err != nil {
		t.Fatalf("failed go generate CA: %v", err)
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &certs.CertCfg{Validity: tc.validity}

			key, cert, err := certs.GenerateSignedCertificate(caKey, caCert, cfg)
			if err != nil {
				t.Fatalf("GenerateSelfSignedCertificate failed: %v", err)
			}

			err = certs.ValidateKeyPair(certs.PrivateKeyToPem(key), certs.CertToPem(cert), cfg, time.Minute)
			isValid := err == nil
			if isValid != tc.expectValid {
				t.Errorf("expected valid: %t, actual valid: %t, error from ValidateKeyPair: %v", tc.expectValid, isValid, err)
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
		)
}

func TestValidateKeyPairRejectsMalformedIP(t *testing.T) {
	t.Parallel()

	t.Run("When config has a malformed IP address, it should fail validation", func(t *testing.T) {
		caCfg := certs.CertCfg{IsCA: true, Subject: pkix.Name{CommonName: "root-ca", OrganizationalUnit: []string{"ou"}}}
		caKey, caCert, err := certs.GenerateSelfSignedCertificate(&caCfg)
		if err != nil {
			t.Fatalf("failed to generate CA: %v", err)
		}

		cfg := &certs.CertCfg{
			Subject:     pkix.Name{CommonName: "test", OrganizationalUnit: []string{"ou"}},
			IPAddresses: []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("10.0.0.1")},
		}
		key, cert, err := certs.GenerateSignedCertificate(caKey, caCert, cfg)
		if err != nil {
			t.Fatalf("GenerateSignedCertificate failed: %v", err)
		}

		cfg.IPAddresses = append(cfg.IPAddresses, net.IP{1, 2, 3})

		err = certs.ValidateKeyPair(certs.PrivateKeyToPem(key), certs.CertToPem(cert), cfg, 0)
		if err == nil {
			t.Fatal("ValidateKeyPair returned a nil error, should have detected the malformed IP")
		}
		if !strings.Contains(err.Error(), "ip addresses") {
			t.Fatalf("expected error about ip addresses, got: %v", err)
		}
	})
}

func TestValidateKeyPairItempotency(t *testing.T) {
	t.Parallel()
	caCfg := certs.CertCfg{IsCA: true, Subject: pkix.Name{CommonName: "root-ca", OrganizationalUnit: []string{"ou"}}}
	caKey, caCert, err := certs.GenerateSelfSignedCertificate(&caCfg)
	if err != nil {
		t.Fatalf("failed go generate CA: %v", err)
	}

	fuzzer := fuzzer()
	for i := 0; i < 1; i++ {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			cfg := &certs.CertCfg{}
			fuzzer.Fuzz(cfg)

			key, cert, err := certs.GenerateSignedCertificate(caKey, caCert, cfg)
			if err != nil {
				t.Fatalf("GenerateSelfSignedCertificate failed: %v", err)
			}

			if err := certs.ValidateKeyPair(certs.PrivateKeyToPem(key), certs.CertToPem(cert), cfg, 0); err != nil {
				t.Errorf("validation failed when config was unchanged: %v", err)
			}
		})
	}
}

// TestReconcileSignedCertIdempotentWithDualStackIPs asserts that repeated
// ReconcileSignedCert calls with the same ipv4-only or dual-stack IPs leave
// tls.crt unchanged.
func TestReconcileSignedCertIdempotentWithDualStackIPs(t *testing.T) {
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

	testCases := []struct {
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

	const reconcileIterations = 2

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			secret := &corev1.Secret{Type: corev1.SecretTypeTLS}
			var firstCert, firstKey []byte

			for i := 0; i < reconcileIterations; i++ {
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
					tc.ips,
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
					t.Fatalf("iteration %d regenerated tls.crt for %s (revalidation should have been a no-op)", i, tc.name)
				}
				if !bytes.Equal(firstKey, key) {
					t.Fatalf("iteration %d regenerated tls.key for %s (revalidation should have been a no-op)", i, tc.name)
				}
			}
		})
	}
}

func abs(i int) int {
	if i < 0 {
		return -i
	}
	return i
}

func TestReconcileSignedCertWithCustomCAKeys(t *testing.T) {
	t.Parallel()
	ca := &corev1.Secret{Type: corev1.SecretTypeTLS}
	if err := certs.ReconcileSelfSignedCA(ca, "some-cn", "some-ou", func(o *certs.CAOpts) {
		o.CASignerCertMapKey = "ca-signer-cert"
		o.CASignerKeyMapKey = "ca-signer-key"
	}); err != nil {
		t.Fatalf("failed to reconcile CA: %v", err)
	}

	if ca.Type != corev1.SecretTypeTLS {
		t.Error("ReconcileSelfSignedCA changed ca secret type")
	}

	certSecret := &corev1.Secret{Type: corev1.SecretTypeTLS}
	if err := certs.ReconcileSignedCert(
		certSecret,
		ca,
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
}

func TestPemToPrivateKey(t *testing.T) {
	t.Parallel()

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("failed to generate RSA key: %v", err)
	}
	ecP256Key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate P-256 key: %v", err)
	}
	ecP384Key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate P-384 key: %v", err)
	}

	rsaPKCS1PEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(rsaKey),
	})
	ecP256DER, err := x509.MarshalECPrivateKey(ecP256Key)
	if err != nil {
		t.Fatalf("failed to marshal P-256 key: %v", err)
	}
	ecP256PEM := pem.EncodeToMemory(&pem.Block{
		Type:  "EC PRIVATE KEY",
		Bytes: ecP256DER,
	})
	ecP384DER, err := x509.MarshalECPrivateKey(ecP384Key)
	if err != nil {
		t.Fatalf("failed to marshal P-384 key: %v", err)
	}
	ecP384PEM := pem.EncodeToMemory(&pem.Block{
		Type:  "EC PRIVATE KEY",
		Bytes: ecP384DER,
	})
	rsaPKCS8DER, err := x509.MarshalPKCS8PrivateKey(rsaKey)
	if err != nil {
		t.Fatalf("failed to marshal RSA PKCS#8 key: %v", err)
	}
	rsaPKCS8PEM := pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: rsaPKCS8DER,
	})
	ecPKCS8DER, err := x509.MarshalPKCS8PrivateKey(ecP256Key)
	if err != nil {
		t.Fatalf("failed to marshal EC PKCS#8 key: %v", err)
	}
	ecPKCS8PEM := pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: ecPKCS8DER,
	})

	ecParamsPreamble := pem.EncodeToMemory(&pem.Block{
		Type:  "EC PARAMETERS",
		Bytes: []byte{0x06, 0x08, 0x2a, 0x86, 0x48, 0xce, 0x3d, 0x03, 0x01, 0x07},
	})
	ecWithParamsPEM := append(ecParamsPreamble, ecP256PEM...)

	testCases := []struct {
		name    string
		pem     []byte
		wantPub any
		wantErr bool
	}{
		{
			name:    "When parsing an RSA PKCS#1 key, it should return a signer with the original public key",
			pem:     rsaPKCS1PEM,
			wantPub: &rsaKey.PublicKey,
		},
		{
			name:    "When parsing an ECDSA P-256 SEC 1 key, it should return a signer with the original public key",
			pem:     ecP256PEM,
			wantPub: &ecP256Key.PublicKey,
		},
		{
			name:    "When parsing an ECDSA P-384 SEC 1 key, it should return a signer with the original public key",
			pem:     ecP384PEM,
			wantPub: &ecP384Key.PublicKey,
		},
		{
			name:    "When parsing an RSA PKCS#8 key, it should return a signer with the original public key",
			pem:     rsaPKCS8PEM,
			wantPub: &rsaKey.PublicKey,
		},
		{
			name:    "When parsing an ECDSA PKCS#8 key, it should return a signer with the original public key",
			pem:     ecPKCS8PEM,
			wantPub: &ecP256Key.PublicKey,
		},
		{
			name:    "When parsing PEM with EC PARAMETERS preamble, it should return a signer with the original public key",
			pem:     ecWithParamsPEM,
			wantPub: &ecP256Key.PublicKey,
		},
		{
			name:    "When parsing invalid PEM, it should return an error",
			pem:     []byte("not a PEM block"),
			wantErr: true,
		},
		{
			name: "When parsing a certificate PEM, it should return an error",
			pem: pem.EncodeToMemory(&pem.Block{
				Type:  "CERTIFICATE",
				Bytes: []byte{0x30},
			}),
			wantErr: true,
		},
		{
			name:    "When parsing empty input, it should return an error",
			pem:     []byte{},
			wantErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			signer, err := certs.PemToPrivateKey(tc.pem)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if signer == nil {
				t.Fatal("expected non-nil signer")
			}
			wantBytes, err := x509.MarshalPKIXPublicKey(tc.wantPub)
			if err != nil {
				t.Fatalf("failed to marshal expected public key: %v", err)
			}
			gotBytes, err := x509.MarshalPKIXPublicKey(signer.Public())
			if err != nil {
				t.Fatalf("failed to marshal parsed public key: %v", err)
			}
			if !bytes.Equal(wantBytes, gotBytes) {
				t.Error("parsed key's public key does not match original")
			}
		})
	}
}

func TestGenerateSignedCertificate(t *testing.T) {
	t.Parallel()

	t.Run("When signing with an RSA CA, it should set chaining attributes and use distinct keys", func(t *testing.T) {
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

		if caKey.Equal(key) {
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

		if caSubKey.Equal(caKey) {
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

	t.Run("When the CA key is ECDSA P-256, it should issue a leaf certificate that verifies against the CA", func(t *testing.T) {
		t.Parallel()

		ecCAKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatalf("failed to generate ECDSA CA key: %v", err)
		}
		caTemplate := &x509.Certificate{
			SerialNumber:          big.NewInt(1),
			Subject:               pkix.Name{CommonName: "ecdsa-ca", OrganizationalUnit: []string{"test"}},
			NotBefore:             time.Now(),
			NotAfter:              time.Now().Add(certs.ValidityOneYear),
			KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
			BasicConstraintsValid: true,
			IsCA:                  true,
		}
		caCertDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &ecCAKey.PublicKey, ecCAKey)
		if err != nil {
			t.Fatalf("failed to create ECDSA CA cert: %v", err)
		}
		caCert, err := x509.ParseCertificate(caCertDER)
		if err != nil {
			t.Fatalf("failed to parse ECDSA CA cert: %v", err)
		}

		leafCfg := &certs.CertCfg{
			Subject:      pkix.Name{CommonName: "leaf"},
			KeyUsages:    x509.KeyUsageDigitalSignature,
			ExtKeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			Validity:     certs.ValidityOneDay,
			DNSNames:     []string{"leaf.example.com"},
		}
		leafKey, leafCert, err := certs.GenerateSignedCertificate(ecCAKey, caCert, leafCfg)
		if err != nil {
			t.Fatalf("GenerateSignedCertificate with ECDSA CA failed: %v", err)
		}

		if leafKey == nil || leafCert == nil {
			t.Fatal("expected non-nil leaf key and cert")
		}

		roots := x509.NewCertPool()
		roots.AddCert(caCert)
		if _, err := leafCert.Verify(x509.VerifyOptions{
			Roots:     roots,
			KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}); err != nil {
			t.Fatalf("leaf cert does not verify against ECDSA CA: %v", err)
		}
	})
}

func TestPublicKeyToPem(t *testing.T) {
	t.Parallel()

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("failed to generate RSA key: %v", err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate ECDSA key: %v", err)
	}

	testCases := []struct {
		name          string
		pub           any
		wantBlockType string
	}{
		{
			name:          "When encoding an RSA public key, it should keep the legacy RSA PUBLIC KEY block type",
			pub:           &rsaKey.PublicKey,
			wantBlockType: "RSA PUBLIC KEY",
		},
		{
			name:          "When encoding an ECDSA public key, it should use the PUBLIC KEY block type",
			pub:           &ecKey.PublicKey,
			wantBlockType: "PUBLIC KEY",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			pemBytes, err := certs.PublicKeyToPem(tc.pub)
			if err != nil {
				t.Fatalf("PublicKeyToPem failed: %v", err)
			}
			block, _ := pem.Decode(pemBytes)
			if block == nil {
				t.Fatal("PublicKeyToPem produced invalid PEM")
			}
			if block.Type != tc.wantBlockType {
				t.Errorf("expected PEM type %q, got %q", tc.wantBlockType, block.Type)
			}
			parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
			if err != nil {
				t.Fatalf("PEM payload is not a PKIX public key: %v", err)
			}
			wantBytes, err := x509.MarshalPKIXPublicKey(tc.pub)
			if err != nil {
				t.Fatalf("failed to marshal expected public key: %v", err)
			}
			gotBytes, err := x509.MarshalPKIXPublicKey(parsed)
			if err != nil {
				t.Fatalf("failed to marshal parsed public key: %v", err)
			}
			if !bytes.Equal(wantBytes, gotBytes) {
				t.Error("PEM payload does not match the original public key")
			}
		})
	}
}
