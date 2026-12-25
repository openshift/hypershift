package certs

import (
	"bytes"
	"crypto"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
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
)

const (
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
		return nil, nil, fmt.Errorf("failed to generate private key: %w", err)
	}

	crt, err := SelfSignedCertificate(cfg, key)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create self-signed certificate: %w", err)
	}
	return key, crt, nil
}

// GenerateSignedCertificate generates a key and cert defined by CertCfg and signed by CA.
func GenerateSignedCertificate(caKey crypto.Signer, caCert *x509.Certificate,
	cfg *CertCfg) (crypto.Signer, *x509.Certificate, error) {
	if cfg == nil {
		return nil, nil, errors.New("certificate configuration is nil")
	}
	if isNilSigner(caKey) {
		return nil, nil, errors.New("CA private key is nil")
	}
	if caCert == nil {
		return nil, nil, errors.New("CA certificate is nil")
	}

	// create a private key
	key, err := GeneratePrivateKey(cfg.KeyConfig)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to generate private key: %w", err)
	}

	// create a CSR
	csrTmpl := x509.CertificateRequest{Subject: cfg.Subject, DNSNames: cfg.DNSNames, IPAddresses: cfg.IPAddresses}
	csrBytes, err := x509.CreateCertificateRequest(Reader(), &csrTmpl, key)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create certificate request: %w", err)
	}
	csr, err := x509.ParseCertificateRequest(csrBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("error parsing x509 certificate request: %w", err)
	}

	// create a cert
	cert, err := signedCertificate(cfg, csr, key, caCert, caKey)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create a signed certificate: %w", err)
	}
	return key, cert, nil
}

// SelfSignedCertificate creates a self-signed certificate
func SelfSignedCertificate(cfg *CertCfg, key crypto.Signer) (*x509.Certificate, error) {
	if cfg == nil {
		return nil, errors.New("certificate configuration is nil")
	}
	if isNilSigner(key) {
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
		return nil, errors.New("certificate subject is not set, or invalid")
	}

	cert.SubjectKeyId, err = subjectKeyID(key.Public())
	if err != nil {
		return nil, fmt.Errorf("failed to set subject key identifier: %w", err)
	}

	certBytes, err := x509.CreateCertificate(Reader(), &cert, &cert, key.Public(), key)
	if err != nil {
		return nil, fmt.Errorf("failed to create certificate: %w", err)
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
		return nil, fmt.Errorf("failed to set subject key identifier: %w", err)
	}

	certBytes, err := x509.CreateCertificate(Reader(), &certTmpl, caCert, key.Public(), caKey)
	if err != nil {
		return nil, fmt.Errorf("failed to create x509 certificate: %w", err)
	}
	return x509.ParseCertificate(certBytes)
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

// PemToCertificate converts a data block to x509.Certificate.
func PemToCertificate(data []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("could not find a PEM block in the certificate")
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
	if _, _, err := decodeCA(ca, opts); err != nil {
		return fmt.Errorf("invalid CA signer secret %s for cert(cn=%s,o=%v): %w", secretName(ca), cn, org, err)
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

// ReconcileSelfSignedCA reconciles a CA secret. It is a oneshot function that
// will never regenerate the CA unless the cert or key entry is missing, fails
// to parse, or does not form a matching keypair. When the signing key survives,
// the CA certificate is re-issued from the existing key instead of rotating it,
// so existing leaf certificates keep verifying against the recovered CA.
func ReconcileSelfSignedCA(secret *corev1.Secret, cn, ou string, o ...func(*CAOpts)) error {
	opts := (&CAOpts{}).withDefaults().withOpts(o...)
	if err := opts.KeyConfig.validate(); err != nil {
		return fmt.Errorf("invalid key configuration for CA (cn=%s,ou=%s): %w", cn, ou, err)
	}
	if validCA(secret, opts) {
		return nil
	}
	keyPEM := secret.Data[opts.CASignerKeyMapKey]

	cfg := &CertCfg{
		Subject:   pkix.Name{CommonName: cn, OrganizationalUnit: []string{ou}},
		KeyUsages: keyUsagesForKeyConfig(opts.KeyConfig, true),
		Validity:  ValidityTenYears,
		IsCA:      true,
		KeyConfig: opts.KeyConfig,
	}
	// If the signing key survived, re-issue the CA certificate from it instead
	// of rotating the key: the subject key ID is derived from the public key,
	// so leaves issued by the recovered CA keep their chain of trust. The key
	// is preserved even when it does not match the configured algorithm — a
	// healthy CA is never rotated on a config mismatch either; deliberate CA
	// rotation is an explicit operator action (deleting the CA secret).
	if len(keyPEM) > 0 {
		if key, err := PemToPrivateKey(keyPEM); err == nil {
			// Derive the key usages from the surviving key, not from the
			// requested config: keyEncipherment is only valid for RSA keys
			// (RFC 8813) and the surviving key may use a different algorithm.
			reissueCfg := &CertCfg{
				Subject:   cfg.Subject,
				KeyUsages: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
				Validity:  cfg.Validity,
				IsCA:      true,
			}
			if _, isRSA := key.(*rsa.PrivateKey); isRSA {
				reissueCfg.KeyUsages |= x509.KeyUsageKeyEncipherment
			}
			crt, err := SelfSignedCertificate(reissueCfg, key)
			if err != nil {
				return fmt.Errorf("failed to re-issue CA certificate from existing key (cn=%s,ou=%s): %w", cn, ou, err)
			}
			if secret.Data == nil {
				secret.Data = map[string][]byte{}
			}
			secret.Data[opts.CASignerCertMapKey] = CertToPem(crt)
			secret.Data[TLSSignerCertMapKey] = secret.Data[opts.CASignerCertMapKey]
			secret.Data[opts.CASignerKeyMapKey] = keyPEM
			secret.Data[TLSSignerKeyMapKey] = keyPEM
			return nil
		}
		// The stored key is unusable; generate a new CA below.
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
	_, _, err := decodeCA(secret, opts)
	return err == nil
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
	if ca == nil {
		return nil, nil, errors.New("CA secret is nil")
	}
	certPEM := ca.Data[opts.CASignerCertMapKey]
	if len(certPEM) == 0 {
		return nil, nil, fmt.Errorf("missing CA certificate key %q", opts.CASignerCertMapKey)
	}
	keyPEM := ca.Data[opts.CASignerKeyMapKey]
	if len(keyPEM) == 0 {
		return nil, nil, fmt.Errorf("missing CA private key %q", opts.CASignerKeyMapKey)
	}
	key, crt, err := parsePemKeypair(keyPEM, certPEM)
	if err != nil {
		return nil, nil, err
	}
	return crt, key, nil
}

func secretName(secret *corev1.Secret) string {
	if secret == nil {
		return "<nil>"
	}
	return secret.Name
}
