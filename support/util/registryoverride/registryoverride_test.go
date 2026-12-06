package registryoverride

import (
	"reflect"
	"testing"
)

func TestReplace(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		image     string
		overrides map[string]string
		want      string
		// wantTwice is the result of feeding want back through Replace. Replace is
		// single-pass, so for most overrides that is a no-op and wantTwice may be left
		// empty to mean "same as want". The cases that set it pin down the exception:
		// when a destination is still matched by a source, the second pass rewrites
		// again, which is why callers must not apply Replace to its own output.
		wantTwice string
	}{
		{
			name:      "When nil overrides are provided, it should return input unchanged",
			image:     "quay.io/openshift-release-dev/ocp-release@sha256:abc",
			overrides: nil,
			want:      "quay.io/openshift-release-dev/ocp-release@sha256:abc",
		},
		{
			name:      "When empty overrides are provided, it should return input unchanged",
			image:     "quay.io/openshift-release-dev/ocp-release@sha256:abc",
			overrides: map[string]string{},
			want:      "quay.io/openshift-release-dev/ocp-release@sha256:abc",
		},
		{
			name:      "When no matching override exists, it should return input unchanged",
			image:     "quay.io/openshift-release-dev/ocp-release@sha256:abc",
			overrides: map[string]string{"registry.redhat.io": "mirror.example.com"},
			want:      "quay.io/openshift-release-dev/ocp-release@sha256:abc",
		},
		{
			name:      "When exact-match key is found, it should replace image",
			image:     "quay.io",
			overrides: map[string]string{"quay.io": "mirror.example.com"},
			want:      "mirror.example.com",
		},
		{
			name:      "When slash-boundary prefix matches, it should preserve path and digest",
			image:     "quay.io/openshift-release-dev/ocp-release@sha256:abc",
			overrides: map[string]string{"quay.io": "mirror.example.com"},
			want:      "mirror.example.com/openshift-release-dev/ocp-release@sha256:abc",
		},
		{
			name:      "When subdomain looks similar, it should not match",
			image:     "quay.io.example.com/foo/bar:latest",
			overrides: map[string]string{"quay.io": "mirror.example.com"},
			want:      "quay.io.example.com/foo/bar:latest",
		},
		{
			name:      "When trailing path component looks similar, it should not match",
			image:     "quay.io-evil/foo:latest",
			overrides: map[string]string{"quay.io": "mirror.example.com"},
			want:      "quay.io-evil/foo:latest",
		},
		{
			name:  "When multiple prefixes match, it should use longest matching prefix",
			image: "quay.io/openshift-release-dev/ocp-release@sha256:abc",
			overrides: map[string]string{
				"quay.io":                       "broad.example.com",
				"quay.io/openshift-release-dev": "narrow.example.com/mirror",
			},
			want: "narrow.example.com/mirror/ocp-release@sha256:abc",
		},
		{
			name:  "When longer prefix does not match, it should use shorter prefix",
			image: "quay.io/some-other-org/image:tag",
			overrides: map[string]string{
				"quay.io":                       "broad.example.com",
				"quay.io/openshift-release-dev": "narrow.example.com/mirror",
			},
			want: "broad.example.com/some-other-org/image:tag",
		},
		{
			name:  "When empty source key exists, it should skip it",
			image: "quay.io/foo/bar:latest",
			overrides: map[string]string{
				"":        "should-never-be-used",
				"quay.io": "mirror.example.com",
			},
			want: "mirror.example.com/foo/bar:latest",
		},
		{
			name:      "When image has tag, it should preserve tag",
			image:     "quay.io/foo/bar:v1.2.3",
			overrides: map[string]string{"quay.io": "mirror.example.com"},
			want:      "mirror.example.com/foo/bar:v1.2.3",
		},
		{
			name:      "When source matches full repository with digest separator, it should replace prefix",
			image:     "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:abc123",
			overrides: map[string]string{"quay.io/openshift-release-dev/ocp-v4.0-art-dev": "mirror.example.com/art-dev"},
			want:      "mirror.example.com/art-dev@sha256:abc123",
		},
		{
			name:      "When source matches full repository with tag separator, it should replace prefix",
			image:     "quay.io/openshift-release-dev/ocp-v4.0-art-dev:latest",
			overrides: map[string]string{"quay.io/openshift-release-dev/ocp-v4.0-art-dev": "mirror.example.com/art-dev"},
			want:      "mirror.example.com/art-dev:latest",
		},
		{
			name:  "When multiple overrides match with digest, it should pick longest prefix",
			image: "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:abc123",
			overrides: map[string]string{
				"quay.io": "broad.example.com",
				"quay.io/openshift-release-dev/ocp-v4.0-art-dev": "narrow.example.com/art-dev",
			},
			want: "narrow.example.com/art-dev@sha256:abc123",
		},
		{
			name:      "When source has trailing dash, it should not match similar prefix (no false positive)",
			image:     "quay.io/openshift-release-dev/ocp-v4.0-art-dev-extra@sha256:abc",
			overrides: map[string]string{"quay.io/openshift-release-dev/ocp-v4.0-art-dev": "mirror/art-dev"},
			want:      "quay.io/openshift-release-dev/ocp-v4.0-art-dev-extra@sha256:abc",
		},
		{
			name:      "When host-only source matches host:port image, it should not match (port is not a tag)",
			image:     "quay.io:5000/org/repo@sha256:abc",
			overrides: map[string]string{"quay.io": "mirror.example.com"},
			want:      "quay.io:5000/org/repo@sha256:abc",
		},
		{
			name:      "When host:port source matches host:port image, it should match via slash",
			image:     "myregistry:5000/org/repo@sha256:abc",
			overrides: map[string]string{"myregistry:5000": "mirror.example.com"},
			want:      "mirror.example.com/org/repo@sha256:abc",
		},
		{
			name:      "When image is empty, it should return empty",
			image:     "",
			overrides: map[string]string{"quay.io": "mirror.example.com"},
			want:      "",
		},
		{
			name:      "When the destination is a path below its own source, it should rewrite again on a second pass",
			image:     "quay.io/openshift-release-dev/ocp-v4.0-art-dev:4.20.0-hypershift",
			overrides: map[string]string{"quay.io": "quay.io/cache"},
			want:      "quay.io/cache/openshift-release-dev/ocp-v4.0-art-dev:4.20.0-hypershift",
			wantTwice: "quay.io/cache/cache/openshift-release-dev/ocp-v4.0-art-dev:4.20.0-hypershift",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := Replace(tc.image, tc.overrides)
			if got != tc.want {
				t.Errorf("Replace(%q, %v) = %q, want %q", tc.image, tc.overrides, got, tc.want)
			}

			wantTwice := tc.wantTwice
			if wantTwice == "" {
				wantTwice = tc.want
			}
			if twice := Replace(got, tc.overrides); twice != wantTwice {
				t.Errorf("Replace(Replace(%q, %v), %v) = %q, want %q", tc.image, tc.overrides, tc.overrides, twice, wantTwice)
			}
		})
	}
}

func TestReplace_DoesNotMutateOverrides(t *testing.T) {
	t.Parallel()

	overrides := map[string]string{
		"quay.io":                       "broad.example.com",
		"quay.io/openshift-release-dev": "narrow.example.com/mirror",
		"registry.redhat.io":            "rh.mirror.example.com",
	}
	snapshot := make(map[string]string, len(overrides))
	for k, v := range overrides {
		snapshot[k] = v
	}

	_ = Replace("quay.io/openshift-release-dev/ocp-release@sha256:abc", overrides)
	_ = Replace("registry.redhat.io/some/image:latest", overrides)
	_ = Replace("does.not.match/anything:tag", overrides)

	if !reflect.DeepEqual(overrides, snapshot) {
		t.Errorf("overrides map was mutated by Replace; got %v, want %v", overrides, snapshot)
	}
}

func TestHasMirroredPrefix(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		image     string
		overrides map[string]string
		want      bool
	}{
		{
			name:      "When no overrides are provided, it should report not mirrored",
			image:     "quay.io/openshift-release-dev/ocp-release@sha256:abc",
			overrides: nil,
			want:      false,
		},
		{
			name:      "When the image sits under a destination that matches its own source, it should report mirrored",
			image:     "quay.io/cache/redhat-user-workloads/crt-redhat-acm-tenant/cpo:latest",
			overrides: map[string]string{"quay.io": "quay.io/cache"},
			want:      true,
		},
		{
			name:      "When the image is the canonical source, it should report not mirrored",
			image:     "quay.io/redhat-user-workloads/crt-redhat-acm-tenant/cpo:latest",
			overrides: map[string]string{"quay.io": "quay.io/cache"},
			want:      false,
		},
		{
			name:      "When the image only shares a destination prefix without a separator, it should report not mirrored",
			image:     "quay.io/cache-team/cpo:latest",
			overrides: map[string]string{"quay.io": "quay.io/cache"},
			want:      false,
		},
		{
			// An identity entry rewrites nothing, so it is no evidence that an image
			// under that registry has been mirrored, and it must not suppress the more
			// specific override below it.
			name:  "When an identity override covers the image registry, it should report not mirrored",
			image: "quay.io/team/cpo:latest",
			overrides: map[string]string{
				"quay.io":      "quay.io",
				"quay.io/team": "mirror.example.com/team",
			},
			want: false,
		},
		{
			name:  "When another registry is mirrored into the image registry, it should report not mirrored",
			image: "quay.io/team/cpo:latest",
			overrides: map[string]string{
				"registry.redhat.io": "quay.io",
				"quay.io/team":       "mirror.example.com/team",
			},
			want: false,
		},
		{
			// Documented limitation: the self-overlapping entry wins even though Replace
			// would have picked the longer, more specific one. Pinned here so the
			// behavior cannot change unnoticed.
			name:  "When a self-overlapping override covers an image a more specific override would rewrite, it should report mirrored",
			image: "quay.io/mirror/team/cpo:latest",
			overrides: map[string]string{
				"quay.io":             "quay.io/mirror",
				"quay.io/mirror/team": "other.example.com/team",
			},
			want: true,
		},
		{
			// Documented limitation: neither link of a chain is self-overlapping, so an
			// image already sitting at the intermediate registry is not treated as
			// mirrored and Replace moves it on to the final one.
			name:  "When overrides are chained and the image sits at the intermediate registry, it should report not mirrored",
			image: "b.example.com/team/cpo:latest",
			overrides: map[string]string{
				"a.example.com": "b.example.com",
				"b.example.com": "c.example.com",
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := HasMirroredPrefix(tc.image, tc.overrides)
			if got != tc.want {
				t.Errorf("HasMirroredPrefix(%q, %v) = %v, want %v", tc.image, tc.overrides, got, tc.want)
			}
		})
	}
}
