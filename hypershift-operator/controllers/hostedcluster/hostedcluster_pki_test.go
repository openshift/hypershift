package hostedcluster

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/featuregate"
	"github.com/openshift/hypershift/support/api"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// setFeatureSet configures the feature gate for a test and restores the
// previous feature set afterwards.
func setFeatureSet(t *testing.T, featureSet string) {
	t.Helper()
	previousFeatureSet := featuregate.FeatureSet()
	featuregate.ConfigureFeatureSet(featureSet)
	t.Cleanup(func() {
		featuregate.ConfigureFeatureSet(string(previousFeatureSet))
	})
}

func managedPKISpec() *hyperv1.PKIManagementSpec {
	return &hyperv1.PKIManagementSpec{ManagementType: hyperv1.ManagedPKI, Managed: hyperv1.ManagedPKISpec{}}
}

func unmanagedPKISpec() *hyperv1.PKIManagementSpec {
	return &hyperv1.PKIManagementSpec{ManagementType: hyperv1.UnmanagedPKI, Unmanaged: &hyperv1.UnmanagedPKISpec{}}
}

func legacyDisableAnnotation() map[string]string {
	return map[string]string{hyperv1.DisablePKIReconciliationAnnotation: "true"}
}

// hostedControlPlaneForPKITest builds a HostedControlPlane fixture. The
// adoption validation uses the Phase-0 observation of the HCP to decide
// whether a cluster already exists: a nil HCP means the control plane was
// never provisioned (creation-time adoption), a non-nil HCP means the
// cluster is already running its control plane.
func hostedControlPlaneForPKITest(pki *hyperv1.PKIManagementSpec, annotations map[string]string) *hyperv1.HostedControlPlane {
	return &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "example",
			Namespace:   "clusters-example",
			Annotations: annotations,
		},
		Spec: hyperv1.HostedControlPlaneSpec{
			PKI: pki,
		},
	}
}

// TestEnsurePKIManagementTypeRecord verifies that the reconciler records the
// adopted control plane PKI management mode in an annotation it never
// overwrites, so the mode stays durable if spec.pki is later pruned (for
// example when the ConfigurablePKI feature gate is disabled).
func TestEnsurePKIManagementTypeRecord(t *testing.T) {
	managedPKI := managedPKISpec()
	unmanagedPKI := unmanagedPKISpec()

	hostedCluster := func(annotations map[string]string, pki *hyperv1.PKIManagementSpec, generation int64) *hyperv1.HostedCluster {
		return &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "example",
				Namespace:   "clusters",
				Annotations: annotations,
				Generation:  generation,
			},
			Spec: hyperv1.HostedClusterSpec{
				PKI: pki,
			},
		}
	}

	testCases := []struct {
		name                string
		hc                  *hyperv1.HostedCluster
		hcp                 *hyperv1.HostedControlPlane
		featureSet          string
		expectedRecord      string
		expectedHCUnchanged bool
	}{
		{
			name:                "When spec.pki is unset, it should not record an annotation",
			hc:                  hostedCluster(nil, nil, 1),
			featureSet:          "Default",
			expectedHCUnchanged: true,
		},
		{
			name:           "When a cluster is created with spec.pki at generation 1, it should record the management mode",
			hc:             hostedCluster(nil, managedPKI, 1),
			featureSet:     "TechPreviewNoUpgrade",
			expectedRecord: "Managed",
		},
		{
			name:           "When a cluster created with spec.pki reaches generation 2 before its control plane exists, it should still record the management mode it was created with",
			hc:             hostedCluster(nil, unmanagedPKI, 2),
			featureSet:     "TechPreviewNoUpgrade",
			expectedRecord: "Unmanaged",
		},
		{
			name:           "When spec.pki is Unmanaged, it should record Unmanaged",
			hc:             hostedCluster(nil, unmanagedPKI, 1),
			featureSet:     "TechPreviewNoUpgrade",
			expectedRecord: "Unmanaged",
		},
		{
			name:                "When an annotation is already recorded, it should not overwrite it",
			hc:                  hostedCluster(map[string]string{hyperv1.PKIManagementTypeRecordAnnotation: "Unmanaged"}, managedPKI, 5),
			featureSet:          "TechPreviewNoUpgrade",
			expectedRecord:      "Unmanaged",
			expectedHCUnchanged: true,
		},
		{
			name:                "When the gate is disabled and spec.pki is set, it should not record an annotation",
			hc:                  hostedCluster(nil, managedPKI, 1),
			featureSet:          "Default",
			expectedHCUnchanged: true,
		},
		{
			name:                "When the gate is disabled and spec.pki is Unmanaged, it should not record an annotation",
			hc:                  hostedCluster(nil, unmanagedPKI, 1),
			featureSet:          "Default",
			expectedHCUnchanged: true,
		},
		{
			name:                "When an existing Managed cluster adopts an Unmanaged spec, it should not record it",
			hc:                  hostedCluster(nil, unmanagedPKI, 5),
			hcp:                 hostedControlPlaneForPKITest(nil, nil),
			featureSet:          "TechPreviewNoUpgrade",
			expectedHCUnchanged: true,
		},
		{
			name:           "When an existing Managed cluster adopts a Managed spec, it should record Managed",
			hc:             hostedCluster(nil, managedPKI, 5),
			hcp:            hostedControlPlaneForPKITest(nil, nil),
			featureSet:     "TechPreviewNoUpgrade",
			expectedRecord: "Managed",
		},
		{
			name:           "When an existing Unmanaged cluster adopts an Unmanaged spec, it should record Unmanaged",
			hc:             hostedCluster(legacyDisableAnnotation(), unmanagedPKI, 5),
			hcp:            hostedControlPlaneForPKITest(nil, legacyDisableAnnotation()),
			featureSet:     "TechPreviewNoUpgrade",
			expectedRecord: "Unmanaged",
		},
		{
			name:           "When an existing cluster whose HostedControlPlane carries a stale disable annotation adopts a Managed spec while its HC is clean, it should record Managed",
			hc:             hostedCluster(nil, managedPKI, 5),
			hcp:            hostedControlPlaneForPKITest(nil, legacyDisableAnnotation()),
			featureSet:     "TechPreviewNoUpgrade",
			expectedRecord: "Managed",
		},
		{
			name:                "When an existing cluster whose HostedControlPlane carries a stale disable annotation adopts an Unmanaged spec while its HC is clean, it should not record it",
			hc:                  hostedCluster(nil, unmanagedPKI, 5),
			hcp:                 hostedControlPlaneForPKITest(nil, legacyDisableAnnotation()),
			featureSet:          "TechPreviewNoUpgrade",
			expectedHCUnchanged: true,
		},
		{
			name:           "When an existing cluster whose HostedControlPlane carries an Unmanaged spec.pki adopts an Unmanaged spec while its HC is clean, it should record Unmanaged",
			hc:             hostedCluster(nil, unmanagedPKI, 5),
			hcp:            hostedControlPlaneForPKITest(unmanagedPKI, nil),
			featureSet:     "TechPreviewNoUpgrade",
			expectedRecord: "Unmanaged",
		},
		{
			name:                "When an existing cluster whose HostedControlPlane carries an Unmanaged spec.pki adopts a Managed spec, it should not record it",
			hc:                  hostedCluster(nil, managedPKI, 5),
			hcp:                 hostedControlPlaneForPKITest(unmanagedPKI, nil),
			featureSet:          "TechPreviewNoUpgrade",
			expectedHCUnchanged: true,
		},
		{
			name:                "When an existing Unmanaged cluster adopts a Managed spec, it should not record it",
			hc:                  hostedCluster(legacyDisableAnnotation(), managedPKI, 5),
			hcp:                 hostedControlPlaneForPKITest(nil, legacyDisableAnnotation()),
			featureSet:          "TechPreviewNoUpgrade",
			expectedHCUnchanged: true,
		},
		{
			name:                "When an existing Unmanaged cluster adopts a default spec, it should not record it",
			hc:                  hostedCluster(legacyDisableAnnotation(), &hyperv1.PKIManagementSpec{}, 5),
			hcp:                 hostedControlPlaneForPKITest(nil, legacyDisableAnnotation()),
			featureSet:          "TechPreviewNoUpgrade",
			expectedHCUnchanged: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			setFeatureSet(t, tc.featureSet)
			cli := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tc.hc).Build()
			r := &HostedClusterReconciler{Client: cli}
			original := tc.hc.DeepCopy()
			originalAnnotations := deepCopyStringMap(tc.hc.Annotations)

			err := r.ensurePKIManagementTypeRecord(t.Context(), tc.hc, tc.hcp)
			g.Expect(err).NotTo(HaveOccurred())

			if tc.expectedRecord != "" {
				g.Expect(tc.hc.Annotations).To(HaveKeyWithValue(hyperv1.PKIManagementTypeRecordAnnotation, tc.expectedRecord))
				stored := &hyperv1.HostedCluster{}
				g.Expect(cli.Get(t.Context(), client.ObjectKey{Namespace: tc.hc.Namespace, Name: tc.hc.Name}, stored)).To(Succeed())
				g.Expect(stored.Annotations).To(HaveKeyWithValue(hyperv1.PKIManagementTypeRecordAnnotation, tc.expectedRecord))
			}

			if tc.expectedHCUnchanged {
				g.Expect(tc.hc.Annotations).To(Equal(originalAnnotations))
				g.Expect(tc.hc.Annotations).To(Equal(original.Annotations))
			}
		})
	}
}

// TestValidatePKI verifies the validation of the optional spec.pki field,
// including the feature gate requirement, the conflict check against the
// adopted-mode record annotation, and the rule that adopting the field on an
// existing cluster cannot change the effective control plane PKI management
// mode. An existing cluster is one whose HostedControlPlane already exists;
// a cluster without one adopts the mode it is created with.
func TestValidatePKI(t *testing.T) {
	managedPKI := managedPKISpec
	unmanagedPKI := unmanagedPKISpec

	testCases := []struct {
		name        string
		hc          *hyperv1.HostedCluster
		hcp         *hyperv1.HostedControlPlane
		featureSet  string
		expectError string
	}{
		{
			name:        "When spec.pki is unset, it should pass",
			hc:          hostedClusterForPKITest(nil),
			featureSet:  "Default",
			expectError: "",
		},
		{
			name:        "When spec.pki is set and the feature gate is disabled, it should fail",
			hc:          hostedClusterForPKITest(managedPKI()),
			featureSet:  "Default",
			expectError: "spec.pki is set but the ConfigurablePKI feature gate is disabled",
		},
		{
			name:        "When spec.pki is set and the gate is enabled, it should pass",
			hc:          hostedClusterForPKITest(managedPKI()),
			featureSet:  "TechPreviewNoUpgrade",
			expectError: "",
		},
		{
			name: "When spec.pki conflicts with the recorded mode, it should fail",
			hc: hostedClusterForPKIAnnotations(
				managedPKI(),
				map[string]string{hyperv1.PKIManagementTypeRecordAnnotation: "Unmanaged"},
			),
			featureSet:  "TechPreviewNoUpgrade",
			expectError: "conflicts with the adopted control plane PKI management mode",
		},
		{
			name: "When spec.pki matches the recorded mode, it should pass",
			hc: hostedClusterForPKIAnnotations(
				managedPKI(),
				map[string]string{hyperv1.PKIManagementTypeRecordAnnotation: "Managed"},
			),
			featureSet:  "TechPreviewNoUpgrade",
			expectError: "",
		},
		{
			name:        "When a cluster created with Unmanaged spec.pki is validated before its control plane exists, it should pass",
			hc:          hostedClusterForPKITest(unmanagedPKI()),
			featureSet:  "TechPreviewNoUpgrade",
			expectError: "",
		},
		{
			name:        "When a cluster created with spec.pki reaches a high generation before its control plane exists, it should still pass",
			hc:          hostedClusterForPKIGeneration(unmanagedPKI(), nil, 5),
			featureSet:  "TechPreviewNoUpgrade",
			expectError: "",
		},
		{
			name:        "When an existing Managed cluster adopts an Unmanaged spec, it should fail",
			hc:          hostedClusterForPKIGeneration(unmanagedPKI(), nil, 5),
			hcp:         hostedControlPlaneForPKITest(nil, nil),
			featureSet:  "TechPreviewNoUpgrade",
			expectError: "would change the control plane PKI management mode",
		},
		{
			name:        "When an existing Managed cluster adopts a Managed spec, it should pass",
			hc:          hostedClusterForPKIGeneration(managedPKI(), nil, 5),
			hcp:         hostedControlPlaneForPKITest(nil, nil),
			featureSet:  "TechPreviewNoUpgrade",
			expectError: "",
		},
		{
			name:        "When an existing Unmanaged cluster adopts an Unmanaged spec, it should pass",
			hc:          hostedClusterForPKIGeneration(unmanagedPKI(), legacyDisableAnnotation(), 5),
			hcp:         hostedControlPlaneForPKITest(nil, legacyDisableAnnotation()),
			featureSet:  "TechPreviewNoUpgrade",
			expectError: "",
		},
		{
			name:        "When an existing Unmanaged cluster adopts a Managed spec, it should fail",
			hc:          hostedClusterForPKIGeneration(managedPKI(), legacyDisableAnnotation(), 5),
			hcp:         hostedControlPlaneForPKITest(nil, legacyDisableAnnotation()),
			featureSet:  "TechPreviewNoUpgrade",
			expectError: "would change the control plane PKI management mode",
		},
		{
			name:        "When an existing Unmanaged cluster adopts a default spec, it should fail",
			hc:          hostedClusterForPKIGeneration(&hyperv1.PKIManagementSpec{}, legacyDisableAnnotation(), 5),
			hcp:         hostedControlPlaneForPKITest(nil, legacyDisableAnnotation()),
			featureSet:  "TechPreviewNoUpgrade",
			expectError: "would change the control plane PKI management mode",
		},
		{
			name:        "When an existing cluster whose HostedControlPlane carries a stale disable annotation adopts a Managed spec while its HC is clean, it should pass",
			hc:          hostedClusterForPKITest(managedPKI()),
			hcp:         hostedControlPlaneForPKITest(nil, legacyDisableAnnotation()),
			featureSet:  "TechPreviewNoUpgrade",
			expectError: "",
		},
		{
			name:        "When an existing cluster whose HostedControlPlane carries a stale disable annotation adopts an Unmanaged spec while its HC is clean, it should fail",
			hc:          hostedClusterForPKITest(unmanagedPKI()),
			hcp:         hostedControlPlaneForPKITest(nil, legacyDisableAnnotation()),
			featureSet:  "TechPreviewNoUpgrade",
			expectError: "would change the control plane PKI management mode",
		},
		{
			name:        "When an existing cluster whose HostedControlPlane carries an Unmanaged spec.pki adopts an Unmanaged spec while its HC is clean, it should pass",
			hc:          hostedClusterForPKITest(unmanagedPKI()),
			hcp:         hostedControlPlaneForPKITest(unmanagedPKI(), nil),
			featureSet:  "TechPreviewNoUpgrade",
			expectError: "",
		},
		{
			name:        "When an existing cluster whose HostedControlPlane carries a Managed spec.pki adopts an Unmanaged spec while its HC is clean, it should fail",
			hc:          hostedClusterForPKITest(unmanagedPKI()),
			hcp:         hostedControlPlaneForPKITest(managedPKI(), nil),
			featureSet:  "TechPreviewNoUpgrade",
			expectError: "would change the control plane PKI management mode",
		},
		{
			name: "When spec.pki matches the recorded mode and the HostedControlPlane exists, it should pass",
			hc: hostedClusterForPKIAnnotations(
				unmanagedPKI(),
				map[string]string{hyperv1.PKIManagementTypeRecordAnnotation: "Unmanaged"},
			),
			hcp:         hostedControlPlaneForPKITest(unmanagedPKI(), nil),
			featureSet:  "TechPreviewNoUpgrade",
			expectError: "",
		},
		{
			name: "When spec.pki conflicts with the recorded mode and the HostedControlPlane exists, it should fail before the HostedControlPlane is consulted",
			hc: hostedClusterForPKIAnnotations(
				unmanagedPKI(),
				map[string]string{hyperv1.PKIManagementTypeRecordAnnotation: "Managed"},
			),
			hcp:         hostedControlPlaneForPKITest(unmanagedPKI(), nil),
			featureSet:  "TechPreviewNoUpgrade",
			expectError: "conflicts with the adopted control plane PKI management mode",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			setFeatureSet(t, tc.featureSet)

			err := validatePKI(tc.hc, tc.hcp)

			if tc.expectError == "" {
				g.Expect(err).NotTo(HaveOccurred())
			} else {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring(tc.expectError))
			}
		})
	}
}

func hostedClusterForPKITest(pki *hyperv1.PKIManagementSpec) *hyperv1.HostedCluster {
	return &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "hc", Namespace: "any"},
		Spec: hyperv1.HostedClusterSpec{
			PKI: pki,
		},
	}
}

func hostedClusterForPKIAnnotations(pki *hyperv1.PKIManagementSpec, annotations map[string]string) *hyperv1.HostedCluster {
	return &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "hc", Namespace: "any", Annotations: annotations},
		Spec: hyperv1.HostedClusterSpec{
			PKI: pki,
		},
	}
}

func hostedClusterForPKIGeneration(pki *hyperv1.PKIManagementSpec, annotations map[string]string, generation int64) *hyperv1.HostedCluster {
	return &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "hc", Namespace: "any", Annotations: annotations, Generation: generation},
		Spec: hyperv1.HostedClusterSpec{
			PKI: pki,
		},
	}
}

func deepCopyStringMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// TestHostedClusterForPKIRecovery verifies that the legacy pull-secret
// recovery path never propagates a spec.pki rejected by validation to the
// HostedControlPlane, and that a valid adoption passes through unchanged.
func TestHostedClusterForPKIRecovery(t *testing.T) {
	testCases := []struct {
		name             string
		hc               *hyperv1.HostedCluster
		hcp              *hyperv1.HostedControlPlane
		featureSet       string
		expectedPKI      string
		expectSameObject bool
	}{
		{
			name:             "When spec.pki passes validation, it should return the HostedCluster itself",
			hc:               hostedClusterForPKITest(managedPKISpec()),
			hcp:              nil,
			featureSet:       "TechPreviewNoUpgrade",
			expectedPKI:      "Managed",
			expectSameObject: true,
		},
		{
			name: "When spec.pki is rejected and the HostedControlPlane already carries it, it should return a copy keeping the HCP's persisted spec.pki",
			hc: hostedClusterForPKIAnnotations(
				&hyperv1.PKIManagementSpec{ManagementType: hyperv1.UnmanagedPKI, Unmanaged: &hyperv1.UnmanagedPKISpec{}},
				map[string]string{hyperv1.PKIManagementTypeRecordAnnotation: "Managed"},
			),
			hcp:         hostedControlPlaneForPKITest(managedPKISpec(), nil),
			featureSet:  "TechPreviewNoUpgrade",
			expectedPKI: "Managed",
		},
		{
			name:        "When spec.pki is rejected and no HostedControlPlane exists yet, it should return a copy without spec.pki",
			hc:          hostedClusterForPKITest(managedPKISpec()),
			hcp:         nil,
			featureSet:  "Default",
			expectedPKI: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			setFeatureSet(t, tc.featureSet)

			originalPKI := tc.hc.Spec.PKI.DeepCopy()

			out := hostedClusterForPKIRecovery(tc.hc, tc.hcp)

			if tc.expectSameObject {
				g.Expect(out).To(BeIdenticalTo(tc.hc))
			} else {
				g.Expect(out).NotTo(BeIdenticalTo(tc.hc))
				g.Expect(tc.hc.Spec.PKI).To(Equal(originalPKI), "the input HostedCluster must not be mutated")
			}
			if tc.expectedPKI == "" {
				g.Expect(out.Spec.PKI).To(BeNil())
			} else {
				g.Expect(out.Spec.PKI).NotTo(BeNil())
				g.Expect(string(out.Spec.PKI.ManagementType)).To(Equal(tc.expectedPKI))
			}
		})
	}
}
