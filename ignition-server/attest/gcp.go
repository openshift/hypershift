package attest

import (
	"context"
	"crypto"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/golang-jwt/jwt/v5"
)

const (
	defaultGCPIssuer                = "https://accounts.google.com"
	defaultGCPJWKSURL               = "https://www.googleapis.com/oauth2/v3/certs"
	defaultJWKSTTL                  = 1 * time.Hour
	defaultJWKSMinRefreshBackoff    = 1 * time.Minute
	defaultJWKSFailedRefreshBackoff = 5 * time.Second
	defaultJWKSFetchTimeout         = 10 * time.Second
)

type gcpKeyProvider func(ctx context.Context, kid string) (crypto.PublicKey, error)

// GCPAttestorConfig configures GCE instance identity JWT verification.
type GCPAttestorConfig struct {
	// ExpectedAudience must match the JWT "aud" claim. It must be server-owned
	// (e.g. derived from the HostedControlPlane identifier) rather than caller-supplied.
	ExpectedAudience string
	// AllowedProjectID, if non-empty, restricts attestation to instances in this GCP project.
	AllowedProjectID string
	allowedIssuer    string
	keyProvider      gcpKeyProvider
	jwksURL          string
	httpClient       *http.Client
	clock            func() time.Time
	minJWKSRefresh   time.Duration
}

// GCPProof is the proof payload submitted by GCE workers from the metadata server.
type GCPProof struct {
	IdentityToken string `json:"identity_token"`
}

type gcpIdentityClaims struct {
	jwt.RegisteredClaims
	Google struct {
		ComputeEngine struct {
			InstanceID   string `json:"instance_id"`
			InstanceName string `json:"instance_name"`
			ProjectID    string `json:"project_id"`
			Zone         string `json:"zone"`
		} `json:"compute_engine"`
	} `json:"google"`
}

// GCPAttestor verifies GCE signed RS256 instance identity JWTs.
type GCPAttestor struct {
	expectedAudience string
	issuer           string
	allowedProjectID string
	keyProvider      gcpKeyProvider
	now              func() time.Time
}

var _ NodeAttestor = (*GCPAttestor)(nil)

// NewGCPAttestor constructs a GCPAttestor from cfg.
func NewGCPAttestor(cfg GCPAttestorConfig) *GCPAttestor {
	issuer := cfg.allowedIssuer
	if issuer == "" {
		issuer = defaultGCPIssuer
	}
	clock := cfg.clock
	if clock == nil {
		clock = time.Now
	}
	kp := cfg.keyProvider
	if kp == nil {
		jwksURL := cfg.jwksURL
		if jwksURL == "" {
			jwksURL = defaultGCPJWKSURL
		}
		httpClient := cfg.httpClient
		if httpClient == nil {
			httpClient = &http.Client{Timeout: 10 * time.Second}
		}
		minRefresh := cfg.minJWKSRefresh
		if minRefresh <= 0 {
			minRefresh = defaultJWKSMinRefreshBackoff
		}
		kp = newCachedJWKSProvider(jwksURL, httpClient, clock, minRefresh)
	}
	return &GCPAttestor{
		expectedAudience: strings.TrimSpace(cfg.ExpectedAudience),
		issuer:           issuer,
		allowedProjectID: cfg.AllowedProjectID,
		keyProvider:      kp,
		now:              clock,
	}
}

// Platform returns hyperv1.GCPPlatform.
func (a *GCPAttestor) Platform() hyperv1.PlatformType {
	return hyperv1.GCPPlatform
}

// Verify parses and cryptographically verifies the GCE RS256 identity JWT and extracts the
// compute_engine claims.
func (a *GCPAttestor) Verify(ctx context.Context, req VerifyRequest) (*VerifiedIdentity, error) {
	var proof GCPProof
	if err := json.Unmarshal(req.RawProof, &proof); err != nil {
		return nil, fmt.Errorf("%w: failed to unmarshal GCP proof: %w", ErrInvalidProof, err)
	}
	if strings.TrimSpace(proof.IdentityToken) == "" {
		return nil, fmt.Errorf("%w: GCP proof requires identity_token", ErrInvalidProof)
	}

	expectedAud := a.expectedAudience
	if expectedAud == "" {
		expectedAud = strings.TrimSpace(req.ExpectedAudience)
	}
	if expectedAud == "" {
		return nil, fmt.Errorf("%w: expected audience must be configured for GCP attestation", ErrInvalidProof)
	}

	var claims gcpIdentityClaims
	var keyErr error

	parserOpts := []jwt.ParserOption{
		jwt.WithValidMethods([]string{jwt.SigningMethodRS256.Alg()}),
		jwt.WithTimeFunc(a.now),
		jwt.WithIssuer(a.issuer),
		jwt.WithAudience(expectedAud),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
	}

	token, err := jwt.ParseWithClaims(proof.IdentityToken, &claims, func(tok *jwt.Token) (any, error) {
		kid, _ := tok.Header["kid"].(string)
		if kid == "" {
			keyErr = fmt.Errorf("%w: missing kid header in GCE identity token", ErrUntrustedSigner)
			return nil, keyErr
		}
		pub, err := a.keyProvider(ctx, kid)
		if err != nil {
			keyErr = err
			return nil, err
		}
		return pub, nil
	}, parserOpts...)
	if err != nil {
		if keyErr != nil && (errors.Is(keyErr, ErrUntrustedSigner) || errors.Is(keyErr, ErrAttestorUnavailable)) {
			return nil, keyErr
		}
		if errors.Is(err, jwt.ErrTokenExpired) || errors.Is(err, jwt.ErrTokenNotValidYet) {
			return nil, fmt.Errorf("%w: %w", ErrExpiredProof, err)
		}
		return nil, fmt.Errorf("%w: GCE identity token verification failed: %w", ErrInvalidProof, err)
	}
	if !token.Valid {
		return nil, fmt.Errorf("%w: GCE identity token is invalid", ErrInvalidProof)
	}

	ce := claims.Google.ComputeEngine
	if ce.InstanceName == "" || ce.ProjectID == "" || ce.Zone == "" {
		return nil, fmt.Errorf("%w: GCE identity token missing compute_engine claims", ErrInvalidProof)
	}
	if a.allowedProjectID != "" && ce.ProjectID != a.allowedProjectID {
		return nil, fmt.Errorf("%w: GCE project %q does not match allowed project %q", ErrInvalidProof, ce.ProjectID, a.allowedProjectID)
	}

	if claims.IssuedAt == nil || claims.IssuedAt.Time.IsZero() {
		return nil, fmt.Errorf("%w: GCE identity token missing required iat claim", ErrInvalidProof)
	}
	issuedAt := claims.IssuedAt.Time

	lowerProject := strings.ToLower(ce.ProjectID)
	lowerZone := strings.ToLower(ce.Zone)

	return &VerifiedIdentity{
		Platform:         hyperv1.GCPPlatform,
		InstanceID:       ce.InstanceName,
		AccountOrProject: ce.ProjectID,
		Zone:             ce.Zone,
		Hostname:         ce.InstanceName,
		ProviderIDCandidates: []string{
			fmt.Sprintf("gce://%s/%s/%s", ce.ProjectID, ce.Zone, ce.InstanceName),
		},
		AllowedFQDNSuffixes: []string{
			fmt.Sprintf(".c.%s.internal", lowerProject),
			fmt.Sprintf(".%s.c.%s.internal", lowerZone, lowerProject),
		},
		IssuedAt: issuedAt,
	}, nil
}

type jwksDocument struct {
	Keys []struct {
		Kid string `json:"kid"`
		Kty string `json:"kty"`
		N   string `json:"n"`
		E   string `json:"e"`
	} `json:"keys"`
}

type jwksRefreshCall struct {
	done chan struct{}
	keys map[string]*rsa.PublicKey
	err  error
}

func fetchJWKSKeys(ctx context.Context, httpClient *http.Client, jwksURL string) (map[string]*rsa.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, jwksURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("JWKS endpoint %s returned status %d", jwksURL, resp.StatusCode)
	}

	var doc jwksDocument
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return nil, err
	}

	parsed := make(map[string]*rsa.PublicKey, len(doc.Keys))
	for _, k := range doc.Keys {
		if k.Kty != "RSA" || k.Kid == "" || k.N == "" || k.E == "" {
			continue
		}
		nBytes, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil {
			continue
		}
		eBytes, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil {
			continue
		}
		e := new(big.Int).SetBytes(eBytes)
		if !e.IsInt64() {
			continue
		}
		parsed[k.Kid] = &rsa.PublicKey{
			N: new(big.Int).SetBytes(nBytes),
			E: int(e.Int64()),
		}
	}

	return parsed, nil
}

func newCachedJWKSProvider(jwksURL string, httpClient *http.Client, clock func() time.Time, minRefreshInterval time.Duration) gcpKeyProvider {
	var (
		mu               sync.RWMutex
		keys             map[string]*rsa.PublicKey
		expiresAt        time.Time
		lastRefreshAt    time.Time
		failedRetryUntil time.Time
		lastRefreshErr   error
		inFlight         *jwksRefreshCall
	)

	failedBackoff := defaultJWKSFailedRefreshBackoff
	if minRefreshInterval > 0 && minRefreshInterval < failedBackoff {
		failedBackoff = minRefreshInterval
	}
	fetchTimeout := httpClient.Timeout
	if fetchTimeout <= 0 {
		fetchTimeout = defaultJWKSFetchTimeout
	}

	return func(ctx context.Context, kid string) (crypto.PublicKey, error) {
		// Fast path: serve valid cached keys immediately without blocking on any refresh or backoff.
		mu.RLock()
		if keys != nil && clock().Before(expiresAt) {
			if k, ok := keys[kid]; ok {
				mu.RUnlock()
				return k, nil
			}
		}
		mu.RUnlock()

		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("%w: context canceled before Google JWKS refresh: %w", ErrAttestorUnavailable, err)
		}

		// Coalesce concurrent refreshes into a single shared in-flight call that callers can wait on
		// with context cancellation, rate-limit unknown-kid refreshes, and back off failed refreshes.
		mu.Lock()
		now := clock()
		if keys != nil && now.Before(expiresAt) {
			if k, ok := keys[kid]; ok {
				mu.Unlock()
				return k, nil
			}
			if !lastRefreshAt.IsZero() && now.Sub(lastRefreshAt) < minRefreshInterval {
				mu.Unlock()
				return nil, fmt.Errorf("%w: unknown Google signing key id %q", ErrUntrustedSigner, kid)
			}
		}
		call := inFlight
		if call == nil {
			if !failedRetryUntil.IsZero() && now.Before(failedRetryUntil) {
				err := lastRefreshErr
				mu.Unlock()
				return nil, fmt.Errorf("%w: Google JWKS refresh backing off after error: %w", ErrAttestorUnavailable, err)
			}
			call = &jwksRefreshCall{done: make(chan struct{})}
			inFlight = call
			go func() {
				fetchCtx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
				defer cancel()
				updated, err := fetchJWKSKeys(fetchCtx, httpClient, jwksURL)
				finishedAt := clock()

				mu.Lock()
				if err != nil {
					failedRetryUntil = finishedAt.Add(failedBackoff)
					lastRefreshErr = err
					call.err = err
				} else {
					keys = updated
					expiresAt = finishedAt.Add(defaultJWKSTTL)
					lastRefreshAt = finishedAt
					failedRetryUntil = time.Time{}
					lastRefreshErr = nil
					call.keys = updated
				}
				inFlight = nil
				close(call.done)
				mu.Unlock()
			}()
		}
		mu.Unlock()

		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w: context canceled waiting for Google JWKS refresh: %w", ErrAttestorUnavailable, ctx.Err())
		case <-call.done:
		}
		if call.err != nil {
			return nil, fmt.Errorf("%w: failed to fetch Google JWKS: %w", ErrAttestorUnavailable, call.err)
		}
		k, ok := call.keys[kid]
		if !ok {
			return nil, fmt.Errorf("%w: unknown Google signing key id %q", ErrUntrustedSigner, kid)
		}
		return k, nil
	}
}
