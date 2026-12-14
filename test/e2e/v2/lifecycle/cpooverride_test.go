//go:build e2ev2

package lifecycle

import (
	"testing"

	. "github.com/onsi/gomega"
)

func TestCPOOverrideTestSkip(t *testing.T) {
	tests := []struct {
		name     string
		override CPOOverrideTest
		want     bool
	}{
		{
			name:     "When the lane is not a CPO override lane, it should not skip",
			override: CPOOverrideTest{},
			want:     false,
		},
		{
			name:     "When the platform's testing block enables tests, it should not skip",
			override: CPOOverrideTest{Enabled: true, RunTests: true},
			want:     false,
		},
		{
			name:     "When the platform's testing block disables or omits tests, it should skip",
			override: CPOOverrideTest{Enabled: true},
			want:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(tt.override.Skip()).To(Equal(tt.want))
		})
	}
}

func TestCPOOverrideTestReleaseImages(t *testing.T) {
	const (
		ciLatest  = "registry.build.ci/ci-op-abc/release@sha256:aaaa"
		ciN1      = "quay.io/openshift-release-dev/ocp-release:5.0.1-x86_64"
		pinLatest = "quay.io/openshift-release-dev/ocp-release:4.22.3-x86_64"
		pinPrev   = "quay.io/openshift-release-dev/ocp-release:4.22.2-x86_64"
	)

	tests := []struct {
		name       string
		override   CPOOverrideTest
		wantLatest string
		wantN1     string
	}{
		{
			name:       "When the lane is not a CPO override lane, it should keep the CI release images",
			override:   CPOOverrideTest{LatestReleaseImage: pinLatest, PreviousReleaseImage: pinPrev, RunTests: true},
			wantLatest: ciLatest,
			wantN1:     ciN1,
		},
		{
			name:       "When the platform's testing block disables tests, it should keep the CI release images",
			override:   CPOOverrideTest{Enabled: true, LatestReleaseImage: pinLatest, PreviousReleaseImage: pinPrev},
			wantLatest: ciLatest,
			wantN1:     ciN1,
		},
		{
			name:       "When the testing block enables tests without a latest release, it should keep the CI release images",
			override:   CPOOverrideTest{Enabled: true, RunTests: true},
			wantLatest: ciLatest,
			wantN1:     ciN1,
		},
		{
			name:       "When the testing block sets latest and previous, it should use them",
			override:   CPOOverrideTest{Enabled: true, RunTests: true, LatestReleaseImage: pinLatest, PreviousReleaseImage: pinPrev},
			wantLatest: pinLatest,
			wantN1:     pinPrev,
		},
		{
			name:       "When the testing block sets only latest, it should use it for both images",
			override:   CPOOverrideTest{Enabled: true, RunTests: true, LatestReleaseImage: pinLatest},
			wantLatest: pinLatest,
			wantN1:     pinLatest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			latest, n1 := tt.override.ReleaseImages(ciLatest, ciN1)
			g.Expect(latest).To(Equal(tt.wantLatest))
			g.Expect(n1).To(Equal(tt.wantN1))
		})
	}
}

func TestResolveCPOOverrideTest(t *testing.T) {
	tests := []struct {
		name     string
		envValue string
		want     CPOOverrideTest
	}{
		{
			name:     "When TEST_CPO_OVERRIDE is unset, it should not enable the override lane",
			envValue: "",
			want:     CPOOverrideTest{},
		},
		{
			name:     "When TEST_CPO_OVERRIDE is not 1, it should not enable the override lane",
			envValue: "0",
			want:     CPOOverrideTest{},
		},
		{
			name:     "When TEST_CPO_OVERRIDE is 1 for a platform without a testing block, it should enable the lane without tests",
			envValue: "1",
			want:     CPOOverrideTest{Enabled: true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			t.Setenv(CPOOverrideTestEnvVar, tt.envValue)
			g.Expect(ResolveCPOOverrideTest("none")).To(Equal(tt.want))
		})
	}
}
