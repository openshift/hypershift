package azureutil

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
)

// newReadCloser creates an io.ReadCloser from a string for test HTTP responses.
func newReadCloser(s string) io.ReadCloser {
	return io.NopCloser(strings.NewReader(s))
}

func TestParseRetryAfterDuration(t *testing.T) {
	tests := []struct {
		name           string
		err            error
		expectedOK     bool
		expectedMinDur time.Duration
		expectedMaxDur time.Duration
	}{
		{
			name:       "When error is nil it should return false",
			err:        nil,
			expectedOK: false,
		},
		{
			name:       "When error is not an Azure error it should return false",
			err:        fmt.Errorf("some random error"),
			expectedOK: false,
		},
		{
			name: "When RawResponse is nil it should return false",
			err: &azcore.ResponseError{
				StatusCode:  429,
				RawResponse: nil,
			},
			expectedOK: false,
		},
		{
			name: "When Retry-After header is absent it should return false",
			err: &azcore.ResponseError{
				StatusCode: 429,
				RawResponse: &http.Response{
					Header: http.Header{},
				},
			},
			expectedOK: false,
		},
		{
			name: "When Retry-After header is empty it should return false",
			err: &azcore.ResponseError{
				StatusCode: 429,
				RawResponse: &http.Response{
					Header: http.Header{
						"Retry-After": {""},
					},
				},
			},
			expectedOK: false,
		},
		{
			name: "When Retry-After is seconds it should parse correctly",
			err: &azcore.ResponseError{
				StatusCode: 429,
				RawResponse: &http.Response{
					Header: http.Header{
						"Retry-After": {"120"},
					},
				},
			},
			expectedOK:     true,
			expectedMinDur: 120 * time.Second,
			expectedMaxDur: 120 * time.Second,
		},
		{
			name: "When Retry-After is 30 seconds it should parse correctly",
			err: &azcore.ResponseError{
				StatusCode: 429,
				RawResponse: &http.Response{
					Header: http.Header{
						"Retry-After": {"30"},
					},
				},
			},
			expectedOK:     true,
			expectedMinDur: 30 * time.Second,
			expectedMaxDur: 30 * time.Second,
		},
		{
			name: "When Retry-After is zero seconds it should return false",
			err: &azcore.ResponseError{
				StatusCode: 429,
				RawResponse: &http.Response{
					Header: http.Header{
						"Retry-After": {"0"},
					},
				},
			},
			expectedOK: false,
		},
		{
			name: "When Retry-After is negative seconds it should return false",
			err: &azcore.ResponseError{
				StatusCode: 429,
				RawResponse: &http.Response{
					Header: http.Header{
						"Retry-After": {"-5"},
					},
				},
			},
			expectedOK: false,
		},
		{
			name: "When Retry-After is a future HTTP-date it should return positive duration",
			err: &azcore.ResponseError{
				StatusCode: 429,
				RawResponse: &http.Response{
					Header: http.Header{
						"Retry-After": {time.Now().Add(2 * time.Minute).UTC().Format(http.TimeFormat)},
					},
				},
			},
			expectedOK:     true,
			expectedMinDur: 1 * time.Minute, // Allow some tolerance
			expectedMaxDur: 3 * time.Minute, // Allow some tolerance
		},
		{
			name: "When Retry-After is a past HTTP-date it should return false",
			err: &azcore.ResponseError{
				StatusCode: 429,
				RawResponse: &http.Response{
					Header: http.Header{
						"Retry-After": {time.Now().Add(-5 * time.Minute).UTC().Format(http.TimeFormat)},
					},
				},
			},
			expectedOK: false,
		},
		{
			name: "When Retry-After is an unparsable string it should return false",
			err: &azcore.ResponseError{
				StatusCode: 429,
				RawResponse: &http.Response{
					Header: http.Header{
						"Retry-After": {"not-a-number-or-date"},
					},
				},
			},
			expectedOK: false,
		},
		{
			name: "When error wraps an Azure ResponseError it should still parse",
			err: fmt.Errorf("outer error: %w", &azcore.ResponseError{
				StatusCode: 429,
				RawResponse: &http.Response{
					Header: http.Header{
						"Retry-After": {"60"},
					},
				},
			}),
			expectedOK:     true,
			expectedMinDur: 60 * time.Second,
			expectedMaxDur: 60 * time.Second,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d, ok := ParseRetryAfterDuration(tt.err)
			if ok != tt.expectedOK {
				t.Errorf("expected ok=%v, got ok=%v (duration=%v)", tt.expectedOK, ok, d)
			}
			if tt.expectedOK {
				if d < tt.expectedMinDur || d > tt.expectedMaxDur {
					t.Errorf("expected duration in [%v, %v], got %v", tt.expectedMinDur, tt.expectedMaxDur, d)
				}
			}
		})
	}
}

func TestClassifyAzureError(t *testing.T) {
	tests := []struct {
		name            string
		err             error
		expectedRequeue time.Duration
		expectedMessage string
		messageContains string
	}{
		{
			name: "When Azure returns 429 without Retry-After it should use default 5 minutes",
			err: &azcore.ResponseError{
				StatusCode:  429,
				RawResponse: &http.Response{Header: http.Header{}},
			},
			expectedRequeue: 5 * time.Minute,
			expectedMessage: "Azure API rate limit exceeded, retrying",
		},
		{
			name: "When Azure returns 429 with Retry-After seconds it should use that duration",
			err: &azcore.ResponseError{
				StatusCode: 429,
				RawResponse: &http.Response{
					Header: http.Header{
						"Retry-After": {"120"},
					},
				},
			},
			expectedRequeue: 120 * time.Second,
			expectedMessage: "Azure API rate limit exceeded, retrying",
		},
		{
			name: "When Azure returns 429 with nil RawResponse it should use default 5 minutes",
			err: &azcore.ResponseError{
				StatusCode:  429,
				RawResponse: nil,
			},
			expectedRequeue: 5 * time.Minute,
			expectedMessage: "Azure API rate limit exceeded, retrying",
		},
		{
			name: "When Azure returns 429 with OperationNotAllowed ErrorCode it should still classify as rate limit",
			err: &azcore.ResponseError{
				StatusCode:  429,
				ErrorCode:   errorCodeOperationNotAllowed,
				RawResponse: &http.Response{Header: http.Header{}},
			},
			expectedRequeue: 5 * time.Minute,
			expectedMessage: "Azure API rate limit exceeded, retrying",
		},
		{
			name:            "When Azure returns 403 without ErrorCode it should requeue after 10 minutes",
			err:             &azcore.ResponseError{StatusCode: 403},
			expectedRequeue: 10 * time.Minute,
			expectedMessage: "Azure API permission denied, check service principal permissions",
		},
		{
			name:            "When Azure returns 409 without ErrorCode it should requeue after 30 seconds",
			err:             &azcore.ResponseError{StatusCode: 409},
			expectedRequeue: 30 * time.Second,
			expectedMessage: "Azure resource conflict, retrying",
		},
		{
			name: "When Azure returns 500 it should requeue after 2 minutes",
			err: &azcore.ResponseError{
				StatusCode: 500,
				ErrorCode:  "InternalServerError",
			},
			expectedRequeue: 2 * time.Minute,
			expectedMessage: "Azure API error (HTTP 500): InternalServerError",
		},
		{
			name:            "When error is not Azure it should requeue after 2 minutes",
			err:             errors.New("network timeout"),
			expectedRequeue: 2 * time.Minute,
			expectedMessage: "Unexpected error: network timeout",
		},
		// ErrorCode-based classification tests
		{
			name: "When ErrorCode is RequestDisallowedByPolicy it should return blocked by policy message",
			err: &azcore.ResponseError{
				StatusCode: 403,
				ErrorCode:  errorCodeRequestDisallowedByPolicy,
			},
			expectedRequeue: 10 * time.Minute,
			expectedMessage: "Azure resource creation blocked by policy",
		},
		{
			name: "When ErrorCode is RequestDisallowedByPolicy with PolicyViolation additionalInfo it should include policy name and assignment ID",
			err: &azcore.ResponseError{
				StatusCode: 403,
				ErrorCode:  errorCodeRequestDisallowedByPolicy,
				RawResponse: &http.Response{
					Body: newReadCloser(`{"error":{"code":"RequestDisallowedByPolicy","message":"Resource was disallowed by policy.","additionalInfo":[{"type":"PolicyViolation","info":{"policyDefinitionDisplayName":"Deny public IP","policyAssignmentId":"/subscriptions/sub-1/providers/Microsoft.Authorization/policyAssignments/deny-public-ip"}}]}}`),
				},
			},
			expectedRequeue: 10 * time.Minute,
			expectedMessage: `Azure resource creation blocked by policy "Deny public IP" (assignment: /subscriptions/sub-1/providers/Microsoft.Authorization/policyAssignments/deny-public-ip)`,
		},
		{
			name: "When ErrorCode is RequestDisallowedByPolicy with assignment ID only it should include the assignment ID",
			err: &azcore.ResponseError{
				StatusCode: 403,
				ErrorCode:  errorCodeRequestDisallowedByPolicy,
				RawResponse: &http.Response{
					Body: newReadCloser(`{"error":{"code":"RequestDisallowedByPolicy","message":"Resource was disallowed by policy.","additionalInfo":[{"type":"PolicyViolation","info":{"policyAssignmentId":"/subscriptions/sub-1/providers/Microsoft.Authorization/policyAssignments/deny-public-ip"}}]}}`),
				},
			},
			expectedRequeue: 10 * time.Minute,
			expectedMessage: `Azure resource creation blocked by policy (assignment: /subscriptions/sub-1/providers/Microsoft.Authorization/policyAssignments/deny-public-ip)`,
		},
		{
			name: "When ErrorCode is QuotaExceeded it should return quota exceeded message",
			err: &azcore.ResponseError{
				StatusCode: 403,
				ErrorCode:  errorCodeQuotaExceeded,
			},
			expectedRequeue: 10 * time.Minute,
			expectedMessage: "Azure quota exceeded",
		},
		{
			name: "When ErrorCode is OperationNotAllowed (non-429) it should return operation not allowed message",
			err: &azcore.ResponseError{
				StatusCode: 403,
				ErrorCode:  errorCodeOperationNotAllowed,
			},
			expectedRequeue: 10 * time.Minute,
			expectedMessage: "Azure operation not allowed, check subscription quota and resource limits",
		},
		{
			name: "When ErrorCode is AllocationFailed it should return allocation failed message with existing 409 requeue interval",
			err: &azcore.ResponseError{
				StatusCode: 409,
				ErrorCode:  errorCodeAllocationFailed,
			},
			expectedRequeue: 30 * time.Second,
			expectedMessage: "Azure allocation failed; requested resource capacity may not be available in the requested zone",
		},
		{
			name: "When ErrorCode is ConflictingResourceName it should return name conflict message with existing 409 requeue interval",
			err: &azcore.ResponseError{
				StatusCode: 409,
				ErrorCode:  errorCodeConflictingResourceName,
			},
			expectedRequeue: 30 * time.Second,
			expectedMessage: "Azure resource name conflict; purge soft-deleted resource or choose a different name",
		},
		{
			name: "When ErrorCode is RoleAssignmentExists it should return role assignment message",
			err: &azcore.ResponseError{
				StatusCode: 409,
				ErrorCode:  errorCodeRoleAssignmentExists,
			},
			expectedRequeue: 30 * time.Second,
			expectedMessage: "Azure role assignment already exists",
		},
		{
			name: "When ErrorCode is SkuNotAvailable it should return SKU not available message with existing 409 requeue interval",
			err: &azcore.ResponseError{
				StatusCode: 409,
				ErrorCode:  errorCodeSkuNotAvailable,
			},
			expectedRequeue: 30 * time.Second,
			expectedMessage: "Azure SKU not available in the requested region or zone",
		},
		{
			name: "When ErrorCode is unrecognized it should fall through to StatusCode handling",
			err: &azcore.ResponseError{
				StatusCode: 500,
				ErrorCode:  "SomethingUnexpected",
			},
			expectedRequeue: 2 * time.Minute,
			expectedMessage: "Azure API error (HTTP 500): SomethingUnexpected",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requeue, message := ClassifyAzureError(tt.err)
			if requeue != tt.expectedRequeue {
				t.Errorf("expected requeue %v, got %v", tt.expectedRequeue, requeue)
			}
			if tt.expectedMessage != "" && message != tt.expectedMessage {
				t.Errorf("expected message %q, got %q", tt.expectedMessage, message)
			}
			if tt.messageContains != "" && !strings.Contains(message, tt.messageContains) {
				t.Errorf("expected message to contain %q, got %q", tt.messageContains, message)
			}
		})
	}

	t.Run("When classifying the same RequestDisallowedByPolicy error twice it should preserve policy details", func(t *testing.T) {
		err := &azcore.ResponseError{
			StatusCode: 403,
			ErrorCode:  errorCodeRequestDisallowedByPolicy,
			RawResponse: &http.Response{
				Body: newReadCloser(`{"error":{"code":"RequestDisallowedByPolicy","message":"Resource was disallowed by policy.","additionalInfo":[{"type":"PolicyViolation","info":{"policyDefinitionDisplayName":"Deny public IP","policyAssignmentId":"/subscriptions/sub-1/providers/Microsoft.Authorization/policyAssignments/deny-public-ip"}}]}}`),
			},
		}

		expected := `Azure resource creation blocked by policy "Deny public IP" (assignment: /subscriptions/sub-1/providers/Microsoft.Authorization/policyAssignments/deny-public-ip)`
		for i := 1; i <= 2; i++ {
			requeue, message := ClassifyAzureError(err)
			if requeue != 10*time.Minute {
				t.Fatalf("call %d: expected requeue 10m, got %v", i, requeue)
			}
			if message != expected {
				t.Fatalf("call %d: expected message %q, got %q", i, expected, message)
			}
		}
	})
}

func TestExtractPolicyDetails(t *testing.T) {
	tests := []struct {
		name             string
		err              error
		expectedPolicy   string
		expectedAssignID string
	}{
		{
			name:             "When error is not an Azure error it should return empty strings",
			err:              errors.New("not an azure error"),
			expectedPolicy:   "",
			expectedAssignID: "",
		},
		{
			name: "When RawResponse is nil it should return empty strings",
			err: &azcore.ResponseError{
				StatusCode:  403,
				RawResponse: nil,
			},
			expectedPolicy:   "",
			expectedAssignID: "",
		},
		{
			name: "When body is nil it should return empty strings",
			err: &azcore.ResponseError{
				StatusCode: 403,
				RawResponse: &http.Response{
					Body: nil,
				},
			},
			expectedPolicy:   "",
			expectedAssignID: "",
		},
		{
			name: "When body contains malformed JSON it should return empty strings",
			err: &azcore.ResponseError{
				StatusCode: 403,
				RawResponse: &http.Response{
					Body: newReadCloser("not json"),
				},
			},
			expectedPolicy:   "",
			expectedAssignID: "",
		},
		{
			name: "When body contains empty details array it should return empty strings",
			err: &azcore.ResponseError{
				StatusCode: 403,
				RawResponse: &http.Response{
					Body: newReadCloser(`{"error":{"code":"RequestDisallowedByPolicy","message":"denied","details":[]}}`),
				},
			},
			expectedPolicy:   "",
			expectedAssignID: "",
		},
		{
			name: "When body contains PolicyViolation additionalInfo it should extract policy display name and assignment ID",
			err: &azcore.ResponseError{
				StatusCode: 403,
				RawResponse: &http.Response{
					Body: newReadCloser(`{"error":{"code":"RequestDisallowedByPolicy","message":"Resource 'my-lb' was disallowed by policy.","additionalInfo":[{"type":"PolicyViolation","info":{"policyDefinitionDisplayName":"Deny Public IP Addresses","policyDefinitionName":"deny-public-ip-def","policyAssignmentDisplayName":"Deny Public IP Assignment","policyAssignmentId":"/subscriptions/xxx/providers/Microsoft.Authorization/policyAssignments/deny-public-ip","policyAssignmentName":"deny-public-ip"}}]}}`),
				},
			},
			expectedPolicy:   "Deny Public IP Addresses",
			expectedAssignID: "/subscriptions/xxx/providers/Microsoft.Authorization/policyAssignments/deny-public-ip",
		},
		{
			name: "When PolicyViolation is nested inside error details additionalInfo it should extract policy name and assignment ID",
			err: &azcore.ResponseError{
				StatusCode: 403,
				RawResponse: &http.Response{
					Body: newReadCloser(`{"error":{"code":"RequestDisallowedByPolicy","message":"Resource blocked by policy.","details":[{"code":"RequestDisallowedByPolicy","message":"denied","additionalInfo":[{"type":"PolicyViolation","info":{"policyDefinitionName":"require-tags-def","policyAssignmentId":"/subscriptions/xxx/providers/Microsoft.Authorization/policyAssignments/require-tags"}}]}]}}`),
				},
			},
			expectedPolicy:   "require-tags-def",
			expectedAssignID: "/subscriptions/xxx/providers/Microsoft.Authorization/policyAssignments/require-tags",
		},
		{
			name: "When body contains only unrelated error detail codes it should not treat them as policy names",
			err: &azcore.ResponseError{
				StatusCode: 403,
				RawResponse: &http.Response{
					Body: newReadCloser(`{"error":{"code":"RequestDisallowedByPolicy","message":"Resource blocked by policy.","details":[{"code":"BadRequest","message":"some unrelated detail"}]}}`),
				},
			},
			expectedPolicy:   "",
			expectedAssignID: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy, assignID := extractPolicyDetails(tt.err)
			if policy != tt.expectedPolicy {
				t.Errorf("expected policy %q, got %q", tt.expectedPolicy, policy)
			}
			if assignID != tt.expectedAssignID {
				t.Errorf("expected assignmentID %q, got %q", tt.expectedAssignID, assignID)
			}
		})
	}
}
