package attest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
)

const maxAttestRequestBodyBytes = 1 << 20 // 1 MiB

type attestResult string

const (
	attestResultSuccess             attestResult = "success"
	attestResultMethodNotAllowed    attestResult = "method_not_allowed"
	attestResultUnauthorized        attestResult = "unauthorized"
	attestResultBadRequest          attestResult = "bad_request"
	attestResultUnsupportedPlatform attestResult = "unsupported_platform"
	attestResultInvalidCSR          attestResult = "invalid_csr"
	attestResultProofRejected       attestResult = "proof_rejected"
	attestResultAttestorUnavailable attestResult = "attestor_unavailable"
	attestResultMachineRejected     attestResult = "machine_rejected"
	attestResultNodePoolMismatch    attestResult = "nodepool_mismatch"
	attestResultReplayRejected      attestResult = "replay_rejected"
	attestResultReplayError         attestResult = "replay_error"
	attestResultSignError           attestResult = "sign_error"
	attestResultDeliveryError       attestResult = "delivery_error"
)

const replayReleaseTimeout = 5 * time.Second

// TokenNodePoolResolver validates the base64-encoded NodePool bearer token from the
// Authorization header and returns the token's NodePool identifier (e.g. "clusters/np-1")
// when known so POST /attest can prevent cross-NodePool attestation.
type TokenNodePoolResolver func(encodedBearerToken string) (nodePool string, ok bool)

// HandlerConfig wires the attestation pipeline behind POST /attest.
type HandlerConfig struct {
	Attestor             NodeAttestor
	Matcher              MachineMatcher
	Signer               CertSigner
	ReplayGuard          ReplayGuard
	ResolveTokenNodePool TokenNodePoolResolver
	CertValidity         time.Duration
	// RequestCounter, if non-nil, increments (platform, result) counters on every attestation request.
	RequestCounter *prometheus.CounterVec
	// AuditLogger emits structured audit records on every attestation denial and certificate issuance.
	AuditLogger logr.Logger
}

type handler struct {
	attestor             NodeAttestor
	matcher              MachineMatcher
	signer               CertSigner
	replayGuard          ReplayGuard
	resolveTokenNodePool TokenNodePoolResolver
	certValidity         time.Duration
	requestCounter       *prometheus.CounterVec
	auditLogger          logr.Logger
}

// NewHandler constructs an http.Handler serving POST /attest.
func NewHandler(cfg HandlerConfig) http.Handler {
	validity := cfg.CertValidity
	if validity <= 0 {
		validity = DefaultCertValidity
	}
	auditLogger := cfg.AuditLogger
	if auditLogger.GetSink() == nil {
		auditLogger = logr.Discard()
	}
	return &handler{
		attestor:             cfg.Attestor,
		matcher:              cfg.Matcher,
		signer:               cfg.Signer,
		replayGuard:          cfg.ReplayGuard,
		resolveTokenNodePool: cfg.ResolveTokenNodePool,
		certValidity:         validity,
		requestCounter:       cfg.RequestCounter,
		auditLogger:          auditLogger,
	}
}

func metricPlatformLabel(platform hyperv1.PlatformType) string {
	switch platform {
	case hyperv1.AWSPlatform, hyperv1.GCPPlatform:
		return string(platform)
	default:
		return "unknown"
	}
}

func (h *handler) recordMetric(platform hyperv1.PlatformType, result attestResult) {
	if h.requestCounter != nil {
		h.requestCounter.WithLabelValues(metricPlatformLabel(platform), string(result)).Inc()
	}
}

func (h *handler) auditDenied(r *http.Request, platform hyperv1.PlatformType, result attestResult, reason string, kv ...any) {
	h.recordMetric(platform, result)
	fields := []any{
		"event", "attestation_denied",
		"result", string(result),
		"platform", string(platform),
		"remoteAddr", r.RemoteAddr,
		"reason", reason,
	}
	fields = append(fields, kv...)
	h.auditLogger.Info("node attestation denied", fields...)
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		h.auditDenied(r, "", attestResultMethodNotAllowed, "method not allowed", "method", r.Method)
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var tokenNodePool string
	if h.resolveTokenNodePool != nil {
		const bearerPrefix = "Bearer "
		auth := r.Header.Get("Authorization")
		if len(auth) <= len(bearerPrefix) || !strings.HasPrefix(auth, bearerPrefix) {
			h.auditDenied(r, "", attestResultUnauthorized, "missing or malformed Authorization bearer header")
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		np, ok := h.resolveTokenNodePool(auth[len(bearerPrefix):])
		if !ok {
			h.auditDenied(r, "", attestResultUnauthorized, "unknown or expired NodePool bearer token")
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		tokenNodePool = np
	}

	rawBody, err := io.ReadAll(io.LimitReader(r.Body, maxAttestRequestBodyBytes+1))
	if err != nil {
		h.auditDenied(r, "", attestResultBadRequest, "failed to read request body", "error", err.Error())
		http.Error(w, "Failed to read request body", http.StatusBadRequest)
		return
	}
	if len(rawBody) > maxAttestRequestBodyBytes {
		h.auditDenied(r, "", attestResultBadRequest, "request body exceeds maximum size")
		http.Error(w, "Request body too large", http.StatusRequestEntityTooLarge)
		return
	}

	var req AttestRequest
	if err := json.Unmarshal(rawBody, &req); err != nil {
		h.auditDenied(r, "", attestResultBadRequest, "invalid JSON request body", "error", err.Error())
		http.Error(w, "Invalid JSON request body", http.StatusBadRequest)
		return
	}
	if req.Platform == "" || strings.TrimSpace(req.CSRPEM) == "" || len(req.Proof) == 0 {
		h.auditDenied(r, req.Platform, attestResultBadRequest, "missing required request fields")
		http.Error(w, "Missing required fields: platform, csr_pem, and proof are required", http.StatusBadRequest)
		return
	}

	if h.attestor == nil || req.Platform != h.attestor.Platform() {
		err := fmt.Errorf("%w: %s", ErrUnsupportedPlatform, req.Platform)
		h.auditDenied(r, req.Platform, attestResultUnsupportedPlatform, err.Error())
		writeAttestError(w, err)
		return
	}

	// Parse and validate the CSR once before checking replay so malformed CSRs do not consume the machine slot.
	csr, err := ParseAndVerifyCSR([]byte(req.CSRPEM))
	if err != nil {
		h.auditDenied(r, req.Platform, attestResultInvalidCSR, err.Error())
		writeAttestError(w, err)
		return
	}

	identity, err := h.attestor.Verify(r.Context(), VerifyRequest{
		RawProof: req.Proof,
	})
	if err != nil {
		result := attestResultProofRejected
		if errors.Is(err, ErrAttestorUnavailable) {
			result = attestResultAttestorUnavailable
		}
		h.auditDenied(r, req.Platform, result, err.Error(), "claimedNodeName", req.NodeName)
		writeAttestError(w, err)
		return
	}

	matched, err := h.matcher.Match(r.Context(), identity, req.NodeName)
	if err != nil {
		h.auditDenied(r, req.Platform, attestResultMachineRejected, err.Error(),
			"instanceID", identity.InstanceID,
			"claimedNodeName", req.NodeName,
		)
		writeAttestError(w, err)
		return
	}

	if h.resolveTokenNodePool != nil && (strings.TrimSpace(tokenNodePool) == "" || !nodePoolsMatch(tokenNodePool, matched.NodePoolName)) {
		err := fmt.Errorf("%w: token NodePool %q cannot attest machine %s/%s belonging to NodePool %q",
			ErrNodePoolMismatch, tokenNodePool, matched.Namespace, matched.Name, matched.NodePoolName)
		h.auditDenied(r, req.Platform, attestResultNodePoolMismatch, err.Error(),
			"tokenNodePool", tokenNodePool,
			"machineNodePool", matched.NodePoolName,
			"machine", matched.Name,
			"machineUID", matched.UID,
		)
		writeAttestError(w, err)
		return
	}

	if h.replayGuard == nil {
		h.auditDenied(r, req.Platform, attestResultReplayError, "replay guard is not configured",
			"machine", matched.Name,
			"machineUID", matched.UID,
		)
		http.Error(w, "Internal attestation error", http.StatusInternalServerError)
		return
	}

	allowed, err := h.replayGuard.Allow(r.Context(), matched)
	if err != nil {
		h.auditDenied(r, req.Platform, attestResultReplayError, err.Error(),
			"machine", matched.Name,
			"machineUID", matched.UID,
		)
		writeAttestError(w, err)
		return
	}
	if !allowed {
		h.auditDenied(r, req.Platform, attestResultReplayRejected, ErrReplayDetected.Error(),
			"machine", matched.Name,
			"machineUID", matched.UID,
			"nodeName", matched.NodeName,
		)
		writeAttestError(w, ErrReplayDetected)
		return
	}

	certPEM, expiresAt, err := h.signer.SignKubeletClientCert(r.Context(), csr, matched.NodeName, h.certValidity)
	if err != nil {
		releaseCtx, releaseCancel := context.WithTimeout(context.WithoutCancel(r.Context()), replayReleaseTimeout)
		releaseErr := h.replayGuard.Release(releaseCtx, matched.UID)
		releaseCancel()
		if releaseErr != nil {
			h.auditLogger.Error(releaseErr, "failed to release replay guard after signing failure",
				"machine", matched.Name,
				"machineUID", matched.UID,
			)
		}
		h.auditDenied(r, req.Platform, attestResultSignError, err.Error(),
			"machine", matched.Name,
			"machineUID", matched.UID,
			"nodeName", matched.NodeName,
		)
		writeAttestError(w, err)
		return
	}

	resp := AttestResponse{
		CertPEM:   string(certPEM),
		NodeName:  matched.NodeName,
		ExpiresAt: expiresAt,
	}
	respBytes, err := json.Marshal(resp)
	if err != nil {
		h.auditDenied(r, req.Platform, attestResultDeliveryError, fmt.Sprintf("failed to marshal attestation response: %v", err),
			"machine", matched.Name,
			"machineUID", matched.UID,
			"nodeName", matched.NodeName,
		)
		http.Error(w, "Internal attestation error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if _, writeErr := w.Write(respBytes); writeErr != nil {
		// Retain the replay Lease because the certificate was already minted and the server
		// cannot determine whether the client received any bytes before the write failed.
		h.recordMetric(req.Platform, attestResultDeliveryError)
		h.auditLogger.Error(writeErr, "node attestation certificate delivery failed",
			"event", "attestation_delivery_failed",
			"result", string(attestResultDeliveryError),
			"platform", string(req.Platform),
			"remoteAddr", r.RemoteAddr,
			"instanceID", identity.InstanceID,
			"machine", matched.Name,
			"machineUID", matched.UID,
			"nodeName", matched.NodeName,
			"nodePool", matched.NodePoolName,
		)
		return
	}

	h.recordMetric(req.Platform, attestResultSuccess)
	h.auditLogger.Info("node attestation succeeded",
		"event", "attestation_succeeded",
		"result", string(attestResultSuccess),
		"platform", string(req.Platform),
		"remoteAddr", r.RemoteAddr,
		"instanceID", identity.InstanceID,
		"machine", matched.Name,
		"machineUID", matched.UID,
		"nodeName", matched.NodeName,
		"nodePool", matched.NodePoolName,
		"expiresAt", expiresAt.UTC().Format(time.RFC3339),
	)
}

// nodePoolsMatch compares a bearer token's NodePool identifier (typically "<ns>/<name>")
// against a CAPI Machine's NodePool identifier ("<ns>/<name>" or "<name>").
func nodePoolsMatch(tokenNodePool, machineNodePool string) bool {
	if machineNodePool == "" {
		return false
	}
	if tokenNodePool == machineNodePool {
		return true
	}
	if !strings.Contains(machineNodePool, "/") {
		if _, name, ok := strings.Cut(tokenNodePool, "/"); ok && name == machineNodePool {
			return true
		}
	}
	return false
}

func writeAttestError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrInvalidCSR), errors.Is(err, ErrUnsupportedPlatform):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, ErrInvalidProof),
		errors.Is(err, ErrExpiredProof),
		errors.Is(err, ErrUntrustedSigner),
		errors.Is(err, ErrMachineNotFound),
		errors.Is(err, ErrMachineDeleting),
		errors.Is(err, ErrNodeNameMismatch),
		errors.Is(err, ErrNodePoolMismatch),
		errors.Is(err, ErrReplayDetected):
		http.Error(w, err.Error(), http.StatusForbidden)
	case errors.Is(err, ErrAttestorUnavailable):
		http.Error(w, "Attestation verifier temporarily unavailable", http.StatusServiceUnavailable)
	default:
		http.Error(w, "Internal attestation error", http.StatusInternalServerError)
	}
}
