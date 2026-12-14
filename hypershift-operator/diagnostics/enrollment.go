// Package diagnostics contains configuration shared by the management-side
// cluster diagnostics controller and observer.
package diagnostics

// EnrollmentAnnotation enables cluster diagnostics when set to "true" on the
// HostedControlPlane by the management service.
const EnrollmentAnnotation = "hypershift.openshift.io/cluster-diagnostics"
