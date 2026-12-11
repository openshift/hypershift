package oidc

import (
	"encoding/json"
	"encoding/pem"
	"io"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
)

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
// "RSA PUBLIC KEY" PEM block type, so that it passes PEM and PKIX decoding but is not
// an RSA key. Only the public key is embedded.
const testECDSAPublicKeyPEM = `-----BEGIN RSA PUBLIC KEY-----
MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAE/2VNwLzO1vdAjEiy2imml2ziTvmW
iDorSp/aaULB1EZFe1/lrP7c0Re3zjM/wmlZdCeyAcXGkXjs8ep0bZxSvw==
-----END RSA PUBLIC KEY-----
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
			name:        "When the PEM block type is not RSA PUBLIC KEY, it should return an error",
			pubKey:      []byte(strings.ReplaceAll(testRSAPublicKeyPEM, "RSA PUBLIC KEY", "PUBLIC KEY")),
			expectErr:   true,
			errContains: "failed to decode PEM block",
		},
		{
			name:        "When the PEM block contains invalid PKIX bytes, it should return an error",
			pubKey:      pem.EncodeToMemory(&pem.Block{Type: "RSA PUBLIC KEY", Bytes: []byte("not a PKIX public key")}),
			expectErr:   true,
			errContains: "failed to parse public key",
		},
		{
			name:        "When the public key is not RSA, it should return an error",
			pubKey:      []byte(testECDSAPublicKeyPEM),
			expectErr:   true,
			errContains: "public key is not RSA",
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

			// The published document must stay byte-identical, including member order,
			// indentation, and the absence of a trailing newline.
			g.Expect(string(raw)).To(Equal(tc.expectedDocument))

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
