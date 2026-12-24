package gcputil

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/googleapis/gax-go/v2/apierror"
	"golang.org/x/oauth2"
	"google.golang.org/api/googleapi"
)

// wifExchangeFailurePattern matches the external-account credential flow's
// deliberately untyped token-exchange error at the start of the LEAF error's
// message:
//
//	"oauth2/google: status code 400: ..."  (golang.org/x/oauth2/google)
//	"credentials: status code 400: ..."    (cloud.google.com/go/auth)
//
// Resource APIs never produce these prefixes (they render as "googleapi: Error
// ..."), so a resource 404 cannot be mistaken for identity loss. Matching the
// prefix is necessary but not sufficient: it establishes which token endpoint
// failed and its HTTP status, and the response body that follows it must
// independently prove the identity is gone (see wifSTSBodyProvesIdentityGone
// and wifServiceAccountGoneBody).
// Server-side 5xx responses stay transient.
var wifExchangeFailurePattern = regexp.MustCompile(`^(?:oauth2/google|credentials): status code (400|401|403|404):`)

// wifImpersonationFailurePattern matches the legacy golang.org/x/oauth2
// service-account impersonation wrapper, which embeds the token-endpoint error
// with %v (NOT %w), so it is not reachable by unwrapping:
//
//	"oauth2/google: unable to generate access token: Post "...": oauth2/google: status code 400: ..."
//
// The pattern is anchored to the wrapper's exact structure — the quoted
// request URL and the inner error's prefix immediately after it — so a
// response body quoting the wrapper (e.g. a 500 body that embeds the whole
// client-side error text) cannot match: the body is only reached through the
// wrapper's own status line. As with wifExchangeFailurePattern, the prefix
// only admits the error to body inspection.
var wifImpersonationFailurePattern = regexp.MustCompile(`^oauth2/google: unable to generate access token: Post "[^"]*": oauth2/google: status code (400|401|403|404):`)

// wifGoneDescriptionPattern matches the STS token-endpoint error_description
// values that prove the workload identity pool or provider named in the
// credential config no longer exists — the motivating case being a deleted
// pool:
//
//	{"error":"invalid_grant","error_description":"pool does not exist"}
//
// The whole description must match (modulo a trailing period), and only
// alongside the invalid_grant error code (see wifSTSBodyProvesIdentityGone), so a
// description that merely mentions a pool/provider ("pool exists, but the
// subject token was not found", "pool not found in cache") cannot classify
// terminal. Descriptions are lowercased before matching. Phrases beyond the
// verified "pool does not exist" are explicit allowances, not verified
// provider behavior; an unrecognized wording stays transient — the safe
// direction.
var wifGoneDescriptionPattern = regexp.MustCompile(`^(?:workload identity )?(?:pool|provider) (?:does not exist|was not found|not found)[.]?$`)

// wifGoneServiceAccountMessagePattern matches the iamcredentials
// generateAccessToken error message for an impersonated service account that
// no longer exists:
//
//	{"error":{"code":404,"message":"Service account customer@test-project.iam.gserviceaccount.com does not exist.","status":"NOT_FOUND"}}
//
// The identifier slot is a single token (the service account email) so a
// message that merely mentions a service account while describing something
// else cannot match. Messages are lowercased before matching. The message
// shape is a representative fixture, not a verified wire response; an
// unrecognized wording stays transient — the safe direction.
var wifGoneServiceAccountMessagePattern = regexp.MustCompile(`^service account \S+ (?:does not exist|was not found|not found)\.?$`)

// IsWIFExchangeFailure reports whether err is a terminal Workload Identity
// Federation (WIF) token-exchange failure: the customer's WIF pool, provider,
// or impersonated service account no longer exists, so exchanging the
// management-cluster service account token for customer credentials can never
// succeed.
//
// The token endpoint's HTTP status alone is not proof: recoverable failures —
// a stale subject token (minted via TokenRequest against the hosted
// kube-apiserver, which is down during teardown) or an un-propagated IAM
// change — share the 400/401/403/404 shape with a deleted pool. Terminal
// classification therefore also requires the response body to carry an
// explicit gone-signal naming the deleted entity; generic invalid_grant,
// invalid_target, bare 404 envelopes, malformed bodies, and unknown formats
// stay transient.
//
// The failure surfaces either as an oauth2.RetrieveError (whose Body carries
// the same evidence) or as the credential flow's untyped error matched by
// wifExchangeFailurePattern / wifImpersonationFailurePattern. Neither
// credential library exposes a typed error, so body parsing is the only
// integration surface; if a library changes its message format,
// classification degrades to "transient" — today's retry-forever behavior —
// never to wrongly skipping cleanup.
//
// Callers use this to distinguish cleanup steps that can never succeed (and
// should be skipped, with a WARNING naming the possibly-leaked resources) from
// transient failures that should keep being retried.
func IsWIFExchangeFailure(err error) bool {
	var retrieveErr *oauth2.RetrieveError
	if errors.As(err, &retrieveErr) {
		// A RetrieveError without a response carries no status, and its Error()
		// method dereferences the response, so never fall through to the string
		// match for it. RetrieveError establishes a status and body but not
		// which endpoint produced them, so only the STS 400 invalid_grant
		// signal is recognized here; the service-account 404 signal is reserved
		// for the credential libraries' own error form, which carries the
		// endpoint's error envelope.
		if retrieveErr.Response == nil || retrieveErr.Response.StatusCode != http.StatusBadRequest {
			return false
		}
		return wifSTSBodyProvesIdentityGone(retrieveErr.Body)
	}
	if err == nil {
		return false
	}
	// Unwrap to the leaf error so the match is anchored to the credential
	// libraries' own message, not to wrapper context.
	leaf := err
	for {
		unwrapped := errors.Unwrap(leaf)
		if unwrapped == nil {
			break
		}
		leaf = unwrapped
	}
	// Everything after a matched prefix is the token endpoint's response body,
	// embedded verbatim. Only the body — never the whole error string, which
	// echoes request URLs — is inspected for gone-signals, so a transient
	// response whose body quotes client-side error text cannot match.
	msg := leaf.Error()
	for _, pattern := range []*regexp.Regexp{wifImpersonationFailurePattern, wifExchangeFailurePattern} {
		if m := pattern.FindStringSubmatch(msg); m != nil {
			body := []byte(msg[len(m[0]):])
			switch m[1] {
			case "400":
				// The STS token endpoint rejected the exchange itself.
				return wifSTSBodyProvesIdentityGone(body)
			case "404":
				// The exchange succeeded but generateAccessToken returned 404
				// for the impersonated service account.
				return wifServiceAccountGoneBody(body)
			default:
				// 401/403 carry no recognized signal: a bare 401/403 is also
				// what recoverable credential problems produce.
				return false
			}
		}
	}
	return false
}

// wifSTSBodyProvesIdentityGone reports whether body is the STS token-endpoint
// response proving the workload identity pool or provider named in the
// credential config no longer exists — an explicit missing-target response:
//
//	{"error":"invalid_grant","error_description":"pool does not exist"}
//
// The error code and the whole description must match (see
// wifGoneDescriptionPattern), so a body that merely mentions a pool/provider,
// or quotes client-side error text inside its description, cannot classify
// terminal. Unrecognized wording stays transient — the safe direction.
func wifSTSBodyProvesIdentityGone(body []byte) bool {
	var stsErr struct {
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	if err := json.Unmarshal(body, &stsErr); err != nil || stsErr.Error != "invalid_grant" {
		return false
	}
	description := strings.ToLower(strings.TrimSpace(stsErr.ErrorDescription))
	return description != "" && wifGoneDescriptionPattern.MatchString(description)
}

// wifServiceAccountGoneBody reports whether body is the iamcredentials
// generateAccessToken response for an impersonated service account that no
// longer exists:
//
//	{"error":{"code":404,"message":"Service account ... does not exist.","status":"NOT_FOUND"}}
//
// The envelope's own code and status must agree with the outer HTTP 404 that
// routed the body here: the leaf error form does not name its endpoint, so
// that agreement is what attributes the 404 to the missing service account
// rather than to an unknown resource. The same message under a 403 is a
// permission problem on a live project, not proof the account is gone.
func wifServiceAccountGoneBody(body []byte) bool {
	var apiErr struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
			Status  string `json:"status"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &apiErr); err != nil {
		return false
	}
	if apiErr.Error.Code != http.StatusNotFound || strings.ToUpper(strings.TrimSpace(apiErr.Error.Status)) != "NOT_FOUND" {
		return false
	}
	message := strings.ToLower(strings.TrimSpace(apiErr.Error.Message))
	return message != "" && wifGoneServiceAccountMessagePattern.MatchString(message)
}

// projectDeletionReasons are GCP error reasons that indicate the project
// itself is gone: deleted or suspended. Reasons are matched in a
// separator-stripped, lowercase form (see NormalizeReason) because GCP
// surfaces them as free-form strings in both UPPER_SNAKE_CASE (structured
// ErrorInfo) and lowerCamelCase (legacy REST error details).
//
// SERVICE_DISABLED is deliberately absent: per Google's ErrorReason catalog it
// describes a per-API state on a live consumer project the customer can fix,
// so treating it as project deletion would terminally skip cleanup (and strip
// GCPMachine finalizers) for a project that still exists.
var projectDeletionReasons = map[string]struct{}{
	NormalizeReason("PROJECT_DELETED"):    {},
	NormalizeReason("PROJECT_SUSPENDED"):  {},
	NormalizeReason("CONSUMER_SUSPENDED"): {},
	NormalizeReason("CONSUMER_INVALID"):   {},
}

// IsProjectDeletionError reports whether err indicates the customer GCP
// project itself is gone (deleted or suspended), as opposed to a fixable
// permission problem on a live project. It matches narrow, explicit signals:
// the structured error reasons PROJECT_DELETED, PROJECT_SUSPENDED,
// CONSUMER_SUSPENDED and CONSUMER_INVALID (project-level states: a consumer
// suspended for ToS violations, or not found/deleted, takes the project's
// access with it), and a "project ... scheduled for deletion" message. A
// plain IAM 403 on a live project is deliberately NOT project deletion —
// treating it as such would skip cleanup and leak resources on a problem the
// customer can fix.
//
// Like IsWIFExchangeFailure, callers use this to terminally skip cleanup steps
// that cannot succeed because the target project no longer exists.
func IsProjectDeletionError(err error) bool {
	for _, reason := range ErrorReasons(err) {
		if _, ok := projectDeletionReasons[NormalizeReason(reason)]; ok {
			return true
		}
	}
	var googleErr *googleapi.Error
	if errors.As(err, &googleErr) {
		// The top-level message only (not the full wrapped error string, which
		// may carry unrelated context), and only when it is about the project.
		message := strings.ToLower(googleErr.Message)
		if strings.Contains(message, "project") && strings.Contains(message, "scheduled for deletion") {
			return true
		}
	}
	return false
}

// CustomerIdentityGoneReason returns a stable, human-readable reason when err
// proves the customer's GCP identity can never authenticate again — either the
// WIF exchange terminally fails or the project itself is gone — or "" when the
// failure is transient or ambiguous. Cleanup callers that skip on this reason
// log it in their WARNINGs, so the log records which classifier fired instead
// of raw provider error text.
func CustomerIdentityGoneReason(err error) string {
	if IsProjectDeletionError(err) {
		return "the customer GCP project is deleted or suspended"
	}
	if IsWIFExchangeFailure(err) {
		return "the customer workload identity is permanently unavailable"
	}
	return ""
}

// IsCustomerIdentityGone reports whether err proves the customer's GCP
// identity can never authenticate again — either the WIF exchange terminally
// fails or the project itself is gone. Cleanup steps that hit such an error
// can never succeed on retry.
func IsCustomerIdentityGone(err error) bool {
	return CustomerIdentityGoneReason(err) != ""
}

// ErrorReasons collects the machine-readable reason strings a GCP API error
// carries, from both the structured ErrorInfo.Reason (exposed by
// apierror.APIError, which the compute/v1 REST client wires up) and the legacy
// free-form googleapi.Error.Errors[].Reason. These are distinct fields in the
// response body (error.details[].reason vs error.errors[].reason) and either
// may be absent, so both are consulted and callers decide how to combine them.
func ErrorReasons(err error) []string {
	var reasons []string
	var apiErr *apierror.APIError
	if errors.As(err, &apiErr) {
		if r := apiErr.Reason(); r != "" {
			reasons = append(reasons, r)
		}
	}
	var googleErr *googleapi.Error
	if errors.As(err, &googleErr) {
		for _, e := range googleErr.Errors {
			if e.Reason != "" {
				reasons = append(reasons, e.Reason)
			}
		}
	}
	return reasons
}

// NormalizeReason reduces a GCP error reason to a lowercase, separator-free
// form so the UPPER_SNAKE_CASE, camelCase, and hyphenated spellings of the
// same reason all compare equal (e.g. "CONSUMER_INVALID" and "consumerInvalid"
// both become "consumerinvalid").
func NormalizeReason(reason string) string {
	var b strings.Builder
	for _, r := range reason {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + ('a' - 'A'))
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		}
	}
	return b.String()
}
