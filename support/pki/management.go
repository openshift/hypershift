package pki

import (
	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
)

// ControlPlanePKIManagementType resolves the effective management mode for the
// hosted control plane PKI from the object's annotations and spec.pki.
// Managed is the default. Unmanaged wins: the cluster is treated as Unmanaged
// when the legacy hypershift.openshift.io/disable-pki-reconciliation annotation
// is present, when the adopted-mode record annotation records Unmanaged, or
// when spec.pki.managementType is Unmanaged.
func ControlPlanePKIManagementType(annotations map[string]string, spec *hyperv1.PKIManagementSpec) hyperv1.PKIManagementType {
	if IsControlPlanePKIUnmanaged(annotations, spec) {
		return hyperv1.UnmanagedPKI
	}
	return hyperv1.ManagedPKI
}

// IsControlPlanePKIUnmanaged reports whether HyperShift reconciles the
// hosted control plane PKI.
//
// The cluster is Unmanaged when the legacy
// hypershift.openshift.io/disable-pki-reconciliation annotation is present,
// when the adopted-mode record annotation records an Unmanaged mode, or when
// spec.pki.managementType is Unmanaged. Otherwise the cluster is Managed.
//
// The annotation is checked by presence: a value of "false" still disables
// PKI reconciliation, matching how the annotation is checked elsewhere.
func IsControlPlanePKIUnmanaged(annotations map[string]string, spec *hyperv1.PKIManagementSpec) bool {
	if _, ok := annotations[hyperv1.DisablePKIReconciliationAnnotation]; ok {
		return true
	}
	if record, ok := annotations[hyperv1.PKIManagementTypeRecordAnnotation]; ok && record == string(hyperv1.UnmanagedPKI) {
		return true
	}
	if spec != nil && spec.ManagementType == hyperv1.UnmanagedPKI {
		return true
	}
	return false
}
