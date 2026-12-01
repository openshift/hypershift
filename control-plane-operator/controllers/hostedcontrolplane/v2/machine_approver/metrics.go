package machineapprover

import (
	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	component "github.com/openshift/hypershift/support/controlplane-component"

	"github.com/blang/semver"
)

// MetricsSupported gates flags on the control plane payload, which supplies the
// machine-approver image. Pre-release 5.2 builds are excluded until 5.2.0.
func MetricsSupported(releaseVersion string) bool {
	version, err := semver.Parse(releaseVersion)
	return err == nil && version.GE(semver.Version{Major: 5, Minor: 2})
}

func metricsEnabled(cpContext component.WorkloadContext) bool {
	return MetricsSupported(cpContext.ReleaseImageProvider.Version())
}

func monitoringEnabled(cpContext component.WorkloadContext) bool {
	_, disabled := cpContext.HCP.Annotations[hyperv1.DisableMonitoringServices]
	return !disabled && metricsEnabled(cpContext)
}
