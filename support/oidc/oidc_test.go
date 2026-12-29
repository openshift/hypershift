package oidc

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	"github.com/go-jose/go-jose/v4"
)

func pemEncodePublicKey(t *testing.T, pub any, blockType string) []byte {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatalf("failed to marshal public key: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der})
}

// testRSAPublicKeyPEM is a fixed RSA-2048 public key (PKIX DER) wrapped in the
// "RSA PUBLIC KEY" PEM block type expected by GenerateJWKSDocument. Only the
// public key is embedded; no private key material is part of this test.
const testRSAPublicKeyPEM = `-----BEGIN RSA PUBLIC KEY-----
MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEA7QXg8Uz9KtSg3lknK1qI
UWw0p/2V6OGDiSIhysmNvN077Bxu+vrJ7cbtdydlPvGLgBk/x5CYEK1ov8bM+2h2
4YzCob02mpdcDU2OAsXX4nq1ntx25EiHj+LiLPxSKyaM3qqsLIiMwgJiNuZ23PRR
w5+fPZisEDphBJpOiAFCktTB0WUa4YBMZlqytSdHHEDj+6GkxeJ35g8sGTIAB+91
rSqsfdY0JuWzv6mDnPRpqY84BjOfXEvbETJcvA3J1w5rixOtifSZvigtWXgYt/m3
hs5X1cWMLxqngnhEeGgtyeKwwHXERUqH4J4818y9vHUY4cm3SMfvINKoPlJgULQM
wQIDAQAB
-----END RSA PUBLIC KEY-----
`

// testECDSAPublicKeyPEM is a fixed ECDSA P-256 public key (PKIX DER) wrapped in the
// "RSA PUBLIC KEY" PEM block type. GenerateJWKSDocument selects the algorithm from the
// parsed key, not the PEM header. Only the public key is embedded.
const testECDSAPublicKeyPEM = `-----BEGIN RSA PUBLIC KEY-----
MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAE/2VNwLzO1vdAjEiy2imml2ziTvmW
iDorSp/aaULB1EZFe1/lrP7c0Re3zjM/wmlZdCeyAcXGkXjs8ep0bZxSvw==
-----END RSA PUBLIC KEY-----
`

// testECDSAP384PublicKeyPEM is a fixed ECDSA P-384 public key (PKIX DER). Only the
// public key is embedded.
const testECDSAP384PublicKeyPEM = `-----BEGIN PUBLIC KEY-----
MHYwEAYHKoZIzj0CAQYFK4EEACIDYgAEadq8qucVIqpfB55WoFNxDGgm/3Cem8e5
kt5kZbMipDNbv9pLIpturjf/D9oSFFpnlRDoXBSOJzqieolnpfsoiMIgiRBaur5E
BDhkGZ2PYzzUc+DAqRCg3LzNbYctZX/B
-----END PUBLIC KEY-----
`

// testEd25519PublicKeyPEM is a fixed Ed25519 public key (PKIX DER), a key type that
// is not supported for service account token signing.
const testEd25519PublicKeyPEM = `-----BEGIN PUBLIC KEY-----
MCowBQYDK2VwAyEAGQ7aeUGEdYe2hZlV6nshw1AOOADSyduuj5KHhKCx2X0=
-----END PUBLIC KEY-----
`

// expectedJWKSDocument is the exact output of GenerateJWKSDocument for testRSAPublicKeyPEM
// as produced with go-jose v3.0.5, before the migration to go-jose v4. It has no trailing
// newline. Comparing bytes guards member order and indentation of the published document.
const expectedJWKSDocument = `{
  "keys": [
    {
      "use": "sig",
      "kty": "RSA",
      "kid": "HhS05sLlP7iRH7URDn54fpQFmRpPiRINL92cINLNptg",
      "alg": "RS256",
      "n": "7QXg8Uz9KtSg3lknK1qIUWw0p_2V6OGDiSIhysmNvN077Bxu-vrJ7cbtdydlPvGLgBk_x5CYEK1ov8bM-2h24YzCob02mpdcDU2OAsXX4nq1ntx25EiHj-LiLPxSKyaM3qqsLIiMwgJiNuZ23PRRw5-fPZisEDphBJpOiAFCktTB0WUa4YBMZlqytSdHHEDj-6GkxeJ35g8sGTIAB-91rSqsfdY0JuWzv6mDnPRpqY84BjOfXEvbETJcvA3J1w5rixOtifSZvigtWXgYt_m3hs5X1cWMLxqngnhEeGgtyeKwwHXERUqH4J4818y9vHUY4cm3SMfvINKoPlJgULQMwQ",
      "e": "AQAB"
    }
  ]
}`

func TestGenerateJWKSDocument(t *testing.T) {
	testCases := []struct {
		name             string
		pubKey           []byte
		expectErr        bool
		errContains      string
		expectedDocument string
		expectedJWK      map[string]string
	}{
		{
			name:             "When given a valid RSA public key, it should return a JWKS document with a single RS256 signing key",
			pubKey:           []byte(testRSAPublicKeyPEM),
			expectedDocument: expectedJWKSDocument,
			// Expected values were computed independently of go-jose: kid is the unpadded
			// base64url SHA-256 of the PKIX DER bytes, n and e are the unpadded base64url
			// big-endian modulus and public exponent (65537).
			expectedJWK: map[string]string{
				"kid": "HhS05sLlP7iRH7URDn54fpQFmRpPiRINL92cINLNptg",
				"kty": "RSA",
				"alg": "RS256",
				"use": "sig",
				"n": "7QXg8Uz9KtSg3lknK1qIUWw0p_2V6OGDiSIhysmNvN077Bxu-vrJ7cbtdydlPvGLgBk_x5CYEK1ov8bM-2h24YzCob02mpdcDU2OAsXX4n" +
					"q1ntx25EiHj-LiLPxSKyaM3qqsLIiMwgJiNuZ23PRRw5-fPZisEDphBJpOiAFCktTB0WUa4YBMZlqytSdHHEDj-6GkxeJ35g8sGTIAB-91r" +
					"SqsfdY0JuWzv6mDnPRpqY84BjOfXEvbETJcvA3J1w5rixOtifSZvigtWXgYt_m3hs5X1cWMLxqngnhEeGgtyeKwwHXERUqH4J4818y9vHUY4c" +
					"m3SMfvINKoPlJgULQMwQ",
				"e": "AQAB",
			},
		},
		{
			name:        "When the input has no PEM block, it should return an error",
			pubKey:      []byte("not a PEM encoded public key"),
			expectErr:   true,
			errContains: "failed to decode PEM block",
		},
		{
			// The kid hashes the PKIX DER bytes, so the header must not change the document.
			name:             "When the PEM block type is PUBLIC KEY, it should return the same JWKS document",
			pubKey:           []byte(strings.ReplaceAll(testRSAPublicKeyPEM, "RSA PUBLIC KEY", "PUBLIC KEY")),
			expectedDocument: expectedJWKSDocument,
			expectedJWK: map[string]string{
				"kid": "HhS05sLlP7iRH7URDn54fpQFmRpPiRINL92cINLNptg",
				"kty": "RSA",
				"alg": "RS256",
				"use": "sig",
				"n": "7QXg8Uz9KtSg3lknK1qIUWw0p_2V6OGDiSIhysmNvN077Bxu-vrJ7cbtdydlPvGLgBk_x5CYEK1ov8bM-2h24YzCob02mpdcDU2OAsXX4n" +
					"q1ntx25EiHj-LiLPxSKyaM3qqsLIiMwgJiNuZ23PRRw5-fPZisEDphBJpOiAFCktTB0WUa4YBMZlqytSdHHEDj-6GkxeJ35g8sGTIAB-91r" +
					"SqsfdY0JuWzv6mDnPRpqY84BjOfXEvbETJcvA3J1w5rixOtifSZvigtWXgYt_m3hs5X1cWMLxqngnhEeGgtyeKwwHXERUqH4J4818y9vHUY4c" +
					"m3SMfvINKoPlJgULQMwQ",
				"e": "AQAB",
			},
		},
		{
			name:        "When the PEM block contains invalid PKIX bytes, it should return an error",
			pubKey:      pem.EncodeToMemory(&pem.Block{Type: "RSA PUBLIC KEY", Bytes: []byte("not a PKIX public key")}),
			expectErr:   true,
			errContains: "failed to parse public key",
		},
		{
			name:   "When given an ECDSA P-256 public key, it should return a JWKS document with a single ES256 signing key",
			pubKey: []byte(testECDSAPublicKeyPEM),
			// x and y are the unpadded base64url big-endian coordinates, left-padded to the curve size.
			expectedJWK: map[string]string{
				"kid": "TilKir1qbOWvteonKdmdZCPsMX1a1Yx4GjnOA4lFJL4",
				"kty": "EC",
				"crv": "P-256",
				"alg": "ES256",
				"use": "sig",
				"x":   "_2VNwLzO1vdAjEiy2imml2ziTvmWiDorSp_aaULB1EY",
				"y":   "RXtf5az-3NEXt84zP8JpWXQnsgHFxpF47PHqdG2cUr8",
			},
		},
		{
			name:   "When given an ECDSA P-384 public key, it should return a JWKS document with a single ES384 signing key",
			pubKey: []byte(testECDSAP384PublicKeyPEM),
			expectedJWK: map[string]string{
				"kid": "H1xRkXaGljW1IbHjLaL2abY8pOQVcuaEo2rszfn4lZM",
				"kty": "EC",
				"crv": "P-384",
				"alg": "ES384",
				"use": "sig",
				"x":   "adq8qucVIqpfB55WoFNxDGgm_3Cem8e5kt5kZbMipDNbv9pLIpturjf_D9oSFFpn",
				"y":   "lRDoXBSOJzqieolnpfsoiMIgiRBaur5EBDhkGZ2PYzzUc-DAqRCg3LzNbYctZX_B",
			},
		},
		{
			name:        "When the public key type is not supported, it should return an error",
			pubKey:      []byte(testEd25519PublicKeyPEM),
			expectErr:   true,
			errContains: "unsupported key type",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			reader, err := GenerateJWKSDocument(OIDCGeneratorParams{PubKey: tc.pubKey})
			if tc.expectErr {
				g.Expect(err).To(MatchError(ContainSubstring(tc.errContains)))
				g.Expect(reader).To(BeNil())
				return
			}
			g.Expect(err).ToNot(HaveOccurred())

			raw, err := io.ReadAll(reader)
			g.Expect(err).ToNot(HaveOccurred())

			// The published RSA document must stay byte-identical, including member order,
			// indentation, and the absence of a trailing newline.
			if tc.expectedDocument != "" {
				g.Expect(string(raw)).To(Equal(tc.expectedDocument))
			}

			// Decode the document generically so the assertions do not depend on go-jose types.
			var document map[string][]map[string]any
			g.Expect(json.Unmarshal(raw, &document)).To(Succeed())
			g.Expect(document).To(HaveLen(1))
			g.Expect(document).To(HaveKey("keys"))
			g.Expect(document["keys"]).To(HaveLen(1))

			jwk := document["keys"][0]
			actual := make(map[string]string, len(jwk))
			for field, value := range jwk {
				s, ok := value.(string)
				g.Expect(ok).To(BeTrue(), "expected JWK field %q to be a string, got %T", field, value)
				actual[field] = s
			}
			// The exact match rejects any unexpected member. The explicit private-field check below is
			// intentionally redundant so that the public-only contract of the document stays visible
			// even if the expected field set changes in the future.
			g.Expect(actual).To(Equal(tc.expectedJWK))
			for _, privateField := range []string{"d", "p", "q", "dp", "dq", "qi", "oth", "k"} {
				g.Expect(jwk).ToNot(HaveKey(privateField))
			}
		})
	}
}

func TestAlgorithmFromPublicKey(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name    string
		keyFunc func(t *testing.T) any
		wantAlg jose.SignatureAlgorithm
		wantErr bool
	}{
		{
			name: "When given an RSA key, it should return RS256",
			keyFunc: func(t *testing.T) any {
				key, err := rsa.GenerateKey(rand.Reader, 2048)
				if err != nil {
					t.Fatalf("failed to generate RSA key: %v", err)
				}
				return &key.PublicKey
			},
			wantAlg: jose.RS256,
		},
		{
			name: "When given an ECDSA P-256 key, it should return ES256",
			keyFunc: func(t *testing.T) any {
				key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
				if err != nil {
					t.Fatalf("failed to generate ECDSA key: %v", err)
				}
				return &key.PublicKey
			},
			wantAlg: jose.ES256,
		},
		{
			name: "When given an ECDSA P-384 key, it should return ES384",
			keyFunc: func(t *testing.T) any {
				key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
				if err != nil {
					t.Fatalf("failed to generate ECDSA key: %v", err)
				}
				return &key.PublicKey
			},
			wantAlg: jose.ES384,
		},
		{
			name: "When given an ECDSA P-521 key, it should return ES512",
			keyFunc: func(t *testing.T) any {
				key, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
				if err != nil {
					t.Fatalf("failed to generate ECDSA key: %v", err)
				}
				return &key.PublicKey
			},
			wantAlg: jose.ES512,
		},
		{
			name: "When given an unsupported key type, it should return an error",
			keyFunc: func(t *testing.T) any {
				pub, _, err := ed25519.GenerateKey(rand.Reader)
				if err != nil {
					t.Fatalf("failed to generate Ed25519 key: %v", err)
				}
				return pub
			},
			wantErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pub := tc.keyFunc(t)
			alg, err := algorithmFromPublicKey(pub)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if alg != tc.wantAlg {
				t.Errorf("got algorithm %q, want %q", alg, tc.wantAlg)
			}
		})
	}
}

func TestGenerateConfigurationDocument(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name    string
		keyFunc func(t *testing.T) []byte
		wantAlg string
	}{
		{
			name: "When given an RSA key, it should advertise RS256",
			keyFunc: func(t *testing.T) []byte {
				key, err := rsa.GenerateKey(rand.Reader, 2048)
				if err != nil {
					t.Fatalf("failed to generate RSA key: %v", err)
				}
				return pemEncodePublicKey(t, &key.PublicKey, "PUBLIC KEY")
			},
			wantAlg: "RS256",
		},
		{
			name: "When given an ECDSA P-256 key, it should advertise ES256",
			keyFunc: func(t *testing.T) []byte {
				key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
				if err != nil {
					t.Fatalf("failed to generate ECDSA key: %v", err)
				}
				return pemEncodePublicKey(t, &key.PublicKey, "PUBLIC KEY")
			},
			wantAlg: "ES256",
		},
		{
			name:    "When PubKey is empty, it should default to RS256",
			keyFunc: func(t *testing.T) []byte { return nil },
			wantAlg: "RS256",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			params := OIDCGeneratorParams{
				IssuerURL: "https://example.com",
				PubKey:    tc.keyFunc(t),
			}
			reader, err := GenerateConfigurationDocument(params)
			if err != nil {
				t.Fatalf("GenerateConfigurationDocument failed: %v", err)
			}
			data, err := io.ReadAll(reader)
			if err != nil {
				t.Fatalf("failed to read config: %v", err)
			}

			var config struct {
				Issuer  string   `json:"issuer"`
				JWKSURI string   `json:"jwks_uri"`
				Algs    []string `json:"id_token_signing_alg_values_supported"`
			}
			if err := json.Unmarshal(data, &config); err != nil {
				t.Fatalf("failed to unmarshal config: %v", err)
			}
			if len(config.Algs) != 1 {
				t.Fatalf("expected 1 algorithm, got %d", len(config.Algs))
			}
			if config.Algs[0] != tc.wantAlg {
				t.Errorf("got algorithm %q, want %q", config.Algs[0], tc.wantAlg)
			}
		})
	}
}
