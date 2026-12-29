package ignitionpayload

import (
	"crypto/ecdsa"
	"fmt"
	"time"

	payloadstore "github.com/openshift/hypershift/support/ignitionpayload"

	"github.com/golang-jwt/jwt/v5"
)

// TokenMinter mints bearer tokens for node ignition fetches. The token authenticates the fetch and
// authorizes the owner (name-scope); it never identifies the payload (the request path + the
// rollout-generation header do), and it is never written to the PayloadStore or to status — it lives
// only inside the generator-authored userData Secret.
type TokenMinter interface {
	// Mint returns a signed bearer token scoped to owner, valid for ttl.
	Mint(owner payloadstore.OwnerRef, ttl time.Duration) (string, error)
}

// jwtMinter mints ES256-signed JWT bearer tokens. The serving tier holds only the matching public
// key and verifies signature, audience, and expiry statelessly.
type jwtMinter struct {
	key       *ecdsa.PrivateKey
	issuer    string
	audience  string
	clockSkew time.Duration
	now       func() time.Time
}

// LoadECDSAPrivateKey parses a PEM-encoded ECDSA private key (the generator's token-signing key).
func LoadECDSAPrivateKey(pemBytes []byte) (*ecdsa.PrivateKey, error) {
	key, err := jwt.ParseECPrivateKeyFromPEM(pemBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to parse ECDSA token-signing key: %w", err)
	}
	return key, nil
}

// NewJWTMinter builds a minter that signs tokens with the given ECDSA private key.
func NewJWTMinter(key *ecdsa.PrivateKey) *jwtMinter {
	return &jwtMinter{
		key:       key,
		issuer:    payloadstore.TokenIssuer,
		audience:  payloadstore.TokenAudience,
		clockSkew: payloadstore.DefaultTokenClockSkew,
		now:       time.Now,
	}
}

// Mint returns an ES256-signed JWT carrying the issuer, audience, the owner it is scoped to (the
// subject, a HashOwner of the owner so the control-plane namespace is never disclosed to the data
// plane), and iat/nbf/exp. It deliberately does NOT carry the rollout generation: the serving selector
// is an unsigned request input (see rolloutGenerationHeader).
func (m *jwtMinter) Mint(owner payloadstore.OwnerRef, ttl time.Duration) (string, error) {
	now := m.now()
	claims := jwt.MapClaims{
		"iss": m.issuer,
		"aud": m.audience,
		"sub": payloadstore.HashOwner(owner),
		"iat": now.Unix(),
		"nbf": now.Add(-m.clockSkew).Unix(),
		"exp": now.Add(ttl).Unix(),
	}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodES256, claims).SignedString(m.key)
	if err != nil {
		return "", fmt.Errorf("failed to sign ignition token: %w", err)
	}
	return signed, nil
}
