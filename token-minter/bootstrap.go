package tokenminter

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/openshift/hypershift/support/oidc"
)

type bootstrapJWTHeader struct {
	Algorithm string `json:"alg"`
	KeyID     string `json:"kid"`
	Type      string `json:"typ"`
}

type bootstrapJWTClaims struct {
	Audience   []string            `json:"aud"`
	Expiration int64               `json:"exp"`
	IssuedAt   int64               `json:"iat"`
	Issuer     string              `json:"iss"`
	NotBefore  int64               `json:"nbf"`
	Subject    string              `json:"sub"`
	Kubernetes bootstrapKubeClaims `json:"kubernetes.io"`
}

type bootstrapKubeClaims struct {
	Namespace      string                  `json:"namespace"`
	ServiceAccount bootstrapServiceAccount `json:"serviceaccount"`
}

type bootstrapServiceAccount struct {
	Name string `json:"name"`
}

func parseRSAPrivateKeyPEM(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, fmt.Errorf("failed to decode PEM block containing private key")
	}
	defer clear(block.Bytes)

	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("failed to parse RSA private key: %w", err)
	}
	rsaKey, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("private key is not RSA")
	}
	return rsaKey, nil
}

func signBootstrapJWT(privateKeyPEM []byte, issuer, namespace, name, audience string, now time.Time, ttl time.Duration) (string, time.Time, error) {
	privKey, err := parseRSAPrivateKeyPEM(privateKeyPEM)
	if err != nil {
		return "", time.Time{}, err
	}

	pubDER, err := x509.MarshalPKIXPublicKey(&privKey.PublicKey)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to marshal public key: %w", err)
	}
	kid := oidc.KeyIDFromPublicKeyDER(pubDER)

	headerJSON, err := json.Marshal(bootstrapJWTHeader{
		Algorithm: "RS256",
		KeyID:     kid,
		Type:      "JWT",
	})
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to marshal JWT header: %w", err)
	}

	expiration := now.Add(ttl)
	claimsJSON, err := json.Marshal(bootstrapJWTClaims{
		Audience:   []string{audience},
		Expiration: expiration.Unix(),
		IssuedAt:   now.Unix(),
		Issuer:     issuer,
		NotBefore:  now.Unix(),
		Subject:    fmt.Sprintf("system:serviceaccount:%s:%s", namespace, name),
		Kubernetes: bootstrapKubeClaims{
			Namespace: namespace,
			ServiceAccount: bootstrapServiceAccount{
				Name: name,
			},
		},
	})
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to marshal JWT claims: %w", err)
	}

	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, privKey, crypto.SHA256, digest[:])
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to sign bootstrap JWT: %w", err)
	}

	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), expiration, nil
}

func writeTokenFileAtomic(tokenFile, token string) (retErr error) {
	tmp, err := os.CreateTemp(filepath.Dir(tokenFile), ".token-minter-*")
	if err != nil {
		return fmt.Errorf("failed to create temporary token file: %w", err)
	}
	tmpName := tmp.Name()
	closed := false
	cleanup := true
	defer func() {
		if !closed {
			if err := tmp.Close(); err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("failed to close temporary token file: %w", err))
			}
		}
		if cleanup {
			if err := os.Remove(tmpName); err != nil && !os.IsNotExist(err) {
				retErr = errors.Join(retErr, fmt.Errorf("failed to remove temporary token file: %w", err))
			}
		}
	}()

	if _, err := tmp.WriteString(token); err != nil {
		return fmt.Errorf("failed to write temporary token file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("failed to sync temporary token file: %w", err)
	}
	closed = true
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("failed to close temporary token file: %w", err)
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return fmt.Errorf("failed to chmod temporary token file: %w", err)
	}
	if err := os.Rename(tmpName, tokenFile); err != nil {
		return fmt.Errorf("failed to atomically replace token file: %w", err)
	}
	cleanup = false
	return nil
}
