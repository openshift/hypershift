package healthcheck

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	. "github.com/onsi/gomega"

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

func TestHealthCheckUpdater_Start(t *testing.T) {
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "")
	g := NewWithT(t)

	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-hcp",
			Namespace:  "test-namespace",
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
		WithObjects(hcp).
		WithStatusSubresource(&hyperv1.HostedControlPlane{}).
		Build()

	ctx, cancel := context.WithCancel(ctrl.LoggerInto(t.Context(), ctrl.Log.WithName("test")))
	defer cancel()

	hcu := &HealthCheckUpdater{
		Client:             fakeClient,
		HostedControlPlane: client.ObjectKeyFromObject(hcp),
	}

	done := make(chan error, 1)
	go func() {
		done <- hcu.Start(ctx)
	}()

	// Initial health check must execute immediately rather than waiting 30s for the first tick.
	g.Eventually(func(g Gomega) {
		updated := &hyperv1.HostedControlPlane{}
		g.Expect(fakeClient.Get(t.Context(), client.ObjectKeyFromObject(hcp), updated)).To(Succeed())
		cond := meta.FindStatusCondition(updated.Status.Conditions, string(hyperv1.ValidAWSIdentityProvider))
		g.Expect(cond).NotTo(BeNil())
	}, 2*time.Second, 20*time.Millisecond).Should(Succeed())

	cancel()
	g.Eventually(done, 2*time.Second).Should(Receive(BeNil()))
}

func TestHealthCheckUpdater_Update(t *testing.T) {
	t.Run("When HCP is not found, it should requeue at failureRequeueInterval", func(t *testing.T) {
		g := NewWithT(t)

		fakeClient := fake.NewClientBuilder().
			WithScheme(api.Scheme).
			WithStatusSubresource(&hyperv1.HostedControlPlane{}).
			Build()

		hcu := &HealthCheckUpdater{
			Client:             fakeClient,
			HostedControlPlane: client.ObjectKey{Namespace: "clusters-missing", Name: "missing"},
			log:                ctrl.Log.WithName("test"),
		}

		requeue, err := hcu.update(t.Context())
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(requeue).To(Equal(failureRequeueInterval))
	})

	t.Run("When GCP health check succeeds without KAS available, it should requeue at successRequeueInterval", func(t *testing.T) {
		g := NewWithT(t)

		old := gcpRegionChecker
		gcpRegionChecker = func(_ context.Context, _, _ string) error { return nil }
		defer func() { gcpRegionChecker = old }()

		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "test-gcp",
				Namespace:  "clusters-gcp",
				Generation: 1,
			},
			Spec: hyperv1.HostedControlPlaneSpec{
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.GCPPlatform,
					GCP:  &hyperv1.GCPPlatformSpec{Project: "proj", Region: "us-central1"},
				},
			},
		}

		fakeClient := fake.NewClientBuilder().
			WithScheme(api.Scheme).
			WithObjects(hcp).
			WithStatusSubresource(&hyperv1.HostedControlPlane{}).
			Build()

		hcu := &HealthCheckUpdater{
			Client:             fakeClient,
			HostedControlPlane: client.ObjectKeyFromObject(hcp),
			log:                ctrl.Log.WithName("test"),
		}

		requeue, err := hcu.update(t.Context())
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(requeue).To(Equal(successRequeueInterval))
	})

	t.Run("When GCP compute client is unavailable, it should not back off to 5 minutes", func(t *testing.T) {
		g := NewWithT(t)

		old := gcpRegionChecker
		gcpRegionChecker = func(_ context.Context, _, _ string) error { return errComputeClientUnavailable }
		defer func() { gcpRegionChecker = old }()

		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "test-gcp",
				Namespace:  "clusters-gcp",
				Generation: 1,
			},
			Spec: hyperv1.HostedControlPlaneSpec{
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.GCPPlatform,
					GCP:  &hyperv1.GCPPlatformSpec{Project: "proj", Region: "us-central1"},
				},
			},
		}

		fakeClient := fake.NewClientBuilder().
			WithScheme(api.Scheme).
			WithObjects(hcp).
			WithStatusSubresource(&hyperv1.HostedControlPlane{}).
			Build()

		hcu := &HealthCheckUpdater{
			Client:             fakeClient,
			HostedControlPlane: client.ObjectKeyFromObject(hcp),
			log:                ctrl.Log.WithName("test"),
		}

		requeue, err := hcu.update(t.Context())
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(requeue).To(Equal(startupRequeueInterval))

		// After maxFastStartupRetries, it should back off to failureRequeueInterval.
		hcu.pendingAttempts = maxFastStartupRetries
		requeue, err = hcu.update(t.Context())
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(requeue).To(Equal(failureRequeueInterval))
	})

	t.Run("When AWS HCP has a deletionTimestamp and EC2 client is unavailable, it should evaluate ValidAWSIdentityProvider and requeue at startupRequeueInterval", func(t *testing.T) {
		g := NewWithT(t)
		t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "")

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
					Type: hyperv1.AWSPlatform,
					AWS:  &hyperv1.AWSPlatformSpec{},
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

		requeue, err := hcu.update(ctx)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(requeue).To(Equal(startupRequeueInterval))

		updated := &hyperv1.HostedControlPlane{}
		g.Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(hcp), updated)).To(Succeed())

		condition := meta.FindStatusCondition(updated.Status.Conditions, string(hyperv1.ValidAWSIdentityProvider))
		g.Expect(condition).NotTo(BeNil())
		g.Expect(condition.Status).To(Equal(metav1.ConditionUnknown))
	})

	t.Run("When GCP HCP has a deletionTimestamp and credentials are unavailable, it should evaluate GCP identity conditions and requeue at startupRequeueInterval", func(t *testing.T) {
		g := NewWithT(t)

		old := gcpRegionChecker
		gcpRegionChecker = func(_ context.Context, _, _ string) error { return errComputeClientUnavailable }
		defer func() { gcpRegionChecker = old }()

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

		requeue, err := hcu.update(ctx)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(requeue).To(Equal(startupRequeueInterval))

		updated := &hyperv1.HostedControlPlane{}
		g.Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(hcp), updated)).To(Succeed())

		for _, condType := range []string{
			string(hyperv1.ValidGCPWorkloadIdentity),
			string(hyperv1.ValidGCPCredentials),
		} {
			condition := meta.FindStatusCondition(updated.Status.Conditions, condType)
			g.Expect(condition).NotTo(BeNil())
			g.Expect(condition.Status).To(Equal(metav1.ConditionUnknown))
		}
	})

	t.Run("When GCP Compute API returns HTTP 401, it should report error and back off to successRequeueInterval", func(t *testing.T) {
		g := NewWithT(t)

		old := gcpRegionChecker
		gcpRegionChecker = func(_ context.Context, _, _ string) error {
			return &googleapi.Error{Code: http.StatusUnauthorized, Message: "unauthorized"}
		}
		defer func() { gcpRegionChecker = old }()

		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "test-gcp-401", Namespace: "clusters-gcp", Generation: 1},
			Spec: hyperv1.HostedControlPlaneSpec{
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.GCPPlatform,
					GCP:  &hyperv1.GCPPlatformSpec{Project: "proj", Region: "us-central1"},
				},
			},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcp).WithStatusSubresource(&hyperv1.HostedControlPlane{}).Build()
		hcu := &HealthCheckUpdater{Client: fakeClient, HostedControlPlane: client.ObjectKeyFromObject(hcp), log: ctrl.Log.WithName("test")}

		requeue, err := hcu.update(t.Context())
		g.Expect(err).To(HaveOccurred())
		g.Expect(requeue).To(Equal(successRequeueInterval))
	})

	t.Run("When GCP WIF token exchange returns HTTP 401, it should report error and back off to successRequeueInterval", func(t *testing.T) {
		g := NewWithT(t)

		old := gcpRegionChecker
		gcpRegionChecker = func(_ context.Context, _, _ string) error {
			return &oauth2.RetrieveError{Response: &http.Response{StatusCode: http.StatusUnauthorized}}
		}
		defer func() { gcpRegionChecker = old }()

		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "test-gcp-wif-401", Namespace: "clusters-gcp", Generation: 1},
			Spec: hyperv1.HostedControlPlaneSpec{
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.GCPPlatform,
					GCP:  &hyperv1.GCPPlatformSpec{Project: "proj", Region: "us-central1"},
				},
			},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcp).WithStatusSubresource(&hyperv1.HostedControlPlane{}).Build()
		hcu := &HealthCheckUpdater{Client: fakeClient, HostedControlPlane: client.ObjectKeyFromObject(hcp), log: ctrl.Log.WithName("test")}

		requeue, err := hcu.update(t.Context())
		g.Expect(err).To(HaveOccurred())
		g.Expect(requeue).To(Equal(successRequeueInterval))
	})

	t.Run("When GCP Compute API returns a transient error, it should retry at startupRequeueInterval during startup and back off to failureRequeueInterval", func(t *testing.T) {
		g := NewWithT(t)

		old := gcpRegionChecker
		gcpRegionChecker = func(_ context.Context, _, _ string) error {
			return errors.New("temporary network timeout")
		}
		defer func() { gcpRegionChecker = old }()

		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "test-gcp-transient", Namespace: "clusters-gcp", Generation: 1},
			Spec: hyperv1.HostedControlPlaneSpec{
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.GCPPlatform,
					GCP:  &hyperv1.GCPPlatformSpec{Project: "proj", Region: "us-central1"},
				},
			},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcp).WithStatusSubresource(&hyperv1.HostedControlPlane{}).Build()
		hcu := &HealthCheckUpdater{Client: fakeClient, HostedControlPlane: client.ObjectKeyFromObject(hcp), log: ctrl.Log.WithName("test")}

		requeue, err := hcu.update(t.Context())
		g.Expect(err).To(HaveOccurred())
		g.Expect(requeue).To(Equal(startupRequeueInterval))
		g.Expect(hcu.pendingAttempts).To(Equal(1))

		// After maxFastStartupRetries, persistent transient errors should back off to failureRequeueInterval.
		hcu.pendingAttempts = maxFastStartupRetries
		requeue, err = hcu.update(t.Context())
		g.Expect(err).To(HaveOccurred())
		g.Expect(requeue).To(Equal(failureRequeueInterval))
	})

	t.Run("When AWS identity check returns a transient error while Unknown, it should retry at startupRequeueInterval before backing off", func(t *testing.T) {
		g := NewWithT(t)

		hcp := &hyperv1.HostedControlPlane{
			Spec: hyperv1.HostedControlPlaneSpec{
				Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
			},
			Status: hyperv1.HostedControlPlaneStatus{
				Conditions: []metav1.Condition{
					{
						Type:   string(hyperv1.ValidAWSIdentityProvider),
						Status: metav1.ConditionUnknown,
					},
				},
			},
		}
		hcu := &HealthCheckUpdater{}
		transientErrs := []error{errors.New("transient STS error")}

		g.Expect(hcu.requeueIntervalForHealthCheck(hcp, transientErrs)).To(Equal(startupRequeueInterval))
		g.Expect(hcu.pendingAttempts).To(Equal(1))

		hcu.pendingAttempts = maxFastStartupRetries
		g.Expect(hcu.requeueIntervalForHealthCheck(hcp, transientErrs)).To(Equal(failureRequeueInterval))
	})
}

func TestHasPendingIdentityCheck(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		hcp      *hyperv1.HostedControlPlane
		expected bool
	}{
		{
			name: "When AWS condition is absent, it should report pending",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform}},
			},
			expected: true,
		},
		{
			name: "When AWS condition is Unknown, it should report pending",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform}},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{{Type: string(hyperv1.ValidAWSIdentityProvider), Status: metav1.ConditionUnknown}},
				},
			},
			expected: true,
		},
		{
			name: "When AWS condition is True, it should not report pending",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform}},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{{Type: string(hyperv1.ValidAWSIdentityProvider), Status: metav1.ConditionTrue}},
				},
			},
			expected: false,
		},
		{
			name: "When AWS condition is False, it should not report pending",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform}},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{{Type: string(hyperv1.ValidAWSIdentityProvider), Status: metav1.ConditionFalse}},
				},
			},
			expected: false,
		},
		{
			name: "When GCP conditions are both True, it should not report pending",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform}},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{Type: string(hyperv1.ValidGCPWorkloadIdentity), Status: metav1.ConditionTrue},
						{Type: string(hyperv1.ValidGCPCredentials), Status: metav1.ConditionTrue},
					},
				},
			},
			expected: false,
		},
		{
			name: "When GCP WIF is False and credentials are Unknown, it should report pending",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform}},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{Type: string(hyperv1.ValidGCPWorkloadIdentity), Status: metav1.ConditionFalse},
						{Type: string(hyperv1.ValidGCPCredentials), Status: metav1.ConditionUnknown},
					},
				},
			},
			expected: true,
		},
		{
			name: "When GCP WIF is True and credentials are False, it should not report pending",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform}},
				Status: hyperv1.HostedControlPlaneStatus{
					Conditions: []metav1.Condition{
						{Type: string(hyperv1.ValidGCPWorkloadIdentity), Status: metav1.ConditionTrue},
						{Type: string(hyperv1.ValidGCPCredentials), Status: metav1.ConditionFalse},
					},
				},
			},
			expected: false,
		},
		{
			name: "When platform is non-AWS/GCP, it should not report pending",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{Platform: hyperv1.PlatformSpec{Type: hyperv1.AzurePlatform}},
			},
			expected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			g.Expect(hasPendingIdentityCheck(tc.hcp)).To(Equal(tc.expected))
		})
	}
}
