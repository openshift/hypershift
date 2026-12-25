package controlplaneoperatoroverrides

import (
	_ "embed"
	"fmt"
	"testing"

	. "github.com/onsi/gomega"
)

func TestCPOImage(t *testing.T) {
	tests := []struct {
		name     string
		platform string
		version  string
		expected string
	}{
		{
			name:     "When the platform has different casing, it should match case-insensitively",
			platform: "AWS",
			version:  "4.17.8",
			expected: "quay.io/hypershift/control-plane-operator-aws:4.17.8",
		},
		{
			name:     "When an exact version override exists, it should return that image",
			platform: "aws",
			version:  "4.17.9",
			expected: "quay.io/hypershift/control-plane-operator-aws:4.17.9",
		},
		{
			name:     "When an azure override exists, it should return the azure image",
			platform: "Azure",
			version:  "4.17.9",
			expected: "quay.io/hypershift/control-plane-operator-azure:4.17.9",
		},
		{
			name:     "When a gcp override exists, it should match the platform case-insensitively and return the gcp image",
			platform: "GCP",
			version:  "4.17.9",
			expected: "quay.io/hypershift/control-plane-operator-gcp:4.17.9",
		},
		{
			name:     "When a gcp payload version carries a suffix and a matching glob exists, it should return the glob image",
			platform: "gcp",
			version:  "4.20.15-hotfix123",
			expected: "quay.io/hypershift/control-plane-operator-gcp:4.20.15-suffixed",
		},
		{
			name:     "When a gcp payload version has no suffix, it should not match a suffix glob",
			platform: "gcp",
			version:  "4.20.15",
			expected: "",
		},
		{
			name:     "When the gcp platform has no override for the version, it should return an empty image",
			platform: "gcp",
			version:  "4.13.9",
			expected: "",
		},
		{
			name:     "When no override exists for the version, it should return an empty image",
			platform: "aws",
			version:  "4.13.9",
			expected: "",
		},
		{
			name:     "When the platform has no overrides, it should return an empty image",
			platform: "foo",
			version:  "4.17.9",
			expected: "",
		},
		{
			name:     "When the version carries a hotfix suffix and a matching glob exists, it should return the glob image",
			platform: "aws",
			version:  "4.17.8-hotfix99999999",
			expected: "quay.io/hypershift/control-plane-operator-aws:4.17.8-suffixed",
		},
		{
			name:     "When the version carries build metadata, it should not match a dash glob",
			platform: "aws",
			version:  "4.17.8+build.1234",
			expected: "",
		},
		{
			name:     "When the version is the plain release and only a suffixed glob exists, it should return an empty image",
			platform: "aws",
			version:  "4.18.2",
			expected: "",
		},
		{
			name:     "When the version carries a suffix and only a suffixed glob exists, it should return the glob image",
			platform: "aws",
			version:  "4.18.2-hotfix34123420",
			expected: "quay.io/hypershift/control-plane-operator-aws:4.18.2-suffixed",
		},
		{
			name:     "When an override exists for the exact suffixed version, it should prefer it over the glob",
			platform: "aws",
			version:  "4.17.8-hotfix34123420",
			expected: "quay.io/hypershift/control-plane-operator-aws:4.17.8-hotfix34123420",
		},
		{
			name:     "When only a plain version override exists, it should not apply to a suffixed version",
			platform: "azure",
			version:  "4.16.5-hotfix34123420",
			expected: "",
		},
		{
			name:     "When several globs match, it should return the first one in file order",
			platform: "aws",
			version:  "4.19.0-hotfix34123420",
			expected: "quay.io/hypershift/control-plane-operator-aws:4.19.0-first",
		},
		{
			name:     "When duplicate exact entries exist, it should return the last one",
			platform: "aws",
			version:  "4.20.9",
			expected: "quay.io/hypershift/control-plane-operator-aws:4.20.9-appended",
		},
		{
			name:     "When the suffixed version has no matching override, it should return an empty image",
			platform: "aws",
			version:  "4.13.9-hotfix34123420",
			expected: "",
		},
		{
			name:     "When the version is a prefix of an overridden version, it should not match",
			platform: "aws",
			version:  "4.17",
			expected: "",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewWithT(t)
			actual := getCPOImage(test.platform, test.version, getOverridesByPlatform(fakeOverrides()))
			g.Expect(actual).To(Equal(test.expected))
		})
	}
}

func TestLatestOverrideTestReleases(t *testing.T) {
	g := NewWithT(t)
	resultLatest, resultPrevious := overrideTestReleases("aws", fakeOverrides())
	g.Expect(resultLatest).To(Equal("quay.io/openshift-release-dev/ocp-release:4.17.9-x86_64"))
	g.Expect(resultPrevious).To(Equal("quay.io/openshift-release-dev/ocp-release:4.17.8-x86_64"))

	resultLatest, resultPrevious = overrideTestReleases("GCP", fakeOverrides())
	g.Expect(resultLatest).To(Equal("quay.io/openshift-release-dev/ocp-release:4.17.7-x86_64"))
	g.Expect(resultPrevious).To(Equal("quay.io/openshift-release-dev/ocp-release:4.17.6-x86_64"))
}

func TestShouldRunOverrideTests(t *testing.T) {
	tests := []struct {
		name         string
		platform     string
		overrides    *CPOOverrides
		expectedRuns bool
	}{
		{
			name:         "When the platform's testing block enables tests, it should run them",
			platform:     "gcp",
			overrides:    fakeOverrides(),
			expectedRuns: true,
		},
		{
			name:         "When the platform's testing block disables tests, it should not run them",
			platform:     "aws",
			overrides:    fakeOverrides(),
			expectedRuns: false,
		},
		{
			name:     "When the platform has overrides but no testing block, it should not run tests",
			platform: "gcp",
			overrides: &CPOOverrides{Platforms: CPOPlatforms{
				GCP: &CPOPlatformOverrides{Overrides: []CPOOverride{{Version: "4.17.9", CPOImage: "quay.io/hypershift/control-plane-operator-gcp:4.17.9"}}},
			}},
			expectedRuns: false,
		},
		{
			name:     "When the platform has no section at all, it should not run tests",
			platform: "foo",
			overrides: &CPOOverrides{Platforms: CPOPlatforms{
				GCP: &CPOPlatformOverrides{Testing: &CPOOverrideTestReleases{RunTests: true}},
			}},
			expectedRuns: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewWithT(t)
			actual := shouldRunOverrideTests(test.platform, test.overrides)
			g.Expect(actual).To(Equal(test.expectedRuns))
		})
	}
}

func TestLoadOverridesSample(t *testing.T) {
	g := NewWithT(t)
	o, err := loadOverrides(overridesSampleYAML)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(o).ToNot(BeNil())
	g.Expect(o.Platforms.AWS.Testing.Previous).To(Equal("quay.io/openshift-release-dev/ocp-release:4.17.8-x86_64"))
	g.Expect(o.Platforms.AWS.Testing.Latest).To(Equal("quay.io/openshift-release-dev/ocp-release:4.17.9-x86_64"))

	g.Expect(o.Platforms.AWS.Overrides).To(HaveLen(2))
	g.Expect(o.Platforms.AWS.Overrides[0].Version).To(Equal("4.17.9"))
	g.Expect(o.Platforms.AWS.Overrides[0].CPOImage).To(Equal("quay.io/hypershift/control-plane-operator:4.17.9"))
	g.Expect(o.Platforms.AWS.Overrides[1].Version).To(Equal("4.17.8"))
	g.Expect(o.Platforms.AWS.Overrides[1].CPOImage).To(Equal("quay.io/hypershift/control-plane-operator:4.17.8"))
}

func TestLoadOverrides(t *testing.T) {
	tests := []struct {
		name        string
		yamlContent []byte
		expectedErr string
		// expectLoaded lists the platforms the content must configure with at
		// least one override; when empty, only a successful parse is checked.
		expectLoaded []string
		// expectEmpty lists the platforms the content must configure as a
		// section without overrides, which every lookup must answer empty.
		expectEmpty []string
	}{
		{
			name:         "When the embedded overrides are loaded, it should return the configured overrides",
			yamlContent:  overridesYAML,
			expectLoaded: []string{"aws"},
		},
		{
			name:         "When an override uses a glob pattern, it should load it",
			yamlContent:  []byte("platforms:\n  aws:\n    overrides:\n      - version: \"4.20.15-*\"\n        cpoImage: \"quay.io/hypershift/control-plane-operator-aws:4.20.15\"\n"),
			expectLoaded: []string{"aws"},
		},
		{
			name:         "When a gcp override uses a glob pattern, it should load it like the other platforms",
			yamlContent:  []byte("platforms:\n  gcp:\n    overrides:\n      - version: \"4.20.15-*\"\n        cpoImage: \"quay.io/hypershift/control-plane-operator-gcp:4.20.15\"\n"),
			expectLoaded: []string{"gcp"},
		},
		{
			name:        "When a gcp section has no overrides, it should load it and answer every lookup empty",
			yamlContent: []byte("platforms:\n  gcp:\n    # Entries are added per fix.\n    overrides: []\n"),
			expectEmpty: []string{"gcp"},
		},
		{
			name:        "When an override has a malformed glob pattern, it should return an error",
			yamlContent: []byte("platforms:\n  aws:\n    overrides:\n      - version: \"4.20.15-[\"\n        cpoImage: \"quay.io/hypershift/control-plane-operator-aws:4.20.15\"\n"),
			expectedErr: "invalid version pattern",
		},
		{
			name:        "When a gcp override has a malformed glob pattern, it should return an error",
			yamlContent: []byte("platforms:\n  gcp:\n    overrides:\n      - version: \"4.20.15-[\"\n        cpoImage: \"quay.io/hypershift/control-plane-operator-gcp:4.20.15\"\n"),
			expectedErr: "invalid version pattern",
		},
		{
			name:        "When a glob is not scoped to a major.minor.patch- prefix, it should return an error",
			yamlContent: []byte("platforms:\n  aws:\n    overrides:\n      - version: \"4.20.*\"\n        cpoImage: \"quay.io/hypershift/control-plane-operator-aws:4.20.15\"\n"),
			expectedErr: "must start with a major.minor.patch- prefix",
		},
		{
			name:        "When a gcp glob is not scoped to a major.minor.patch- prefix, it should return an error",
			yamlContent: []byte("platforms:\n  gcp:\n    overrides:\n      - version: \"4.20.*\"\n        cpoImage: \"quay.io/hypershift/control-plane-operator-gcp:4.20.15\"\n"),
			expectedErr: "must start with a major.minor.patch- prefix",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewWithT(t)
			o, err := loadOverrides(test.yamlContent)
			if test.expectedErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(test.expectedErr)))
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(o).ToNot(BeNil())
			sections := map[string]*CPOPlatformOverrides{
				"aws":   o.Platforms.AWS,
				"azure": o.Platforms.Azure,
				"gcp":   o.Platforms.GCP,
			}
			for _, platform := range test.expectLoaded {
				g.Expect(sections[platform]).ToNot(BeNil())
				g.Expect(sections[platform].Overrides).ToNot(BeEmpty())
			}
			for _, platform := range test.expectEmpty {
				g.Expect(sections[platform]).ToNot(BeNil())
				g.Expect(sections[platform].Overrides).To(BeEmpty())
				byPlatform := getOverridesByPlatform(o)
				g.Expect(getCPOImage(platform, "4.20.15", byPlatform)).To(BeEmpty())
				g.Expect(getCPOImage(platform, "4.20.15-hotfix34123420", byPlatform)).To(BeEmpty())
			}
		})
	}
}

func TestExistingOverride(t *testing.T) {
	g := NewWithT(t)
	result := CPOImage("aws", "4.15.53")
	g.Expect(result).To(Equal("quay.io/redhat-user-workloads/crt-redhat-acm-tenant/openshift-cert-hotfix-415-multi:ab45f5df65f19c9e4db4977b0d756c8d87baff0a"))
}

func fakeOverrides() *CPOOverrides {
	result := &CPOOverrides{
		Platforms: CPOPlatforms{
			AWS: &CPOPlatformOverrides{
				Testing: &CPOOverrideTestReleases{
					Latest:   "quay.io/openshift-release-dev/ocp-release:4.17.9-x86_64",
					Previous: "quay.io/openshift-release-dev/ocp-release:4.17.8-x86_64",
				},
			},
			Azure: &CPOPlatformOverrides{
				Testing: &CPOOverrideTestReleases{
					Latest:   "quay.io/openshift-release-dev/ocp-release:4.17.9-x86_64",
					Previous: "quay.io/openshift-release-dev/ocp-release:4.17.8-x86_64",
				},
			},
			GCP: &CPOPlatformOverrides{
				Testing: &CPOOverrideTestReleases{
					Latest:   "quay.io/openshift-release-dev/ocp-release:4.17.7-x86_64",
					Previous: "quay.io/openshift-release-dev/ocp-release:4.17.6-x86_64",
					RunTests: true,
				},
			},
		},
	}
	generateOverrides := func(platform string) []CPOOverride {
		result := []CPOOverride{}
		for _, minor := range []int{15, 16, 17} {
			for patch := range 10 {
				result = append(result, CPOOverride{
					Version:  fmt.Sprintf("4.%d.%d", minor, patch),
					CPOImage: fmt.Sprintf("quay.io/hypershift/control-plane-operator-%s:4.%d.%d", platform, minor, patch),
				})
			}
		}
		return result
	}
	result.Platforms.AWS.Overrides = generateOverrides("aws")
	// Glob entries cover every suffixed build of a z-stream without naming the
	// build; the exact suffixed entry pins one specific build.
	result.Platforms.AWS.Overrides = append(result.Platforms.AWS.Overrides,
		CPOOverride{
			Version:  "4.17.8-*",
			CPOImage: "quay.io/hypershift/control-plane-operator-aws:4.17.8-suffixed",
		},
		CPOOverride{
			Version:  "4.17.8-hotfix34123420",
			CPOImage: "quay.io/hypershift/control-plane-operator-aws:4.17.8-hotfix34123420",
		},
		CPOOverride{
			Version:  "4.18.2-*",
			CPOImage: "quay.io/hypershift/control-plane-operator-aws:4.18.2-suffixed",
		},
		CPOOverride{
			Version:  "4.19.0-h*",
			CPOImage: "quay.io/hypershift/control-plane-operator-aws:4.19.0-first",
		},
		CPOOverride{
			Version:  "4.19.0-*",
			CPOImage: "quay.io/hypershift/control-plane-operator-aws:4.19.0-second",
		},
		// A duplicate exact version, as an append-oriented config could produce.
		// The later entry must win, matching the previous map-based lookup.
		CPOOverride{
			Version:  "4.20.9",
			CPOImage: "quay.io/hypershift/control-plane-operator-aws:4.20.9-original",
		},
		CPOOverride{
			Version:  "4.20.9",
			CPOImage: "quay.io/hypershift/control-plane-operator-aws:4.20.9-appended",
		},
	)
	result.Platforms.Azure.Overrides = generateOverrides("azure")
	result.Platforms.GCP.Overrides = append(generateOverrides("gcp"),
		CPOOverride{
			Version:  "4.20.15-*",
			CPOImage: "quay.io/hypershift/control-plane-operator-gcp:4.20.15-suffixed",
		},
	)
	return result
}

//go:embed assets/overrides_sample.yaml
var overridesSampleYAML []byte
