package gcputil

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/googleapis/gax-go/v2/apierror"
	"golang.org/x/oauth2"
	"google.golang.org/api/googleapi"
)

// gonePoolBody is the STS token-endpoint response body produced when the WIF
// pool named in the credential config has been deleted — the failure mode
// this classifier exists to catch.
const gonePoolBody = `{"error":"invalid_grant","error_description":"pool does not exist"}`

func retrieveError(code int, body string) error {
	return &oauth2.RetrieveError{
		Response: &http.Response{StatusCode: code},
		Body:     []byte(body),
	}
}

func TestIsWIFExchangeFailure(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "When the token endpoint returns HTTP 400 with a deleted-pool body, it should classify it as a terminal exchange failure",
			err:  retrieveError(http.StatusBadRequest, gonePoolBody),
			want: true,
		},
		{
			// A bare 400 invalid_grant is ambiguous: it is also what a stale
			// subject token or an un-propagated IAM change produces, so the
			// status alone must not authorize skipping cleanup.
			name: "When the token endpoint returns a bare HTTP 400 invalid_grant, it should stay transient",
			err:  retrieveError(http.StatusBadRequest, `{"error":"invalid_grant"}`),
			want: false,
		},
		{
			name: "When the token endpoint returns HTTP 401 without a gone-signal body, it should stay transient",
			err:  retrieveError(http.StatusUnauthorized, `{"error":"invalid_client"}`),
			want: false,
		},
		{
			name: "When the token endpoint returns HTTP 403 without a gone-signal body, it should stay transient",
			err:  retrieveError(http.StatusForbidden, `{"error":"unauthorized_client"}`),
			want: false,
		},
		{
			name: "When the token endpoint returns HTTP 500, it should stay transient",
			err:  retrieveError(http.StatusInternalServerError, `{"error":"internal"}`),
			want: false,
		},
		{
			name: "When a RetrieveError carries no response, it should not be classified",
			err:  &oauth2.RetrieveError{},
			want: false,
		},
		{
			name: "When an exchange failure is wrapped, it should be unwrapped and classified",
			err:  fmt.Errorf("failed to delete PSC endpoint: %w", retrieveError(http.StatusBadRequest, gonePoolBody)),
			want: true,
		},
		{
			name: "When the external-account exchange error format carries a deleted-pool body, it should be classified as terminal",
			err:  fmt.Errorf("oauth2/google: status code 400: " + gonePoolBody),
			want: true,
		},
		{
			name: "When the external-account exchange error format carries a generic invalid_grant body, it should stay transient",
			err:  fmt.Errorf(`oauth2/google: status code 400: {"error":"invalid_grant","error_description":"subject token is invalid"}`),
			want: false,
		},
		{
			name: "When the external-account exchange error format has HTTP 401, it should stay transient",
			err:  fmt.Errorf("oauth2/google: status code 401: unauthorized"),
			want: false,
		},
		{
			name: "When the external-account exchange error format has HTTP 403, it should stay transient",
			err:  fmt.Errorf("oauth2/google: status code 403: forbidden"),
			want: false,
		},
		{
			name: "When a wrapped external-account exchange error is returned, it should be matched",
			err:  fmt.Errorf("failed to delete PSC endpoint: %w", fmt.Errorf("oauth2/google: status code 400: "+gonePoolBody)),
			want: true,
		},
		{
			// The exact shape produced at runtime: the legacy impersonation step
			// embeds the token-endpoint error with %v behind the wrapper prefix,
			// and the API call's url.Error wraps the wrapper, so the wrapper is
			// the leaf of a wrapping chain.
			name: "When the legacy impersonation wrapper embeds a gone-signal exchange failure, it should be matched",
			err: &url.Error{
				Op:  "Get",
				URL: "https://dns.googleapis.com/dns/v1/projects/customer-project/managedZones/test-zone",
				Err: fmt.Errorf(`oauth2/google: unable to generate access token: Post "https://iamcredentials.example/v1/projects/-/serviceAccounts/customer@test-project.iam.gserviceaccount.com:generateAccessToken": oauth2/google: status code 400: ` + gonePoolBody),
			},
			want: true,
		},
		{
			name: "When the legacy impersonation wrapper embeds a transient 500, it should stay transient",
			err:  fmt.Errorf(`oauth2/google: unable to generate access token: Post "http://sts.example/...": oauth2/google: status code 500: {"error":"internal"}`),
			want: false,
		},
		{
			// Regression: a greedy match that crosses into the response body
			// would wrongly classify this terminal-looking 500 as terminal.
			name: "When a 500 impersonation response body quotes a terminal status code, it should stay transient",
			err:  fmt.Errorf(`oauth2/google: unable to generate access token: Post "http://sts.example/...": oauth2/google: status code 500: {"error":"upstream said oauth2/google: status code 400: invalid_grant"}`),
			want: false,
		},
		{
			// Regression: the full wrapper quoted verbatim inside a 500 response
			// body (here a plain-text error page, so the quotes are real). The
			// old unanchored pattern matched this against the whole error string
			// and classified it terminal; the anchored leaf match cannot,
			// because the leaf's own status is 500.
			name: "When a 500 exchange response body quotes the full impersonation wrapper, it should stay transient",
			err: fmt.Errorf(`Get "https://dns.googleapis.com/dns/v1/...": %w`,
				fmt.Errorf(`oauth2/google: status code 500: upstream error: oauth2/google: unable to generate access token: Post "http://sts.example/v1/token": oauth2/google: status code 400: {"error":"invalid_grant","error_description":"pool does not exist"}`)),
			want: false,
		},
		{
			// Regression: the body is parsed structurally and the description
			// match is anchored, so a gone-signal quoted inside a description
			// about something else cannot classify terminal.
			name: "When a 400 body's error_description quotes client-side error text, it should stay transient",
			err:  fmt.Errorf(`oauth2/google: status code 400: {"error":"invalid_grant","error_description":"upstream reported: oauth2/google: unable to generate access token: Post \"http://sts.example/...\": oauth2/google: status code 400: "}`),
			want: false,
		},
		{
			// A deleted impersonated service account: the token exchange
			// succeeds but generateAccessToken returns 404 (in the plain
			// status-code form — the impersonation wrapper only wraps client.Do
			// failures, not non-2xx responses). Retrying cannot bring the
			// service account back.
			name: "When the impersonation endpoint returns 404 for a deleted service account, it should be classified as terminal",
			err:  fmt.Errorf(`oauth2/google: status code 404: {"error":{"code":404,"message":"Service account customer@test-project.iam.gserviceaccount.com does not exist.","status":"NOT_FOUND"}}`),
			want: true,
		},
		{
			// A bare 404 envelope does not say what is missing, so it is not
			// proof the service account is gone.
			name: "When the impersonation endpoint returns a bare 404 envelope, it should stay transient",
			err:  fmt.Errorf(`oauth2/google: status code 404: {"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`),
			want: false,
		},
		{
			// The missing-service-account message under a 403 is a permission
			// problem on a live project, not proof the account is gone: only a
			// 404 may carry that message terminally.
			name: "When the impersonation endpoint returns a missing-service-account body with HTTP 403, it should stay transient",
			err:  fmt.Errorf(`oauth2/google: status code 403: {"error":{"code":403,"message":"Service account customer@test-project.iam.gserviceaccount.com does not exist.","status":"PERMISSION_DENIED"}}`),
			want: false,
		},
		{
			// The envelope's code and status must agree with the outer 404:
			// without the agreement the 404 cannot be attributed to the
			// missing service account.
			name: "When a 404 body's error envelope disagrees with the outer status, it should stay transient",
			err:  fmt.Errorf(`oauth2/google: status code 404: {"error":{"code":403,"message":"Service account customer@test-project.iam.gserviceaccount.com does not exist.","status":"PERMISSION_DENIED"}}`),
			want: false,
		},
		{
			name: "When the token endpoint returns a bare HTTP 404, it should stay transient",
			err:  fmt.Errorf("oauth2/google: status code 404: not found"),
			want: false,
		},
		{
			name: "When the external-account exchange error is wrapped through a url.Error, it should still be matched",
			err: fmt.Errorf(`Post "https://sts.googleapis.com/v1/token": %w`,
				fmt.Errorf("oauth2/google: status code 400: "+gonePoolBody)),
			want: true,
		},
		{
			name: "When a 500 exchange error body quotes a terminal status code, it should stay transient",
			err:  fmt.Errorf(`oauth2/google: status code 500: {"error":"upstream said oauth2/google: status code 400: ..."}`),
			want: false,
		},
		{
			name: "When a googleapi error quotes the exchange pattern in its message, it should not be matched",
			err: &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "oauth2/google: status code 400: invalid_grant",
			},
			want: false,
		},
		{
			name: "When the cloud.google.com/go/auth exchange error format carries a deleted-pool body, it should be matched",
			err:  fmt.Errorf("credentials: status code 400: " + gonePoolBody),
			want: true,
		},
		{
			name: "When the external-account exchange error format has HTTP 500, it should stay transient",
			err:  fmt.Errorf("oauth2/google: status code 500: internal error"),
			want: false,
		},
		{
			name: "When the external-account exchange error format has HTTP 429, it should stay transient",
			err:  fmt.Errorf("oauth2/google: status code 429: rate limited"),
			want: false,
		},
		{
			name: "When a googleapi 400 is returned, it should not be classified as a WIF exchange failure",
			err:  &googleapi.Error{Code: http.StatusBadRequest, Message: "invalid value"},
			want: false,
		},
		{
			name: "When a googleapi 403 is returned, it should not be classified as a WIF exchange failure",
			err:  &googleapi.Error{Code: http.StatusForbidden, Message: "permission denied"},
			want: false,
		},
		{
			name: "When a generic error is returned, it should not be classified as a WIF exchange failure",
			err:  fmt.Errorf("network timeout"),
			want: false,
		},
		{
			name: "When the error is nil, it should not be classified as a WIF exchange failure",
			err:  nil,
			want: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsWIFExchangeFailure(tc.err); got != tc.want {
				t.Errorf("IsWIFExchangeFailure() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIsProjectDeletionError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "When the PROJECT_DELETED reason is returned, it should classify it as project deletion",
			err: &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "permission denied",
				Errors:  []googleapi.ErrorItem{{Reason: "PROJECT_DELETED"}},
			},
			want: true,
		},
		{
			// SERVICE_DISABLED describes a per-API state on a live project the
			// customer can fix, so it must not terminally skip cleanup.
			name: "When the SERVICE_DISABLED reason is returned on a live project, it should stay retryable",
			err: &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "permission denied",
				Errors:  []googleapi.ErrorItem{{Reason: "SERVICE_DISABLED"}},
			},
			want: false,
		},
		{
			name: "When the PROJECT_SUSPENDED reason is returned, it should classify it as project deletion",
			err: &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "permission denied",
				Errors:  []googleapi.ErrorItem{{Reason: "PROJECT_SUSPENDED"}},
			},
			want: true,
		},
		{
			name: "When the CONSUMER_SUSPENDED reason is returned, it should classify it as project deletion",
			err: &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "permission denied",
				Errors:  []googleapi.ErrorItem{{Reason: "CONSUMER_SUSPENDED"}},
			},
			want: true,
		},
		{
			name: "When the CONSUMER_INVALID reason is returned, it should classify it as project deletion",
			err: &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "permission denied",
				Errors:  []googleapi.ErrorItem{{Reason: "CONSUMER_INVALID"}},
			},
			want: true,
		},
		{
			name: "When the reason is spelled in lowerCamelCase, it should still match",
			err: &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "permission denied",
				Errors:  []googleapi.ErrorItem{{Reason: "consumerInvalid"}},
			},
			want: true,
		},
		{
			name: "When the message says the project is scheduled for deletion, it should classify it as project deletion",
			err: &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "The project 'my-project' is scheduled for deletion and cannot be modified",
			},
			want: true,
		},
		{
			name: "When a project-deletion error is wrapped, it should be unwrapped and classified",
			err: fmt.Errorf("failed to get firewall rule: %w", &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "permission denied",
				Errors:  []googleapi.ErrorItem{{Reason: "PROJECT_DELETED"}},
			}),
			want: true,
		},
		{
			name: "When an apierror carries a project-deletion reason, it should be classified",
			err: func() error {
				googleErr := &googleapi.Error{
					Code:    http.StatusForbidden,
					Message: "permission denied",
					Errors:  []googleapi.ErrorItem{{Reason: "PROJECT_DELETED"}},
				}
				apiErr, ok := apierror.FromError(googleErr)
				if !ok {
					t.Fatalf("apierror.FromError failed to convert: %v", googleErr)
				}
				return apiErr
			}(),
			want: true,
		},
		{
			name: "When a plain IAM 403 is returned on a live project, it should not be classified as project deletion",
			err: &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "permission denied",
				Errors:  []googleapi.ErrorItem{{Reason: "forbidden"}},
			},
			want: false,
		},
		{
			name: "When a quota 403 is returned, it should not be classified as project deletion",
			err: &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "quota exceeded",
				Errors:  []googleapi.ErrorItem{{Reason: "quotaExceeded"}},
			},
			want: false,
		},
		{
			name: "When a 404 is returned, it should not be classified as project deletion",
			err: &googleapi.Error{
				Code:    http.StatusNotFound,
				Message: "not found",
				Errors:  []googleapi.ErrorItem{{Reason: "notFound"}},
			},
			want: false,
		},
		{
			name: "When a deletion phrase is about a non-project resource, it should not be classified as project deletion",
			err: &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "The forwarding rule is scheduled for deletion",
				Errors:  []googleapi.ErrorItem{{Reason: "forbidden"}},
			},
			want: false,
		},
		{
			name: "When an oauth2 exchange failure is returned, it should not be classified as project deletion",
			err:  retrieveError(http.StatusBadRequest, gonePoolBody),
			want: false,
		},
		{
			name: "When a generic error is returned, it should not be classified as project deletion",
			err:  fmt.Errorf("network timeout"),
			want: false,
		},
		{
			name: "When the error is nil, it should not be classified as project deletion",
			err:  nil,
			want: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsProjectDeletionError(tc.err); got != tc.want {
				t.Errorf("IsProjectDeletionError() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIsCustomerIdentityGone(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "When a WIF exchange failure is returned, it should report the identity as gone",
			err:  retrieveError(http.StatusBadRequest, gonePoolBody),
			want: true,
		},
		{
			name: "When an ambiguous exchange failure is returned, it should keep retrying",
			err:  retrieveError(http.StatusBadRequest, `{"error":"invalid_grant"}`),
			want: false,
		},
		{
			name: "When project deletion is returned, it should report the identity as gone",
			err: &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "permission denied",
				Errors:  []googleapi.ErrorItem{{Reason: "PROJECT_DELETED"}},
			},
			want: true,
		},
		{
			name: "When a transient 5xx exchange error is returned, it should keep retrying",
			err:  retrieveError(http.StatusInternalServerError, `{"error":"internal"}`),
			want: false,
		},
		{
			name: "When a plain 403 is returned, it should keep retrying",
			err: &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "permission denied",
				Errors:  []googleapi.ErrorItem{{Reason: "forbidden"}},
			},
			want: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsCustomerIdentityGone(tc.err); got != tc.want {
				t.Errorf("IsCustomerIdentityGone() = %v, want %v", got, tc.want)
			}
		})
	}
}
