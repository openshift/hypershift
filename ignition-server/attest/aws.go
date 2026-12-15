package attest

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"strings"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
)

const (
	defaultAWSMaxDocumentAge = 24 * time.Hour
	awsClockSkewAllowance    = 5 * time.Minute
)

// AWSAttestorConfig configures offline EC2 IMDSv2 instance identity verification.
type AWSAttestorConfig struct {
	// RegionCerts maps AWS region names (e.g., "us-east-1") to AWS's public RSA-2048 signing certificate.
	RegionCerts map[string]*x509.Certificate
	// AllowedAccountID, if non-empty, restricts attestation to instances in this AWS account.
	AllowedAccountID string
	// AllowedRegion, if non-empty, restricts attestation to instances in this AWS region.
	AllowedRegion string
	// MaxDocumentAge bounds how old pendingTime may be relative to now. Defaults to 24h.
	MaxDocumentAge time.Duration
	clock          func() time.Time
}

// AWSProof is the proof payload submitted by EC2 workers from IMDSv2.
// RSA2048Signature is the base64-encoded (or PEM-wrapped) PKCS#7/CMS SignedData
// returned by http://169.254.169.254/latest/dynamic/instance-identity/rsa2048.
type AWSProof struct {
	Document         string `json:"document"`
	RSA2048Signature string `json:"rsa2048_signature"`
}

type awsInstanceIdentityDocument struct {
	AccountID        string `json:"accountId"`
	Architecture     string `json:"architecture"`
	AvailabilityZone string `json:"availabilityZone"`
	InstanceID       string `json:"instanceId"`
	InstanceType     string `json:"instanceType"`
	PendingTime      string `json:"pendingTime"`
	PrivateIP        string `json:"privateIp"`
	Region           string `json:"region"`
}

// AWSAttestor verifies EC2 IMDSv2 RSA-2048 PKCS#7/CMS instance identity documents
// completely locally with zero outbound AWS API calls.
type AWSAttestor struct {
	regionCerts      map[string]*x509.Certificate
	allowedAccountID string
	allowedRegion    string
	maxDocumentAge   time.Duration
	now              func() time.Time
}

var _ NodeAttestor = (*AWSAttestor)(nil)

// NewAWSAttestor constructs an AWSAttestor from cfg.
func NewAWSAttestor(cfg AWSAttestorConfig) *AWSAttestor {
	maxAge := cfg.MaxDocumentAge
	if maxAge <= 0 {
		maxAge = defaultAWSMaxDocumentAge
	}
	clock := cfg.clock
	if clock == nil {
		clock = time.Now
	}
	certsCopy := make(map[string]*x509.Certificate, len(cfg.RegionCerts))
	for k, v := range cfg.RegionCerts {
		certsCopy[k] = v
	}
	return &AWSAttestor{
		regionCerts:      certsCopy,
		allowedAccountID: cfg.AllowedAccountID,
		allowedRegion:    cfg.AllowedRegion,
		maxDocumentAge:   maxAge,
		now:              clock,
	}
}

// Platform returns hyperv1.AWSPlatform.
func (a *AWSAttestor) Platform() hyperv1.PlatformType {
	return hyperv1.AWSPlatform
}

// Verify checks the EC2 IMDSv2 /rsa2048 PKCS#7/CMS SignedData signature over the raw instance
// identity document, validates region/account/freshness constraints, and returns a VerifiedIdentity.
func (a *AWSAttestor) Verify(_ context.Context, req VerifyRequest) (*VerifiedIdentity, error) {
	var proof AWSProof
	if err := json.Unmarshal(req.RawProof, &proof); err != nil {
		return nil, fmt.Errorf("%w: failed to unmarshal AWS proof: %w", ErrInvalidProof, err)
	}
	if proof.Document == "" || strings.TrimSpace(proof.RSA2048Signature) == "" {
		return nil, fmt.Errorf("%w: AWS proof requires document and rsa2048_signature", ErrInvalidProof)
	}

	var doc awsInstanceIdentityDocument
	if err := json.Unmarshal([]byte(proof.Document), &doc); err != nil {
		return nil, fmt.Errorf("%w: failed to parse EC2 instance identity document: %w", ErrInvalidProof, err)
	}
	if doc.InstanceID == "" || doc.Region == "" || doc.AvailabilityZone == "" {
		return nil, fmt.Errorf("%w: EC2 identity document missing required fields", ErrInvalidProof)
	}

	cert, ok := a.regionCerts[doc.Region]
	if !ok || cert == nil {
		return nil, fmt.Errorf("%w: no trusted AWS EC2 signing certificate for region %q", ErrUntrustedSigner, doc.Region)
	}

	pkcs7Bytes, err := decodeAWSRSA2048Proof(proof.RSA2048Signature)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid rsa2048 PKCS#7 encoding: %w", ErrInvalidProof, err)
	}

	if err := verifyCMSPKCS7(pkcs7Bytes, []byte(proof.Document), cert); err != nil {
		return nil, err
	}

	if a.allowedRegion != "" && doc.Region != a.allowedRegion {
		return nil, fmt.Errorf("%w: EC2 region %q does not match allowed region %q", ErrInvalidProof, doc.Region, a.allowedRegion)
	}
	if a.allowedAccountID != "" && doc.AccountID != a.allowedAccountID {
		return nil, fmt.Errorf("%w: EC2 accountId %q does not match allowed account %q", ErrInvalidProof, doc.AccountID, a.allowedAccountID)
	}

	var pendingTime time.Time
	if doc.PendingTime != "" {
		pendingTime, err = time.Parse(time.RFC3339, doc.PendingTime)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid pendingTime %q: %w", ErrInvalidProof, doc.PendingTime, err)
		}
		now := a.now().UTC()
		if now.Sub(pendingTime) > a.maxDocumentAge {
			return nil, fmt.Errorf("%w: EC2 document pendingTime %s exceeds max age %s", ErrExpiredProof, pendingTime.Format(time.RFC3339), a.maxDocumentAge)
		}
		if pendingTime.After(now.Add(awsClockSkewAllowance)) {
			return nil, fmt.Errorf("%w: EC2 document pendingTime %s is in the future", ErrInvalidProof, pendingTime.Format(time.RFC3339))
		}
	}

	var earlyBootHostname string
	if doc.PrivateIP != "" {
		earlyBootHostname = "ip-" + strings.ReplaceAll(doc.PrivateIP, ".", "-")
	}

	return &VerifiedIdentity{
		Platform:         hyperv1.AWSPlatform,
		InstanceID:       doc.InstanceID,
		AccountOrProject: doc.AccountID,
		Region:           doc.Region,
		Zone:             doc.AvailabilityZone,
		ProviderIDCandidates: []string{
			fmt.Sprintf("aws:///%s/%s", doc.AvailabilityZone, doc.InstanceID),
		},
		EarlyBootHostname: earlyBootHostname,
		AllowedFQDNSuffixes: []string{
			".ec2.internal",
			"." + strings.ToLower(doc.Region) + ".compute.internal",
		},
		IssuedAt: pendingTime,
	}, nil
}

// decodeAWSRSA2048Proof decodes either PEM-wrapped PKCS#7 ("-----BEGIN PKCS7-----")
// or raw base64 (as returned directly by EC2 IMDS /latest/dynamic/instance-identity/rsa2048).
func decodeAWSRSA2048Proof(raw string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "-----BEGIN") {
		block, _ := pem.Decode([]byte(trimmed))
		if block == nil || len(block.Bytes) == 0 {
			return nil, fmt.Errorf("failed to decode PEM PKCS#7 block")
		}
		return block.Bytes, nil
	}
	clean := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, trimmed)
	return base64.StdEncoding.DecodeString(clean)
}
