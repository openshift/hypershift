package certs_test

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha512"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"strings"
	"testing"
	"time"

	"github.com/openshift/hypershift/support/certs"

	corev1 "k8s.io/api/core/v1"
)

func assertRSAKeyBits(wantBits int) func(t *testing.T, key crypto.Signer) {
	return func(t *testing.T, key crypto.Signer) {
		t.Helper()
		rsaKey, ok := key.(*rsa.PrivateKey)
		if !ok {
			t.Fatalf("expected *rsa.PrivateKey, got %T", key)
		}
		if rsaKey.N.BitLen() != wantBits {
			t.Errorf("expected %d-bit RSA key, got %d", wantBits, rsaKey.N.BitLen())
		}
	}
}

// testCACertificate returns a self-signed CA certificate for key, for tests
// that need a realistic CERTIFICATE PEM block.
func testCACertificate(t *testing.T, key crypto.Signer) *x509.Certificate {
	t.Helper()
	crt, err := certs.SelfSignedCertificate(&certs.CertCfg{
		Subject:   pkix.Name{CommonName: "test-ca", OrganizationalUnit: []string{"test"}},
		KeyUsages: x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		Validity:  certs.ValidityOneDay,
		IsCA:      true,
	}, key)
	if err != nil {
		t.Fatalf("failed to create test CA certificate: %v", err)
	}
	return crt
}

func assertECDSACurve(wantCurve elliptic.Curve) func(t *testing.T, key crypto.Signer) {
	return func(t *testing.T, key crypto.Signer) {
		t.Helper()
		ecdsaKey, ok := key.(*ecdsa.PrivateKey)
		if !ok {
			t.Fatalf("expected *ecdsa.PrivateKey, got %T", key)
		}
		if ecdsaKey.Curve != wantCurve {
			t.Errorf("expected %v curve, got %v", wantCurve, ecdsaKey.Curve)
		}
	}
}

func assertMLDSAParameters(wantParams mldsa.Parameters) func(t *testing.T, key crypto.Signer) {
	return func(t *testing.T, key crypto.Signer) {
		t.Helper()
		mldsaKey, ok := key.(*mldsa.PrivateKey)
		if !ok {
			t.Fatalf("expected *mldsa.PrivateKey, got %T", key)
		}
		if mldsaKey.PublicKey().Parameters() != wantParams {
			t.Errorf("expected %s, got %s", wantParams, mldsaKey.PublicKey().Parameters())
		}
	}
}

func assertKeyPEMRoundTrip(t *testing.T, key crypto.Signer, wantPrivPEMType, wantPubPEMType string, verifyKey func(*testing.T, crypto.Signer)) {
	t.Helper()

	privPEM, err := certs.PrivateKeyToPem(key)
	if err != nil {
		t.Fatalf("PrivateKeyToPem() error = %v", err)
	}
	privBlock, _ := pem.Decode(privPEM)
	if privBlock == nil {
		t.Fatal("PrivateKeyToPem() produced invalid PEM")
	}
	if privBlock.Type != wantPrivPEMType {
		t.Errorf("PrivateKeyToPem() block type = %q, want %q", privBlock.Type, wantPrivPEMType)
	}
	if mldsaKey, ok := key.(*mldsa.PrivateKey); ok {
		// Go 1.27 encodes ML-DSA PKCS#8 in compact seed-only form (32-byte seed + ASN.1 wrapper),
		// not multi-kilobyte expanded key form.
		if len(privBlock.Bytes) >= 100 || !bytes.Contains(privBlock.Bytes, mldsaKey.Bytes()) {
			t.Errorf("expected compact seed-only ML-DSA PKCS#8 DER containing 32-byte seed, got %d bytes", len(privBlock.Bytes))
		}
	}

	parsedKey, err := certs.PemToPrivateKey(privPEM)
	if err != nil {
		t.Fatalf("PemToPrivateKey() error = %v", err)
	}
	verifyKey(t, parsedKey)

	equalPriv, ok := key.(interface{ Equal(crypto.PrivateKey) bool })
	if !ok || !equalPriv.Equal(parsedKey) {
		t.Error("round-tripped private key does not equal original key")
	}

	pubPEM, err := certs.PublicKeyToPem(key.Public())
	if err != nil {
		t.Fatalf("PublicKeyToPem() error = %v", err)
	}
	pubBlock, _ := pem.Decode(pubPEM)
	if pubBlock == nil {
		t.Fatal("PublicKeyToPem() produced invalid PEM")
	}
	if pubBlock.Type != wantPubPEMType {
		t.Errorf("PublicKeyToPem() block type = %q, want %q", pubBlock.Type, wantPubPEMType)
	}

	parsedPub, err := x509.ParsePKIXPublicKey(pubBlock.Bytes)
	if err != nil {
		t.Fatalf("ParsePKIXPublicKey() error = %v", err)
	}
	equalPub, ok := key.Public().(interface{ Equal(crypto.PublicKey) bool })
	if !ok || !equalPub.Equal(parsedPub) {
		t.Error("round-tripped public key does not equal original public key")
	}
}

func TestGeneratePrivateKey(t *testing.T) {
	t.Parallel()

	validCases := []struct {
		name            string
		keyConfig       certs.KeyConfig
		wantPrivPEMType string
		wantPubPEMType  string
		verifyKey       func(t *testing.T, key crypto.Signer)
	}{
		{
			name:            "When key config is zero, it should generate default RSA-2048 key with PKCS#1 private and RSA public PEM",
			keyConfig:       certs.KeyConfig{},
			wantPrivPEMType: "RSA PRIVATE KEY",
			wantPubPEMType:  "RSA PUBLIC KEY",
			verifyKey:       assertRSAKeyBits(2048),
		},
		{
			name:            "When key config requests RSA with zero bits, it should generate RSA-2048 key",
			keyConfig:       certs.KeyConfig{Algorithm: certs.KeyAlgorithmRSA},
			wantPrivPEMType: "RSA PRIVATE KEY",
			wantPubPEMType:  "RSA PUBLIC KEY",
			verifyKey:       assertRSAKeyBits(2048),
		},
		{
			name:            "When key config requests RSA-3072, it should generate 3072-bit RSA key",
			keyConfig:       certs.KeyConfig{Algorithm: certs.KeyAlgorithmRSA, RSABits: 3072},
			wantPrivPEMType: "RSA PRIVATE KEY",
			wantPubPEMType:  "RSA PUBLIC KEY",
			verifyKey:       assertRSAKeyBits(3072),
		},
		{
			name:            "When key config requests RSA-4096, it should generate 4096-bit RSA key",
			keyConfig:       certs.KeyConfig{Algorithm: certs.KeyAlgorithmRSA, RSABits: 4096},
			wantPrivPEMType: "RSA PRIVATE KEY",
			wantPubPEMType:  "RSA PUBLIC KEY",
			verifyKey:       assertRSAKeyBits(4096),
		},
		{
			name:            "When key config requests ECDSA P-256, it should generate P-256 key with PKCS#8 private and SPKI public PEM",
			keyConfig:       certs.KeyConfig{Algorithm: certs.KeyAlgorithmECDSA, ECDSACurve: certs.ECDSACurveP256},
			wantPrivPEMType: "PRIVATE KEY",
			wantPubPEMType:  "PUBLIC KEY",
			verifyKey:       assertECDSACurve(elliptic.P256()),
		},
		{
			name:            "When key config requests ECDSA P-384, it should generate P-384 key",
			keyConfig:       certs.KeyConfig{Algorithm: certs.KeyAlgorithmECDSA, ECDSACurve: certs.ECDSACurveP384},
			wantPrivPEMType: "PRIVATE KEY",
			wantPubPEMType:  "PUBLIC KEY",
			verifyKey:       assertECDSACurve(elliptic.P384()),
		},
		{
			name:            "When key config requests ECDSA P-521, it should generate P-521 key",
			keyConfig:       certs.KeyConfig{Algorithm: certs.KeyAlgorithmECDSA, ECDSACurve: certs.ECDSACurveP521},
			wantPrivPEMType: "PRIVATE KEY",
			wantPubPEMType:  "PUBLIC KEY",
			verifyKey:       assertECDSACurve(elliptic.P521()),
		},
		{
			name:            "When key config requests ML-DSA-44, it should generate ML-DSA-44 key with seed-only PKCS#8 PEM",
			keyConfig:       certs.KeyConfig{Algorithm: certs.KeyAlgorithmMLDSA, MLDSAParameterSet: certs.MLDSAParameterSet44},
			wantPrivPEMType: "PRIVATE KEY",
			wantPubPEMType:  "PUBLIC KEY",
			verifyKey:       assertMLDSAParameters(mldsa.MLDSA44()),
		},
		{
			name:            "When key config requests ML-DSA-65, it should generate ML-DSA-65 key with seed-only PKCS#8 PEM",
			keyConfig:       certs.KeyConfig{Algorithm: certs.KeyAlgorithmMLDSA, MLDSAParameterSet: certs.MLDSAParameterSet65},
			wantPrivPEMType: "PRIVATE KEY",
			wantPubPEMType:  "PUBLIC KEY",
			verifyKey:       assertMLDSAParameters(mldsa.MLDSA65()),
		},
		{
			name:            "When key config requests ML-DSA-87, it should generate ML-DSA-87 key with seed-only PKCS#8 PEM",
			keyConfig:       certs.KeyConfig{Algorithm: certs.KeyAlgorithmMLDSA, MLDSAParameterSet: certs.MLDSAParameterSet87},
			wantPrivPEMType: "PRIVATE KEY",
			wantPubPEMType:  "PUBLIC KEY",
			verifyKey:       assertMLDSAParameters(mldsa.MLDSA87()),
		},
	}

	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			key, err := certs.GeneratePrivateKey(tc.keyConfig)
			if err != nil {
				t.Fatalf("GeneratePrivateKey() error = %v", err)
			}
			tc.verifyKey(t, key)
			assertKeyPEMRoundTrip(t, key, tc.wantPrivPEMType, tc.wantPubPEMType, tc.verifyKey)
		})
	}

	invalidCases := []struct {
		name      string
		keyConfig certs.KeyConfig
	}{
		{
			name:      "When algorithm is empty but RSA bits are set, it should return an error",
			keyConfig: certs.KeyConfig{RSABits: 2048},
		},
		{
			name:      "When algorithm is unknown, it should return an error",
			keyConfig: certs.KeyConfig{Algorithm: certs.KeyAlgorithm("DSA")},
		},
		{
			name:      "When RSA bits are below 2048, it should return an error",
			keyConfig: certs.KeyConfig{Algorithm: certs.KeyAlgorithmRSA, RSABits: 1024},
		},
		{
			name:      "When RSA bits are above 4096, it should return an error without attempting generation",
			keyConfig: certs.KeyConfig{Algorithm: certs.KeyAlgorithmRSA, RSABits: 4097},
		},
		{
			name:      "When RSA bits are unreasonably large, it should return an error without attempting generation",
			keyConfig: certs.KeyConfig{Algorithm: certs.KeyAlgorithmRSA, RSABits: 1000000},
		},
		{
			name:      "When RSA config also sets ECDSA curve, it should return an error",
			keyConfig: certs.KeyConfig{Algorithm: certs.KeyAlgorithmRSA, ECDSACurve: certs.ECDSACurveP256},
		},
		{
			name:      "When ECDSA config omits curve, it should return an error",
			keyConfig: certs.KeyConfig{Algorithm: certs.KeyAlgorithmECDSA},
		},
		{
			name:      "When ECDSA curve is unknown, it should return an error",
			keyConfig: certs.KeyConfig{Algorithm: certs.KeyAlgorithmECDSA, ECDSACurve: certs.ECDSACurve("P224")},
		},
		{
			name:      "When ECDSA config also sets RSA bits, it should return an error",
			keyConfig: certs.KeyConfig{Algorithm: certs.KeyAlgorithmECDSA, ECDSACurve: certs.ECDSACurveP256, RSABits: 2048},
		},
		{
			name:      "When ML-DSA config omits parameter set, it should return an error",
			keyConfig: certs.KeyConfig{Algorithm: certs.KeyAlgorithmMLDSA},
		},
		{
			name:      "When ML-DSA parameter set is unknown, it should return an error",
			keyConfig: certs.KeyConfig{Algorithm: certs.KeyAlgorithmMLDSA, MLDSAParameterSet: certs.MLDSAParameterSet("ML-DSA-99")},
		},
		{
			name:      "When ML-DSA config also sets ECDSA curve, it should return an error",
			keyConfig: certs.KeyConfig{Algorithm: certs.KeyAlgorithmMLDSA, MLDSAParameterSet: certs.MLDSAParameterSet65, ECDSACurve: certs.ECDSACurveP256},
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if _, err := certs.GeneratePrivateKey(tc.keyConfig); err == nil {
				t.Fatalf("GeneratePrivateKey(%+v) expected error, got nil", tc.keyConfig)
			}
		})
	}
}

func TestPemToPrivateKey(t *testing.T) {
	t.Parallel()

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	rsaPKCS8DER, err := x509.MarshalPKCS8PrivateKey(rsaKey)
	if err != nil {
		t.Fatalf("marshal RSA PKCS#8: %v", err)
	}

	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ECDSA key: %v", err)
	}
	ecSEC1DER, err := x509.MarshalECPrivateKey(ecKey)
	if err != nil {
		t.Fatalf("marshal EC SEC1: %v", err)
	}

	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate Ed25519 key: %v", err)
	}
	edPKCS8DER, err := x509.MarshalPKCS8PrivateKey(edKey)
	if err != nil {
		t.Fatalf("marshal Ed25519 PKCS#8: %v", err)
	}

	testCases := []struct {
		name      string
		pemData   []byte
		wantErr   bool
		wantEqual func(crypto.Signer) bool
	}{
		{
			name:    "When PEM contains PKCS#1 RSA private key, it should parse successfully",
			pemData: pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)}),
			wantEqual: func(k crypto.Signer) bool {
				return rsaKey.Equal(k)
			},
		},
		{
			name:    "When PEM contains PKCS#8 RSA private key, it should parse successfully",
			pemData: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: rsaPKCS8DER}),
			wantEqual: func(k crypto.Signer) bool {
				return rsaKey.Equal(k)
			},
		},
		{
			name:    "When PEM contains legacy PKCS#1 RSA DER under PRIVATE KEY header, it should parse successfully",
			pemData: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)}),
			wantEqual: func(k crypto.Signer) bool {
				return rsaKey.Equal(k)
			},
		},
		{
			name:    "When PEM contains malformed DER under PRIVATE KEY header, it should return an error",
			pemData: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("malformed-der")}),
			wantErr: true,
		},
		{
			name:    "When PEM contains legacy SEC1 EC private key, it should parse successfully",
			pemData: pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: ecSEC1DER}),
			wantEqual: func(k crypto.Signer) bool {
				return ecKey.Equal(k)
			},
		},
		{
			name: "When PEM contains EC PARAMETERS preamble before SEC1 EC key, it should parse successfully",
			pemData: append(
				pem.EncodeToMemory(&pem.Block{
					Type:  "EC PARAMETERS",
					Bytes: []byte{0x06, 0x08, 0x2a, 0x86, 0x48, 0xce, 0x3d, 0x03, 0x01, 0x07},
				}),
				pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: ecSEC1DER})...,
			),
			wantEqual: func(k crypto.Signer) bool {
				return ecKey.Equal(k)
			},
		},
		{
			name: "When PEM contains a certificate block before the private key, it should parse the key",
			pemData: append(
				pem.EncodeToMemory(&pem.Block{
					Type:  "CERTIFICATE",
					Bytes: testCACertificate(t, rsaKey).Raw,
				}),
				pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)})...,
			),
			wantEqual: func(k crypto.Signer) bool {
				return rsaKey.Equal(k)
			},
		},
		{
			name: "When PEM contains a malformed key block before a valid key, it should parse the valid key",
			pemData: append(
				pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: []byte("malformed-der")}),
				pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)})...,
			),
			wantEqual: func(k crypto.Signer) bool {
				return rsaKey.Equal(k)
			},
		},
		{
			name:    "When PEM contains unsupported Ed25519 PKCS#8 private key, it should return an error",
			pemData: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: edPKCS8DER}),
			wantErr: true,
		},
		{
			name:    "When PEM contains only unrelated blocks, it should return an error",
			pemData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("dummy")}),
			wantErr: true,
		},
		{
			name:    "When input is not valid PEM, it should return an error",
			pemData: []byte("not a pem"),
			wantErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			parsed, err := certs.PemToPrivateKey(tc.pemData)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("PemToPrivateKey() expected error, got nil (key %T)", parsed)
				}
				return
			}
			if err != nil {
				t.Fatalf("PemToPrivateKey() unexpected error = %v", err)
			}
			if !tc.wantEqual(parsed) {
				t.Errorf("PemToPrivateKey() returned unexpected key %T", parsed)
			}
		})
	}
}

func TestValidateServiceAccountSigningKey(t *testing.T) {
	t.Parallel()

	rsa2048, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA-2048 key: %v", err)
	}
	rsa1024, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatalf("generate RSA-1024 key: %v", err)
	}
	ecP256, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ECDSA P-256 key: %v", err)
	}
	ecP224, err := ecdsa.GenerateKey(elliptic.P224(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ECDSA P-224 key: %v", err)
	}
	_, ed25519Key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate Ed25519 key: %v", err)
	}

	testCases := []struct {
		name        string
		key         crypto.Signer
		wantErrSub  string
		wantNoError bool
	}{
		{
			name:        "When the key is an RSA-2048 key, it should be accepted",
			key:         rsa2048,
			wantNoError: true,
		},
		{
			name:       "When the key is a 1024-bit RSA key, it should be rejected",
			key:        rsa1024,
			wantErrSub: "unsupported RSA key size 1024 bits",
		},
		{
			name:        "When the key is an ECDSA P-256 key, it should be accepted",
			key:         ecP256,
			wantNoError: true,
		},
		{
			name:       "When the key is an ECDSA P-224 key, it should be rejected",
			key:        ecP224,
			wantErrSub: "unsupported ECDSA curve P-224",
		},
		{
			name:       "When the key is an Ed25519 key, it should be rejected",
			key:        ed25519Key,
			wantErrSub: "unsupported service account signing key type ed25519.PrivateKey",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := certs.ValidateServiceAccountSigningKey(tc.key)
			if tc.wantNoError {
				if err != nil {
					t.Fatalf("ValidateServiceAccountSigningKey() unexpected error = %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("ValidateServiceAccountSigningKey() expected error, got nil")
			}
			if !strings.Contains(err.Error(), tc.wantErrSub) {
				t.Errorf("ValidateServiceAccountSigningKey() error = %q, want it to contain %q", err.Error(), tc.wantErrSub)
			}
		})
	}
}

func TestPemToPublicKeys(t *testing.T) {
	t.Parallel()

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	rsaPubPEM, err := certs.PublicKeyToPem(&rsaKey.PublicKey)
	if err != nil {
		t.Fatalf("encode RSA public key: %v", err)
	}
	rsaPKCS8DER, err := x509.MarshalPKCS8PrivateKey(rsaKey)
	if err != nil {
		t.Fatalf("marshal RSA PKCS#8 private key: %v", err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ECDSA key: %v", err)
	}
	ecPubPEM, err := certs.PublicKeyToPem(&ecKey.PublicKey)
	if err != nil {
		t.Fatalf("encode ECDSA public key: %v", err)
	}

	testCases := []struct {
		name     string
		pemData  []byte
		wantKeys int
		wantErr  bool
	}{
		{
			name:     "When PEM contains an RSA public key, it should return one key",
			pemData:  rsaPubPEM,
			wantKeys: 1,
		},
		{
			name:     "When PEM contains RSA and ECDSA public keys, it should return both keys",
			pemData:  append(append([]byte{}, rsaPubPEM...), ecPubPEM...),
			wantKeys: 2,
		},
		{
			name: "When PEM contains only a certificate, it should return the certificate's public key",
			pemData: pem.EncodeToMemory(&pem.Block{
				Type:  "CERTIFICATE",
				Bytes: testCACertificate(t, rsaKey).Raw,
			}),
			wantKeys: 1,
		},
		{
			name:     "When PEM contains a private key, it should return its public key",
			pemData:  pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)}),
			wantKeys: 1,
		},
		{
			name:     "When PEM contains a PKCS#8 private key, it should return its public key",
			pemData:  pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: rsaPKCS8DER}),
			wantKeys: 1,
		},
		{
			name: "When PEM contains non-key blocks, it should tolerate them and return the keys",
			pemData: append(
				pem.EncodeToMemory(&pem.Block{
					Type:  "EC PARAMETERS",
					Bytes: []byte{0x06, 0x08, 0x2a, 0x86, 0x48, 0xce, 0x3d, 0x03, 0x01, 0x07},
				}),
				rsaPubPEM...,
			),
			wantKeys: 1,
		},
		{
			name:    "When PEM contains no parseable public key, it should return an error",
			pemData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("not-a-certificate")}),
			wantErr: true,
		},
		{
			name:    "When input is not valid PEM, it should return an error",
			pemData: []byte("not a pem"),
			wantErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			keys, err := certs.PemToPublicKeys(tc.pemData)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("PemToPublicKeys() expected error, got %d keys", len(keys))
				}
				return
			}
			if err != nil {
				t.Fatalf("PemToPublicKeys() unexpected error = %v", err)
			}
			if len(keys) != tc.wantKeys {
				t.Errorf("PemToPublicKeys() returned %d keys, want %d", len(keys), tc.wantKeys)
			}
		})
	}
}

func TestPrivateKeyToPem(t *testing.T) {
	t.Parallel()

	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate Ed25519 key: %v", err)
	}

	testCases := []struct {
		name string
		key  crypto.Signer
	}{
		{
			name: "When private key is nil, it should return an error",
			key:  nil,
		},
		{
			name: "When private key is a typed nil RSA pointer, it should return an error",
			key:  (*rsa.PrivateKey)(nil),
		},
		{
			name: "When private key is a typed nil ECDSA pointer, it should return an error",
			key:  (*ecdsa.PrivateKey)(nil),
		},
		{
			name: "When private key is a typed nil ML-DSA pointer, it should return an error",
			key:  (*mldsa.PrivateKey)(nil),
		},
		{
			name: "When RSA private key is incomplete without primes, it should return an error instead of panicking",
			key:  &rsa.PrivateKey{},
		},
		{
			name: "When private key is an unsupported Ed25519 key, it should return an error",
			key:  edKey,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if _, err := certs.PrivateKeyToPem(tc.key); err == nil {
				t.Fatalf("PrivateKeyToPem(%T) expected error, got nil", tc.key)
			}
		})
	}
}

func TestPublicKeyToPem(t *testing.T) {
	t.Parallel()

	edPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate Ed25519 key: %v", err)
	}

	testCases := []struct {
		name string
		key  crypto.PublicKey
	}{
		{
			name: "When public key is nil, it should return an error",
			key:  nil,
		},
		{
			name: "When public key is a typed nil RSA pointer, it should return an error",
			key:  (*rsa.PublicKey)(nil),
		},
		{
			name: "When public key is a typed nil ECDSA pointer, it should return an error",
			key:  (*ecdsa.PublicKey)(nil),
		},
		{
			name: "When public key is a typed nil ML-DSA pointer, it should return an error",
			key:  (*mldsa.PublicKey)(nil),
		},
		{
			name: "When public key is an unsupported Ed25519 key, it should return an error",
			key:  edPub,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if _, err := certs.PublicKeyToPem(tc.key); err == nil {
				t.Fatalf("PublicKeyToPem(%T) expected error, got nil", tc.key)
			}
		})
	}
}

func TestGenerateSelfSignedCertificate(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		keyConfig certs.KeyConfig
		isRSA     bool
	}{
		{
			name:      "When generating self-signed cert with default config, it should produce RSA-2048 cert with SHA-512 modulus SKID",
			keyConfig: certs.KeyConfig{},
			isRSA:     true,
		},
		{
			name:      "When generating self-signed cert with ECDSA P-256, it should produce verifiable P-256 cert with non-empty SKID",
			keyConfig: certs.KeyConfig{Algorithm: certs.KeyAlgorithmECDSA, ECDSACurve: certs.ECDSACurveP256},
		},
		{
			name:      "When generating self-signed cert with ECDSA P-384, it should produce verifiable P-384 cert with non-empty SKID",
			keyConfig: certs.KeyConfig{Algorithm: certs.KeyAlgorithmECDSA, ECDSACurve: certs.ECDSACurveP384},
		},
		{
			name:      "When generating self-signed cert with ECDSA P-521, it should produce verifiable P-521 cert with non-empty SKID",
			keyConfig: certs.KeyConfig{Algorithm: certs.KeyAlgorithmECDSA, ECDSACurve: certs.ECDSACurveP521},
		},
		{
			name:      "When generating self-signed cert with ML-DSA-44, it should produce verifiable ML-DSA-44 cert with non-empty SKID",
			keyConfig: certs.KeyConfig{Algorithm: certs.KeyAlgorithmMLDSA, MLDSAParameterSet: certs.MLDSAParameterSet44},
		},
		{
			name:      "When generating self-signed cert with ML-DSA-65, it should produce verifiable ML-DSA-65 cert with non-empty SKID",
			keyConfig: certs.KeyConfig{Algorithm: certs.KeyAlgorithmMLDSA, MLDSAParameterSet: certs.MLDSAParameterSet65},
		},
		{
			name:      "When generating self-signed cert with ML-DSA-87, it should produce verifiable ML-DSA-87 cert with non-empty SKID",
			keyConfig: certs.KeyConfig{Algorithm: certs.KeyAlgorithmMLDSA, MLDSAParameterSet: certs.MLDSAParameterSet87},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			key, cert, err := certs.GenerateSelfSignedCertificate(&certs.CertCfg{
				Subject:   pkix.Name{CommonName: "test-ca", OrganizationalUnit: []string{"openshift"}},
				KeyUsages: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
				Validity:  time.Hour,
				IsCA:      true,
				KeyConfig: tc.keyConfig,
			})
			if err != nil {
				t.Fatalf("GenerateSelfSignedCertificate() error = %v", err)
			}
			if err := cert.CheckSignatureFrom(cert); err != nil {
				t.Fatalf("self-signed certificate failed signature check: %v", err)
			}
			if len(cert.SubjectKeyId) == 0 {
				t.Fatal("expected non-empty SubjectKeyId")
			}
			if tc.isRSA {
				rsaPub, ok := key.Public().(*rsa.PublicKey)
				if !ok {
					t.Fatalf("expected *rsa.PublicKey, got %T", key.Public())
				}
				wantSKID := sha512.Sum512(rsaPub.N.Bytes())
				if !bytes.Equal(cert.SubjectKeyId, wantSKID[:]) {
					t.Errorf("RSA SubjectKeyId = %x, want sha512(N.Bytes()) = %x", cert.SubjectKeyId, wantSKID)
				}
			}
		})
	}
}

func TestSelfSignedCertificate(t *testing.T) {
	t.Parallel()

	t.Run("When private key is a typed nil pointer, it should return an error", func(t *testing.T) {
		t.Parallel()

		if _, err := certs.SelfSignedCertificate(&certs.CertCfg{
			Subject:   pkix.Name{CommonName: "test-ca", OrganizationalUnit: []string{"openshift"}},
			KeyUsages: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
			Validity:  time.Hour,
			IsCA:      true,
		}, (*rsa.PrivateKey)(nil)); err == nil {
			t.Fatal("SelfSignedCertificate() with typed nil *rsa.PrivateKey expected error, got nil")
		}
	})
}

func assertPEMBlockType(t *testing.T, pemData []byte, wantType string) {
	t.Helper()
	block, _ := pem.Decode(pemData)
	if block == nil || block.Type != wantType {
		t.Fatalf("PEM block = %v, want type %q", block, wantType)
	}
}

func TestReconcileSelfSignedCA(t *testing.T) {
	t.Parallel()

	t.Run("When reconciling an existing valid RSA CA under default config, it should leave the secret unchanged", func(t *testing.T) {
		t.Parallel()

		ca := &corev1.Secret{}
		if err := certs.ReconcileSelfSignedCA(ca, "legacy-ca", "openshift"); err != nil {
			t.Fatalf("initial ReconcileSelfSignedCA() error = %v", err)
		}
		origCert := append([]byte(nil), ca.Data[certs.CASignerCertMapKey]...)
		origKey := append([]byte(nil), ca.Data[certs.CASignerKeyMapKey]...)
		assertPEMBlockType(t, origKey, "RSA PRIVATE KEY")

		if err := certs.ReconcileSelfSignedCA(ca, "legacy-ca", "openshift"); err != nil {
			t.Fatalf("second ReconcileSelfSignedCA() error = %v", err)
		}
		if !bytes.Equal(ca.Data[certs.CASignerCertMapKey], origCert) || !bytes.Equal(ca.Data[certs.CASignerKeyMapKey], origKey) {
			t.Error("ReconcileSelfSignedCA modified existing valid RSA CA secret")
		}
	})

	t.Run("When CA secret has an unusable key but is missing the cert, it should regenerate the CA", func(t *testing.T) {
		t.Parallel()

		ca := &corev1.Secret{
			Data: map[string][]byte{
				certs.CASignerKeyMapKey: []byte("orphaned-key"),
			},
		}
		if err := certs.ReconcileSelfSignedCA(ca, "missing-cert-ca", "openshift"); err != nil {
			t.Fatalf("ReconcileSelfSignedCA() error = %v", err)
		}
		if len(ca.Data[certs.CASignerCertMapKey]) == 0 {
			t.Fatal("expected ReconcileSelfSignedCA to populate missing CA cert")
		}
		assertPEMBlockType(t, ca.Data[certs.CASignerKeyMapKey], "RSA PRIVATE KEY")
	})

	t.Run("When CA secret has a valid key but is missing the cert, it should re-issue the cert from the existing key", func(t *testing.T) {
		t.Parallel()

		assertCARecoveryPreservesChain(t, "recover-ca", nil, nil, false)
	})

	t.Run("When CA secret has a valid key and a corrupt cert, it should re-issue the cert from the existing key", func(t *testing.T) {
		t.Parallel()

		assertCARecoveryPreservesChain(t, "corrupt-cert-ca", nil, nil, true)
	})

	t.Run("When CA secret has a valid key that does not match the configured algorithm, it should preserve the key", func(t *testing.T) {
		t.Parallel()

		ecdsaConfig := func(o *certs.CAOpts) {
			o.KeyConfig = certs.KeyConfig{Algorithm: certs.KeyAlgorithmECDSA, ECDSACurve: certs.ECDSACurveP256}
		}
		assertCARecoveryPreservesChain(t, "config-ca", nil, []func(*certs.CAOpts){ecdsaConfig}, false)
	})

	t.Run("When an ECDSA CA key survives recovery under a zero config, it should re-issue a cert without keyEncipherment", func(t *testing.T) {
		t.Parallel()

		ecdsaConfig := func(o *certs.CAOpts) {
			o.KeyConfig = certs.KeyConfig{Algorithm: certs.KeyAlgorithmECDSA, ECDSACurve: certs.ECDSACurveP256}
		}
		newCert := assertCARecoveryPreservesChain(t, "ec-ca", []func(*certs.CAOpts){ecdsaConfig}, nil, false)
		if newCert.KeyUsage&x509.KeyUsageKeyEncipherment != 0 {
			t.Error("re-issued ECDSA CA cert carries keyEncipherment, which RFC 8813 prohibits for EC keys")
		}
		if newCert.KeyUsage&x509.KeyUsageCertSign == 0 {
			t.Error("re-issued CA cert is missing keyCertSign")
		}
	})

	t.Run("When ReconcileSelfSignedCA receives invalid KeyConfig, it should fail without mutating the secret", func(t *testing.T) {
		t.Parallel()

		ca := &corev1.Secret{}
		err := certs.ReconcileSelfSignedCA(ca, "bad-ca", "openshift", func(o *certs.CAOpts) {
			o.KeyConfig = certs.KeyConfig{Algorithm: certs.KeyAlgorithmECDSA}
		})
		if err == nil {
			t.Fatal("ReconcileSelfSignedCA() with invalid KeyConfig expected error, got nil")
		}
		if len(ca.Data) != 0 {
			t.Errorf("ReconcileSelfSignedCA() mutated secret data on error: %v", ca.Data)
		}
	})
	t.Run("When CA secret has a valid cert and a corrupt key, it should regenerate a valid CA", func(t *testing.T) {
		t.Parallel()

		ca := &corev1.Secret{}
		if err := certs.ReconcileSelfSignedCA(ca, "corrupt-key-ca", "openshift"); err != nil {
			t.Fatalf("initial ReconcileSelfSignedCA() error = %v", err)
		}
		origCert := append([]byte(nil), ca.Data[certs.CASignerCertMapKey]...)
		ca.Data[certs.CASignerKeyMapKey] = []byte("corrupt-key-data")
		assertCARegeneratedAndUsable(t, ca, "corrupt-key-ca", origCert)
	})

	t.Run("When CA secret has both corrupt cert and corrupt key, it should regenerate a valid CA", func(t *testing.T) {
		t.Parallel()

		ca := &corev1.Secret{
			Data: map[string][]byte{
				certs.CASignerCertMapKey: []byte("corrupt-cert-data"),
				certs.CASignerKeyMapKey:  []byte("corrupt-key-data"),
			},
		}
		assertCARegeneratedAndUsable(t, ca, "both-corrupt-ca", []byte("corrupt-cert-data"))
	})

	t.Run("When CA secret has a mismatched cert and key, it should re-issue the cert from the existing key", func(t *testing.T) {
		t.Parallel()

		assertMismatchedCARecoversPreservingKey(t)
	})
}

func assertCARegeneratedAndUsable(t *testing.T, ca *corev1.Secret, cn string, previousCert []byte) {
	t.Helper()

	if err := certs.ReconcileSelfSignedCA(ca, cn, "openshift"); err != nil {
		t.Fatalf("ReconcileSelfSignedCA() error = %v", err)
	}
	if bytes.Equal(ca.Data[certs.CASignerCertMapKey], previousCert) {
		t.Fatal("ReconcileSelfSignedCA() did not regenerate CA certificate")
	}
	if !bytes.Equal(ca.Data[certs.TLSSignerCertMapKey], ca.Data[certs.CASignerCertMapKey]) {
		t.Error("tls.crt does not match ca.crt after regeneration")
	}
	if !bytes.Equal(ca.Data[certs.TLSSignerKeyMapKey], ca.Data[certs.CASignerKeyMapKey]) {
		t.Error("tls.key does not match ca.key after regeneration")
	}
	assertCACanSignAndVerifyLeaf(t, ca)
}

func assertMismatchedCARecoversPreservingKey(t *testing.T) {
	t.Helper()

	ca := &corev1.Secret{}
	if err := certs.ReconcileSelfSignedCA(ca, "mismatched-ca", "openshift"); err != nil {
		t.Fatalf("initial ReconcileSelfSignedCA() error = %v", err)
	}
	origKey := append([]byte(nil), ca.Data[certs.CASignerKeyMapKey]...)
	origCert, err := certs.PemToCertificate(ca.Data[certs.CASignerCertMapKey])
	if err != nil {
		t.Fatalf("PemToCertificate() error = %v", err)
	}
	origKeySigner, err := certs.PemToPrivateKey(origKey)
	if err != nil {
		t.Fatalf("PemToPrivateKey() error = %v", err)
	}
	_, existingLeaf, err := certs.GenerateSignedCertificate(origKeySigner, origCert, &certs.CertCfg{
		Subject:      pkix.Name{CommonName: "existing-leaf", OrganizationalUnit: []string{"test"}},
		KeyUsages:    x509.KeyUsageDigitalSignature,
		ExtKeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		Validity:     certs.ValidityOneDay,
		DNSNames:     []string{"existing-leaf.example.com"},
	})
	if err != nil {
		t.Fatalf("GenerateSignedCertificate() error = %v", err)
	}

	otherCA := &corev1.Secret{}
	if err := certs.ReconcileSelfSignedCA(otherCA, "other-ca", "openshift"); err != nil {
		t.Fatalf("other ReconcileSelfSignedCA() error = %v", err)
	}
	otherCertPEM := append([]byte(nil), otherCA.Data[certs.CASignerCertMapKey]...)
	ca.Data[certs.CASignerCertMapKey] = otherCertPEM

	if err := certs.ReconcileSelfSignedCA(ca, "mismatched-ca", "openshift"); err != nil {
		t.Fatalf("recovery ReconcileSelfSignedCA() error = %v", err)
	}
	if bytes.Equal(ca.Data[certs.CASignerCertMapKey], otherCertPEM) {
		t.Fatal("ReconcileSelfSignedCA() left mismatched CA certificate unchanged")
	}
	if !bytes.Equal(ca.Data[certs.CASignerKeyMapKey], origKey) {
		t.Error("ReconcileSelfSignedCA() rotated the CA key during mismatch recovery")
	}

	recoveredCert, err := certs.PemToCertificate(ca.Data[certs.CASignerCertMapKey])
	if err != nil {
		t.Fatalf("PemToCertificate(recovered CA) error = %v", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(recoveredCert)
	if _, err := existingLeaf.Verify(x509.VerifyOptions{
		Roots:     roots,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		t.Errorf("existing leaf does not verify against recovered CA: %v", err)
	}
	assertCACanSignAndVerifyLeaf(t, ca)
}

func assertCACanSignAndVerifyLeaf(t *testing.T, ca *corev1.Secret) {
	t.Helper()

	leaf := &corev1.Secret{}
	if err := certs.ReconcileSignedCert(
		leaf,
		ca,
		"test-leaf",
		[]string{"openshift"},
		[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		corev1.TLSCertKey,
		corev1.TLSPrivateKeyKey,
		certs.CASignerCertMapKey,
		[]string{"test-leaf.svc.local"},
		nil,
	); err != nil {
		t.Fatalf("ReconcileSignedCert() with recovered CA error = %v", err)
	}
	caCert, err := certs.PemToCertificate(ca.Data[certs.CASignerCertMapKey])
	if err != nil {
		t.Fatalf("PemToCertificate(CA) error = %v", err)
	}
	leafCert, err := certs.PemToCertificate(leaf.Data[corev1.TLSCertKey])
	if err != nil {
		t.Fatalf("PemToCertificate(leaf) error = %v", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(caCert)
	if _, err := leafCert.Verify(x509.VerifyOptions{
		Roots:     roots,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		t.Errorf("newly signed leaf does not verify against recovered CA: %v", err)
	}
}

// assertCARecoveryPreservesChain reconciles a CA secret with initialOpts,
// signs a leaf with it, simulates loss of the CA certificate (deleted, or
// replaced with garbage when corruptCert is true), reconciles again with
// recoveryOpts, and asserts that the CA key was preserved and the leaf still
// verifies against the recovered CA certificate. It returns the recovered
// certificate for additional assertions.
func assertCARecoveryPreservesChain(
	t *testing.T,
	cn string,
	initialOpts, recoveryOpts []func(*certs.CAOpts),
	corruptCert bool,
) *x509.Certificate {
	t.Helper()

	ca := &corev1.Secret{}
	if err := certs.ReconcileSelfSignedCA(ca, cn, "openshift", initialOpts...); err != nil {
		t.Fatalf("initial ReconcileSelfSignedCA() error = %v", err)
	}
	origKey := append([]byte(nil), ca.Data[certs.CASignerKeyMapKey]...)
	origCert, err := certs.PemToCertificate(ca.Data[certs.CASignerCertMapKey])
	if err != nil {
		t.Fatalf("PemToCertificate() error = %v", err)
	}
	origKeySigner, err := certs.PemToPrivateKey(origKey)
	if err != nil {
		t.Fatalf("PemToPrivateKey() error = %v", err)
	}
	_, leafCert, err := certs.GenerateSignedCertificate(origKeySigner, origCert, &certs.CertCfg{
		Subject:      pkix.Name{CommonName: "leaf", OrganizationalUnit: []string{"test"}},
		KeyUsages:    x509.KeyUsageDigitalSignature,
		ExtKeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		Validity:     certs.ValidityOneDay,
		DNSNames:     []string{"leaf.example.com"},
	})
	if err != nil {
		t.Fatalf("GenerateSignedCertificate() error = %v", err)
	}

	if corruptCert {
		ca.Data[certs.CASignerCertMapKey] = []byte("corrupt-cert-data")
	} else {
		delete(ca.Data, certs.CASignerCertMapKey)
	}
	if err := certs.ReconcileSelfSignedCA(ca, cn, "openshift", recoveryOpts...); err != nil {
		t.Fatalf("recovery ReconcileSelfSignedCA() error = %v", err)
	}
	if !bytes.Equal(ca.Data[certs.CASignerKeyMapKey], origKey) {
		t.Error("ReconcileSelfSignedCA rotated the CA key during recovery")
	}
	newCert, err := certs.PemToCertificate(ca.Data[certs.CASignerCertMapKey])
	if err != nil {
		t.Fatalf("PemToCertificate(new CA) error = %v", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(newCert)
	if _, err := leafCert.Verify(x509.VerifyOptions{
		Roots:     roots,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		t.Errorf("leaf signed by the original CA does not verify against the recovered CA: %v", err)
	}
	return newCert
}

func assertMixedAlgorithmReconciliation(
	t *testing.T,
	caConfig, leafConfig certs.KeyConfig,
	wantCAKeyPEM, wantLeafKeyPEM string,
	wantCAKeyUsage, wantLeafUsage x509.KeyUsage,
) {
	t.Helper()

	ca := &corev1.Secret{}
	if err := certs.ReconcileSelfSignedCA(ca, "mixed-ca", "openshift", func(o *certs.CAOpts) {
		o.KeyConfig = caConfig
	}); err != nil {
		t.Fatalf("ReconcileSelfSignedCA() error = %v", err)
	}

	assertPEMBlockType(t, ca.Data[certs.CASignerKeyMapKey], wantCAKeyPEM)
	caCert, err := certs.PemToCertificate(ca.Data[certs.CASignerCertMapKey])
	if err != nil {
		t.Fatalf("PemToCertificate(CA) error = %v", err)
	}
	if caCert.KeyUsage != wantCAKeyUsage {
		t.Errorf("CA KeyUsage = %v, want %v", caCert.KeyUsage, wantCAKeyUsage)
	}

	leaf := &corev1.Secret{}
	reconcileLeaf := func() error {
		return certs.ReconcileSignedCert(
			leaf,
			ca,
			"mixed-leaf",
			[]string{"openshift"},
			[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			corev1.TLSCertKey,
			corev1.TLSPrivateKeyKey,
			certs.CASignerCertMapKey,
			[]string{"mixed-leaf.svc.local"},
			[]string{"127.0.0.1"},
			func(o *certs.CAOpts) {
				o.KeyConfig = leafConfig
			},
		)
	}
	if err := reconcileLeaf(); err != nil {
		t.Fatalf("ReconcileSignedCert() error = %v", err)
	}

	assertPEMBlockType(t, leaf.Data[corev1.TLSPrivateKeyKey], wantLeafKeyPEM)
	leafCert, err := certs.PemToCertificate(leaf.Data[corev1.TLSCertKey])
	if err != nil {
		t.Fatalf("PemToCertificate(leaf) error = %v", err)
	}
	if leafCert.KeyUsage != wantLeafUsage {
		t.Errorf("leaf KeyUsage = %v, want %v", leafCert.KeyUsage, wantLeafUsage)
	}

	roots := x509.NewCertPool()
	roots.AddCert(caCert)
	if _, err := leafCert.Verify(x509.VerifyOptions{
		Roots:     roots,
		DNSName:   "mixed-leaf.svc.local",
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		t.Fatalf("leaf certificate verification failed: %v", err)
	}

	origLeafCert := append([]byte(nil), leaf.Data[corev1.TLSCertKey]...)
	origLeafKey := append([]byte(nil), leaf.Data[corev1.TLSPrivateKeyKey]...)
	if err := reconcileLeaf(); err != nil {
		t.Fatalf("second ReconcileSignedCert() error = %v", err)
	}
	if !bytes.Equal(leaf.Data[corev1.TLSCertKey], origLeafCert) || !bytes.Equal(leaf.Data[corev1.TLSPrivateKeyKey], origLeafKey) {
		t.Error("second ReconcileSignedCert() unexpectedly rotated valid certificate")
	}
}
