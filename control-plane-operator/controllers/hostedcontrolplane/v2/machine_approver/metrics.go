package machineapprover

import (
	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	component "github.com/openshift/hypershift/support/controlplane-component"

	"github.com/blang/semver"
)

// MetricsSupported reports whether the control plane payload, which supplies the
// machine-approver image, understands the metrics serving flags. Pre-release builds
// of an eligible minor carry the same machine-approver, so nightlies and release
// candidates are eligible too.
func MetricsSupported(releaseVersion string) bool {
	version, err := semver.Parse(releaseVersion)
	if err != nil {
		return false
	}
	return version.Major > 5 || (version.Major == 5 && version.Minor >= 2)
}

// metricsEnabled reports whether the machine-approver serves metrics. Besides a
// payload that supports the flags, the deployment needs the PKI material it mounts:
// the serving certificate comes from the PKI reconciliation that
// DisablePKIReconciliationAnnotation turns off, and the control plane operator
// reconciles it before the components. Without that pass an upgraded control plane
// never gets the secret, and a pod mounting it would never start, so the approver
// keeps running without metrics instead.
func metricsEnabled(cpContext component.WorkloadContext) bool {
	if _, disabled := cpContext.HCP.Annotations[hyperv1.DisablePKIReconciliationAnnotation]; disabled {
		return false
	}
	return MetricsSupported(cpContext.ReleaseImageProvider.Version())
}

func monitoringEnabled(cpContext component.WorkloadContext) bool {
	_, disabled := cpContext.HCP.Annotations[hyperv1.DisableMonitoringServices]
	return !disabled && metricsEnabled(cpContext)
}
