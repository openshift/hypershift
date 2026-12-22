package pki

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
)

func TestIsControlPlanePKIUnmanaged(t *testing.T) {
	testCases := []struct {
		name        string
		annotations map[string]string
		spec        *hyperv1.PKIManagementSpec
		expected    bool
	}{
		{
			name:        "When no annotations and no spec are set, it should be Managed",
			annotations: nil,
			spec:        nil,
			expected:    false,
		},
		{
			name:        "When an empty spec is set, it should be Managed",
			annotations: nil,
			spec:        &hyperv1.PKIManagementSpec{},
			expected:    false,
		},
		{
			name:        "When the spec is Managed, it should be Managed",
			annotations: nil,
			spec:        &hyperv1.PKIManagementSpec{ManagementType: hyperv1.ManagedPKI},
			expected:    false,
		},
		{
			name:        "When the spec is Unmanaged, it should be Unmanaged",
			annotations: nil,
			spec:        &hyperv1.PKIManagementSpec{ManagementType: hyperv1.UnmanagedPKI},
			expected:    true,
		},
		{
			name:        "When the legacy annotation has value true, it should be Unmanaged",
			annotations: map[string]string{hyperv1.DisablePKIReconciliationAnnotation: "true"},
			spec:        nil,
			expected:    true,
		},
		{
			name:        "When the legacy annotation has value false, it should be Unmanaged",
			annotations: map[string]string{hyperv1.DisablePKIReconciliationAnnotation: "false"},
			spec:        nil,
			expected:    true,
		},
		{
			name:        "When the spec is Managed and the legacy annotation is set, it should be Unmanaged",
			annotations: map[string]string{hyperv1.DisablePKIReconciliationAnnotation: "true"},
			spec:        &hyperv1.PKIManagementSpec{ManagementType: hyperv1.ManagedPKI},
			expected:    true,
		},
		{
			name:        "When the adopted record is Managed and the spec was pruned, it should be Managed",
			annotations: map[string]string{hyperv1.PKIManagementTypeRecordAnnotation: string(hyperv1.ManagedPKI)},
			spec:        nil,
			expected:    false,
		},
		{
			name:        "When the adopted record is Unmanaged and the spec was pruned, it should be Unmanaged",
			annotations: map[string]string{hyperv1.PKIManagementTypeRecordAnnotation: string(hyperv1.UnmanagedPKI)},
			spec:        nil,
			expected:    true,
		},
		{
			name:        "When the adopted record is Unmanaged and the spec is Managed, it should be Unmanaged",
			annotations: map[string]string{hyperv1.PKIManagementTypeRecordAnnotation: string(hyperv1.UnmanagedPKI)},
			spec:        &hyperv1.PKIManagementSpec{ManagementType: hyperv1.ManagedPKI},
			expected:    true,
		},
		{
			name:        "When the adopted record is Managed and the spec is Unmanaged, it should be Unmanaged",
			annotations: map[string]string{hyperv1.PKIManagementTypeRecordAnnotation: string(hyperv1.ManagedPKI)},
			spec:        &hyperv1.PKIManagementSpec{ManagementType: hyperv1.UnmanagedPKI},
			expected:    true,
		},
		{
			name:        "When the record holds an unknown value and the spec is nil, it should be Managed",
			annotations: map[string]string{hyperv1.PKIManagementTypeRecordAnnotation: "garbage"},
			spec:        nil,
			expected:    false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(IsControlPlanePKIUnmanaged(tc.annotations, tc.spec)).To(Equal(tc.expected))
		})
	}
}

func TestControlPlanePKIManagementType(t *testing.T) {
	testCases := []struct {
		name        string
		annotations map[string]string
		spec        *hyperv1.PKIManagementSpec
		expected    hyperv1.PKIManagementType
	}{
		{
			name:        "When no annotations and no spec are set, it should return Managed",
			annotations: nil,
			spec:        nil,
			expected:    hyperv1.ManagedPKI,
		},
		{
			name:        "When the spec is Unmanaged, it should return Unmanaged",
			annotations: nil,
			spec:        &hyperv1.PKIManagementSpec{ManagementType: hyperv1.UnmanagedPKI},
			expected:    hyperv1.UnmanagedPKI,
		},
		{
			name:        "When the legacy annotation is set, it should return Unmanaged",
			annotations: map[string]string{hyperv1.DisablePKIReconciliationAnnotation: "true"},
			spec:        &hyperv1.PKIManagementSpec{ManagementType: hyperv1.ManagedPKI},
			expected:    hyperv1.UnmanagedPKI,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(ControlPlanePKIManagementType(tc.annotations, tc.spec)).To(Equal(tc.expected))
		})
	}
}
