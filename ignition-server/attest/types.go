package attest

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
)

var (
	// ErrInvalidProof indicates the attestation proof is malformed or fails cryptographic verification.
	ErrInvalidProof = errors.New("invalid attestation proof")
	// ErrExpiredProof indicates the attestation proof is outside its allowed validity window.
	ErrExpiredProof = errors.New("attestation proof expired")
	// ErrUntrustedSigner indicates the signing certificate or key does not chain to a trusted authority.
	ErrUntrustedSigner = errors.New("untrusted attestation signer")
	// ErrMachineNotFound indicates no active CAPI Machine matches the verified instance identity.
	ErrMachineNotFound = errors.New("matching CAPI machine not found")
	// ErrMachineDeleting indicates the matched CAPI Machine is marked for deletion.
	ErrMachineDeleting = errors.New("matching CAPI machine is deleting")
	// ErrNodeNameMismatch indicates the claimed node name does not match the CAPI Machine's authoritative identity.
	ErrNodeNameMismatch = errors.New("claimed node name does not match CAPI machine")
	// ErrNodePoolMismatch indicates the bearer token's NodePool does not match the attested CAPI Machine's NodePool.
	ErrNodePoolMismatch = errors.New("bearer token NodePool does not match CAPI machine NodePool")
	// ErrReplayDetected indicates an attestation certificate was already issued for this Machine UID.
	ErrReplayDetected = errors.New("attestation replay detected for machine")
	// ErrUnsupportedPlatform indicates no NodeAttestor is registered for the requested platform.
	ErrUnsupportedPlatform = errors.New("unsupported attestation platform")
	// ErrInvalidCSR indicates the client-provided PKCS#10 CSR is malformed or fails signature verification.
	ErrInvalidCSR = errors.New("invalid certificate signing request")
	// ErrAttestorUnavailable indicates a temporary upstream failure prevented verifying the attestation proof.
	ErrAttestorUnavailable = errors.New("attestation verifier temporarily unavailable")
	// ErrInvalidAttestationConfig indicates a permanent node attestation configuration error.
	ErrInvalidAttestationConfig = errors.New("invalid node attestation configuration")
)

// DefaultCertValidity is the short-lived validity duration for minted kubelet client certificates.
// Kubelet's built-in certificate rotation will submit a standard Day-2 CSR before expiry.
const DefaultCertValidity = 24 * time.Hour

// VerifiedIdentity holds the cryptographically verified instance attributes extracted by a NodeAttestor.
type VerifiedIdentity struct {
	Platform             hyperv1.PlatformType
	InstanceID           string
	ProviderIDCandidates []string
	// MachineAnnotations maps CAPI Machine annotation keys to expected values (case-insensitive).
	MachineAnnotations map[string]string
	Region             string
	Zone               string
	AccountOrProject   string
	// Hostname is an authoritative short or fully-qualified hostname derived from the proof.
	Hostname string
	// EarlyBootHostname is a proof-derived fallback short hostname used only before
	// CAPI populates Machine.Status.Addresses (for example, AWS "ip-10-0-1-2").
	EarlyBootHostname string
	// AllowedFQDNSuffixes lists dot-prefixed cloud-internal DNS suffixes (e.g., ".ec2.internal")
	// permitted when expanding a short hostname to an FQDN.
	AllowedFQDNSuffixes []string
	IssuedAt            time.Time
}

// VerifyRequest carries the raw platform proof and request-derived verification context.
type VerifyRequest struct {
	RawProof         json.RawMessage
	ExpectedAudience string
}

// MatchedMachine represents a CAPI Machine in the HCP namespace authorized to receive a kubelet cert.
type MatchedMachine struct {
	Name         string
	Namespace    string
	UID          string
	NodeName     string
	ProviderID   string
	NodePoolName string
}

// AttestRequest is the JSON request body accepted by POST /attest.
type AttestRequest struct {
	Platform hyperv1.PlatformType `json:"platform"`
	CSRPEM   string               `json:"csr_pem"`
	NodeName string               `json:"node_name"`
	Proof    json.RawMessage      `json:"proof"`
}

// AttestResponse is the JSON response body returned by POST /attest on success.
type AttestResponse struct {
	CertPEM   string    `json:"cert_pem"`
	NodeName  string    `json:"node_name"`
	ExpiresAt time.Time `json:"expires_at"`
}

// NodeAttestor cryptographically verifies platform-specific instance identity proofs.
type NodeAttestor interface {
	Platform() hyperv1.PlatformType
	Verify(ctx context.Context, req VerifyRequest) (*VerifiedIdentity, error)
}

// MachineMatcher correlates a VerifiedIdentity against active CAPI Machines in the HCP namespace.
type MachineMatcher interface {
	Match(ctx context.Context, identity *VerifiedIdentity, claimedNodeName string) (*MatchedMachine, error)
}

// CertSigner mints short-lived kubelet client certificates signed by the HCP's kube-csr-signer CA.
type CertSigner interface {
	SignKubeletClientCert(ctx context.Context, csr *x509.CertificateRequest, nodeName string, validity time.Duration) (certPEM []byte, expiresAt time.Time, err error)
}

// ReplayGuard enforces single-use or bounded certificate issuance per CAPI Machine UID.
type ReplayGuard interface {
	Allow(ctx context.Context, machine *MatchedMachine) (bool, error)
	// Release frees a previously reserved machine UID if certificate issuance fails before a
	// certificate is minted, allowing the node to retry.
	Release(ctx context.Context, machineUID string) error
}
