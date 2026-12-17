package catalogs

import (
	"errors"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	oapiv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/oapi"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/testutil"
	"github.com/openshift/hypershift/support/upsert"

	configv1 "github.com/openshift/api/config/v1"
	imagev1 "github.com/openshift/api/image/v1"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestCatalogsPredicate(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name                     string
		olmCatalogPlacement      hyperv1.OLMCatalogPlacement
		disableAllDefaultSources bool
		expectedResult           bool
	}{
		{
			name:                     "When OLMCatalogPlacement is Management and default sources are not disabled, it should return true",
			olmCatalogPlacement:      hyperv1.ManagementOLMCatalogPlacement,
			disableAllDefaultSources: false,
			expectedResult:           true,
		},
		{
			name:                     "When OLMCatalogPlacement is Guest, it should return false",
			olmCatalogPlacement:      hyperv1.GuestOLMCatalogPlacement,
			disableAllDefaultSources: false,
			expectedResult:           false,
		},
		{
			name:                     "When default sources are disabled, it should return false regardless of placement",
			olmCatalogPlacement:      hyperv1.ManagementOLMCatalogPlacement,
			disableAllDefaultSources: true,
			expectedResult:           false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					OLMCatalogPlacement: tc.olmCatalogPlacement,
				},
			}

			if tc.disableAllDefaultSources {
				hcp.Spec.Configuration = &hyperv1.ClusterConfiguration{
					OperatorHub: &configv1.OperatorHubSpec{
						DisableAllDefaultSources: true,
					},
				}
			}

			cpContext := component.WorkloadContext{
				HCP: hcp,
			}

			result, err := catalogsPredicate(cpContext)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(result).To(Equal(tc.expectedResult))
		})
	}
}

func TestImageStreamPredicate(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name                  string
		capabilityImageStream bool
		annotationPresent     bool
		expectedResult        bool
	}{
		{
			name:                  "When capabilityImageStream is false, it should return false",
			capabilityImageStream: false,
			annotationPresent:     false,
			expectedResult:        false,
		},
		{
			name:                  "When annotation is present, it should return false",
			capabilityImageStream: true,
			annotationPresent:     true,
			expectedResult:        false,
		},
		{
			name:                  "When capabilityImageStream is true and no annotation, it should return true",
			capabilityImageStream: true,
			annotationPresent:     false,
			expectedResult:        true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "test-namespace",
				},
			}

			if tc.annotationPresent {
				hcp.Annotations = map[string]string{
					hyperv1.RedHatOperatorsCatalogImageAnnotation: "some-image",
				}
			}

			catalogOpts := &catalogOptions{
				capabilityImageStream: tc.capabilityImageStream,
			}

			cpContext := component.WorkloadContext{
				HCP: hcp,
			}

			result := catalogOpts.imageStreamPredicate(cpContext)
			g.Expect(result).To(Equal(tc.expectedResult))
		})
	}
}

func TestNewCatalogComponents(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name                  string
		capabilityImageStream bool
		expectedCount         int
	}{
		{
			name:                  "When creating catalog components, it should return 3 components",
			capabilityImageStream: false,
			expectedCount:         3,
		},
		{
			name:                  "When creating catalog components with image stream capability, it should return 3 components",
			capabilityImageStream: true,
			expectedCount:         3,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			components := NewCatalogComponents(tc.capabilityImageStream)

			g.Expect(components).To(HaveLen(tc.expectedCount))
			expectedNames := []string{redhatOperatorsCatalogComponentName, communityOperatorsCatalogComponentName, certifiedOperatorsCatalogComponentName}
			for i, comp := range components {
				g.Expect(comp).ToNot(BeNil())
				g.Expect(comp.Name()).To(Equal(expectedNames[i]))
				// Only the component that manages the catalogs ImageStream bounds its tag history, using
				// the same catalog options as the component itself.
				wrapper, boundsHistory := comp.(*catalogImageStreamHistoryComponent)
				g.Expect(boundsHistory).To(Equal(comp.Name() == redhatOperatorsCatalogComponentName))
				if boundsHistory {
					g.Expect(wrapper.options).ToNot(BeNil())
					g.Expect(wrapper.options.capabilityImageStream).To(Equal(tc.capabilityImageStream))
				}
			}
		})
	}
}

// fakeCatalogComponent stands in for the wrapped framework component.
type fakeCatalogComponent struct {
	err         error
	onReconcile func()
}

func (f *fakeCatalogComponent) Name() string {
	return redhatOperatorsCatalogComponentName
}

func (f *fakeCatalogComponent) Reconcile(_ component.ControlPlaneContext) error {
	f.onReconcile()
	return f.err
}

func TestCatalogImageStreamHistoryComponent_Reconcile(t *testing.T) {
	t.Parallel()

	errReconcile := errors.New("synthetic reconcile failure")
	errPatch := errors.New("synthetic status patch failure")

	testCases := []struct {
		name               string
		placement          hyperv1.OLMCatalogPlacement
		historyLength      int
		reconcileErr       error
		patchErr           error
		expectedErrs       []error
		expectedSequence   []string
		expectedItemCounts map[string]int
	}{
		{
			name:               "When the wrapped reconcile succeeds, it should bound the history afterwards",
			placement:          hyperv1.ManagementOLMCatalogPlacement,
			historyLength:      7,
			expectedSequence:   []string{"reconcile", "get", "status patch"},
			expectedItemCounts: map[string]int{redhatOperatorsTag: 5},
		},
		{
			name:               "When the wrapped reconcile fails, it should still bound the history and return the reconcile error",
			placement:          hyperv1.ManagementOLMCatalogPlacement,
			historyLength:      7,
			reconcileErr:       errReconcile,
			expectedErrs:       []error{errReconcile},
			expectedSequence:   []string{"reconcile", "get", "status patch"},
			expectedItemCounts: map[string]int{redhatOperatorsTag: 5},
		},
		{
			name:               "When both the wrapped reconcile and the history bound fail, it should return both errors",
			placement:          hyperv1.ManagementOLMCatalogPlacement,
			historyLength:      7,
			reconcileErr:       errReconcile,
			patchErr:           errPatch,
			expectedErrs:       []error{errReconcile, errPatch},
			expectedSequence:   []string{"reconcile", "get", "status patch"},
			expectedItemCounts: map[string]int{redhatOperatorsTag: 7},
		},
		{
			name:               "When the history is within the limit, it should not write status after the wrapped reconcile",
			placement:          hyperv1.ManagementOLMCatalogPlacement,
			historyLength:      5,
			expectedSequence:   []string{"reconcile", "get"},
			expectedItemCounts: map[string]int{redhatOperatorsTag: 5},
		},
		{
			name:               "When the catalog component is disabled, it should not access the ImageStream after the wrapped reconcile",
			placement:          hyperv1.GuestOLMCatalogPlacement,
			historyLength:      7,
			reconcileErr:       errReconcile,
			expectedErrs:       []error{errReconcile},
			expectedSequence:   []string{"reconcile"},
			expectedItemCounts: map[string]int{redhatOperatorsTag: 7},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			imageStream := testCatalogsImageStream(testTagHistory(redhatOperatorsTag, tc.historyLength))
			calls := &imageStreamCalls{}
			base, intercepted := testImageStreamClient(calls, nil, tc.patchErr, nil, imageStream.DeepCopy())
			wrapped := &fakeCatalogComponent{
				err:         tc.reconcileErr,
				onReconcile: func() { calls.sequence = append(calls.sequence, "reconcile") },
			}
			c := &catalogImageStreamHistoryComponent{
				ControlPlaneComponent: wrapped,
				options:               &catalogOptions{capabilityImageStream: true},
			}
			cpContext := component.ControlPlaneContext{
				Context: t.Context(),
				Client:  intercepted,
				HCP: testCatalogsHCP(func(hcp *hyperv1.HostedControlPlane) {
					hcp.Spec.OLMCatalogPlacement = tc.placement
				}),
			}

			err := c.Reconcile(cpContext)
			if len(tc.expectedErrs) == 0 {
				g.Expect(err).ToNot(HaveOccurred())
			}
			for _, expectedErr := range tc.expectedErrs {
				g.Expect(err).To(MatchError(expectedErr))
			}
			g.Expect(calls.sequence).To(Equal(tc.expectedSequence))

			stored := &imagev1.ImageStream{}
			g.Expect(base.Get(t.Context(), client.ObjectKeyFromObject(imageStream), stored)).To(Succeed())
			expectBoundedHistory(g, stored, imageStream, tc.expectedItemCounts)
		})
	}

	// The same guarantees against the real framework component: the bound is not blocked by the
	// framework skipping or aborting its update, and its errors never reach the component status.
	realComponentCases := []struct {
		name                  string
		dependenciesAvailable bool
		patchErr              error
		expectedErr           error
		expectedErrSubstring  string
		expectedRolloutReason string
		expectedItemCount     int
	}{
		{
			name:                  "When the real catalog component waits for unavailable dependencies, it should still bound the history",
			expectedRolloutReason: hyperv1.WaitingForDependenciesReason,
			expectedItemCount:     5,
		},
		{
			name:                  "When the real catalog component fails to adapt its ImageStream, it should still bound the history and report only the reconcile error",
			dependenciesAvailable: true,
			expectedErrSubstring:  "failed to get pull secret",
			expectedRolloutReason: hyperv1.ReconciliationErrorReason,
			expectedItemCount:     5,
		},
		{
			name:                  "When bounding the history fails for the real catalog component, it should return the error without changing the component status",
			patchErr:              errPatch,
			expectedErr:           errPatch,
			expectedRolloutReason: hyperv1.WaitingForDependenciesReason,
			expectedItemCount:     7,
		},
	}

	for _, tc := range realComponentCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			imageProvider := testutil.FakeImageProvider()
			imageStream := testCatalogsImageStream(testTagHistory(redhatOperatorsTag, 7))
			objs := []client.Object{imageStream.DeepCopy()}
			if tc.dependenciesAvailable {
				for _, name := range []string{oapiv2.ComponentName, "kube-apiserver"} {
					objs = append(objs, &hyperv1.ControlPlaneComponent{
						ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testCatalogsNamespace},
						Status: hyperv1.ControlPlaneComponentStatus{
							Version: imageProvider.Version(),
							Conditions: []metav1.Condition{
								{Type: string(hyperv1.ControlPlaneComponentAvailable), Status: metav1.ConditionTrue, Reason: hyperv1.AsExpectedReason},
								{Type: string(hyperv1.ControlPlaneComponentRolloutComplete), Status: metav1.ConditionTrue, Reason: hyperv1.AsExpectedReason},
							},
						},
					})
				}
			}
			calls := &imageStreamCalls{}
			base, intercepted := testImageStreamClient(calls, nil, tc.patchErr, nil, objs...)
			var catalogComponent component.ControlPlaneComponent
			for _, comp := range NewCatalogComponents(true) {
				if comp.Name() == redhatOperatorsCatalogComponentName {
					catalogComponent = comp
				}
			}
			g.Expect(catalogComponent).ToNot(BeNil())
			cpContext := component.ControlPlaneContext{
				Context:              t.Context(),
				Client:               intercepted,
				HCP:                  testCatalogsHCP(nil),
				ReleaseImageProvider: imageProvider,
				ApplyProvider:        upsert.NewApplyProvider(false),
			}

			err := catalogComponent.Reconcile(cpContext)
			switch {
			case tc.expectedErr != nil:
				g.Expect(err).To(MatchError(tc.expectedErr))
			case tc.expectedErrSubstring != "":
				g.Expect(err).To(MatchError(ContainSubstring(tc.expectedErrSubstring)))
				g.Expect(err.Error()).ToNot(ContainSubstring("tag history"))
			default:
				g.Expect(err).ToNot(HaveOccurred())
			}

			componentStatus := &hyperv1.ControlPlaneComponent{}
			g.Expect(base.Get(t.Context(), client.ObjectKey{Namespace: testCatalogsNamespace, Name: redhatOperatorsCatalogComponentName}, componentStatus)).To(Succeed())
			rolloutComplete := meta.FindStatusCondition(componentStatus.Status.Conditions, string(hyperv1.ControlPlaneComponentRolloutComplete))
			g.Expect(rolloutComplete).ToNot(BeNil())
			g.Expect(rolloutComplete.Reason).To(Equal(tc.expectedRolloutReason))
			g.Expect(rolloutComplete.Message).ToNot(ContainSubstring("tag history"))

			stored := &imagev1.ImageStream{}
			g.Expect(base.Get(t.Context(), client.ObjectKeyFromObject(imageStream), stored)).To(Succeed())
			expectBoundedHistory(g, stored, imageStream, map[string]int{redhatOperatorsTag: tc.expectedItemCount})
		})
	}
}
