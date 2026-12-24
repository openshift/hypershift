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
			name:           "When spec.pki is set, it should record the management mode",
			hc:             hostedCluster(nil, managedPKI, 1),
			featureSet:     "TechPreviewNoUpgrade",
			expectedRecord: "Managed",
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
			featureSet:          "TechPreviewNoUpgrade",
			expectedHCUnchanged: true,
		},
		{
			name:           "When an existing Managed cluster adopts a Managed spec, it should record Managed",
			hc:             hostedCluster(nil, managedPKI, 5),
			featureSet:     "TechPreviewNoUpgrade",
			expectedRecord: "Managed",
		},
		{
			name:           "When an existing Unmanaged cluster adopts an Unmanaged spec, it should record Unmanaged",
			hc:             hostedCluster(legacyDisableAnnotation(), unmanagedPKI, 5),
			featureSet:     "TechPreviewNoUpgrade",
			expectedRecord: "Unmanaged",
		},
		{
			name:                "When an existing Unmanaged cluster adopts a Managed spec, it should not record it",
			hc:                  hostedCluster(legacyDisableAnnotation(), managedPKI, 5),
			featureSet:          "TechPreviewNoUpgrade",
			expectedHCUnchanged: true,
		},
		{
			name:                "When an existing Unmanaged cluster adopts a default spec, it should not record it",
			hc:                  hostedCluster(legacyDisableAnnotation(), &hyperv1.PKIManagementSpec{}, 5),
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

			err := r.ensurePKIManagementTypeRecord(t.Context(), tc.hc)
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
// mode.
func TestValidatePKI(t *testing.T) {
	managedPKI := managedPKISpec
	unmanagedPKI := unmanagedPKISpec

	testCases := []struct {
		name        string
		hc          *hyperv1.HostedCluster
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
			name:        "When a cluster created with Unmanaged spec.pki is validated, it should pass",
			hc:          hostedClusterForPKIGeneration(unmanagedPKI(), nil, 1),
			featureSet:  "TechPreviewNoUpgrade",
			expectError: "",
		},
		{
			name:        "When an existing Managed cluster adopts an Unmanaged spec, it should fail",
			hc:          hostedClusterForPKIGeneration(unmanagedPKI(), nil, 5),
			featureSet:  "TechPreviewNoUpgrade",
			expectError: "would change the control plane PKI management mode",
		},
		{
			name:        "When an existing Managed cluster adopts a Managed spec, it should pass",
			hc:          hostedClusterForPKIGeneration(managedPKI(), nil, 5),
			featureSet:  "TechPreviewNoUpgrade",
			expectError: "",
		},
		{
			name:        "When an existing Unmanaged cluster adopts an Unmanaged spec, it should pass",
			hc:          hostedClusterForPKIGeneration(unmanagedPKI(), legacyDisableAnnotation(), 5),
			featureSet:  "TechPreviewNoUpgrade",
			expectError: "",
		},
		{
			name:        "When an existing Unmanaged cluster adopts a Managed spec, it should fail",
			hc:          hostedClusterForPKIGeneration(managedPKI(), legacyDisableAnnotation(), 5),
			featureSet:  "TechPreviewNoUpgrade",
			expectError: "would change the control plane PKI management mode",
		},
		{
			name:        "When an existing Unmanaged cluster adopts a default spec, it should fail",
			hc:          hostedClusterForPKIGeneration(&hyperv1.PKIManagementSpec{}, legacyDisableAnnotation(), 5),
			featureSet:  "TechPreviewNoUpgrade",
			expectError: "would change the control plane PKI management mode",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			setFeatureSet(t, tc.featureSet)

			err := validatePKI(tc.hc)

			if tc.expectError == "" {
				g.Expect(err).NotTo(HaveOccurred())
			} else {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring(tc.expectError))
			}
		})
	}
}

// TestReconcileHostedControlPlaneAnnotationsBridgePKI verifies that the
// resolved control plane PKI management mode is bridged onto the
// HostedControlPlane as the legacy disable-pki-reconciliation annotation, so
// control plane operators that do not know spec.pki keep honoring an
// Unmanaged cluster. This includes clusters whose spec.pki was pruned after
// the adoption was recorded.
func TestReconcileHostedControlPlaneAnnotationsBridgePKI(t *testing.T) {
	testCases := []struct {
		name                    string
		hcAnnotations           map[string]string
		hcPKI                   *hyperv1.PKIManagementSpec
		expectDisableAnnotation bool
	}{
		{
			name:                    "When the record annotation is Unmanaged and spec.pki is unset, the HCP should carry the disable annotation",
			hcAnnotations:           map[string]string{hyperv1.PKIManagementTypeRecordAnnotation: "Unmanaged"},
			expectDisableAnnotation: true,
		},
		{
			name:                    "When spec.pki is Unmanaged, the HCP should carry the disable annotation",
			hcPKI:                   unmanagedPKISpec(),
			expectDisableAnnotation: true,
		},
		{
			name:                    "When the record annotation is Managed and spec.pki is unset, the HCP should not carry the disable annotation",
			hcAnnotations:           map[string]string{hyperv1.PKIManagementTypeRecordAnnotation: "Managed"},
			expectDisableAnnotation: false,
		},
		{
			name:                    "When nothing is set, the HCP should not carry the disable annotation",
			expectDisableAnnotation: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hcp",
					Namespace: "clusters-example",
				},
			}
			hcluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "example",
					Namespace:   "clusters",
					Annotations: tc.hcAnnotations,
				},
				Spec: hyperv1.HostedClusterSpec{
					PKI: tc.hcPKI,
				},
			}

			err := reconcileHostedControlPlaneAnnotations(hcp, hcluster, true, true, func() (map[string]string, error) { return nil, nil })
			g.Expect(err).NotTo(HaveOccurred())

			if tc.expectDisableAnnotation {
				g.Expect(hcp.Annotations).To(HaveKeyWithValue(hyperv1.DisablePKIReconciliationAnnotation, "true"))
			} else {
				g.Expect(hcp.Annotations).NotTo(HaveKey(hyperv1.DisablePKIReconciliationAnnotation))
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
