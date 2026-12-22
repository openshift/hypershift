package controlplanecomponent

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

func TestAdaptPodDisruptionBudget(t *testing.T) {
	t.Parallel()

	yamlMinAvailable := ptr.To(intstr.FromInt32(1))
	tests := []struct {
		name                  string
		availabilityPolicy    hyperv1.AvailabilityPolicy
		initialMinAvailable   *intstr.IntOrString
		initialMaxUnavailable *intstr.IntOrString
		wantPredicate         bool
		wantMinAvailable      *intstr.IntOrString
		wantMaxUnavailable    *intstr.IntOrString
	}{
		{
			name:               "When SingleReplica, it should disable the PDB",
			availabilityPolicy: hyperv1.SingleReplica,
			wantPredicate:      false,
		},
		{
			name:                "When HighlyAvailable, it should set maxUnavailable to 1 and clear minAvailable",
			availabilityPolicy:  hyperv1.HighlyAvailable,
			initialMinAvailable: yamlMinAvailable,
			wantPredicate:       true,
			wantMinAvailable:    nil,
			wantMaxUnavailable:  ptr.To(intstr.FromInt32(1)),
		},
		{
			name:                "When availability policy is unset, it should clear minAvailable from the YAML default",
			availabilityPolicy:  "",
			initialMinAvailable: yamlMinAvailable,
			wantPredicate:       true,
			wantMinAvailable:    nil,
			wantMaxUnavailable:  nil,
		},
		{
			name:                  "When availability policy is unset and maxUnavailable is set, it should clear maxUnavailable",
			availabilityPolicy:    "",
			initialMaxUnavailable: ptr.To(intstr.FromInt32(1)),
			wantPredicate:         true,
			wantMinAvailable:      nil,
			wantMaxUnavailable:    nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewGomegaWithT(t)

			pdb := &policyv1.PodDisruptionBudget{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pdb",
					Namespace: "test-ns",
				},
				Spec: policyv1.PodDisruptionBudgetSpec{
					MinAvailable:   tt.initialMinAvailable,
					MaxUnavailable: tt.initialMaxUnavailable,
				},
			}

			opt := AdaptPodDisruptionBudget()
			ga := &genericAdapter{}
			opt(ga)

			cpContext := WorkloadContext{
				HCP: &hyperv1.HostedControlPlane{
					Spec: hyperv1.HostedControlPlaneSpec{
						ControllerAvailabilityPolicy: tt.availabilityPolicy,
					},
				},
			}

			g.Expect(ga.predicate).ToNot(BeNil(), "AdaptPodDisruptionBudget must configure a predicate")
			g.Expect(ga.predicate(cpContext)).To(Equal(tt.wantPredicate), "unexpected predicate result for availability policy %q", tt.availabilityPolicy)

			if !tt.wantPredicate {
				return
			}

			err := ga.adapt(cpContext, pdb)
			g.Expect(err).ToNot(HaveOccurred())

			g.Expect(pdb.Spec.MinAvailable).To(Equal(tt.wantMinAvailable), "minAvailable should be cleared or replaced for policy %q", tt.availabilityPolicy)
			g.Expect(pdb.Spec.MaxUnavailable).To(Equal(tt.wantMaxUnavailable), "maxUnavailable mismatch for policy %q", tt.availabilityPolicy)
			g.Expect(pdb.Spec.UnhealthyPodEvictionPolicy).ToNot(BeNil())
			g.Expect(*pdb.Spec.UnhealthyPodEvictionPolicy).To(Equal(policyv1.AlwaysAllow))
		})
	}

	t.Run("When PDB already has unhealthyPodEvictionPolicy set to IfHealthyBudget, it should overwrite to AlwaysAllow", func(t *testing.T) {
		g := NewGomegaWithT(t)

		pdb := &policyv1.PodDisruptionBudget{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-pdb",
				Namespace: "test-ns",
			},
			Spec: policyv1.PodDisruptionBudgetSpec{
				UnhealthyPodEvictionPolicy: ptr.To(policyv1.IfHealthyBudget),
			},
		}

		opt := AdaptPodDisruptionBudget()
		ga := &genericAdapter{}
		opt(ga)

		cpContext := WorkloadContext{
			HCP: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					ControllerAvailabilityPolicy: hyperv1.HighlyAvailable,
				},
			},
		}

		err := ga.adapt(cpContext, pdb)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(pdb.Spec.UnhealthyPodEvictionPolicy).ToNot(BeNil())
		g.Expect(*pdb.Spec.UnhealthyPodEvictionPolicy).To(Equal(policyv1.AlwaysAllow))
	})
}

func TestIsStorageAndCSIManaged(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		platform hyperv1.PlatformType
		expected bool
	}{
		{
			name:     "When platform is IBMCloud, it should return false",
			platform: hyperv1.IBMCloudPlatform,
			expected: false,
		},
		{
			name:     "When platform is PowerVS, it should return false",
			platform: hyperv1.PowerVSPlatform,
			expected: false,
		},
		{
			name:     "When platform is AWS, it should return true",
			platform: hyperv1.AWSPlatform,
			expected: true,
		},
		{
			name:     "When platform is Azure, it should return true",
			platform: hyperv1.AzurePlatform,
			expected: true,
		},
		{
			name:     "When platform is KubeVirt, it should return true",
			platform: hyperv1.KubevirtPlatform,
			expected: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			result := IsStorageAndCSIManaged(tc.platform)
			g.Expect(result).To(Equal(tc.expected))
		})
	}
}

func TestDisableIfControlPlanePKIUnmanaged(t *testing.T) {
	testCases := []struct {
		name        string
		annotations map[string]string
		spec        *hyperv1.PKIManagementSpec
		want        bool
	}{
		{
			name:        "When no annotation is set and spec is nil, it should return true",
			annotations: map[string]string{},
			spec:        nil,
			want:        true,
		},
		{
			name:        "When annotations are nil and spec is Managed, it should return true",
			annotations: nil,
			spec:        &hyperv1.PKIManagementSpec{ManagementType: hyperv1.ManagedPKI},
			want:        true,
		},
		{
			name:        "When spec is Unmanaged, it should return false",
			annotations: nil,
			spec:        &hyperv1.PKIManagementSpec{ManagementType: hyperv1.UnmanagedPKI, Unmanaged: &hyperv1.UnmanagedPKISpec{}},
			want:        false,
		},
		{
			name:        "When the reconciliation-disabling annotation is present, it should return false",
			annotations: map[string]string{hyperv1.DisablePKIReconciliationAnnotation: "true"},
			spec:        nil,
			want:        false,
		},
		{
			name:        "When the reconciliation-disabling annotation is set to false, it should still return false",
			annotations: map[string]string{hyperv1.DisablePKIReconciliationAnnotation: "false"},
			spec:        nil,
			want:        false,
		},
		{
			name:        "When the adoption record annotation is Unmanaged, it should return false",
			annotations: map[string]string{hyperv1.PKIManagementTypeRecordAnnotation: "Unmanaged"},
			spec:        nil,
			want:        false,
		},
		{
			name:        "When the adoption record annotation is Managed, it should return true",
			annotations: map[string]string{hyperv1.PKIManagementTypeRecordAnnotation: "Managed"},
			spec:        nil,
			want:        true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewGomegaWithT(t)

			opt := DisableIfControlPlanePKIUnmanaged()
			ga := &genericAdapter{}
			opt(ga)
			g.Expect(ga.predicate).ToNot(BeNil(), "DisableIfControlPlanePKIUnmanaged must configure a predicate")

			cpContext := WorkloadContext{
				HCP: &hyperv1.HostedControlPlane{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: tc.annotations,
					},
					Spec: hyperv1.HostedControlPlaneSpec{
						PKI: tc.spec,
					},
				},
			}
			g.Expect(ga.predicate(cpContext)).To(Equal(tc.want))
		})
	}
}
