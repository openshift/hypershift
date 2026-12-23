package ignitionpayload

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	payloadstore "github.com/openshift/hypershift/support/ignitionpayload"

	configv1 "github.com/openshift/api/config/v1"

	ignitionapi "github.com/coreos/ignition/v2/config/v3_2/types"
	"github.com/golang-jwt/jwt/v5"
)

func TestNewJWTMinter(t *testing.T) {
	t.Run("mints a signed token the serving tier can verify, scoped to the owner, with no generation", func(t *testing.T) {
		g := NewWithT(t)
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		g.Expect(err).ToNot(HaveOccurred())
		m := NewJWTMinter(key)
		owner := payloadstore.OwnerRef{Namespace: "hcp", Name: "np-1"}

		tok, err := m.Mint(owner, time.Hour)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(tok).ToNot(BeEmpty())

		// The serving tier verifies signature, audience, issuer, and expiry with only the public key.
		claims := jwt.MapClaims{}
		parsed, err := jwt.ParseWithClaims(tok, claims, func(token *jwt.Token) (any, error) {
			return &key.PublicKey, nil
		}, jwt.WithValidMethods([]string{"ES256"}), jwt.WithAudience(payloadstore.TokenAudience), jwt.WithIssuer(payloadstore.TokenIssuer))
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(parsed.Valid).To(BeTrue())

		// The token is scoped to the owner via an opaque subject hash (no cleartext namespace/name) and
		// carries NO rollout generation (selector is unsigned).
		g.Expect(claims["sub"]).To(Equal(payloadstore.HashOwner(owner)))
		g.Expect(claims).ToNot(HaveKey("payloadNamespace"))
		g.Expect(claims).ToNot(HaveKey("rolloutGeneration"))
	})

	t.Run("an expired token fails verification", func(t *testing.T) {
		g := NewWithT(t)
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		g.Expect(err).ToNot(HaveOccurred())
		m := NewJWTMinter(key)
		// Issue a token that expired well before now (beyond the allowed clock skew).
		m.now = func() time.Time { return time.Now().Add(-24 * time.Hour) }

		tok, err := m.Mint(payloadstore.OwnerRef{Namespace: "hcp", Name: "np-1"}, time.Minute)
		g.Expect(err).ToNot(HaveOccurred())

		_, err = jwt.ParseWithClaims(tok, jwt.MapClaims{}, func(token *jwt.Token) (any, error) {
			return &key.PublicKey, nil
		}, jwt.WithValidMethods([]string{"ES256"}))
		g.Expect(err).To(HaveOccurred(), "an expired token must fail verification")
	})

	t.Run("a minted token verifies against the shared serving-tier verifier, scoped to the owner", func(t *testing.T) {
		g := NewWithT(t)
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		g.Expect(err).ToNot(HaveOccurred())
		owner := payloadstore.OwnerRef{Namespace: "hcp", Name: "np-1"}

		// A token the generator mints must verify against the shared serving-tier verifier. This
		// pins the two sides to the same audience/issuer/claim contract.
		tok, err := NewJWTMinter(key).Mint(owner, time.Hour)
		g.Expect(err).ToNot(HaveOccurred())

		got, err := payloadstore.NewTokenVerifier(&key.PublicKey).Verify(tok)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(got).To(Equal(payloadstore.HashOwner(owner)))
	})
}

func TestPointerIgnitionConfig(t *testing.T) {
	t.Run("embeds the CA, per-payload path, token, and generation header", func(t *testing.T) {
		g := NewWithT(t)
		cfg := pointerIgnitionConfig([]byte("CA"), "tok-abc", "ign.example.com", "np-1", 3, nil)

		g.Expect(cfg.Ignition.Version).To(Equal("3.2.0"))
		g.Expect(cfg.Ignition.Security.TLS.CertificateAuthorities).To(HaveLen(1))
		g.Expect(cfg.Ignition.Config.Merge).To(HaveLen(1))
		g.Expect(cfg.Ignition.Proxy).To(BeZero(), "a cluster without proxy settings fetches directly")

		merge := cfg.Ignition.Config.Merge[0]
		g.Expect(*merge.Source).To(Equal("https://ign.example.com/ignition/np-1"), "per-payload path carries the CR name")

		headers := map[string]string{}
		for _, h := range merge.HTTPHeaders {
			headers[h.Name] = *h.Value
		}
		g.Expect(headers["Authorization"]).To(Equal("Bearer tok-abc"))
		g.Expect(headers[payloadstore.RolloutGenerationHeader]).To(Equal("3"), "static header selects the rollout generation")
	})

	t.Run("embeds the effective proxy settings so the first fetch goes through it", func(t *testing.T) {
		g := NewWithT(t)
		proxy := &configv1.Proxy{}
		proxy.Status = configv1.ProxyStatus{
			HTTPProxy:  "http://proxy.example.com:3128",
			HTTPSProxy: "https://proxy.example.com:3128",
			NoProxy:    ".example.com,10.0.0.0/16",
		}

		cfg := pointerIgnitionConfig([]byte("CA"), "tok-abc", "ign.example.com", "np-1", 3, proxy)

		g.Expect(cfg.Ignition.Proxy.HTTPProxy).To(HaveValue(Equal("http://proxy.example.com:3128")))
		g.Expect(cfg.Ignition.Proxy.HTTPSProxy).To(HaveValue(Equal("https://proxy.example.com:3128")))
		g.Expect(cfg.Ignition.Proxy.NoProxy).To(ConsistOf(
			ignitionapi.NoProxyItem(".example.com"),
			ignitionapi.NoProxyItem("10.0.0.0/16"),
		))
	})
}

func TestLoadECDSAPrivateKey(t *testing.T) {
	g := NewWithT(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	g.Expect(err).ToNot(HaveOccurred())
	der, err := x509.MarshalECPrivateKey(key)
	g.Expect(err).ToNot(HaveOccurred())
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})

	loaded, err := LoadECDSAPrivateKey(pemBytes)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(loaded.Equal(key)).To(BeTrue())

	_, err = LoadECDSAPrivateKey([]byte("not a key"))
	g.Expect(err).To(HaveOccurred())
}
