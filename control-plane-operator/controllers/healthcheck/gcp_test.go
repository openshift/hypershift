package healthcheck

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/api"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"golang.org/x/oauth2"
	"google.golang.org/api/googleapi"
)

func TestGCPHealthCheckIdentityProviderConditionLogic(t *testing.T) {
	testCases := []struct {
		name            string
		kasCondition    *metav1.Condition
		gcpSpec         *hyperv1.GCPPlatformSpec
		expectError     bool
		expectedStatus  metav1.ConditionStatus
		expectedReason  string
		expectedMessage string
	}{
		{
			// The check must not gate on the guest KAS: its subject token comes
			// from the management cluster, so it stays fresh during teardown with
			// KAS down. A missing KAS condition runs the real check; without
			// credentials the compute client is unavailable, so this stays
			// Unknown/pending.
			name:         "When KAS condition is missing and no credentials are available, it should set credentials condition to Unknown",
			kasCondition: nil,
			gcpSpec: &hyperv1.GCPPlatformSpec{
				Project: "test-project",
				Region:  "us-central1",
			},
			expectError:     false,
			expectedStatus:  metav1.ConditionUnknown,
			expectedReason:  hyperv1.StatusUnknownReason,
			expectedMessage: "GCP compute client is not available",
		},
		{
			name: "When KAS condition is False and no credentials are available, it should set credentials condition to Unknown",
			kasCondition: &metav1.Condition{
				Type:   string(hyperv1.KubeAPIServerAvailable),
				Status: metav1.ConditionFalse,
			},
			gcpSpec: &hyperv1.GCPPlatformSpec{
				Project: "test-project",
				Region:  "us-central1",
			},
			expectError:     false,
			expectedStatus:  metav1.ConditionUnknown,
			expectedReason:  hyperv1.StatusUnknownReason,
			expectedMessage: "GCP compute client is not available",
		},
		{
			name: "When KAS is available but GCP spec is missing, it should set credentials condition to Unknown",
			kasCondition: &metav1.Condition{
				Type:   string(hyperv1.KubeAPIServerAvailable),
				Status: metav1.ConditionTrue,
			},
			gcpSpec:         nil,
			expectError:     true,
			expectedStatus:  metav1.ConditionUnknown,
			expectedReason:  "MissingGCPConfiguration",
			expectedMessage: "GCP platform configuration is missing from HostedControlPlane spec",
		},
		{
			name: "When KAS is available with GCP spec but no credentials, it should set credentials condition to Unknown",
			kasCondition: &metav1.Condition{
				Type:   string(hyperv1.KubeAPIServerAvailable),
				Status: metav1.ConditionTrue,
			},
			gcpSpec: &hyperv1.GCPPlatformSpec{
				Project: "test-project",
				Region:  "us-central1",
			},
			expectError:    false,
			expectedStatus: metav1.ConditionUnknown,
			expectedReason: hyperv1.StatusUnknownReason,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-hcp",
					Namespace:  "test-namespace",
					Generation: 1,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.GCPPlatform,
						GCP:  tc.gcpSpec,
					},
				},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{},
				},
			}

			if tc.kasCondition != nil {
				meta.SetStatusCondition(&hcp.Status.Conditions, *tc.kasCondition)
			}

			outcome, err := gcpHealthCheckIdentityProvider(t.Context(), hcp)
			if tc.expectError && err == nil {
				t.Fatal("expected error but got nil")
			}
			if !tc.expectError && err != nil {
				t.Fatalf("expected no error but got: %v", err)
			}
			expectedOutcome := checkPending
			if tc.expectError {
				expectedOutcome = checkFailed
			}
			if outcome != expectedOutcome {
				t.Errorf("expected outcome %v, got %v", expectedOutcome, outcome)
			}

			for _, condType := range []string{
				string(hyperv1.ValidGCPWorkloadIdentity),
				string(hyperv1.ValidGCPCredentials),
			} {
				condition := meta.FindStatusCondition(hcp.Status.Conditions, condType)
				if condition == nil {
					t.Fatalf("%s condition was not set", condType)
				}
				if condition.Status != tc.expectedStatus {
					t.Errorf("%s: expected status %v, got %v", condType, tc.expectedStatus, condition.Status)
				}
				if condition.Reason != tc.expectedReason {
					t.Errorf("%s: expected reason %v, got %v", condType, tc.expectedReason, condition.Reason)
				}
				if tc.expectedMessage != "" && condition.Message != tc.expectedMessage {
					t.Errorf("%s: expected message %q, got %q", condType, tc.expectedMessage, condition.Message)
				}
				if condition.ObservedGeneration != hcp.Generation {
					t.Errorf("%s: expected ObservedGeneration %v, got %v", condType, hcp.Generation, condition.ObservedGeneration)
				}
			}
		})
	}
}

func TestUpdateRunsGCPIdentityCheckDuringDeletion(t *testing.T) {
	now := metav1.Now()
	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-hcp",
			Namespace:         "test-namespace",
			Generation:        1,
			DeletionTimestamp: &now,
			Finalizers:        []string{"test-finalizer"},
		},
		Spec: hyperv1.HostedControlPlaneSpec{
			Platform: hyperv1.PlatformSpec{
				Type: hyperv1.GCPPlatform,
				GCP: &hyperv1.GCPPlatformSpec{
					Project: "test-project",
					Region:  "us-central1",
				},
			},
		},
		Status: hyperv1.HostedControlPlaneStatus{
			Conditions: []metav1.Condition{},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(api.Scheme).
		WithObjects(hcp).
		WithStatusSubresource(&hyperv1.HostedControlPlane{}).
		Build()

	ctx := ctrl.LoggerInto(t.Context(), ctrl.Log.WithName("test"))

	hcu := &HealthCheckUpdater{
		Client:             fakeClient,
		HostedControlPlane: client.ObjectKeyFromObject(hcp),
		log:                ctrl.Log.WithName("test"),
	}

	outcome, err := hcu.update(ctx)
	if err != nil {
		t.Fatalf("update() should succeed when GCP credentials are not available, got: %v", err)
	}
	if outcome != checkPending {
		t.Errorf("expected outcome %v, got %v", checkPending, outcome)
	}

	updated := &hyperv1.HostedControlPlane{}
	if err := fakeClient.Get(ctx, client.ObjectKeyFromObject(hcp), updated); err != nil {
		t.Fatalf("failed to get updated HCP: %v", err)
	}

	for _, condType := range []string{
		string(hyperv1.ValidGCPWorkloadIdentity),
		string(hyperv1.ValidGCPCredentials),
	} {
		condition := meta.FindStatusCondition(updated.Status.Conditions, condType)
		if condition == nil {
			t.Fatalf("%s condition was not set during deletion", condType)
		}
		if condition.Status != metav1.ConditionUnknown {
			t.Errorf("%s: expected status %v, got %v", condType, metav1.ConditionUnknown, condition.Status)
		}
	}
}

func TestGCPHealthCheckConditionDifferentiation(t *testing.T) {
	kasTrue := &metav1.Condition{
		Type:   string(hyperv1.KubeAPIServerAvailable),
		Status: metav1.ConditionTrue,
	}
	gcpSpec := &hyperv1.GCPPlatformSpec{Project: "test-project", Region: "us-central1"}

	testCases := []struct {
		name               string
		kasCondition       *metav1.Condition
		regionErr          error
		expectedWIFStatus  metav1.ConditionStatus
		expectedCredStatus metav1.ConditionStatus
		expectedOutcome    checkOutcome
		expectError        bool
	}{
		{
			// A 400 invalid_grant without a gone-signal body is ambiguous — it
			// is also what a stale subject token produces — so it must stay
			// Unknown and keep retrying, never the False that authorizes
			// orphan-machine cleanup.
			name:               "When the WIF exchange fails ambiguously, it should set both conditions to Unknown",
			kasCondition:       kasTrue,
			regionErr:          &oauth2.RetrieveError{Response: &http.Response{StatusCode: http.StatusUnauthorized}, Body: []byte(`{"error":"invalid_client"}`)},
			expectedWIFStatus:  metav1.ConditionUnknown,
			expectedCredStatus: metav1.ConditionUnknown,
			expectedOutcome:    checkFailed,
			expectError:        true,
		},
		{
			// During teardown the guest KAS is down. The check must still
			// report a verified gone-signal exchange failure as
			// False/InvalidIdentityProvider so DeleteOrphanedMachines can strip
			// GCPMachine finalizers, instead of masking it as Unknown behind
			// the KAS gate.
			name:               "When KAS is unavailable and the WIF pool is deleted, it should set WIF to False and Credentials to Unknown",
			kasCondition:       nil,
			regionErr:          &oauth2.RetrieveError{Response: &http.Response{StatusCode: http.StatusBadRequest}, Body: []byte(`{"error":"invalid_grant","error_description":"pool does not exist"}`)},
			expectedWIFStatus:  metav1.ConditionFalse,
			expectedCredStatus: metav1.ConditionUnknown,
			expectedOutcome:    checkFailed,
			expectError:        true,
		},
		{
			// Regression: a disabled Compute API is a per-API state on a live
			// project the customer can fix; it must not be classified as
			// project deletion (which would set False/InvalidIdentityProvider
			// and strip GCPMachine finalizers, leaking VMs in a live project).
			name:         "When Compute API returns SERVICE_DISABLED, it should set both conditions to Unknown",
			kasCondition: kasTrue,
			regionErr: &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "permission denied",
				Errors:  []googleapi.ErrorItem{{Reason: "SERVICE_DISABLED"}},
			},
			expectedWIFStatus:  metav1.ConditionUnknown,
			expectedCredStatus: metav1.ConditionUnknown,
			expectedOutcome:    checkFailed,
			expectError:        true,
		},
		{
			name:         "When Compute API reports the project deleted, it should set WIF to True and Credentials to False",
			kasCondition: kasTrue,
			regionErr: &googleapi.Error{
				Code:    http.StatusForbidden,
				Message: "permission denied",
				Errors:  []googleapi.ErrorItem{{Reason: "PROJECT_DELETED"}},
			},
			expectedWIFStatus:  metav1.ConditionTrue,
			expectedCredStatus: metav1.ConditionFalse,
			expectedOutcome:    checkFailed,
			expectError:        true,
		},
		{
			name:               "When Compute API returns 401, it should set WIF to True and Credentials to False",
			kasCondition:       kasTrue,
			regionErr:          &googleapi.Error{Code: 401, Message: "Unauthorized"},
			expectedWIFStatus:  metav1.ConditionTrue,
			expectedCredStatus: metav1.ConditionFalse,
			expectedOutcome:    checkFailed,
			expectError:        true,
		},
		{
			name:               "When Compute API returns transient error, it should set both conditions to Unknown",
			kasCondition:       kasTrue,
			regionErr:          &googleapi.Error{Code: 500, Message: "Internal Server Error"},
			expectedWIFStatus:  metav1.ConditionUnknown,
			expectedCredStatus: metav1.ConditionUnknown,
			expectedOutcome:    checkFailed,
			expectError:        true,
		},
		{
			name:               "When Compute API succeeds, it should set both conditions to True",
			kasCondition:       kasTrue,
			regionErr:          nil,
			expectedWIFStatus:  metav1.ConditionTrue,
			expectedCredStatus: metav1.ConditionTrue,
			expectedOutcome:    checkSucceeded,
			expectError:        false,
		},
		{
			name:               "When compute client is unavailable, it should set both conditions to Unknown without returning an error",
			kasCondition:       kasTrue,
			regionErr:          errComputeClientUnavailable,
			expectedWIFStatus:  metav1.ConditionUnknown,
			expectedCredStatus: metav1.ConditionUnknown,
			expectedOutcome:    checkPending,
			expectError:        false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			injectedErr := tc.regionErr
			old := gcpRegionChecker
			gcpRegionChecker = func(_ context.Context, _, _ string) error { return injectedErr }
			defer func() { gcpRegionChecker = old }()

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Generation: 1},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform, GCP: gcpSpec},
				},
				Status: hyperv1.HostedControlPlaneStatus{Conditions: []metav1.Condition{}},
			}
			if tc.kasCondition != nil {
				meta.SetStatusCondition(&hcp.Status.Conditions, *tc.kasCondition)
			}

			outcome, err := gcpHealthCheckIdentityProvider(t.Context(), hcp)
			if tc.expectError && err == nil {
				t.Fatal("expected error but got nil")
			}
			if !tc.expectError && err != nil {
				t.Fatalf("expected no error but got: %v", err)
			}
			if outcome != tc.expectedOutcome {
				t.Errorf("expected outcome %v, got %v", tc.expectedOutcome, outcome)
			}

			wifCond := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ValidGCPWorkloadIdentity))
			if wifCond == nil {
				t.Fatal("ValidGCPWorkloadIdentity condition was not set")
			}
			if wifCond.Status != tc.expectedWIFStatus {
				t.Errorf("ValidGCPWorkloadIdentity: expected status %v, got %v", tc.expectedWIFStatus, wifCond.Status)
			}

			credCond := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.ValidGCPCredentials))
			if credCond == nil {
				t.Fatal("ValidGCPCredentials condition was not set")
			}
			if credCond.Status != tc.expectedCredStatus {
				t.Errorf("ValidGCPCredentials: expected status %v, got %v", tc.expectedCredStatus, credCond.Status)
			}
		})
	}
}

func TestIsComputeAuthError(t *testing.T) {
	testCases := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "When a 401 googleapi error occurs, it should classify the error as a compute auth error",
			err:  &googleapi.Error{Code: 401, Message: "Unauthorized"},
			want: true,
		},
		{
			name: "When a wrapped googleapi 401 error occurs, it should classify the error as a compute auth error",
			err:  fmt.Errorf("compute call failed: %w", &googleapi.Error{Code: 401}),
			want: true,
		},
		{
			name: "When a 403 googleapi error occurs, it should not classify the error as a compute auth error",
			err:  &googleapi.Error{Code: 403, Message: "Forbidden"},
			want: false,
		},
		{
			name: "When a 403 googleapi error with rateLimitExceeded occurs, it should not classify the error as a compute auth error",
			err:  &googleapi.Error{Code: 403, Errors: []googleapi.ErrorItem{{Reason: "rateLimitExceeded"}}},
			want: false,
		},
		{
			name: "When a 403 googleapi error with quotaExceeded occurs, it should not classify the error as a compute auth error",
			err:  &googleapi.Error{Code: 403, Errors: []googleapi.ErrorItem{{Reason: "quotaExceeded"}}},
			want: false,
		},
		{
			name: "When a 403 googleapi error with accessNotConfigured occurs, it should not classify the error as a compute auth error",
			err:  &googleapi.Error{Code: 403, Errors: []googleapi.ErrorItem{{Reason: "accessNotConfigured"}}},
			want: false,
		},
		{
			name: "When a 500 googleapi error occurs, it should not classify the error as a compute auth error",
			err:  &googleapi.Error{Code: 500, Message: "Internal Server Error"},
			want: false,
		},
		{
			name: "When an OAuth2 error occurs, it should not classify the error as a compute auth error",
			err:  &oauth2.RetrieveError{Response: &http.Response{StatusCode: http.StatusUnauthorized}},
			want: false,
		},
		{
			name: "When a generic error occurs, it should not classify the error as a compute auth error",
			err:  fmt.Errorf("network timeout"),
			want: false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isComputeAuthError(tc.err); got != tc.want {
				t.Errorf("isComputeAuthError() = %v, want %v", got, tc.want)
			}
		})
	}
}
