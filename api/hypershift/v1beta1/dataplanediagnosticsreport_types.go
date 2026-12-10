package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

func init() {
	SchemeBuilder.Register(func(scheme *runtime.Scheme) error {
		scheme.AddKnownTypes(SchemeGroupVersion, &DataPlaneDiagnosticsReport{}, &DataPlaneDiagnosticsReportList{})
		return nil
	})
}

const (
	// DataPlaneDiagnosticsReportName is the report name in the hosted control plane namespace.
	DataPlaneDiagnosticsReportName = "data-plane-diagnostics-report"

	// DataPlaneDiagnosticsReportMaxFindings bounds the number of findings in one check.
	DataPlaneDiagnosticsReportMaxFindings = 50

	// DataPlaneDiagnosticsReportMaxFeedbackSnapshotLength bounds the exported feedback string.
	DataPlaneDiagnosticsReportMaxFeedbackSnapshotLength = 4096
)

// DataPlaneDiagnosticsReportSpec controls observation of a hosted cluster's data plane.
// +kubebuilder:validation:MinProperties=1
type DataPlaneDiagnosticsReportSpec struct {
	// observationPolicy controls whether the operator collects data plane diagnostics.
	// The default is Disabled.
	// +optional
	// +default="Disabled"
	ObservationPolicy DataPlaneDiagnosticsReportObservationPolicy `json:"observationPolicy,omitempty"`
}

// DataPlaneDiagnosticsReportObservationPolicy controls whether observations are collected.
// +kubebuilder:validation:Enum=Disabled;Enabled
type DataPlaneDiagnosticsReportObservationPolicy string

const (
	// DataPlaneDiagnosticsReportObservationPolicyDisabled stops collecting observations.
	DataPlaneDiagnosticsReportObservationPolicyDisabled DataPlaneDiagnosticsReportObservationPolicy = "Disabled"

	// DataPlaneDiagnosticsReportObservationPolicyEnabled starts collecting observations.
	DataPlaneDiagnosticsReportObservationPolicyEnabled DataPlaneDiagnosticsReportObservationPolicy = "Enabled"
)

// DataPlaneDiagnosticsReportStatus records the latest observations of a hosted cluster's data plane.
// +kubebuilder:validation:MinProperties=1
type DataPlaneDiagnosticsReportStatus struct {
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
	Checks []DataPlaneDiagnosticsReportCheck `json:"checks,omitempty"`

	// feedbackSnapshot is a versioned JSON string containing the same observation
	// without workload identifiers. It is suitable for delivery as scalar feedback.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=4096
	FeedbackSnapshot string `json:"feedbackSnapshot,omitempty"`
}

// DataPlaneDiagnosticsReportCheckName identifies a data plane diagnostics check.
// +kubebuilder:validation:Enum=StructuralPodDisruptionBudgetDrain
type DataPlaneDiagnosticsReportCheckName string

const (
	// DataPlaneDiagnosticsReportStructuralPodDisruptionBudgetDrain checks for disruption budgets
	// that structurally prevent worker drain.
	DataPlaneDiagnosticsReportStructuralPodDisruptionBudgetDrain DataPlaneDiagnosticsReportCheckName = "StructuralPodDisruptionBudgetDrain"
)

// DataPlaneDiagnosticsReportCoverage describes how much of the check's scope was observed.
// +kubebuilder:validation:Enum=Complete;Partial;Unavailable
type DataPlaneDiagnosticsReportCoverage string

const (
	// DataPlaneDiagnosticsReportCoverageComplete means the check examined its full scope.
	DataPlaneDiagnosticsReportCoverageComplete DataPlaneDiagnosticsReportCoverage = "Complete"

	// DataPlaneDiagnosticsReportCoveragePartial means the check verified only part of its scope.
	DataPlaneDiagnosticsReportCoveragePartial DataPlaneDiagnosticsReportCoverage = "Partial"

	// DataPlaneDiagnosticsReportCoverageUnavailable means the check could not verify its scope.
	DataPlaneDiagnosticsReportCoverageUnavailable DataPlaneDiagnosticsReportCoverage = "Unavailable"
)

// DataPlaneDiagnosticsReportCheck describes one observation of the named check.
type DataPlaneDiagnosticsReportCheck struct {
	// name identifies the check.
	// +required
	Name DataPlaneDiagnosticsReportCheckName `json:"name,omitempty"`

	// checkedAt is the time at which observation began.
	// +required
	CheckedAt metav1.Time `json:"checkedAt,omitempty,omitzero"`

	// expiresAt is the time after which the observation should no longer be used.
	// +required
	ExpiresAt metav1.Time `json:"expiresAt,omitempty,omitzero"`

	// coverage describes whether the observation examined the full intended scope.
	// +required
	Coverage DataPlaneDiagnosticsReportCoverage `json:"coverage,omitempty"`

	// findings contains confirmed blockers. A complete observation with no findings
	// means there were no blockers within the check's scope.
	// +optional
	// +listType=map
	// +listMapKey=namespace
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=50
	Findings []DataPlaneDiagnosticsReportFinding `json:"findings,omitempty"`
}

// DataPlaneDiagnosticsReportFinding identifies an observed PodDisruptionBudget that blocks worker drain.
type DataPlaneDiagnosticsReportFinding struct {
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
// +kubebuilder:resource:path=dataplanediagnosticsreports,scope=Namespaced,singular=dataplanediagnosticsreport
// +kubebuilder:storageversion
// +kubebuilder:subresource:status

// DataPlaneDiagnosticsReport configures and reports read-only checks for a hosted cluster's data plane.
// The diagnostics controller manages the data-plane-diagnostics-report object
// in the hosted control plane namespace.
// +openshift:enable:FeatureGate=ClusterDiagnostics
type DataPlaneDiagnosticsReport struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is standard object metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec controls observation of the hosted cluster's data plane.
	// +optional
	Spec DataPlaneDiagnosticsReportSpec `json:"spec,omitzero"`

	// status records the latest observations.
	// +optional
	Status DataPlaneDiagnosticsReportStatus `json:"status,omitzero"`
}

// DataPlaneDiagnosticsReportList is a list of DataPlaneDiagnosticsReport reports.
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type DataPlaneDiagnosticsReportList struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is standard list metadata.
	// +optional
	metav1.ListMeta `json:"metadata,omitzero"`

	// items contains the DataPlaneDiagnosticsReport reports.
	// +required
	Items []DataPlaneDiagnosticsReport `json:"items,omitempty"`
}
