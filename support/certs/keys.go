package certs

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"reflect"
)

const (
	keySize       = 2048
	maxRSAKeySize = 4096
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
		if kc.RSABits != 0 && (kc.RSABits < keySize || kc.RSABits > maxRSAKeySize) {
			return fmt.Errorf("unsupported RSA key size %d: must be between %d and %d bits", kc.RSABits, keySize, maxRSAKeySize)
		}
		return nil
	case KeyAlgorithmECDSA:
		if kc.RSABits != 0 || kc.MLDSAParameterSet != "" {
			return errors.New("RSA bits and ML-DSA parameter set cannot be set for ECDSA keys")
		}
		_, err := ecdsaCurve(kc.ECDSACurve)
		return err
	case KeyAlgorithmMLDSA:
		if kc.RSABits != 0 || kc.ECDSACurve != "" {
			return errors.New("RSA bits and ECDSA curve cannot be set for ML-DSA keys")
		}
		_, err := mldsaParameters(kc.MLDSAParameterSet)
		return err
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

// GeneratePrivateKey generates a private key according to cfg.
// A zero KeyConfig defaults to RSA-2048.
func GeneratePrivateKey(cfg KeyConfig) (crypto.Signer, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	switch {
	case cfg.IsZero(), cfg.Algorithm == KeyAlgorithmRSA:
		bits := cfg.RSABits
		if bits == 0 {
			bits = keySize
		}
		rsaKey, err := rsa.GenerateKey(Reader(), bits)
		if err != nil {
			return nil, fmt.Errorf("error generating RSA private key: %w", err)
		}
		return rsaKey, nil
	case cfg.Algorithm == KeyAlgorithmECDSA:
		curve, err := ecdsaCurve(cfg.ECDSACurve)
		if err != nil {
			return nil, err
		}
		ecdsaKey, err := ecdsa.GenerateKey(curve, Reader())
		if err != nil {
			return nil, fmt.Errorf("error generating ECDSA private key: %w", err)
		}
		return ecdsaKey, nil
	case cfg.Algorithm == KeyAlgorithmMLDSA:
		params, err := mldsaParameters(cfg.MLDSAParameterSet)
		if err != nil {
			return nil, err
		}
		mldsaKey, err := mldsa.GenerateKey(params)
		if err != nil {
			return nil, fmt.Errorf("error generating ML-DSA private key: %w", err)
		}
		return mldsaKey, nil
	default:
		return nil, fmt.Errorf("unsupported key algorithm %q", cfg.Algorithm)
	}
}

func isNilSigner(key crypto.Signer) bool {
	if key == nil {
		return true
	}
	v := reflect.ValueOf(key)
	return v.Kind() == reflect.Pointer && v.IsNil()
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
			return nil, fmt.Errorf("failed to encode ECDSA public key: %w", err)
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
	if isNilSigner(key) {
		return nil, errors.New("private key is nil")
	}
	switch k := key.(type) {
	case *rsa.PrivateKey:
		if err := k.Validate(); err != nil {
			return nil, fmt.Errorf("invalid RSA private key: %w", err)
		}
		der := x509.MarshalPKCS1PrivateKey(k)
		// Clear the DER copy of the key material once the PEM output has been
		// encoded; do not rely on the garbage collector.
		defer clear(der)
		return pem.EncodeToMemory(&pem.Block{
			Type:  "RSA PRIVATE KEY",
			Bytes: der,
		}), nil
	case *ecdsa.PrivateKey, *mldsa.PrivateKey:
		keyInBytes, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal %T private key: %w", k, err)
		}
		// Clear the DER copy of the key material once the PEM output has been
		// encoded; do not rely on the garbage collector.
		defer clear(keyInBytes)
		return pem.EncodeToMemory(&pem.Block{
			Type:  "PRIVATE KEY",
			Bytes: keyInBytes,
		}), nil
	default:
		return nil, fmt.Errorf("unsupported private key type %T", key)
	}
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
		return nil, fmt.Errorf("failed to marshal PKIX public key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{
		Type:  pemType,
		Bytes: keyInBytes,
	}), nil
}

// PemToPrivateKey parses a PEM-encoded RSA, ECDSA, or ML-DSA private key.
// Supports PKCS#8 ("PRIVATE KEY", including Go 1.27 seed-only ML-DSA),
// legacy PKCS#1 RSA ("RSA PRIVATE KEY"), and legacy SEC1 EC ("EC PRIVATE KEY").
// Unrelated PEM blocks, such as the EC PARAMETERS preamble emitted by
// `openssl ecparam -genkey` or leading certificate bundles, are skipped, and
// scanning continues past blocks that fail to parse, like client-go's
// keyutil.ParsePrivateKeyPEM does.
func PemToPrivateKey(data []byte) (crypto.Signer, error) {
	var lastErr error
	for {
		block, rest := pem.Decode(data)
		if block == nil {
			break
		}
		data = rest
		// pem.Decode allocates the DER buffer separately from the input.
		// The parsed key does not reference it, so zero it on return instead
		// of relying on the garbage collector.
		defer clear(block.Bytes)
		switch block.Type {
		case "RSA PRIVATE KEY":
			key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
			if err == nil {
				return key, nil
			}
			lastErr = err
		case "EC PRIVATE KEY":
			key, err := x509.ParseECPrivateKey(block.Bytes)
			if err == nil {
				return key, nil
			}
			lastErr = err
		case "PRIVATE KEY":
			parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
			if err != nil {
				// Preserve backward compatibility with legacy secrets that store PKCS#1 RSA DER under "PRIVATE KEY".
				if rsaKey, pkcs1Err := x509.ParsePKCS1PrivateKey(block.Bytes); pkcs1Err == nil {
					if validateErr := rsaKey.Validate(); validateErr == nil {
						return rsaKey, nil
					}
				}
				lastErr = err
			} else {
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
			}
		default:
			// Not a private key block; keep scanning.
		}
	}
	if lastErr != nil {
		return nil, fmt.Errorf("could not find a supported private key in the PEM data: %w", lastErr)
	}
	return nil, errors.New("could not find a supported private key in the PEM data")
}

// PemToPublicKeys parses RSA or ECDSA public keys from a PEM file. It
// mirrors the leniency of client-go's keyutil.ParsePublicKeysPEM, which
// kube-apiserver uses to load service account verification keys: PKIX public
// keys, certificates, PKCS#1 RSA private keys, SEC1 EC private keys and
// PKCS#8 RSA or ECDSA private keys are accepted, other PEM blocks are
// tolerated, and the input must contain at least one valid key.
func PemToPublicKeys(data []byte) ([]crypto.PublicKey, error) {
	var keys []crypto.PublicKey
	for {
		block, rest := pem.Decode(data)
		if block == nil {
			break
		}
		data = rest
		// pem.Decode allocates the DER buffer separately from the input; the
		// private-key fallbacks below decode private key material into it, so
		// zero it on return instead of relying on the garbage collector.
		defer clear(block.Bytes)
		var pub crypto.PublicKey
		if parsed, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
			pub = parsed
		} else if cert, certErr := x509.ParseCertificate(block.Bytes); certErr == nil {
			pub = cert.PublicKey
		} else if rsaKey, rsaErr := x509.ParsePKCS1PrivateKey(block.Bytes); rsaErr == nil {
			pub = &rsaKey.PublicKey
		} else if ecKey, ecErr := x509.ParseECPrivateKey(block.Bytes); ecErr == nil {
			pub = &ecKey.PublicKey
		} else if pkcs8Key, pkcs8Err := x509.ParsePKCS8PrivateKey(block.Bytes); pkcs8Err == nil {
			switch k := pkcs8Key.(type) {
			case *rsa.PrivateKey:
				pub = &k.PublicKey
			case *ecdsa.PrivateKey:
				pub = &k.PublicKey
			default:
				// Unsupported key type; keep scanning.
				continue
			}
		} else {
			// Tolerate non-key PEM blocks, like keyutil does.
			continue
		}
		switch pub.(type) {
		case *rsa.PublicKey, *ecdsa.PublicKey:
			keys = append(keys, pub)
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("data does not contain any valid RSA or ECDSA public keys")
	}
	return keys, nil
}

// ValidateServiceAccountSigningKey returns an error unless key can be used as
// a kube-apiserver service account signing key: RSA keys of at least 2048
// bits and ECDSA keys on P-256, P-384 or P-521. The supported key types and
// curves must stay in sync with the JWS algorithms support/oidc derives from
// the key type (RS256, ES256, ES384, ES512) and with what kube-apiserver can
// sign service account tokens with.
func ValidateServiceAccountSigningKey(key crypto.Signer) error {
	if isNilSigner(key) {
		return errors.New("service account signing key is nil")
	}
	switch k := key.(type) {
	case *rsa.PrivateKey:
		bits := 0
		if k.N != nil {
			bits = k.N.BitLen()
		}
		if bits < keySize {
			return fmt.Errorf("unsupported RSA key size %d bits for service account signing key: must be at least %d bits", bits, keySize)
		}
		return nil
	case *ecdsa.PrivateKey:
		switch k.Curve {
		case elliptic.P256(), elliptic.P384(), elliptic.P521():
			return nil
		default:
			return fmt.Errorf("unsupported ECDSA curve %s for service account signing key: supported curves are P-256, P-384 and P-521", k.Curve.Params().Name)
		}
	default:
		return fmt.Errorf("unsupported service account signing key type %T: only RSA and ECDSA keys are supported", key)
	}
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
		if ecdsaPub == nil {
			return errors.New("ECDSA public key is nil")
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
		if mldsaPub == nil {
			return errors.New("ML-DSA public key is nil")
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
