package healthcheck

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/awsapi"
	"github.com/openshift/hypershift/support/testutil"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/smithy-go"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/go-logr/logr"
	"go.uber.org/mock/gomock"
	"golang.org/x/oauth2"
)

func TestHealthCheckUpdater_RunCheck(t *testing.T) {
	hcpKey := client.ObjectKey{Namespace: "clusters-test", Name: "test-hcp"}

	newHCP := func(platform hyperv1.PlatformSpec, conditions ...metav1.Condition) *hyperv1.HostedControlPlane {
		return &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{
				Name:       hcpKey.Name,
				Namespace:  hcpKey.Namespace,
				Generation: 1,
			},
			Spec: hyperv1.HostedControlPlaneSpec{
				Platform: platform,
			},
			Status: hyperv1.HostedControlPlaneStatus{
				Conditions: conditions,
			},
		}
	}

	kasAvailable := metav1.Condition{
		Type:   string(hyperv1.KubeAPIServerAvailable),
		Status: metav1.ConditionTrue,
	}

	testCases := []struct {
		name               string
		hcp                *hyperv1.HostedControlPlane
		ec2Err             error
		ec2ClientNil       bool
		gcpRegionErr       error
		getErr             error
		statusPatchErr     error
		expectNoPatch      bool
		expectErrorLog     bool
		expectedInfoLog    string
		expectedInterval   time.Duration
		expectedConditions map[hyperv1.ConditionType]metav1.ConditionStatus
	}{
		{
			name:             "When HostedControlPlane is not found, it should requeue at failureRequeueInterval without error log",
			hcp:              nil,
			expectedInfoLog:  "Health checks pending prerequisites, retrying",
			expectedInterval: failureRequeueInterval,
		},
		{
			name:             "When getting HostedControlPlane fails, it should log error and requeue at failureRequeueInterval",
			hcp:              nil,
			getErr:           errors.New("apiserver unavailable"),
			expectErrorLog:   true,
			expectedInterval: failureRequeueInterval,
		},
		{
			// The check no longer gates on the guest KAS: with KAS down during
			// teardown, a WIF exchange failure must still be reported as False so
			// DeleteOrphanedMachines can act on it.
			name: "When GCP KAS is not available and the WIF token exchange fails, it should persist False and requeue at failureRequeueInterval",
			hcp: newHCP(hyperv1.PlatformSpec{
				Type: hyperv1.GCPPlatform,
				GCP:  &hyperv1.GCPPlatformSpec{Project: "test-project", Region: "us-central1"},
			}),
			gcpRegionErr:     &oauth2.RetrieveError{Response: &http.Response{StatusCode: http.StatusBadRequest}, Body: []byte(`{"error":"invalid_grant","error_description":"pool does not exist"}`)},
			expectErrorLog:   true,
			expectedInterval: failureRequeueInterval,
			expectedConditions: map[hyperv1.ConditionType]metav1.ConditionStatus{
				hyperv1.ValidGCPWorkloadIdentity: metav1.ConditionFalse,
				hyperv1.ValidGCPCredentials:      metav1.ConditionUnknown,
			},
		},
		{
			name: "When GCP KAS is not available and the compute client is unavailable, it should set Unknown and requeue at failureRequeueInterval without error log",
			hcp: newHCP(hyperv1.PlatformSpec{
				Type: hyperv1.GCPPlatform,
				GCP:  &hyperv1.GCPPlatformSpec{Project: "test-project", Region: "us-central1"},
			}),
			gcpRegionErr:     errComputeClientUnavailable,
			expectedInfoLog:  "Health checks pending prerequisites, retrying",
			expectedInterval: failureRequeueInterval,
			expectedConditions: map[hyperv1.ConditionType]metav1.ConditionStatus{
				hyperv1.ValidGCPWorkloadIdentity: metav1.ConditionUnknown,
				hyperv1.ValidGCPCredentials:      metav1.ConditionUnknown,
			},
		},
		{
			name: "When GCP compute client is unavailable, it should set Unknown and requeue at failureRequeueInterval without error log",
			hcp: newHCP(hyperv1.PlatformSpec{
				Type: hyperv1.GCPPlatform,
				GCP:  &hyperv1.GCPPlatformSpec{Project: "test-project", Region: "us-central1"},
			}, kasAvailable),
			gcpRegionErr:     errComputeClientUnavailable,
			expectedInfoLog:  "Health checks pending prerequisites, retrying",
			expectedInterval: failureRequeueInterval,
			expectedConditions: map[hyperv1.ConditionType]metav1.ConditionStatus{
				hyperv1.ValidGCPWorkloadIdentity: metav1.ConditionUnknown,
				hyperv1.ValidGCPCredentials:      metav1.ConditionUnknown,
			},
		},
		{
			name: "When GCP WIF token exchange fails, it should persist False, log error, and requeue at failureRequeueInterval",
			hcp: newHCP(hyperv1.PlatformSpec{
				Type: hyperv1.GCPPlatform,
				GCP:  &hyperv1.GCPPlatformSpec{Project: "test-project", Region: "us-central1"},
			}, kasAvailable),
			gcpRegionErr:     &oauth2.RetrieveError{Response: &http.Response{StatusCode: http.StatusBadRequest}, Body: []byte(`{"error":"invalid_grant","error_description":"pool does not exist"}`)},
			expectErrorLog:   true,
			expectedInterval: failureRequeueInterval,
			expectedConditions: map[hyperv1.ConditionType]metav1.ConditionStatus{
				hyperv1.ValidGCPWorkloadIdentity: metav1.ConditionFalse,
				hyperv1.ValidGCPCredentials:      metav1.ConditionUnknown,
			},
		},
		{
			name: "When GCP health check succeeds, it should set True and requeue at successRequeueInterval",
			hcp: newHCP(hyperv1.PlatformSpec{
				Type: hyperv1.GCPPlatform,
				GCP:  &hyperv1.GCPPlatformSpec{Project: "test-project", Region: "us-central1"},
			}, kasAvailable),
			gcpRegionErr:     nil,
			expectedInfoLog:  "Health checks succeeded",
			expectedInterval: successRequeueInterval,
			expectedConditions: map[hyperv1.ConditionType]metav1.ConditionStatus{
				hyperv1.ValidGCPWorkloadIdentity: metav1.ConditionTrue,
				hyperv1.ValidGCPCredentials:      metav1.ConditionTrue,
			},
		},
		{
			name: "When AWS EC2 client is nil, it should set Unknown and requeue at failureRequeueInterval without error log",
			hcp: newHCP(hyperv1.PlatformSpec{
				Type: hyperv1.AWSPlatform,
				AWS:  &hyperv1.AWSPlatformSpec{},
			}),
			ec2ClientNil:     true,
			expectedInfoLog:  "Health checks pending prerequisites, retrying",
			expectedInterval: failureRequeueInterval,
			expectedConditions: map[hyperv1.ConditionType]metav1.ConditionStatus{
				hyperv1.ValidAWSIdentityProvider: metav1.ConditionUnknown,
			},
		},
		{
			name: "When AWS DescribeVpcEndpoints returns AccessDenied, it should persist False, log error, and requeue at failureRequeueInterval",
			hcp: newHCP(hyperv1.PlatformSpec{
				Type: hyperv1.AWSPlatform,
				AWS:  &hyperv1.AWSPlatformSpec{},
			}),
			ec2Err:           &smithy.GenericAPIError{Code: "AccessDenied", Message: "Not authorized"},
			expectErrorLog:   true,
			expectedInterval: failureRequeueInterval,
			expectedConditions: map[hyperv1.ConditionType]metav1.ConditionStatus{
				hyperv1.ValidAWSIdentityProvider: metav1.ConditionFalse,
			},
		},
		{
			name: "When AWS DescribeVpcEndpoints succeeds, it should set True and requeue at successRequeueInterval",
			hcp: newHCP(hyperv1.PlatformSpec{
				Type: hyperv1.AWSPlatform,
				AWS:  &hyperv1.AWSPlatformSpec{},
			}),
			ec2Err:           nil,
			expectedInfoLog:  "Health checks succeeded",
			expectedInterval: successRequeueInterval,
			expectedConditions: map[hyperv1.ConditionType]metav1.ConditionStatus{
				hyperv1.ValidAWSIdentityProvider: metav1.ConditionTrue,
			},
		},
		{
			name: "When AWS DescribeVpcEndpoints succeeds but status patch fails, it should log error and requeue at failureRequeueInterval",
			hcp: newHCP(hyperv1.PlatformSpec{
				Type: hyperv1.AWSPlatform,
				AWS:  &hyperv1.AWSPlatformSpec{},
			}),
			ec2Err:           nil,
			statusPatchErr:   errors.New("optimistic lock conflict"),
			expectErrorLog:   true,
			expectedInterval: failureRequeueInterval,
		},
		{
			name: "When platform has no identity health check, it should skip status patch and requeue at successRequeueInterval",
			hcp: newHCP(hyperv1.PlatformSpec{
				Type: hyperv1.AzurePlatform,
			}),
			expectNoPatch:    true,
			expectedInfoLog:  "Health checks succeeded",
			expectedInterval: successRequeueInterval,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			statusPatchCalled := false
			builder := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithStatusSubresource(&hyperv1.HostedControlPlane{}).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if tc.getErr != nil {
							return tc.getErr
						}
						return c.Get(ctx, key, obj, opts...)
					},
					SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						statusPatchCalled = true
						if tc.statusPatchErr != nil {
							return tc.statusPatchErr
						}
						return c.Status().Patch(ctx, obj, patch, opts...)
					},
				})
			if tc.hcp != nil {
				builder = builder.WithObjects(tc.hcp)
			}
			fakeClient := builder.Build()

			if tc.hcp != nil && tc.hcp.Spec.Platform.Type == hyperv1.AWSPlatform {
				old := ec2ClientGetter
				t.Cleanup(func() { ec2ClientGetter = old })
				if tc.ec2ClientNil {
					ec2ClientGetter = func(context.Context) awsapi.EC2API { return nil }
				} else {
					mockCtrl := gomock.NewController(t)
					mockEC2 := awsapi.NewMockEC2API(mockCtrl)
					var out *ec2.DescribeVpcEndpointsOutput
					if tc.ec2Err == nil {
						out = &ec2.DescribeVpcEndpointsOutput{}
					}
					mockEC2.EXPECT().DescribeVpcEndpoints(gomock.Any(), gomock.Any()).Return(out, tc.ec2Err)
					ec2ClientGetter = func(context.Context) awsapi.EC2API { return mockEC2 }
				}
			}

			if tc.hcp != nil && tc.hcp.Spec.Platform.Type == hyperv1.GCPPlatform {
				injectedErr := tc.gcpRegionErr
				old := gcpRegionChecker
				gcpRegionChecker = func(_ context.Context, _, _ string) error { return injectedErr }
				t.Cleanup(func() { gcpRegionChecker = old })
			}

			logSink := &testutil.RecordingLogSink{}
			hcu := &HealthCheckUpdater{
				Client:             fakeClient,
				HostedControlPlane: hcpKey,
				log:                logr.New(logSink),
			}

			gotInterval := hcu.runCheck(t.Context())
			if gotInterval != tc.expectedInterval {
				t.Errorf("expected requeue interval %v, got %v", tc.expectedInterval, gotInterval)
			}
			if tc.expectNoPatch && statusPatchCalled {
				t.Error("expected no status patch call for platform without identity health checks")
			}

			if tc.expectErrorLog && len(logSink.Errs) == 0 {
				t.Error("expected an error log entry, got none")
			}
			if !tc.expectErrorLog && len(logSink.Errs) > 0 {
				t.Errorf("expected no error logs, got: %v", logSink.Errs)
			}
			if tc.expectedInfoLog != "" && !slices.Contains(logSink.InfoMsgs, tc.expectedInfoLog) {
				t.Errorf("expected info log %q, got %v", tc.expectedInfoLog, logSink.InfoMsgs)
			}
			if tc.expectedInterval != successRequeueInterval && slices.Contains(logSink.InfoMsgs, "Health checks succeeded") {
				t.Errorf("expected not to log %q when requeuing at %v", "Health checks succeeded", tc.expectedInterval)
			}

			if len(tc.expectedConditions) > 0 {
				updated := &hyperv1.HostedControlPlane{}
				if err := fakeClient.Get(t.Context(), hcpKey, updated); err != nil {
					t.Fatalf("failed to get updated HCP: %v", err)
				}
				for condType, wantStatus := range tc.expectedConditions {
					cond := meta.FindStatusCondition(updated.Status.Conditions, string(condType))
					if cond == nil {
						t.Fatalf("expected condition %s to be set", condType)
					}
					if cond.Status != wantStatus {
						t.Errorf("condition %s: expected status %v, got %v", condType, wantStatus, cond.Status)
					}
				}
			}
		})
	}

	t.Run("When GCP KAS stays unavailable across consecutive checks, it should skip redundant status patches and keep retrying at failureRequeueInterval", func(t *testing.T) {
		assertConsecutivePendingGCPChecks(t, hcpKey, newHCP(hyperv1.PlatformSpec{
			Type: hyperv1.GCPPlatform,
			GCP:  &hyperv1.GCPPlatformSpec{Project: "test-project", Region: "us-central1"},
		}))
	})
}

func assertConsecutivePendingGCPChecks(t *testing.T, hcpKey client.ObjectKey, hcp *hyperv1.HostedControlPlane) {
	t.Helper()

	patchCalls := 0
	var lastPatchData []byte
	fakeClient := fake.NewClientBuilder().
		WithScheme(api.Scheme).
		WithStatusSubresource(&hyperv1.HostedControlPlane{}).
		WithObjects(hcp).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				patchCalls++
				data, err := patch.Data(obj)
				if err != nil {
					return err
				}
				lastPatchData = data
				return c.Status().Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	logSink := &testutil.RecordingLogSink{}
	hcu := &HealthCheckUpdater{
		Client:             fakeClient,
		HostedControlPlane: hcpKey,
		log:                logr.New(logSink),
	}

	// First pending check persists the Unknown conditions with an optimistic lock.
	if got := hcu.runCheck(t.Context()); got != failureRequeueInterval {
		t.Fatalf("first check: expected requeue interval %v, got %v", failureRequeueInterval, got)
	}
	if patchCalls != 1 {
		t.Fatalf("first check: expected 1 status patch, got %d", patchCalls)
	}
	if !bytes.Contains(lastPatchData, []byte(`"resourceVersion"`)) {
		t.Errorf("first check: expected optimistic-lock resourceVersion in status patch, got %s", string(lastPatchData))
	}

	// Second pending check with unchanged status skips PATCH while still retrying at 30s.
	logSink.InfoMsgs = nil
	logSink.Errs = nil
	if got := hcu.runCheck(t.Context()); got != failureRequeueInterval {
		t.Fatalf("second check: expected requeue interval %v, got %v", failureRequeueInterval, got)
	}
	if patchCalls != 1 {
		t.Errorf("second check: expected no additional status patch (total 1), got %d", patchCalls)
	}
	if len(logSink.Errs) > 0 {
		t.Errorf("second check: expected no error logs, got %v", logSink.Errs)
	}
	if !slices.Contains(logSink.InfoMsgs, "Health checks pending prerequisites, retrying") {
		t.Errorf("second check: expected pending info log, got %v", logSink.InfoMsgs)
	}
}
