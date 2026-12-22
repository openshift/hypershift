//go:build e2ev2

package lifecycle

import (
	"os"

	controlplaneoperatoroverrides "github.com/openshift/hypershift/hypershift-operator/controlplaneoperator-overrides"
)

// CPOOverrideTestEnvVar marks a CI lane as a CPO override lane. It carries the
// same meaning as in the v1 e2e suite: the lane follows the platform's
// testing block in the CPO override table (overrides.yaml).
const CPOOverrideTestEnvVar = "TEST_CPO_OVERRIDE"

// CPOOverrideTest describes how a v2 lane runs when CPOOverrideTestEnvVar is
// set, according to the platform's testing block in the CPO override table.
type CPOOverrideTest struct {
	// Enabled is true when the lane runs with TEST_CPO_OVERRIDE=1.
	Enabled bool
	// RunTests mirrors the platform's testing.runTests field.
	RunTests bool
	// LatestReleaseImage and PreviousReleaseImage mirror the platform's
	// testing.latest and testing.previous fields.
	LatestReleaseImage   string
	PreviousReleaseImage string
}

// ResolveCPOOverrideTest reads CPOOverrideTestEnvVar and, when it is set, the
// platform's testing block from the embedded CPO override table.
func ResolveCPOOverrideTest(platform string) CPOOverrideTest {
	if os.Getenv(CPOOverrideTestEnvVar) != "1" {
		return CPOOverrideTest{}
	}
	latest, previous := controlplaneoperatoroverrides.LatestOverrideTestReleases(platform)
	return CPOOverrideTest{
		Enabled:              true,
		RunTests:             controlplaneoperatoroverrides.ShouldRunOverrideTests(platform),
		LatestReleaseImage:   latest,
		PreviousReleaseImage: previous,
	}
}

// Skip reports whether the lane must skip guest creation and tests: it is a
// CPO override lane, but the platform's testing block does not enable tests.
// This matches the v1 suite, which exits successfully without running tests.
func (c CPOOverrideTest) Skip() bool {
	return c.Enabled && !c.RunTests
}

// ReleaseImages returns the latest and N-1 release images for the hosted clusters.
// Outside an enabled CPO override lane it returns its inputs unchanged.
// Inside one, the testing block's releases replace them, so the guests run the
// shipped z-stream versions that override entries target instead of the CI
// payload. When the block sets latest but not previous, latest is used for
// both, so the N-1 image is never newer than the latest one.
func (c CPOOverrideTest) ReleaseImages(latest, n1 string) (string, string) {
	if !c.Enabled || !c.RunTests || c.LatestReleaseImage == "" {
		return latest, n1
	}
	if c.PreviousReleaseImage == "" {
		return c.LatestReleaseImage, c.LatestReleaseImage
	}
	return c.LatestReleaseImage, c.PreviousReleaseImage
}
