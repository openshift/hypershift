package certs

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/md5"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"io"
	"math"
	"math/big"
	"net"
	"os"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/pkg/errors"
)

const (
	keySize = 2048

	ValidityOneDay   = 24 * time.Hour
	ValidityOneYear  = 365 * ValidityOneDay
	ValidityTenYears = 10 * ValidityOneYear

	CAHashAnnotation = "hypershiftlite.openshift.io/ca-hash"
	// CASignerCertMapKey is the key value in a CA cert utilized by the control plane operator.
	CASignerCertMapKey = "ca.crt"
	// OCPCASignerCertMapKey is the key value in a CA cert created by OCP library-go mechanisms.
	OCPCASignerCertMapKey = "ca-bundle.crt"
	// CASignerKeyMapKey is the key for the private key field in a CA cert utilized by the control plane operator.
	CASignerKeyMapKey = "ca.key"
	// TLSSignerCertMapKey is the key value the default k8s cert-manager looks for in a TLS certificate in a TLS secret.
	//TLSSignerCertMapKey is programmatically enforced to have the same data as CASignerCertMapKey.
	TLSSignerCertMapKey = "tls.crt"
	// TLSSignerKeyMapKey is the key the default k8s cert-manager looks for in a private key field in a TLS secret.
	// TLSSignerKeyMapKey is programmatically enforced to have the same data as CASignerKeyMapKey.
	TLSSignerKeyMapKey = "tls.key"
	// UserCABundleMapKeyis the key value in a user-provided CA configMap.
	UserCABundleMapKey = "ca-bundle.crt"
	// Custom certificate validity. The format of the annotation is a go duration string with a numeric component and unit.
	// Valid time units are "ns", "us" (or "µs"), "ms", "s", "m", "h"
	CertificateValidityAnnotation = "hypershift.openshift.io/certificate-validity"
	CertificateValidityEnvVar     = "CERTIFICATE_VALIDITY"
	// Custom certificate renewal percentage. The format of the annotation is a float64 value between 0 and 1.
	// The certificate will renew when less than CertificateRenewalEnvVar of its validity period remains.
	// For example, if you set the validity period to 100 days and the renewal percentage to 0.30,
	// the certificate will renew when there are fewer than 30 days remaining (100 days * 0.30 = 30 days) before it expires.
	CertificateRenewalAnnotation = "hypershift.openshift.io/certificate-renewal"
	CertificateRenewalEnvVar     = "CERTIFICATE_RENEWAL_PERCENTAGE"
)

// KeyAlgorithm identifies the cryptographic algorithm used for certificate keys.
type KeyAlgorithm string

const (
	KeyAlgorithmRSA   KeyAlgorithm = "RSA"
	KeyAlgorithmECDSA KeyAlgorithm = "ECDSA"
	KeyAlgorithmMLDSA KeyAlgorithm = "ML-DSA"
)

// ECDSACurve identifies a NIST elliptic curve for ECDSA key generation.
type ECDSACurve string

const (
	ECDSACurveP256 ECDSACurve = "P256"
	ECDSACurveP384 ECDSACurve = "P384"
	ECDSACurveP521 ECDSACurve = "P521"
)

// MLDSAParameterSet identifies a FIPS 204 ML-DSA parameter set.
type MLDSAParameterSet string

const (
	MLDSAParameterSet44 MLDSAParameterSet = "ML-DSA-44"
	MLDSAParameterSet65 MLDSAParameterSet = "ML-DSA-65"
	MLDSAParameterSet87 MLDSAParameterSet = "ML-DSA-87"
)

// KeyConfig specifies cryptographic parameters for certificate key generation and validation.
// A zero KeyConfig defaults to RSA-2048 for generation and does not enforce a specific
// key algorithm or parameter set during validation.
type KeyConfig struct {
	Algorithm         KeyAlgorithm
	RSABits           int
	ECDSACurve        ECDSACurve
	MLDSAParameterSet MLDSAParameterSet
}

// IsZero reports whether kc is the zero value.
func (kc KeyConfig) IsZero() bool {
	return kc == KeyConfig{}
}

func (kc KeyConfig) validate() error {
	if kc.IsZero() {
		return nil
	}
	if kc.Algorithm == "" {
		return errors.New("key algorithm must be specified when key parameters are set")
	}
	switch kc.Algorithm {
	case KeyAlgorithmRSA:
		if kc.ECDSACurve != "" || kc.MLDSAParameterSet != "" {
			return errors.New("ECDSA curve and ML-DSA parameter set cannot be set for RSA keys")
		}
		if kc.RSABits != 0 && kc.RSABits < keySize {
			return fmt.Errorf("unsupported RSA key size %d: must be at least %d bits", kc.RSABits, keySize)
		}
		return nil
	case KeyAlgorithmECDSA:
		if kc.RSABits != 0 || kc.MLDSAParameterSet != "" {
			return errors.New("RSA bits and ML-DSA parameter set cannot be set for ECDSA keys")
		}
		if _, err := ecdsaCurve(kc.ECDSACurve); err != nil {
			return err
		}
		return nil
	case KeyAlgorithmMLDSA:
		if kc.RSABits != 0 || kc.ECDSACurve != "" {
			return errors.New("RSA bits and ECDSA curve cannot be set for ML-DSA keys")
		}
		if _, err := mldsaParameters(kc.MLDSAParameterSet); err != nil {
			return err
		}
		return nil
	default:
		return fmt.Errorf("unsupported key algorithm %q", kc.Algorithm)
	}
}

func ecdsaCurve(curve ECDSACurve) (elliptic.Curve, error) {
	switch curve {
	case ECDSACurveP256:
		return elliptic.P256(), nil
	case ECDSACurveP384:
		return elliptic.P384(), nil
	case ECDSACurveP521:
		return elliptic.P521(), nil
	default:
		return nil, fmt.Errorf("unsupported ECDSA curve %q", curve)
	}
}

func mldsaParameters(paramSet MLDSAParameterSet) (mldsa.Parameters, error) {
	switch paramSet {
	case MLDSAParameterSet44:
		return mldsa.MLDSA44(), nil
	case MLDSAParameterSet65:
		return mldsa.MLDSA65(), nil
	case MLDSAParameterSet87:
		return mldsa.MLDSA87(), nil
	default:
		return mldsa.Parameters{}, fmt.Errorf("unsupported ML-DSA parameter set %q", paramSet)
	}
}

// CertCfg contains all needed fields to configure a new certificate
type CertCfg struct {
	DNSNames     []string
	ExtKeyUsages []x509.ExtKeyUsage
	IPAddresses  []net.IP
	KeyUsages    x509.KeyUsage
	Subject      pkix.Name
	Validity     time.Duration
	IsCA         bool
	KeyConfig    KeyConfig
}

// GenerateSelfSignedCertificate generates a key/cert pair defined by CertCfg.
func GenerateSelfSignedCertificate(cfg *CertCfg) (crypto.Signer, *x509.Certificate, error) {
	if cfg == nil {
		return nil, nil, errors.New("certificate configuration is nil")
	}
	key, err := GeneratePrivateKey(cfg.KeyConfig)
	if err != nil {
		return nil, nil, errors.Wrap(err, "failed to generate private key")
	}

	crt, err := SelfSignedCertificate(cfg, key)
	if err != nil {
		return nil, nil, errors.Wrap(err, "failed to create self-signed certificate")
	}
	return key, crt, nil
}

// GenerateSignedCertificate generates a key and cert defined by CertCfg and signed by CA.
func GenerateSignedCertificate(caKey crypto.Signer, caCert *x509.Certificate,
	cfg *CertCfg) (crypto.Signer, *x509.Certificate, error) {
	if cfg == nil {
		return nil, nil, errors.New("certificate configuration is nil")
	}
	if caKey == nil {
		return nil, nil, errors.New("CA private key is nil")
	}
	if caCert == nil {
		return nil, nil, errors.New("CA certificate is nil")
	}

	// create a private key
	key, err := GeneratePrivateKey(cfg.KeyConfig)
	if err != nil {
		return nil, nil, errors.Wrap(err, "failed to generate private key")
	}

	// create a CSR
	csrTmpl := x509.CertificateRequest{Subject: cfg.Subject, DNSNames: cfg.DNSNames, IPAddresses: cfg.IPAddresses}
	csrBytes, err := x509.CreateCertificateRequest(Reader(), &csrTmpl, key)
	if err != nil {
		return nil, nil, errors.Wrap(err, "failed to create certificate request")
	}
	csr, err := x509.ParseCertificateRequest(csrBytes)
	if err != nil {
		return nil, nil, errors.Wrap(err, "error parsing x509 certificate request")
	}

	// create a cert
	cert, err := signedCertificate(cfg, csr, key, caCert, caKey)
	if err != nil {
		return nil, nil, errors.Wrap(err, "failed to create a signed certificate")
	}
	return key, cert, nil
}

// PrivateKey generates an RSA Private key and returns the value
func PrivateKey() (*rsa.PrivateKey, error) {
	rsaKey, err := rsa.GenerateKey(Reader(), keySize)
	if err != nil {
		return nil, errors.Wrap(err, "error generating RSA private key")
	}

	return rsaKey, nil
}

// GeneratePrivateKey generates a private key according to cfg.
// A zero KeyConfig defaults to RSA-2048.
func GeneratePrivateKey(cfg KeyConfig) (crypto.Signer, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if cfg.IsZero() {
		return PrivateKey()
	}
	switch cfg.Algorithm {
	case KeyAlgorithmRSA:
		bits := cfg.RSABits
		if bits == 0 {
			bits = keySize
		}
		rsaKey, err := rsa.GenerateKey(Reader(), bits)
		if err != nil {
			return nil, errors.Wrap(err, "error generating RSA private key")
		}
		return rsaKey, nil
	case KeyAlgorithmECDSA:
		curve, err := ecdsaCurve(cfg.ECDSACurve)
		if err != nil {
			return nil, err
		}
		ecdsaKey, err := ecdsa.GenerateKey(curve, Reader())
		if err != nil {
			return nil, errors.Wrap(err, "error generating ECDSA private key")
		}
		return ecdsaKey, nil
	case KeyAlgorithmMLDSA:
		params, err := mldsaParameters(cfg.MLDSAParameterSet)
		if err != nil {
			return nil, err
		}
		r := Reader()
		if r == rand.Reader {
			mldsaKey, err := mldsa.GenerateKey(params)
			if err != nil {
				return nil, errors.Wrap(err, "error generating ML-DSA private key")
			}
			return mldsaKey, nil
		}
		seed := make([]byte, mldsa.PrivateKeySize)
		if _, err := io.ReadFull(r, seed); err != nil {
			return nil, errors.Wrap(err, "error reading ML-DSA private key seed")
		}
		mldsaKey, err := mldsa.NewPrivateKey(params, seed)
		if err != nil {
			return nil, errors.Wrap(err, "error generating ML-DSA private key")
		}
		return mldsaKey, nil
	default:
		return nil, fmt.Errorf("unsupported key algorithm %q", cfg.Algorithm)
	}
}

// SelfSignedCertificate creates a self-signed certificate
func SelfSignedCertificate(cfg *CertCfg, key crypto.Signer) (*x509.Certificate, error) {
	if cfg == nil {
		return nil, errors.New("certificate configuration is nil")
	}
	if key == nil {
		return nil, errors.New("private key is nil")
	}
	serial, err := rand.Int(Reader(), new(big.Int).SetInt64(math.MaxInt64))
	if err != nil {
		return nil, err
	}

	now := time.Now()
	cert := x509.Certificate{
		BasicConstraintsValid: true,
		IsCA:                  cfg.IsCA,
		KeyUsage:              cfg.KeyUsages,
		NotAfter:              now.Add(cfg.Validity),
		NotBefore:             now,
		SerialNumber:          serial,
		Subject:               cfg.Subject,
		DNSNames:              cfg.DNSNames,
		ExtKeyUsage:           cfg.ExtKeyUsages,
	}
	// verifies that the CN and/or OU for the cert is set
	if len(cfg.Subject.CommonName) == 0 || len(cfg.Subject.OrganizationalUnit) == 0 {
		return nil, errors.Errorf("certificate subject is not set, or invalid")
	}

	cert.SubjectKeyId, err = subjectKeyID(key.Public())
	if err != nil {
		return nil, errors.Wrap(err, "failed to set subject key identifier")
	}

	certBytes, err := x509.CreateCertificate(Reader(), &cert, &cert, key.Public(), key)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create certificate")
	}
	return x509.ParseCertificate(certBytes)
}

// signedCertificate creates a new X.509 certificate based on a template.
func signedCertificate(
	cfg *CertCfg,
	csr *x509.CertificateRequest,
	key crypto.Signer,
	caCert *x509.Certificate,
	caKey crypto.Signer,
) (*x509.Certificate, error) {
	serial, err := rand.Int(Reader(), new(big.Int).SetInt64(math.MaxInt64))
	if err != nil {
		return nil, err
	}

	now := time.Now()
	certTmpl := x509.Certificate{
		DNSNames:              csr.DNSNames,
		ExtKeyUsage:           cfg.ExtKeyUsages,
		IPAddresses:           csr.IPAddresses,
		KeyUsage:              cfg.KeyUsages,
		NotAfter:              now.Add(cfg.Validity),
		NotBefore:             now,
		SerialNumber:          serial,
		Subject:               csr.Subject,
		IsCA:                  cfg.IsCA,
		Version:               3,
		BasicConstraintsValid: true,
	}

	certTmpl.SubjectKeyId, err = subjectKeyID(key.Public())
	if err != nil {
		return nil, errors.Wrap(err, "failed to set subject key identifier")
	}

	certBytes, err := x509.CreateCertificate(Reader(), &certTmpl, caCert, key.Public(), caKey)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create x509 certificate")
	}
	return x509.ParseCertificate(certBytes)
}

func subjectKeyID(pub crypto.PublicKey) ([]byte, error) {
	switch k := pub.(type) {
	case *rsa.PublicKey:
		if k == nil {
			return nil, errors.New("RSA public key is nil")
		}
		if k.N == nil {
			return nil, errors.New("RSA public key modulus is nil")
		}
		return rsaPubKeySHA512Hash(k)
	case *ecdsa.PublicKey:
		if k == nil {
			return nil, errors.New("ECDSA public key is nil")
		}
		rawBytes, err := k.Bytes()
		if err != nil {
			return nil, errors.Wrap(err, "failed to encode ECDSA public key")
		}
		h := sha256.Sum256(rawBytes)
		return h[:20], nil
	case *mldsa.PublicKey:
		if k == nil {
			return nil, errors.New("ML-DSA public key is nil")
		}
		h := sha256.Sum256(k.Bytes())
		return h[:20], nil
	default:
		return nil, fmt.Errorf("unsupported public key type %T", pub)
	}
}

func rsaPubKeySHA512Hash(pub *rsa.PublicKey) ([]byte, error) {
	hash := sha512.New()
	if _, err := hash.Write(pub.N.Bytes()); err != nil {
		return nil, err
	}
	return hash.Sum(nil), nil
}

// PrivateKeyToPem encodes a supported crypto.Signer to PEM.
// RSA keys preserve PKCS#1 ("RSA PRIVATE KEY") encoding; ECDSA and ML-DSA keys
// use PKCS#8 ("PRIVATE KEY") encoding (seed-only for ML-DSA).
func PrivateKeyToPem(key crypto.Signer) ([]byte, error) {
	switch k := key.(type) {
	case *rsa.PrivateKey:
		if k == nil {
			return nil, errors.New("RSA private key is nil")
		}
		return pem.EncodeToMemory(&pem.Block{
			Type:  "RSA PRIVATE KEY",
			Bytes: x509.MarshalPKCS1PrivateKey(k),
		}), nil
	case *ecdsa.PrivateKey:
		if k == nil {
			return nil, errors.New("ECDSA private key is nil")
		}
		keyInBytes, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			return nil, errors.Wrap(err, "failed to marshal ECDSA private key")
		}
		return pem.EncodeToMemory(&pem.Block{
			Type:  "PRIVATE KEY",
			Bytes: keyInBytes,
		}), nil
	case *mldsa.PrivateKey:
		if k == nil {
			return nil, errors.New("ML-DSA private key is nil")
		}
		keyInBytes, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			return nil, errors.Wrap(err, "failed to marshal ML-DSA private key")
		}
		return pem.EncodeToMemory(&pem.Block{
			Type:  "PRIVATE KEY",
			Bytes: keyInBytes,
		}), nil
	default:
		return nil, fmt.Errorf("unsupported private key type %T", key)
	}
}

// CertToPem converts an x509.Certificate object to a pem string
func CertToPem(cert *x509.Certificate) []byte {
	certInPem := pem.EncodeToMemory(
		&pem.Block{
			Type:  "CERTIFICATE",
			Bytes: cert.Raw,
		},
	)
	return certInPem
}

// PublicKeyToPem encodes a supported crypto.PublicKey to PEM.
// RSA keys preserve "RSA PUBLIC KEY" PEM headers; ECDSA and ML-DSA keys use "PUBLIC KEY".
func PublicKeyToPem(key crypto.PublicKey) ([]byte, error) {
	var pemType string
	switch k := key.(type) {
	case *rsa.PublicKey:
		if k == nil {
			return nil, errors.New("RSA public key is nil")
		}
		pemType = "RSA PUBLIC KEY"
	case *ecdsa.PublicKey:
		if k == nil {
			return nil, errors.New("ECDSA public key is nil")
		}
		pemType = "PUBLIC KEY"
	case *mldsa.PublicKey:
		if k == nil {
			return nil, errors.New("ML-DSA public key is nil")
		}
		pemType = "PUBLIC KEY"
	default:
		return nil, fmt.Errorf("unsupported public key type %T", key)
	}
	keyInBytes, err := x509.MarshalPKIXPublicKey(key)
	if err != nil {
		return nil, errors.Wrap(err, "failed to MarshalPKIXPublicKey")
	}
	return pem.EncodeToMemory(&pem.Block{
		Type:  pemType,
		Bytes: keyInBytes,
	}), nil
}

// PemToPrivateKey parses a PEM-encoded RSA, ECDSA, or ML-DSA private key.
// Supports PKCS#8 ("PRIVATE KEY", including Go 1.27 seed-only ML-DSA),
// legacy PKCS#1 RSA ("RSA PRIVATE KEY"), and legacy SEC1 EC ("EC PRIVATE KEY").
func PemToPrivateKey(data []byte) (crypto.Signer, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.Errorf("could not find a PEM block in the private key")
	}
	switch block.Type {
	case "RSA PRIVATE KEY":
		return x509.ParsePKCS1PrivateKey(block.Bytes)
	case "EC PRIVATE KEY":
		return x509.ParseECPrivateKey(block.Bytes)
	case "PRIVATE KEY":
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("failed to parse PKCS#8 private key: %w", err)
		}
		switch k := parsed.(type) {
		case *rsa.PrivateKey:
			return k, nil
		case *ecdsa.PrivateKey:
			return k, nil
		case *mldsa.PrivateKey:
			return k, nil
		default:
			return nil, fmt.Errorf("unsupported private key type %T", parsed)
		}
	default:
		return nil, fmt.Errorf("unsupported private key PEM type %q", block.Type)
	}
}

// PemToCertificate converts a data block to x509.Certificate.
func PemToCertificate(data []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.Errorf("could not find a PEM block in the certificate")
	}
	return x509.ParseCertificate(block.Bytes)
}

func Base64(data []byte) string {
	return base64.StdEncoding.EncodeToString(data)
}

func parsePemKeypair(key, certificate []byte) (crypto.Signer, *x509.Certificate, error) {
	signer, err := PemToPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	cert, err := PemToCertificate(certificate)
	if err != nil {
		return nil, nil, err
	}
	if !publicKeysEqual(signer.Public(), cert.PublicKey) {
		return nil, nil, errors.New("private key does not match certificate")
	}

	return signer, cert, nil
}

func publicKeysEqual(a, b crypto.PublicKey) bool {
	if a == nil || b == nil {
		return false
	}
	eq, ok := a.(interface{ Equal(crypto.PublicKey) bool })
	if !ok {
		return false
	}
	return eq.Equal(b)
}

func validatePublicKeyConfig(pub crypto.PublicKey, cfg KeyConfig) error {
	if err := cfg.validate(); err != nil {
		return err
	}
	if cfg.IsZero() {
		return nil
	}
	switch cfg.Algorithm {
	case KeyAlgorithmRSA:
		rsaPub, ok := pub.(*rsa.PublicKey)
		if !ok {
			return fmt.Errorf("actual public key type %T does not match expected algorithm %s", pub, cfg.Algorithm)
		}
		if rsaPub == nil || rsaPub.N == nil {
			return errors.New("RSA public key modulus is nil")
		}
		if cfg.RSABits != 0 && rsaPub.N.BitLen() != cfg.RSABits {
			return fmt.Errorf("actual RSA key size %d differs from expected %d", rsaPub.N.BitLen(), cfg.RSABits)
		}
		return nil
	case KeyAlgorithmECDSA:
		ecdsaPub, ok := pub.(*ecdsa.PublicKey)
		if !ok {
			return fmt.Errorf("actual public key type %T does not match expected algorithm %s", pub, cfg.Algorithm)
		}
		wantCurve, err := ecdsaCurve(cfg.ECDSACurve)
		if err != nil {
			return err
		}
		if ecdsaPub.Curve != wantCurve {
			return fmt.Errorf("actual ECDSA curve %v differs from expected %s", ecdsaPub.Curve, cfg.ECDSACurve)
		}
		return nil
	case KeyAlgorithmMLDSA:
		mldsaPub, ok := pub.(*mldsa.PublicKey)
		if !ok {
			return fmt.Errorf("actual public key type %T does not match expected algorithm %s", pub, cfg.Algorithm)
		}
		wantParams, err := mldsaParameters(cfg.MLDSAParameterSet)
		if err != nil {
			return err
		}
		if mldsaPub.Parameters() != wantParams {
			return fmt.Errorf("actual ML-DSA parameter set %s differs from expected %s", mldsaPub.Parameters(), cfg.MLDSAParameterSet)
		}
		return nil
	default:
		return fmt.Errorf("unsupported key algorithm %q", cfg.Algorithm)
	}
}

func ValidateKeyPair(pemKey, pemCertificate []byte, cfg *CertCfg, minimumRemainingValidity time.Duration) error {
	if cfg == nil {
		return errors.New("certificate configuration is nil")
	}
	_, cert, err := parsePemKeypair(pemKey, pemCertificate)
	if err != nil {
		return fmt.Errorf("failed to parse keypair: %w", err)
	}

	var errs []error
	if err := validatePublicKeyConfig(cert.PublicKey, cfg.KeyConfig); err != nil {
		errs = append(errs, err)
	}
	stringLessFN := func(a, b string) bool { return a < b }

	dnsNamesDiff := cmp.Diff(cert.DNSNames, cfg.DNSNames, cmpopts.SortSlices(stringLessFN))
	if dnsNamesDiff != "" {
		errs = append(errs, fmt.Errorf("actual dns names differ from expected: %s", dnsNamesDiff))
	}

	tolerance := float64(time.Second * 1)
	certValidity := cert.NotAfter.Sub(cert.NotBefore)
	expectedValidity := cfg.Validity
	if diff := (certValidity - expectedValidity).Abs().Seconds(); diff >= float64(tolerance) {
		errs = append(errs, fmt.Errorf("actual validity differs from expected with %v seconds", diff))
	}

	extUsageDiff := cmp.Diff(cert.ExtKeyUsage, cfg.ExtKeyUsages, cmpopts.SortSlices(func(a, b x509.ExtKeyUsage) bool { return a < b }))
	if extUsageDiff != "" {
		errs = append(errs, fmt.Errorf("actual extended key usages differ from expected: %s", extUsageDiff))
	}

	ipAddressDiff := cmp.Diff(
		normalizedIPAddresses(cert.IPAddresses),
		normalizedIPAddresses(cfg.IPAddresses),
		cmpopts.SortSlices(func(a, b []byte) bool { return bytes.Compare(a, b) == -1 }),
	)
	if ipAddressDiff != "" {
		errs = append(errs, fmt.Errorf("actual ip addresses differ from expected: %s", ipAddressDiff))
	}

	if cert.KeyUsage != cfg.KeyUsages {
		errs = append(errs, fmt.Errorf("actual key usage %d differs from expected %d", cert.KeyUsage, cfg.KeyUsages))
	}

	// subjectDiff ignores the "Names" field, as it contains the parsed attributes but is ignored during marshaling.
	subjectDiff := cmp.Diff(cert.Subject, cfg.Subject, cmpopts.SortSlices(stringLessFN), cmpopts.IgnoreFields(pkix.Name{}, "Names"))
	if subjectDiff != "" {
		errs = append(errs, fmt.Errorf("actual subject differs from expected: %s", subjectDiff))
	}

	if remainingvalidity := time.Until(cert.NotAfter); remainingvalidity < minimumRemainingValidity {
		errs = append(errs, fmt.Errorf("remaining validity %s is smaller than the minimum remaining validity %s", remainingvalidity, minimumRemainingValidity))
	}

	if cert.IsCA != cfg.IsCA {
		errs = append(errs, fmt.Errorf("actual isCA %t does not match expected %t", cert.IsCA, cfg.IsCA))
	}

	return utilerrors.NewAggregate(errs)
}

// normalizedIPAddresses expands IPs to 16-byte form for comparison so 4-byte
// X.509 IPv4 SANs match net.ParseIP's IPv4-mapped form. Entries where To16
// returns nil are kept as-is to avoid silently dropping them from the diff.
func normalizedIPAddresses(ips []net.IP) []net.IP {
	normalizedIPs := make([]net.IP, 0, len(ips))
	for _, ip := range ips {
		if ip16 := ip.To16(); ip16 != nil {
			normalizedIPs = append(normalizedIPs, ip16)
		} else {
			normalizedIPs = append(normalizedIPs, ip)
		}
	}
	return normalizedIPs
}

// ReconcileSignedCert reconciles a certificate secret using the provided config. It will
// rotate the cert if there are less than 30 days of validity left.
func ReconcileSignedCert(
	secret *corev1.Secret,
	ca *corev1.Secret,
	cn string,
	org []string,
	extUsages []x509.ExtKeyUsage,
	crtKey string,
	keyKey string,
	caKey string,
	dnsNames []string,
	ips []string,
	o ...func(*CAOpts),
) error {
	opts := (&CAOpts{}).withDefaults().withOpts(o...)

	if err := opts.KeyConfig.validate(); err != nil {
		return fmt.Errorf("invalid key configuration for cert(cn=%s,o=%v): %w", cn, org, err)
	}
	if !validCA(ca, opts) {
		return fmt.Errorf("invalid CA signer secret %s for cert(cn=%s,o=%v)", ca.Name, cn, org)
	}
	var ipAddresses []net.IP
	for _, ip := range ips {
		address := net.ParseIP(ip)
		if address == nil {
			return fmt.Errorf("invalid IP address %s for cert(cn=%s,o=%v)", ip, cn, org)
		}
		ipAddresses = append(ipAddresses, address)
	}

	if !HasCAHash(secret, ca, opts) {
		annotateWithCA(secret, ca, opts)
	}
	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	if caKey != "" {
		secret.Data[caKey] = append([]byte(nil), ca.Data[opts.CASignerCertMapKey]...)
	}

	certValidity := ValidityOneYear

	if value := os.Getenv(CertificateValidityEnvVar); value != "" {
		customCertValidityEnvVar, err := time.ParseDuration(value)
		if err != nil {
			return fmt.Errorf("failed to parse custom certificate validity from env var %s: %w", CertificateValidityEnvVar, err)
		}
		certValidity = customCertValidityEnvVar
	}

	cfg := &CertCfg{
		Subject:      pkix.Name{CommonName: cn, Organization: org},
		KeyUsages:    keyUsagesForKeyConfig(opts.KeyConfig, false),
		ExtKeyUsages: extUsages,
		Validity:     certValidity,
		DNSNames:     dnsNames,
		IPAddresses:  ipAddresses,
		KeyConfig:    opts.KeyConfig,
	}

	minimumRemainingValidity := 30 * ValidityOneDay

	if value := os.Getenv(CertificateRenewalEnvVar); value != "" {
		renewalPercentage, err := strconv.ParseFloat(value, 64)
		if err != nil {
			return fmt.Errorf("failed to parse custom certificate renewal percentage from env var %s: %w", CertificateRenewalEnvVar, err)
		}
		minimumRemainingValidity = time.Duration(float64(certValidity) * renewalPercentage)
	}

	if err := ValidateKeyPair(secret.Data[keyKey], secret.Data[crtKey], cfg, minimumRemainingValidity); err == nil {
		return nil
	}
	certBytes, keyBytes, _, err := signCertificate(cfg, ca, opts)
	if err != nil {
		return fmt.Errorf("error signing cert(cn=%s,o=%v): %w", cn, org, err)
	}
	secret.Data[crtKey] = certBytes
	secret.Data[keyKey] = keyBytes
	return nil
}

type CAOpts struct {
	CASignerCertMapKey string
	CASignerKeyMapKey  string
	KeyConfig          KeyConfig
}

func keyUsagesForKeyConfig(kc KeyConfig, isCA bool) x509.KeyUsage {
	usage := x509.KeyUsageDigitalSignature
	if kc.IsZero() || kc.Algorithm == KeyAlgorithmRSA {
		usage |= x509.KeyUsageKeyEncipherment
	}
	if isCA {
		usage |= x509.KeyUsageCertSign
	}
	return usage
}

func (s *CAOpts) withDefaults() *CAOpts {
	if s.CASignerCertMapKey == "" {
		s.CASignerCertMapKey = CASignerCertMapKey
	}
	if s.CASignerKeyMapKey == "" {
		s.CASignerKeyMapKey = CASignerKeyMapKey
	}

	return s
}

func (s *CAOpts) withOpts(opts ...func(*CAOpts)) *CAOpts {
	for _, o := range opts {
		o(s)
	}
	return s
}

// ReconcileSelfSignedCA reconciles a CA secret. It is a oneshot function that will never regenerate the CA unless
// the cert or key entry is missing from the secret.
func ReconcileSelfSignedCA(secret *corev1.Secret, cn, ou string, o ...func(*CAOpts)) error {
	opts := (&CAOpts{}).withDefaults().withOpts(o...)
	if err := opts.KeyConfig.validate(); err != nil {
		return fmt.Errorf("invalid key configuration for CA (cn=%s,ou=%s): %w", cn, ou, err)
	}
	if validCA(secret, opts) {
		return nil
	}
	cfg := &CertCfg{
		Subject:   pkix.Name{CommonName: cn, OrganizationalUnit: []string{ou}},
		KeyUsages: keyUsagesForKeyConfig(opts.KeyConfig, true),
		Validity:  ValidityTenYears,
		IsCA:      true,
		KeyConfig: opts.KeyConfig,
	}
	key, crt, err := GenerateSelfSignedCertificate(cfg)
	if err != nil {
		return fmt.Errorf("failed to generate CA (cn=%s,ou=%s): %w", cn, ou, err)
	}
	keyBytes, err := PrivateKeyToPem(key)
	if err != nil {
		return fmt.Errorf("failed to encode CA private key (cn=%s,ou=%s): %w", cn, ou, err)
	}
	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	secret.Data[opts.CASignerCertMapKey] = CertToPem(crt)
	secret.Data[TLSSignerCertMapKey] = secret.Data[opts.CASignerCertMapKey]
	secret.Data[opts.CASignerKeyMapKey] = keyBytes
	secret.Data[TLSSignerKeyMapKey] = secret.Data[opts.CASignerKeyMapKey]
	return nil
}

func validCA(secret *corev1.Secret, opts *CAOpts) bool {
	return hasKeys(secret, opts.CASignerCertMapKey, opts.CASignerKeyMapKey)
}

func signCertificate(cfg *CertCfg, ca *corev1.Secret, opts *CAOpts) (crtBytes []byte, keyBytes []byte, caBytes []byte, err error) {
	caCert, caKey, err := decodeCA(ca, opts)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to decode CA secret: %w", err)
	}
	key, crt, err := GenerateSignedCertificate(caKey, caCert, cfg)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to generate etcd client secret: %w", err)
	}
	keyPEM, err := PrivateKeyToPem(key)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to encode private key: %w", err)
	}
	return CertToPem(crt), keyPEM, CertToPem(caCert), nil
}

func HasCAHash(secret *corev1.Secret, ca *corev1.Secret, opts *CAOpts) bool {
	opts = opts.withDefaults()
	if secret.Annotations == nil {
		return false
	}
	actualHash, hasHash := secret.Annotations[CAHashAnnotation]
	if !hasHash {
		return false
	}
	desiredHash := computeCAHash(ca, opts)
	return desiredHash == actualHash
}

func computeCAHash(ca *corev1.Secret, opts *CAOpts) string {
	return fmt.Sprintf("%x", md5.Sum(append(ca.Data[opts.CASignerCertMapKey], ca.Data[opts.CASignerKeyMapKey]...)))
}

func annotateWithCA(secret, ca *corev1.Secret, opts *CAOpts) {
	if secret.Annotations == nil {
		secret.Annotations = map[string]string{}
	}
	secret.Annotations[CAHashAnnotation] = computeCAHash(ca, opts)
}

func decodeCA(ca *corev1.Secret, opts *CAOpts) (*x509.Certificate, crypto.Signer, error) {
	crt, err := PemToCertificate(ca.Data[opts.CASignerCertMapKey])
	if err != nil {
		return nil, nil, err
	}
	key, err := PemToPrivateKey(ca.Data[opts.CASignerKeyMapKey])
	if err != nil {
		return nil, nil, err
	}
	return crt, key, nil
}

func hasKeys(secret *corev1.Secret, keys ...string) bool {
	for _, key := range keys {
		if value, hasKey := secret.Data[key]; !hasKey || string(value) == "" {
			return false
		}
	}
	return true
}
