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

// TestEnsurePKIManagementTypeRecord verifies that the reconciler records the
// adopted control plane PKI management mode in an annotation it never
// overwrites, so the mode stays durable if spec.pki is later pruned (for
// example when the ConfigurablePKI feature gate is disabled).
func TestEnsurePKIManagementTypeRecord(t *testing.T) {
	managedPKI := &hyperv1.PKIManagementSpec{ManagementType: hyperv1.ManagedPKI}
	unmanagedPKI := &hyperv1.PKIManagementSpec{ManagementType: hyperv1.UnmanagedPKI, Unmanaged: &hyperv1.UnmanagedPKISpec{}}

	hostedCluster := func(annotations map[string]string, pki *hyperv1.PKIManagementSpec) *hyperv1.HostedCluster {
		return &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "example",
				Namespace:   "clusters",
				Annotations: annotations,
			},
			Spec: hyperv1.HostedClusterSpec{
				PKI: pki,
			},
		}
	}

	testCases := []struct {
		name                string
		hc                  *hyperv1.HostedCluster
		expectedRecord      string
		expectedHCUnchanged bool
	}{
		{
			name:                "When spec.pki is unset, it should not record an annotation",
			hc:                  hostedCluster(nil, nil),
			expectedHCUnchanged: true,
		},
		{
			name:           "When spec.pki is set, it should record the management mode",
			hc:             hostedCluster(nil, managedPKI),
			expectedRecord: "Managed",
		},
		{
			name:           "When spec.pki is Unmanaged, it should record Unmanaged",
			hc:             hostedCluster(nil, unmanagedPKI),
			expectedRecord: "Unmanaged",
		},
		{
			name:                "When an annotation is already recorded, it should not overwrite it",
			hc:                  hostedCluster(map[string]string{hyperv1.PKIManagementTypeRecordAnnotation: "Unmanaged"}, managedPKI),
			expectedRecord:      "Unmanaged",
			expectedHCUnchanged: true,
		},
		{
			name:           "When annotations are nil, it should create the annotation map",
			hc:             hostedCluster(nil, unmanagedPKI),
			expectedRecord: "Unmanaged",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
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
// including the feature gate requirement and the conflict check against the
// adopted-mode record annotation.
func TestValidatePKI(t *testing.T) {
	managedPKI := func() *hyperv1.PKIManagementSpec {
		return &hyperv1.PKIManagementSpec{ManagementType: hyperv1.ManagedPKI, Managed: hyperv1.ManagedPKISpec{}}
	}

	testCases := []struct {
		name        string
		hic         *hyperv1.HostedCluster
		featureSet  string
		expectError string
	}{
		{
			name:        "When spec.pki is unset, it should pass",
			hic:         hostedClusterForPKITest(nil),
			featureSet:  "Default",
			expectError: "",
		},
		{
			name:        "When spec.pki is set and the feature gate is disabled, it should fail",
			hic:         hostedClusterForPKITest(managedPKI()),
			featureSet:  "Default",
			expectError: "spec.pki is set but the ConfigurablePKI feature gate is disabled",
		},
		{
			name:        "When spec.pki is set and the gate is enabled, it should pass",
			hic:         hostedClusterForPKITest(managedPKI()),
			featureSet:  "TechPreviewNoUpgrade",
			expectError: "",
		},
		{
			name: "When spec.pki conflicts with the recorded mode, it should fail",
			hic: hostedClusterForPKIAnnotations(
				managedPKI(),
				map[string]string{hyperv1.PKIManagementTypeRecordAnnotation: "Unmanaged"},
			),
			featureSet:  "TechPreviewNoUpgrade",
			expectError: "conflicts with the adopted control plane PKI management mode",
		},
		{
			name: "When spec.pki matches the recorded mode, it should pass",
			hic: hostedClusterForPKIAnnotations(
				managedPKI(),
				map[string]string{hyperv1.PKIManagementTypeRecordAnnotation: "Managed"},
			),
			featureSet:  "TechPreviewNoUpgrade",
			expectError: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			featuregate.ConfigureFeatureSet(tc.featureSet)

			err := validatePKI(tc.hic)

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
