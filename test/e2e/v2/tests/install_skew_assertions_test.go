//go:build e2ev2

package tests

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	configv1 "github.com/openshift/api/config/v1"
)

func TestExpectInstalledPlaneReleases(t *testing.T) {
	cp := configv1.Release{Image: "quay.io/openshift-release-dev/ocp-release:5.0.6-x86_64", Version: "5.0.6"}
	dp := configv1.Release{Image: "quay.io/openshift-release-dev/ocp-release:5.0.0-x86_64", Version: "5.0.0"}
	pin := &hyperv1.Release{Image: cp.Image}

	for _, tc := range []struct {
		name           string
		controlPlane   *hyperv1.Release
		historyVersion string
		wantFailure    string
	}{
		{"When both planes match, it should confirm the installed skew", pin, cp.Version, ""},
		{"When the pin is omitted, it should report the missing skew configuration", nil, cp.Version, "controlPlaneRelease"},
		{"When the control plane reports the data-plane version, it should flag its history", pin, dp.Version, "completed hosted control-plane version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hc := &hyperv1.HostedCluster{}
			hc.Spec.ControlPlaneRelease = tc.controlPlane
			hc.Spec.Release.Image = dp.Image
			hc.Status.ControlPlaneVersion.Desired = cp
			hc.Status.ControlPlaneVersion.History = []hyperv1.ControlPlaneUpdateHistory{
				{Image: cp.Image, Version: tc.historyVersion, State: configv1.CompletedUpdate},
			}
			hc.Status.Version = &hyperv1.ClusterVersionStatus{
				Desired: dp,
				History: []configv1.UpdateHistory{{Image: dp.Image, Version: dp.Version, State: configv1.CompletedUpdate}},
			}
			var failures []string
			recorder := NewGomega(func(message string, _ ...int) { failures = append(failures, message) })
			expectInstalledPlaneReleases(recorder, hc, cp, dp)

			g := NewWithT(t)
			if tc.wantFailure == "" {
				g.Expect(failures).To(BeEmpty())
				return
			}
			g.Expect(failures).To(ConsistOf(ContainSubstring(tc.wantFailure)))
		})
	}
}
