package attest

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/golang-jwt/jwt/v5"
)

func TestGCPAttestor_Verify(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	trustedKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("failed to generate key: %v", err)
	}
	untrustedKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("failed to generate untrusted key: %v", err)
	}

	signJWT := func(key *rsa.PrivateKey, kid string, claims jwt.MapClaims) string {
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
		tok.Header["kid"] = kid
		signed, err := tok.SignedString(key)
		if err != nil {
			t.Fatalf("failed to sign jwt: %v", err)
		}
		return signed
	}

	keyProvider := func(_ context.Context, kid string) (crypto.PublicKey, error) {
		if kid == "google-key-1" {
			return &trustedKey.PublicKey, nil
		}
		return nil, ErrUntrustedSigner
	}

	baseClaims := func(exp time.Time, aud, iss, projectID string) jwt.MapClaims {
		return jwt.MapClaims{
			"iss": iss,
			"aud": aud,
			"sub": "11223344556677889900",
			"iat": now.Add(-2 * time.Minute).Unix(),
			"exp": exp.Unix(),
			"google": map[string]any{
				"compute_engine": map[string]any{
					"instance_id":   "1234567890123456789",
					"instance_name": "worker-gcp-us-central1-a-0",
					"project_id":    projectID,
					"zone":          "us-central1-a",
				},
			},
		}
	}

	tests := []struct {
		name      string
		cfg       GCPAttestorConfig
		token     string
		expectErr error
		verify    func(g Gomega, id *VerifiedIdentity)
	}{
		{
			name: "When given a valid GCE identity JWT signed by a trusted key, it should return the verified GCP identity",
			cfg: GCPAttestorConfig{
				ExpectedAudience: "https://ignition.cluster.example.com/attest",
				AllowedProjectID: "my-gcp-project",
				keyProvider:      keyProvider,
				clock:            func() time.Time { return now },
			},
			token: signJWT(trustedKey, "google-key-1", baseClaims(now.Add(15*time.Minute), "https://ignition.cluster.example.com/attest", defaultGCPIssuer, "my-gcp-project")),
			verify: func(g Gomega, id *VerifiedIdentity) {
				g.Expect(id.Platform).To(Equal(hyperv1.GCPPlatform))
				g.Expect(id.InstanceID).To(Equal("worker-gcp-us-central1-a-0"))
				g.Expect(id.AccountOrProject).To(Equal("my-gcp-project"))
				g.Expect(id.Zone).To(Equal("us-central1-a"))
				g.Expect(id.Hostname).To(Equal("worker-gcp-us-central1-a-0"))
				g.Expect(id.AllowedFQDNSuffixes).To(ConsistOf(".c.my-gcp-project.internal", ".us-central1-a.c.my-gcp-project.internal"))
				g.Expect(id.ProviderIDCandidates).To(ContainElement("gce://my-gcp-project/us-central1-a/worker-gcp-us-central1-a-0"))
			},
		},
		{
			name: "When the JWT is expired, it should reject with ErrExpiredProof",
			cfg: GCPAttestorConfig{
				ExpectedAudience: "https://ignition.cluster.example.com/attest",
				keyProvider:      keyProvider,
				clock:            func() time.Time { return now },
			},
			token:     signJWT(trustedKey, "google-key-1", baseClaims(now.Add(-5*time.Minute), "https://ignition.cluster.example.com/attest", defaultGCPIssuer, "my-gcp-project")),
			expectErr: ErrExpiredProof,
		},
		{
			name: "When the JWT audience does not match, it should reject with ErrInvalidProof",
			cfg: GCPAttestorConfig{
				ExpectedAudience: "https://ignition.cluster.example.com/attest",
				keyProvider:      keyProvider,
				clock:            func() time.Time { return now },
			},
			token:     signJWT(trustedKey, "google-key-1", baseClaims(now.Add(15*time.Minute), "https://wrong.example.com/attest", defaultGCPIssuer, "my-gcp-project")),
			expectErr: ErrInvalidProof,
		},
		{
			name: "When the JWT is signed with an untrusted key, it should reject with ErrInvalidProof",
			cfg: GCPAttestorConfig{
				ExpectedAudience: "https://ignition.cluster.example.com/attest",
				keyProvider:      keyProvider,
				clock:            func() time.Time { return now },
			},
			token:     signJWT(untrustedKey, "google-key-1", baseClaims(now.Add(15*time.Minute), "https://ignition.cluster.example.com/attest", defaultGCPIssuer, "my-gcp-project")),
			expectErr: ErrInvalidProof,
		},
		{
			name: "When the JWT kid is unknown, it should reject with ErrUntrustedSigner",
			cfg: GCPAttestorConfig{
				ExpectedAudience: "https://ignition.cluster.example.com/attest",
				keyProvider:      keyProvider,
				clock:            func() time.Time { return now },
			},
			token:     signJWT(trustedKey, "unknown-kid", baseClaims(now.Add(15*time.Minute), "https://ignition.cluster.example.com/attest", defaultGCPIssuer, "my-gcp-project")),
			expectErr: ErrUntrustedSigner,
		},
		{
			name: "When project_id does not match AllowedProjectID, it should reject with ErrInvalidProof",
			cfg: GCPAttestorConfig{
				ExpectedAudience: "https://ignition.cluster.example.com/attest",
				AllowedProjectID: "expected-project",
				keyProvider:      keyProvider,
				clock:            func() time.Time { return now },
			},
			token:     signJWT(trustedKey, "google-key-1", baseClaims(now.Add(15*time.Minute), "https://ignition.cluster.example.com/attest", defaultGCPIssuer, "other-project")),
			expectErr: ErrInvalidProof,
		},
		{
			name: "When the JWT omits the iat claim, it should reject with ErrInvalidProof",
			cfg: GCPAttestorConfig{
				ExpectedAudience: "https://ignition.cluster.example.com/attest",
				keyProvider:      keyProvider,
				clock:            func() time.Time { return now },
			},
			token: func() string {
				claims := baseClaims(now.Add(15*time.Minute), "https://ignition.cluster.example.com/attest", defaultGCPIssuer, "my-gcp-project")
				delete(claims, "iat")
				return signJWT(trustedKey, "google-key-1", claims)
			}(),
			expectErr: ErrInvalidProof,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			attestor := NewGCPAttestor(tc.cfg)
			g.Expect(attestor.Platform()).To(Equal(hyperv1.GCPPlatform))

			raw, err := json.Marshal(GCPProof{IdentityToken: tc.token})
			g.Expect(err).ToNot(HaveOccurred())

			id, err := attestor.Verify(context.Background(), VerifyRequest{RawProof: raw})
			if tc.expectErr != nil {
				g.Expect(err).To(HaveOccurred())
				g.Expect(errors.Is(err, tc.expectErr)).To(BeTrue(), "expected %v, got %v", tc.expectErr, err)
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			tc.verify(g, id)
		})
	}

	t.Run("When ExpectedAudience is provided via VerifyRequest, it should enforce the dynamic audience", func(t *testing.T) {
		g := NewWithT(t)
		attestor := NewGCPAttestor(GCPAttestorConfig{
			keyProvider: keyProvider,
			clock:       func() time.Time { return now },
		})

		rawGood, err := json.Marshal(GCPProof{
			IdentityToken: signJWT(trustedKey, "google-key-1", baseClaims(now.Add(15*time.Minute), "https://dynamic.example.com/attest", defaultGCPIssuer, "my-gcp-project")),
		})
		g.Expect(err).ToNot(HaveOccurred())

		id, err := attestor.Verify(context.Background(), VerifyRequest{
			RawProof:         rawGood,
			ExpectedAudience: "https://dynamic.example.com/attest",
		})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(id.InstanceID).To(Equal("worker-gcp-us-central1-a-0"))

		_, err = attestor.Verify(context.Background(), VerifyRequest{
			RawProof:         rawGood,
			ExpectedAudience: "https://other.example.com/attest",
		})
		g.Expect(err).To(HaveOccurred())
		g.Expect(errors.Is(err, ErrInvalidProof)).To(BeTrue())
	})

	t.Run("When neither config nor request specifies an expected audience, it should fail closed with ErrInvalidProof", func(t *testing.T) {
		g := NewWithT(t)
		attestor := NewGCPAttestor(GCPAttestorConfig{
			keyProvider: keyProvider,
			clock:       func() time.Time { return now },
		})

		rawGood, err := json.Marshal(GCPProof{
			IdentityToken: signJWT(trustedKey, "google-key-1", baseClaims(now.Add(15*time.Minute), "https://any.example.com", defaultGCPIssuer, "my-gcp-project")),
		})
		g.Expect(err).ToNot(HaveOccurred())

		_, err = attestor.Verify(context.Background(), VerifyRequest{RawProof: rawGood})
		g.Expect(err).To(HaveOccurred())
		g.Expect(errors.Is(err, ErrInvalidProof)).To(BeTrue())
	})

	t.Run("When using the cached JWKS provider, it should cache keys, rate-limit unknown-kid refreshes, and refresh on key rotation after backoff", func(t *testing.T) {
		g := NewWithT(t)
		key1, err := rsa.GenerateKey(rand.Reader, 2048)
		g.Expect(err).ToNot(HaveOccurred())
		key2, err := rsa.GenerateKey(rand.Reader, 2048)
		g.Expect(err).ToNot(HaveOccurred())

		currentTime := now
		var fetches atomic.Int32
		var rotated atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fetches.Add(1)
			pub := &key1.PublicKey
			kid := "kid-1"
			if rotated.Load() {
				pub = &key2.PublicKey
				kid = "kid-2"
			}
			doc := map[string]any{
				"keys": []map[string]string{
					{
						"kid": kid,
						"kty": "RSA",
						"n":   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
						"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
					},
				},
			}
			_ = json.NewEncoder(w).Encode(doc)
		}))
		defer srv.Close()

		attestor := NewGCPAttestor(GCPAttestorConfig{
			ExpectedAudience: "https://hypershift.openshift.io/attest/cluster-123",
			jwksURL:          srv.URL,
			httpClient:       srv.Client(),
			clock:            func() time.Time { return currentTime },
			minJWKSRefresh:   time.Minute,
		})

		raw1, _ := json.Marshal(GCPProof{
			IdentityToken: signJWT(key1, "kid-1", baseClaims(now.Add(15*time.Minute), "https://hypershift.openshift.io/attest/cluster-123", defaultGCPIssuer, "my-gcp-project")),
		})
		_, err = attestor.Verify(context.Background(), VerifyRequest{RawProof: raw1})
		g.Expect(err).ToNot(HaveOccurred())
		_, err = attestor.Verify(context.Background(), VerifyRequest{RawProof: raw1})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(fetches.Load()).To(Equal(int32(1)), "expected JWKS to be served from cache on second verification")

		// Unknown kid within minJWKSRefresh backoff must NOT hammer upstream JWKS endpoint.
		for range 5 {
			rawBogus, _ := json.Marshal(GCPProof{
				IdentityToken: signJWT(key2, "bogus-kid", baseClaims(now.Add(15*time.Minute), "https://hypershift.openshift.io/attest/cluster-123", defaultGCPIssuer, "my-gcp-project")),
			})
			_, err = attestor.Verify(context.Background(), VerifyRequest{RawProof: rawBogus})
			g.Expect(err).To(HaveOccurred())
			g.Expect(errors.Is(err, ErrUntrustedSigner)).To(BeTrue())
		}
		g.Expect(fetches.Load()).To(Equal(int32(1)), "expected unknown kid storms within backoff window not to trigger upstream JWKS fetches")

		// Advance clock past minJWKSRefresh and rotate key; unknown kid now triggers a cache refresh.
		currentTime = currentTime.Add(2 * time.Minute)
		rotated.Store(true)
		raw2, _ := json.Marshal(GCPProof{
			IdentityToken: signJWT(key2, "kid-2", baseClaims(now.Add(15*time.Minute), "https://hypershift.openshift.io/attest/cluster-123", defaultGCPIssuer, "my-gcp-project")),
		})
		_, err = attestor.Verify(context.Background(), VerifyRequest{RawProof: raw2})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(fetches.Load()).To(Equal(int32(2)), "expected JWKS cache refresh on key rotation after backoff")
	})

	t.Run("When Google JWKS is unavailable, it should return retryable ErrAttestorUnavailable, back off failed refreshes, preserve valid cached keys, and recover after retry window", func(t *testing.T) {
		g := NewWithT(t)
		key1, err := rsa.GenerateKey(rand.Reader, 2048)
		g.Expect(err).ToNot(HaveOccurred())
		key2, err := rsa.GenerateKey(rand.Reader, 2048)
		g.Expect(err).ToNot(HaveOccurred())

		currentTime := now
		var fetches atomic.Int32
		var failUpstream atomic.Bool
		failUpstream.Store(true)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fetches.Add(1)
			if failUpstream.Load() {
				http.Error(w, "upstream overloaded", http.StatusServiceUnavailable)
				return
			}
			doc := map[string]any{
				"keys": []map[string]string{
					{
						"kid": "kid-1",
						"kty": "RSA",
						"n":   base64.RawURLEncoding.EncodeToString(key1.PublicKey.N.Bytes()),
						"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key1.PublicKey.E)).Bytes()),
					},
				},
			}
			_ = json.NewEncoder(w).Encode(doc)
		}))
		defer srv.Close()

		attestor := NewGCPAttestor(GCPAttestorConfig{
			ExpectedAudience: "https://hypershift.openshift.io/attest/cluster-123",
			jwksURL:          srv.URL,
			httpClient:       srv.Client(),
			clock:            func() time.Time { return currentTime },
			minJWKSRefresh:   time.Minute,
		})

		raw1, _ := json.Marshal(GCPProof{
			IdentityToken: signJWT(key1, "kid-1", baseClaims(now.Add(15*time.Minute), "https://hypershift.openshift.io/attest/cluster-123", defaultGCPIssuer, "my-gcp-project")),
		})

		// First call fails with 503 -> must return ErrAttestorUnavailable (not ErrUntrustedSigner).
		_, err = attestor.Verify(context.Background(), VerifyRequest{RawProof: raw1})
		g.Expect(err).To(HaveOccurred())
		g.Expect(errors.Is(err, ErrAttestorUnavailable)).To(BeTrue(), "expected ErrAttestorUnavailable, got %v", err)
		g.Expect(errors.Is(err, ErrUntrustedSigner)).To(BeFalse())
		g.Expect(fetches.Load()).To(Equal(int32(1)))

		// Subsequent calls within failed-refresh backoff window reuse the error without hammering upstream.
		for range 3 {
			_, err = attestor.Verify(context.Background(), VerifyRequest{RawProof: raw1})
			g.Expect(errors.Is(err, ErrAttestorUnavailable)).To(BeTrue())
		}
		g.Expect(fetches.Load()).To(Equal(int32(1)), "expected failed JWKS refresh backoff to prevent repeated upstream fetches")

		// Advance clock past failed-refresh backoff and restore upstream; verification succeeds.
		currentTime = currentTime.Add(defaultJWKSFailedRefreshBackoff + time.Second)
		failUpstream.Store(false)
		_, err = attestor.Verify(context.Background(), VerifyRequest{RawProof: raw1})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(fetches.Load()).To(Equal(int32(2)))

		// Trigger a failed refresh for an unknown kid after minJWKSRefresh; cached valid key must still work immediately.
		currentTime = currentTime.Add(2 * time.Minute)
		failUpstream.Store(true)
		rawUnknown, _ := json.Marshal(GCPProof{
			IdentityToken: signJWT(key2, "kid-missing", baseClaims(now.Add(15*time.Minute), "https://hypershift.openshift.io/attest/cluster-123", defaultGCPIssuer, "my-gcp-project")),
		})
		_, err = attestor.Verify(context.Background(), VerifyRequest{RawProof: rawUnknown})
		g.Expect(errors.Is(err, ErrAttestorUnavailable)).To(BeTrue())
		g.Expect(fetches.Load()).To(Equal(int32(3)))

		// Still-valid cached key kid-1 continues to verify immediately during the failed-refresh backoff window.
		_, err = attestor.Verify(context.Background(), VerifyRequest{RawProof: raw1})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(fetches.Load()).To(Equal(int32(3)))
	})

	t.Run("When a second request is canceled while JWKS refresh is in flight, it should stop waiting immediately", func(t *testing.T) {
		g := NewWithT(t)
		key1, err := rsa.GenerateKey(rand.Reader, 2048)
		g.Expect(err).ToNot(HaveOccurred())

		fetchStarted := make(chan struct{}, 1)
		releaseFetch := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			select {
			case fetchStarted <- struct{}{}:
			default:
			}
			<-releaseFetch
			doc := map[string]any{
				"keys": []map[string]string{
					{
						"kid": "kid-1",
						"kty": "RSA",
						"n":   base64.RawURLEncoding.EncodeToString(key1.PublicKey.N.Bytes()),
						"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key1.PublicKey.E)).Bytes()),
					},
				},
			}
			_ = json.NewEncoder(w).Encode(doc)
		}))
		defer srv.Close()

		attestor := NewGCPAttestor(GCPAttestorConfig{
			ExpectedAudience: "https://hypershift.openshift.io/attest/cluster-123",
			jwksURL:          srv.URL,
			httpClient:       srv.Client(),
			clock:            func() time.Time { return now },
		})

		raw1, _ := json.Marshal(GCPProof{
			IdentityToken: signJWT(key1, "kid-1", baseClaims(now.Add(15*time.Minute), "https://hypershift.openshift.io/attest/cluster-123", defaultGCPIssuer, "my-gcp-project")),
		})

		firstDone := make(chan error, 1)
		go func() {
			_, verifyErr := attestor.Verify(context.Background(), VerifyRequest{RawProof: raw1})
			firstDone <- verifyErr
		}()

		<-fetchStarted

		waiterCtx, cancelWaiter := context.WithCancel(context.Background())
		waiterDone := make(chan error, 1)
		go func() {
			_, verifyErr := attestor.Verify(waiterCtx, VerifyRequest{RawProof: raw1})
			waiterDone <- verifyErr
		}()

		cancelWaiter()
		select {
		case waiterErr := <-waiterDone:
			g.Expect(waiterErr).To(HaveOccurred())
			g.Expect(errors.Is(waiterErr, ErrAttestorUnavailable)).To(BeTrue(), "expected ErrAttestorUnavailable, got %v", waiterErr)
			g.Expect(errors.Is(waiterErr, context.Canceled)).To(BeTrue())
		case <-time.After(2 * time.Second):
			close(releaseFetch)
			t.Fatal("canceled waiter remained blocked waiting for in-flight JWKS refresh")
		}

		close(releaseFetch)
		g.Expect(<-firstDone).ToNot(HaveOccurred())
	})
}
