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

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/smithy-go"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/go-logr/logr"
	"go.uber.org/mock/gomock"
	"golang.org/x/oauth2"
)

type recordingLogSink struct {
	infoMsgs []string
	errs     []error
}

func (s *recordingLogSink) Init(logr.RuntimeInfo) {}
func (s *recordingLogSink) Enabled(int) bool      { return true }
func (s *recordingLogSink) Info(_ int, msg string, _ ...any) {
	s.infoMsgs = append(s.infoMsgs, msg)
}
func (s *recordingLogSink) Error(err error, _ string, _ ...any) {
	s.errs = append(s.errs, err)
}
func (s *recordingLogSink) WithValues(...any) logr.LogSink { return s }
func (s *recordingLogSink) WithName(string) logr.LogSink   { return s }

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
		initialPending     int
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
			name:             "When HostedControlPlane is not found during startup, it should requeue at startupRequeueInterval without error log",
			hcp:              nil,
			expectedInfoLog:  "Health checks pending prerequisites, retrying",
			expectedInterval: startupRequeueInterval,
		},
		{
			name:             "When HostedControlPlane stays not found after fast startup retries, it should fall back to failureRequeueInterval",
			hcp:              nil,
			initialPending:   maxFastStartupRetries,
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
			name: "When GCP compute client is unavailable during startup, it should set Unknown and requeue at startupRequeueInterval without error log",
			hcp: newHCP(hyperv1.PlatformSpec{
				Type: hyperv1.GCPPlatform,
				GCP:  &hyperv1.GCPPlatformSpec{Project: "test-project", Region: "us-central1"},
			}, kasAvailable),
			gcpRegionErr:     errComputeClientUnavailable,
			expectedInfoLog:  "Health checks pending prerequisites, retrying",
			expectedInterval: startupRequeueInterval,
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
			gcpRegionErr:     &oauth2.RetrieveError{Response: &http.Response{StatusCode: http.StatusUnauthorized}},
			expectErrorLog:   true,
			expectedInterval: failureRequeueInterval,
			expectedConditions: map[hyperv1.ConditionType]metav1.ConditionStatus{
				hyperv1.ValidGCPWorkloadIdentity: metav1.ConditionFalse,
				hyperv1.ValidGCPCredentials:      metav1.ConditionUnknown,
			},
		},
		{
			name: "When GCP health check succeeds without KAS condition, it should set True and requeue at successRequeueInterval",
			hcp: newHCP(hyperv1.PlatformSpec{
				Type: hyperv1.GCPPlatform,
				GCP:  &hyperv1.GCPPlatformSpec{Project: "test-project", Region: "us-central1"},
			}),
			gcpRegionErr:     nil,
			expectedInfoLog:  "Health checks succeeded",
			expectedInterval: successRequeueInterval,
			expectedConditions: map[hyperv1.ConditionType]metav1.ConditionStatus{
				hyperv1.ValidGCPWorkloadIdentity: metav1.ConditionTrue,
				hyperv1.ValidGCPCredentials:      metav1.ConditionTrue,
			},
		},
		{
			name: "When AWS EC2 client is nil during startup, it should set Unknown and requeue at startupRequeueInterval without error log",
			hcp: newHCP(hyperv1.PlatformSpec{
				Type: hyperv1.AWSPlatform,
				AWS:  &hyperv1.AWSPlatformSpec{},
			}),
			ec2ClientNil:     true,
			expectedInfoLog:  "Health checks pending prerequisites, retrying",
			expectedInterval: startupRequeueInterval,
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
			statusPatchErr:   errors.New("apiserver write error"),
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

			logSink := &recordingLogSink{}
			hcu := &HealthCheckUpdater{
				Client:             fakeClient,
				HostedControlPlane: hcpKey,
				log:                logr.New(logSink),
				pendingAttempts:    tc.initialPending,
			}

			gotInterval := hcu.runCheck(t.Context())
			if gotInterval != tc.expectedInterval {
				t.Errorf("expected requeue interval %v, got %v", tc.expectedInterval, gotInterval)
			}
			if tc.expectNoPatch && statusPatchCalled {
				t.Error("expected no status patch call for platform without identity health checks")
			}

			if tc.expectErrorLog && len(logSink.errs) == 0 {
				t.Error("expected an error log entry, got none")
			}
			if !tc.expectErrorLog && len(logSink.errs) > 0 {
				t.Errorf("expected no error logs, got: %v", logSink.errs)
			}
			if tc.expectedInfoLog != "" && !slices.Contains(logSink.infoMsgs, tc.expectedInfoLog) {
				t.Errorf("expected info log %q, got %v", tc.expectedInfoLog, logSink.infoMsgs)
			}
			if tc.expectedInterval != successRequeueInterval && slices.Contains(logSink.infoMsgs, "Health checks succeeded") {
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

	t.Run("When GCP compute client stays unavailable across consecutive checks, it should skip redundant status patches and back off after fast startup retries", func(t *testing.T) {
		old := gcpRegionChecker
		gcpRegionChecker = func(_ context.Context, _, _ string) error { return errComputeClientUnavailable }
		t.Cleanup(func() { gcpRegionChecker = old })

		assertConsecutivePendingGCPChecks(t, hcpKey, newHCP(hyperv1.PlatformSpec{
			Type: hyperv1.GCPPlatform,
			GCP:  &hyperv1.GCPPlatformSpec{Project: "test-project", Region: "us-central1"},
		}))
	})

	t.Run("When a concurrent HCP status update causes a 409 conflict, it should retry and preserve unrelated conditions", func(t *testing.T) {
		assertConflictRetryPreservesConditions(t, hcpKey, newHCP(hyperv1.PlatformSpec{
			Type: hyperv1.AWSPlatform,
			AWS:  &hyperv1.AWSPlatformSpec{},
		}, kasAvailable))
	})
}

func assertConflictRetryPreservesConditions(t *testing.T, hcpKey client.ObjectKey, hcp *hyperv1.HostedControlPlane) {
	t.Helper()

	old := ec2ClientGetter
	t.Cleanup(func() { ec2ClientGetter = old })
	mockCtrl := gomock.NewController(t)
	mockEC2 := awsapi.NewMockEC2API(mockCtrl)
	mockEC2.EXPECT().DescribeVpcEndpoints(gomock.Any(), gomock.Any()).Return(&ec2.DescribeVpcEndpointsOutput{}, nil)
	ec2ClientGetter = func(context.Context) awsapi.EC2API { return mockEC2 }

	patchAttempts := 0
	fakeClient := fake.NewClientBuilder().
		WithScheme(api.Scheme).
		WithStatusSubresource(&hyperv1.HostedControlPlane{}).
		WithObjects(hcp).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				patchAttempts++
				if patchAttempts == 1 {
					return apierrors.NewConflict(schema.GroupResource{Group: "hypershift.openshift.io", Resource: "hostedcontrolplanes"}, hcpKey.Name, errors.New("concurrent update"))
				}
				return c.Status().Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	hcu := &HealthCheckUpdater{
		Client:             fakeClient,
		HostedControlPlane: hcpKey,
		log:                logr.Discard(),
	}

	if got := hcu.runCheck(t.Context()); got != successRequeueInterval {
		t.Fatalf("expected requeue interval %v after conflict retry, got %v", successRequeueInterval, got)
	}
	if patchAttempts != 2 {
		t.Fatalf("expected 2 patch attempts (1 conflict + 1 retry), got %d", patchAttempts)
	}

	updated := &hyperv1.HostedControlPlane{}
	if err := fakeClient.Get(t.Context(), hcpKey, updated); err != nil {
		t.Fatalf("failed to get updated HCP: %v", err)
	}
	if cond := meta.FindStatusCondition(updated.Status.Conditions, string(hyperv1.ValidAWSIdentityProvider)); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Errorf("expected ValidAWSIdentityProvider=True, got %+v", cond)
	}
	if cond := meta.FindStatusCondition(updated.Status.Conditions, string(hyperv1.KubeAPIServerAvailable)); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Errorf("expected unrelated KubeAPIServerAvailable condition to be preserved, got %+v", cond)
	}
}

func TestHealthCheckUpdater_Start(t *testing.T) {
	t.Run("When Start is called, it should run the initial health check immediately", func(t *testing.T) {
		hcpKey := client.ObjectKey{Namespace: "clusters-test", Name: "test-hcp"}
		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{
				Name:       hcpKey.Name,
				Namespace:  hcpKey.Namespace,
				Generation: 1,
			},
			Spec: hyperv1.HostedControlPlaneSpec{
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.AWSPlatform,
					AWS:  &hyperv1.AWSPlatformSpec{},
				},
			},
		}

		fakeClient := fake.NewClientBuilder().
			WithScheme(api.Scheme).
			WithStatusSubresource(&hyperv1.HostedControlPlane{}).
			WithObjects(hcp).
			Build()

		checked := make(chan struct{}, 1)
		old := ec2ClientGetter
		t.Cleanup(func() { ec2ClientGetter = old })
		mockCtrl := gomock.NewController(t)
		mockEC2 := awsapi.NewMockEC2API(mockCtrl)
		mockEC2.EXPECT().DescribeVpcEndpoints(gomock.Any(), gomock.Any()).DoAndReturn(
			func(context.Context, *ec2.DescribeVpcEndpointsInput, ...func(*ec2.Options)) (*ec2.DescribeVpcEndpointsOutput, error) {
				select {
				case checked <- struct{}{}:
				default:
				}
				return &ec2.DescribeVpcEndpointsOutput{}, nil
			},
		)
		ec2ClientGetter = func(context.Context) awsapi.EC2API { return mockEC2 }

		ctx, cancel := context.WithCancel(ctrl.LoggerInto(t.Context(), logr.Discard()))
		defer cancel()

		hcu := &HealthCheckUpdater{
			Client:             fakeClient,
			HostedControlPlane: hcpKey,
		}

		done := make(chan error, 1)
		go func() {
			done <- hcu.Start(ctx)
		}()

		select {
		case <-checked:
			cancel()
		case <-time.After(2 * time.Second):
			cancel()
			t.Fatal("expected Start() to run initial health check immediately without waiting for failureRequeueInterval")
		}

		if err := <-done; err != nil {
			t.Fatalf("Start() returned unexpected error: %v", err)
		}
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

	logSink := &recordingLogSink{}
	hcu := &HealthCheckUpdater{
		Client:             fakeClient,
		HostedControlPlane: hcpKey,
		log:                logr.New(logSink),
	}

	// First pending check persists the Unknown conditions with an optimistic lock and fast startup requeue.
	if got := hcu.runCheck(t.Context()); got != startupRequeueInterval {
		t.Fatalf("first check: expected requeue interval %v, got %v", startupRequeueInterval, got)
	}
	if patchCalls != 1 {
		t.Fatalf("first check: expected 1 status patch, got %d", patchCalls)
	}
	if !bytes.Contains(lastPatchData, []byte(`"resourceVersion"`)) {
		t.Errorf("first check: expected optimistic-lock resourceVersion in status patch, got %s", string(lastPatchData))
	}

	// Subsequent pending checks with unchanged status skip PATCH and back off to 30s after maxFastStartupRetries.
	for i := 1; i < maxFastStartupRetries; i++ {
		if got := hcu.runCheck(t.Context()); got != startupRequeueInterval {
			t.Fatalf("check %d: expected requeue interval %v, got %v", i+1, startupRequeueInterval, got)
		}
	}
	logSink.infoMsgs = nil
	logSink.errs = nil
	if got := hcu.runCheck(t.Context()); got != failureRequeueInterval {
		t.Fatalf("after fast retries: expected requeue interval %v, got %v", failureRequeueInterval, got)
	}
	if patchCalls != 1 {
		t.Errorf("expected no additional status patch (total 1), got %d", patchCalls)
	}
	if len(logSink.errs) > 0 {
		t.Errorf("expected no error logs, got %v", logSink.errs)
	}
	if !slices.Contains(logSink.infoMsgs, "Health checks pending prerequisites, retrying") {
		t.Errorf("expected pending info log, got %v", logSink.infoMsgs)
	}
}
