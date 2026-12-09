package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

func init() {
	SchemeBuilder.Register(func(scheme *runtime.Scheme) error {
		scheme.AddKnownTypes(SchemeGroupVersion, &UpgradeReadiness{}, &UpgradeReadinessList{})
		return nil
	})
}

const (
	// UpgradeReadinessName is the report name in the hosted control plane namespace.
	UpgradeReadinessName = "upgrade-readiness"

	// UpgradeReadinessMaxFindings bounds the number of findings in one check.
	UpgradeReadinessMaxFindings = 50

	// UpgradeReadinessMaxFeedbackSnapshotLength bounds the exported feedback string.
	UpgradeReadinessMaxFeedbackSnapshotLength = 4096
)

// UpgradeReadinessSpec controls observation for a hosted control plane.
// +kubebuilder:validation:MinProperties=1
type UpgradeReadinessSpec struct {
	// observationPolicy controls whether the operator collects upgrade readiness observations.
	// The default is Disabled.
	// +optional
	// +default="Disabled"
	ObservationPolicy UpgradeReadinessObservationPolicy `json:"observationPolicy,omitempty"`
}

// UpgradeReadinessObservationPolicy controls whether observations are collected.
// +kubebuilder:validation:Enum=Disabled;Enabled
type UpgradeReadinessObservationPolicy string

const (
	// UpgradeReadinessObservationPolicyDisabled stops collecting observations.
	UpgradeReadinessObservationPolicyDisabled UpgradeReadinessObservationPolicy = "Disabled"

	// UpgradeReadinessObservationPolicyEnabled starts collecting observations.
	UpgradeReadinessObservationPolicyEnabled UpgradeReadinessObservationPolicy = "Enabled"
)

// UpgradeReadinessStatus records the latest observations for a hosted control plane.
// +kubebuilder:validation:MinProperties=1
type UpgradeReadinessStatus struct {
	// hostedControlPlaneUID identifies the observed HostedControlPlane instance.
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	HostedControlPlaneUID types.UID `json:"hostedControlPlaneUID,omitempty"`

	// observedGeneration is the report generation used for the observation.
	// +optional
	// +kubebuilder:validation:Minimum=1
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// checks contains the observations for each check.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=1
	Checks []UpgradeReadinessCheck `json:"checks,omitempty"`

	// feedbackSnapshot is a versioned JSON string containing the same observation
	// without workload identifiers. It is suitable for delivery as scalar feedback.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=4096
	FeedbackSnapshot string `json:"feedbackSnapshot,omitempty"`
}

// UpgradeReadinessCheckName identifies an upgrade readiness check.
// +kubebuilder:validation:Enum=StructuralPodDisruptionBudgetDrain
type UpgradeReadinessCheckName string

const (
	// UpgradeReadinessStructuralPodDisruptionBudgetDrain checks for disruption budgets
	// that structurally prevent worker drain.
	UpgradeReadinessStructuralPodDisruptionBudgetDrain UpgradeReadinessCheckName = "StructuralPodDisruptionBudgetDrain"
)

// UpgradeReadinessCoverage describes how much of the check's scope was observed.
// +kubebuilder:validation:Enum=Complete;Partial;Unavailable
type UpgradeReadinessCoverage string

const (
	// UpgradeReadinessCoverageComplete means the check examined its full scope.
	UpgradeReadinessCoverageComplete UpgradeReadinessCoverage = "Complete"

	// UpgradeReadinessCoveragePartial means the check verified only part of its scope.
	UpgradeReadinessCoveragePartial UpgradeReadinessCoverage = "Partial"

	// UpgradeReadinessCoverageUnavailable means the check could not verify its scope.
	UpgradeReadinessCoverageUnavailable UpgradeReadinessCoverage = "Unavailable"
)

// UpgradeReadinessCheck describes one observation of the named check.
type UpgradeReadinessCheck struct {
	// name identifies the check.
	// +required
	Name UpgradeReadinessCheckName `json:"name,omitempty"`

	// checkedAt is the time at which observation began.
	// +required
	CheckedAt metav1.Time `json:"checkedAt,omitempty,omitzero"`

	// expiresAt is the time after which the observation should no longer be used.
	// +required
	ExpiresAt metav1.Time `json:"expiresAt,omitempty,omitzero"`

	// coverage describes whether the observation examined the full intended scope.
	// +required
	Coverage UpgradeReadinessCoverage `json:"coverage,omitempty"`

	// findings contains confirmed blockers. A complete observation with no findings
	// means there were no blockers within the check's scope.
	// +optional
	// +listType=map
	// +listMapKey=namespace
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=50
	Findings []UpgradeReadinessFinding `json:"findings,omitempty"`
}

// UpgradeReadinessFinding identifies an observed PodDisruptionBudget that blocks worker drain.
type UpgradeReadinessFinding struct {
	// namespace is the namespace of the PodDisruptionBudget in the hosted cluster.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace,omitempty"`

	// name is the name of the PodDisruptionBudget in that namespace.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name,omitempty"`
}

// +genclient
// +kubebuilder:object:root=true
// +kubebuilder:resource:path=upgradereadinesses,scope=Namespaced,singular=upgradereadiness
// +kubebuilder:storageversion
// +kubebuilder:subresource:status

// UpgradeReadiness configures and reports read-only checks for a hosted control plane.
// The report named upgrade-readiness is used in the hosted control plane namespace.
type UpgradeReadiness struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is standard object metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec controls observation for the hosted control plane.
	// +optional
	Spec UpgradeReadinessSpec `json:"spec,omitzero"`

	// status records the latest observations.
	// +optional
	Status UpgradeReadinessStatus `json:"status,omitzero"`
}

// UpgradeReadinessList is a list of UpgradeReadiness reports.
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type UpgradeReadinessList struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is standard list metadata.
	// +optional
	metav1.ListMeta `json:"metadata,omitzero"`

	// items contains the UpgradeReadiness reports.
	// +required
	Items []UpgradeReadiness `json:"items,omitempty"`
}
