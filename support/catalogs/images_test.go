package catalogs

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/thirdparty/library-go/pkg/image/dockerv1client"
	imgref "github.com/openshift/hypershift/support/thirdparty/library-go/pkg/image/reference"
	"github.com/openshift/hypershift/support/util"
	"github.com/openshift/hypershift/support/util/fakeimagemetadataprovider"

	"github.com/blang/semver"
	"github.com/opencontainers/go-digest"
)

type testImageMetadataProvider struct {
	*fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider
	err error
}

func (p *testImageMetadataProvider) GetDigest(ctx context.Context, imageRef string, pullSecret []byte) (digest.Digest, *imgref.DockerImageReference, error) {
	if p.err != nil {
		return "", nil, p.err
	}
	return p.FakeRegistryClientImageMetadataProvider.GetDigest(ctx, imageRef, pullSecret)
}

func TestComputeCatalogImages(t *testing.T) {
	tests := []struct {
		name              string
		releaseVersion    semver.Version
		existingImages    []string
		registryOverrides map[string][]string
		expected          map[string]string
		lookupErrors      map[string]error
		expectedErr       string
		// expectedLookups maps a catalog index image name to the images that must be looked up for it, in order.
		expectedLookups map[string][]string
		// olmCatalogPlacement, when set, resolves image existence with imageExistsFn for that placement instead of
		// existingImages; its image metadata provider fails every registry lookup.
		olmCatalogPlacement hyperv1.OLMCatalogPlacement
	}{
		{
			name:           "When all current release images are available, it should use them",
			releaseVersion: semver.MustParse("4.19.2"),
			existingImages: []string{
				"registry.redhat.io/redhat/certified-operator-index:v4.19",
				"registry.redhat.io/redhat/community-operator-index:v4.19",
				"registry.redhat.io/redhat/redhat-operator-index:v4.19",
			},
			expected: map[string]string{
				"certified-operators": "registry.redhat.io/redhat/certified-operator-index:v4.19",
				"community-operators": "registry.redhat.io/redhat/community-operator-index:v4.19",
				"redhat-operators":    "registry.redhat.io/redhat/redhat-operator-index:v4.19",
			},
		},
		{
			name:           "When some catalogs only have previous release images, it should use them",
			releaseVersion: semver.MustParse("4.19.2"),
			existingImages: []string{
				"registry.redhat.io/redhat/certified-operator-index:v4.19",
				"registry.redhat.io/redhat/community-operator-index:v4.17",
				"registry.redhat.io/redhat/redhat-operator-index:v4.18",
			},
			expected: map[string]string{
				"certified-operators": "registry.redhat.io/redhat/certified-operator-index:v4.19",
				"community-operators": "registry.redhat.io/redhat/community-operator-index:v4.17",
				"redhat-operators":    "registry.redhat.io/redhat/redhat-operator-index:v4.18",
			},
		},
		{
			name:           "When image overrides are present, it should use them",
			releaseVersion: semver.MustParse("4.19.0"),
			existingImages: []string{
				"example.org/test/certified-operator-index:v4.19",
				"example.org/test/community-operator-index:v4.19",
				"example.org/test/community-operator-index:v4.18",
				"another.example.org/redhat/redhat-operator-index:v4.19",
			},
			registryOverrides: map[string][]string{
				"registry.redhat.io/redhat": {
					"example.org/test",
					"another.example.org/redhat",
				},
			},
			expected: map[string]string{
				"certified-operators": "example.org/test/certified-operator-index:v4.19",
				"community-operators": "example.org/test/community-operator-index:v4.19",
				"redhat-operators":    "another.example.org/redhat/redhat-operator-index:v4.19",
			},
		},
		{
			name:           "When current version overrides are not available, it should use previous versions",
			releaseVersion: semver.MustParse("4.19.0"),
			existingImages: []string{
				"example.org/test/certified-operator-index:v4.19",
				"example.org/test/community-operator-index:v4.18",
				"another.example.org/redhat/redhat-operator-index:v4.17",
			},
			registryOverrides: map[string][]string{
				"registry.redhat.io/redhat": {
					"example.org/test",
					"another.example.org/redhat",
				},
			},
			expected: map[string]string{
				"certified-operators": "example.org/test/certified-operator-index:v4.19",
				"community-operators": "example.org/test/community-operator-index:v4.18",
				"redhat-operators":    "another.example.org/redhat/redhat-operator-index:v4.17",
			},
		},
		{
			name:           "When overrides mix root registry and root registry with namespace, it should resolve correctly",
			releaseVersion: semver.MustParse("4.19.0"),
			existingImages: []string{
				"example.org/test/certified-operator-index:v4.19",
				"example.org/test/community-operator-index:v4.19",
				"example.org/test/community-operator-index:v4.18",
				"another.example.org/redhat/redhat-operator-index:v4.19",
			},
			registryOverrides: map[string][]string{
				"registry.redhat.io": {
					"example.org/test",
					"another.example.org",
				},
			},
			expected: map[string]string{
				"certified-operators": "example.org/test/certified-operator-index:v4.19",
				"community-operators": "example.org/test/community-operator-index:v4.19",
				"redhat-operators":    "another.example.org/redhat/redhat-operator-index:v4.19",
			},
		},
		{
			name:           "When version is 5.0, it should use 5.0 catalog images",
			releaseVersion: semver.MustParse("5.0.0"),
			existingImages: []string{
				"registry.redhat.io/redhat/certified-operator-index:v5.0",
				"registry.redhat.io/redhat/community-operator-index:v5.0",
				"registry.redhat.io/redhat/redhat-operator-index:v5.0",
				"registry.redhat.io/redhat/certified-operator-index:v4.22",
				"registry.redhat.io/redhat/community-operator-index:v4.22",
				"registry.redhat.io/redhat/redhat-operator-index:v4.22",
			},
			expected: map[string]string{
				"certified-operators": "registry.redhat.io/redhat/certified-operator-index:v5.0",
				"community-operators": "registry.redhat.io/redhat/community-operator-index:v5.0",
				"redhat-operators":    "registry.redhat.io/redhat/redhat-operator-index:v5.0",
			},
			expectedLookups: map[string][]string{
				"certified-operator-index": {"registry.redhat.io/redhat/certified-operator-index:v5.0"},
				"community-operator-index": {"registry.redhat.io/redhat/community-operator-index:v5.0"},
				"redhat-operator-index":    {"registry.redhat.io/redhat/redhat-operator-index:v5.0"},
			},
		},
		{
			name:           "When version is 5.0 nightly, it should use 5.0 catalog images",
			releaseVersion: semver.MustParse("5.0.0-0.nightly-multi-2026-04-07-214955"),
			existingImages: []string{
				"registry.redhat.io/redhat/certified-operator-index:v5.0",
				"registry.redhat.io/redhat/community-operator-index:v5.0",
				"registry.redhat.io/redhat/redhat-operator-index:v5.0",
				"registry.redhat.io/redhat/certified-operator-index:v4.22",
				"registry.redhat.io/redhat/community-operator-index:v4.22",
				"registry.redhat.io/redhat/redhat-operator-index:v4.22",
			},
			expected: map[string]string{
				"certified-operators": "registry.redhat.io/redhat/certified-operator-index:v5.0",
				"community-operators": "registry.redhat.io/redhat/community-operator-index:v5.0",
				"redhat-operators":    "registry.redhat.io/redhat/redhat-operator-index:v5.0",
			},
		},
		{
			name:           "When version is 5.0 and 5.0 images are not available, it should fall back across the major version boundary in order",
			releaseVersion: semver.MustParse("5.0.0"),
			existingImages: []string{
				"registry.redhat.io/redhat/certified-operator-index:v4.22",
				"registry.redhat.io/redhat/community-operator-index:v4.21",
				"registry.redhat.io/redhat/redhat-operator-index:v4.20",
			},
			expected: map[string]string{
				"certified-operators": "registry.redhat.io/redhat/certified-operator-index:v4.22",
				"community-operators": "registry.redhat.io/redhat/community-operator-index:v4.21",
				"redhat-operators":    "registry.redhat.io/redhat/redhat-operator-index:v4.20",
			},
			expectedLookups: map[string][]string{
				"certified-operator-index": {
					"registry.redhat.io/redhat/certified-operator-index:v5.0",
					"registry.redhat.io/redhat/certified-operator-index:v4.22",
				},
				"community-operator-index": {
					"registry.redhat.io/redhat/community-operator-index:v5.0",
					"registry.redhat.io/redhat/community-operator-index:v4.22",
					"registry.redhat.io/redhat/community-operator-index:v4.21",
				},
				"redhat-operator-index": {
					"registry.redhat.io/redhat/redhat-operator-index:v5.0",
					"registry.redhat.io/redhat/redhat-operator-index:v4.22",
					"registry.redhat.io/redhat/redhat-operator-index:v4.21",
					"registry.redhat.io/redhat/redhat-operator-index:v4.20",
				},
			},
		},
		{
			name:           "When version is 5.1, it should be capped to 5.0 catalog images",
			releaseVersion: semver.MustParse("5.1.0"),
			existingImages: []string{
				"registry.redhat.io/redhat/certified-operator-index:v5.1",
				"registry.redhat.io/redhat/community-operator-index:v5.1",
				"registry.redhat.io/redhat/redhat-operator-index:v5.1",
				"registry.redhat.io/redhat/certified-operator-index:v5.0",
				"registry.redhat.io/redhat/community-operator-index:v5.0",
				"registry.redhat.io/redhat/redhat-operator-index:v5.0",
			},
			expected: map[string]string{
				"certified-operators": "registry.redhat.io/redhat/certified-operator-index:v5.0",
				"community-operators": "registry.redhat.io/redhat/community-operator-index:v5.0",
				"redhat-operators":    "registry.redhat.io/redhat/redhat-operator-index:v5.0",
			},
			expectedLookups: map[string][]string{
				"certified-operator-index": {"registry.redhat.io/redhat/certified-operator-index:v5.0"},
				"community-operator-index": {"registry.redhat.io/redhat/community-operator-index:v5.0"},
				"redhat-operator-index":    {"registry.redhat.io/redhat/redhat-operator-index:v5.0"},
			},
		},
		{
			name:           "When version is 5.2, it should be capped to 5.0 catalog images",
			releaseVersion: semver.MustParse("5.2.0"),
			existingImages: []string{
				"registry.redhat.io/redhat/certified-operator-index:v5.2",
				"registry.redhat.io/redhat/community-operator-index:v5.2",
				"registry.redhat.io/redhat/redhat-operator-index:v5.2",
				"registry.redhat.io/redhat/certified-operator-index:v5.0",
				"registry.redhat.io/redhat/community-operator-index:v5.0",
				"registry.redhat.io/redhat/redhat-operator-index:v5.0",
			},
			expected: map[string]string{
				"certified-operators": "registry.redhat.io/redhat/certified-operator-index:v5.0",
				"community-operators": "registry.redhat.io/redhat/community-operator-index:v5.0",
				"redhat-operators":    "registry.redhat.io/redhat/redhat-operator-index:v5.0",
			},
			expectedLookups: map[string][]string{
				"certified-operator-index": {"registry.redhat.io/redhat/certified-operator-index:v5.0"},
				"community-operator-index": {"registry.redhat.io/redhat/community-operator-index:v5.0"},
				"redhat-operator-index":    {"registry.redhat.io/redhat/redhat-operator-index:v5.0"},
			},
		},
		{
			name:           "When version is 5.0 and no image exists in the last four versions, it should return an error after four lookups",
			releaseVersion: semver.MustParse("5.0.0"),
			existingImages: []string{
				"registry.redhat.io/redhat/certified-operator-index:v5.0",
				"registry.redhat.io/redhat/community-operator-index:v5.0",
				"registry.redhat.io/redhat/redhat-operator-index:v4.19",
			},
			expectedErr: "failed to fetch image digest for 4 previous versions of redhat-operators",
			expectedLookups: map[string][]string{
				"redhat-operator-index": {
					"registry.redhat.io/redhat/redhat-operator-index:v5.0",
					"registry.redhat.io/redhat/redhat-operator-index:v4.22",
					"registry.redhat.io/redhat/redhat-operator-index:v4.21",
					"registry.redhat.io/redhat/redhat-operator-index:v4.20",
				},
			},
		},
		{
			name:           "When looking up a 5.0 catalog image fails, it should return the lookup error without falling back",
			releaseVersion: semver.MustParse("5.0.0"),
			existingImages: []string{
				"registry.redhat.io/redhat/certified-operator-index:v5.0",
				"registry.redhat.io/redhat/community-operator-index:v5.0",
				"registry.redhat.io/redhat/redhat-operator-index:v4.22",
			},
			lookupErrors: map[string]error{
				"registry.redhat.io/redhat/redhat-operator-index:v5.0": errors.New("failed to get image digest: dial tcp: i/o timeout"),
			},
			expectedErr: "failed to get image digest: dial tcp: i/o timeout",
			expectedLookups: map[string][]string{
				"redhat-operator-index": {"registry.redhat.io/redhat/redhat-operator-index:v5.0"},
			},
		},
		{
			name:           "When version is 5.0 and registry overrides are present, it should use the override registries in order and fall back to 4.22",
			releaseVersion: semver.MustParse("5.0.0"),
			existingImages: []string{
				"registry.redhat.io/redhat/certified-operator-index:v5.0",
				"registry.redhat.io/redhat/community-operator-index:v5.0",
				"registry.redhat.io/redhat/redhat-operator-index:v5.0",
				"example.org/test/certified-operator-index:v5.0",
				"another.example.org/redhat/community-operator-index:v5.0",
				"example.org/test/redhat-operator-index:v4.22",
			},
			registryOverrides: map[string][]string{
				"registry.redhat.io/redhat": {
					"example.org/test",
					"another.example.org/redhat",
				},
			},
			expected: map[string]string{
				"certified-operators": "example.org/test/certified-operator-index:v5.0",
				"community-operators": "another.example.org/redhat/community-operator-index:v5.0",
				"redhat-operators":    "example.org/test/redhat-operator-index:v4.22",
			},
			expectedLookups: map[string][]string{
				"certified-operator-index": {
					"example.org/test/certified-operator-index:v5.0",
				},
				"community-operator-index": {
					"example.org/test/community-operator-index:v5.0",
					"another.example.org/redhat/community-operator-index:v5.0",
				},
				"redhat-operator-index": {
					"example.org/test/redhat-operator-index:v5.0",
					"another.example.org/redhat/redhat-operator-index:v5.0",
					"example.org/test/redhat-operator-index:v4.22",
				},
			},
		},
		{
			name:           "When version is 4.23, it should use 4.23 catalog images instead of 5.0 catalog images",
			releaseVersion: semver.MustParse("4.23.0"),
			existingImages: []string{
				"registry.redhat.io/redhat/certified-operator-index:v5.0",
				"registry.redhat.io/redhat/community-operator-index:v5.0",
				"registry.redhat.io/redhat/redhat-operator-index:v5.0",
				"registry.redhat.io/redhat/certified-operator-index:v4.23",
				"registry.redhat.io/redhat/community-operator-index:v4.23",
				"registry.redhat.io/redhat/redhat-operator-index:v4.23",
				"registry.redhat.io/redhat/certified-operator-index:v4.22",
				"registry.redhat.io/redhat/community-operator-index:v4.22",
				"registry.redhat.io/redhat/redhat-operator-index:v4.22",
			},
			expected: map[string]string{
				"certified-operators": "registry.redhat.io/redhat/certified-operator-index:v4.23",
				"community-operators": "registry.redhat.io/redhat/community-operator-index:v4.23",
				"redhat-operators":    "registry.redhat.io/redhat/redhat-operator-index:v4.23",
			},
			expectedLookups: map[string][]string{
				"certified-operator-index": {"registry.redhat.io/redhat/certified-operator-index:v4.23"},
				"community-operator-index": {"registry.redhat.io/redhat/community-operator-index:v4.23"},
				"redhat-operator-index":    {"registry.redhat.io/redhat/redhat-operator-index:v4.23"},
			},
		},
		{
			name:           "When version is 4.23 nightly, it should use 4.23 catalog images",
			releaseVersion: semver.MustParse("4.23.0-0.nightly-2026-12-01-000000"),
			existingImages: []string{
				"registry.redhat.io/redhat/certified-operator-index:v4.23",
				"registry.redhat.io/redhat/community-operator-index:v4.23",
				"registry.redhat.io/redhat/redhat-operator-index:v4.23",
			},
			expected: map[string]string{
				"certified-operators": "registry.redhat.io/redhat/certified-operator-index:v4.23",
				"community-operators": "registry.redhat.io/redhat/community-operator-index:v4.23",
				"redhat-operators":    "registry.redhat.io/redhat/redhat-operator-index:v4.23",
			},
		},
		{
			name:           "When version is 4.23 and 4.23 images are not available, it should fall back to previous 4.x versions in order without trying 5.0",
			releaseVersion: semver.MustParse("4.23.0"),
			existingImages: []string{
				"registry.redhat.io/redhat/certified-operator-index:v5.0",
				"registry.redhat.io/redhat/community-operator-index:v5.0",
				"registry.redhat.io/redhat/redhat-operator-index:v5.0",
				"registry.redhat.io/redhat/certified-operator-index:v4.22",
				"registry.redhat.io/redhat/community-operator-index:v4.21",
				"registry.redhat.io/redhat/redhat-operator-index:v4.20",
			},
			expected: map[string]string{
				"certified-operators": "registry.redhat.io/redhat/certified-operator-index:v4.22",
				"community-operators": "registry.redhat.io/redhat/community-operator-index:v4.21",
				"redhat-operators":    "registry.redhat.io/redhat/redhat-operator-index:v4.20",
			},
			expectedLookups: map[string][]string{
				"certified-operator-index": {
					"registry.redhat.io/redhat/certified-operator-index:v4.23",
					"registry.redhat.io/redhat/certified-operator-index:v4.22",
				},
				"community-operator-index": {
					"registry.redhat.io/redhat/community-operator-index:v4.23",
					"registry.redhat.io/redhat/community-operator-index:v4.22",
					"registry.redhat.io/redhat/community-operator-index:v4.21",
				},
				"redhat-operator-index": {
					"registry.redhat.io/redhat/redhat-operator-index:v4.23",
					"registry.redhat.io/redhat/redhat-operator-index:v4.22",
					"registry.redhat.io/redhat/redhat-operator-index:v4.21",
					"registry.redhat.io/redhat/redhat-operator-index:v4.20",
				},
			},
		},
		{
			name:           "When version is 4.23 and no image exists in the last four versions, it should return an error after four lookups",
			releaseVersion: semver.MustParse("4.23.0"),
			existingImages: []string{
				"registry.redhat.io/redhat/certified-operator-index:v4.23",
				"registry.redhat.io/redhat/community-operator-index:v4.23",
				"registry.redhat.io/redhat/redhat-operator-index:v5.0",
				"registry.redhat.io/redhat/redhat-operator-index:v4.19",
			},
			expectedErr: "failed to fetch image digest for 4 previous versions of redhat-operators",
			expectedLookups: map[string][]string{
				"redhat-operator-index": {
					"registry.redhat.io/redhat/redhat-operator-index:v4.23",
					"registry.redhat.io/redhat/redhat-operator-index:v4.22",
					"registry.redhat.io/redhat/redhat-operator-index:v4.21",
					"registry.redhat.io/redhat/redhat-operator-index:v4.20",
				},
			},
		},
		{
			name:                "When version is 4.23 with guest OLM catalog placement, it should use 4.23 catalog images without probing the registry",
			releaseVersion:      semver.MustParse("4.23.0"),
			olmCatalogPlacement: hyperv1.GuestOLMCatalogPlacement,
			expected: map[string]string{
				"certified-operators": "registry.redhat.io/redhat/certified-operator-index:v4.23",
				"community-operators": "registry.redhat.io/redhat/community-operator-index:v4.23",
				"redhat-operators":    "registry.redhat.io/redhat/redhat-operator-index:v4.23",
			},
			expectedLookups: map[string][]string{
				"certified-operator-index": {"registry.redhat.io/redhat/certified-operator-index:v4.23"},
				"community-operator-index": {"registry.redhat.io/redhat/community-operator-index:v4.23"},
				"redhat-operator-index":    {"registry.redhat.io/redhat/redhat-operator-index:v4.23"},
			},
		},
		{
			name:                "When version is 5.0 with guest OLM catalog placement, it should use 5.0 catalog images without probing the registry",
			releaseVersion:      semver.MustParse("5.0.0"),
			olmCatalogPlacement: hyperv1.GuestOLMCatalogPlacement,
			expected: map[string]string{
				"certified-operators": "registry.redhat.io/redhat/certified-operator-index:v5.0",
				"community-operators": "registry.redhat.io/redhat/community-operator-index:v5.0",
				"redhat-operators":    "registry.redhat.io/redhat/redhat-operator-index:v5.0",
			},
			expectedLookups: map[string][]string{
				"certified-operator-index": {"registry.redhat.io/redhat/certified-operator-index:v5.0"},
				"community-operator-index": {"registry.redhat.io/redhat/community-operator-index:v5.0"},
				"redhat-operator-index":    {"registry.redhat.io/redhat/redhat-operator-index:v5.0"},
			},
		},
		{
			name:           "When version is 4.22, it should use 4.22 catalog images",
			releaseVersion: semver.MustParse("4.22.0"),
			existingImages: []string{
				"registry.redhat.io/redhat/certified-operator-index:v4.22",
				"registry.redhat.io/redhat/community-operator-index:v4.22",
				"registry.redhat.io/redhat/redhat-operator-index:v4.22",
			},
			expected: map[string]string{
				"certified-operators": "registry.redhat.io/redhat/certified-operator-index:v4.22",
				"community-operators": "registry.redhat.io/redhat/community-operator-index:v4.22",
				"redhat-operators":    "registry.redhat.io/redhat/redhat-operator-index:v4.22",
			},
		},
		{
			name:           "When version is 4.22 and 4.22 images are not available, it should fall back to previous versions",
			releaseVersion: semver.MustParse("4.22.0"),
			existingImages: []string{
				"registry.redhat.io/redhat/certified-operator-index:v4.21",
				"registry.redhat.io/redhat/community-operator-index:v4.20",
				"registry.redhat.io/redhat/redhat-operator-index:v4.19",
			},
			expected: map[string]string{
				"certified-operators": "registry.redhat.io/redhat/certified-operator-index:v4.21",
				"community-operators": "registry.redhat.io/redhat/community-operator-index:v4.20",
				"redhat-operators":    "registry.redhat.io/redhat/redhat-operator-index:v4.19",
			},
			expectedLookups: map[string][]string{
				"redhat-operator-index": {
					"registry.redhat.io/redhat/redhat-operator-index:v4.22",
					"registry.redhat.io/redhat/redhat-operator-index:v4.21",
					"registry.redhat.io/redhat/redhat-operator-index:v4.20",
					"registry.redhat.io/redhat/redhat-operator-index:v4.19",
				},
			},
		},
		{
			name:           "When version is 4.22 and no image exists in the last four versions, it should return an error",
			releaseVersion: semver.MustParse("4.22.0"),
			existingImages: []string{
				"registry.redhat.io/redhat/certified-operator-index:v4.22",
				"registry.redhat.io/redhat/community-operator-index:v4.22",
				"registry.redhat.io/redhat/redhat-operator-index:v4.18",
			},
			expectedErr: "failed to fetch image digest for 4 previous versions of redhat-operators",
			expectedLookups: map[string][]string{
				"redhat-operator-index": {
					"registry.redhat.io/redhat/redhat-operator-index:v4.22",
					"registry.redhat.io/redhat/redhat-operator-index:v4.21",
					"registry.redhat.io/redhat/redhat-operator-index:v4.20",
					"registry.redhat.io/redhat/redhat-operator-index:v4.19",
				},
			},
		},
		{
			name:           "When the fallback would go below 4.0, it should return an error instead of looking up an underflowed version",
			releaseVersion: semver.MustParse("4.2.0"),
			existingImages: []string{
				"registry.redhat.io/redhat/certified-operator-index:v4.2",
				"registry.redhat.io/redhat/community-operator-index:v4.2",
			},
			expectedErr: "failed to determine the catalog version before 4.0 for redhat-operators: cannot go back 1 minor versions from 4.0.0 (normalized minor 0)",
			expectedLookups: map[string][]string{
				"redhat-operator-index": {
					"registry.redhat.io/redhat/redhat-operator-index:v4.2",
					"registry.redhat.io/redhat/redhat-operator-index:v4.1",
					"registry.redhat.io/redhat/redhat-operator-index:v4.0",
				},
			},
		},
		{
			name:           "When overrides use root registry only, it should resolve correctly",
			releaseVersion: semver.MustParse("4.19.0"),
			existingImages: []string{
				"example.org/test/certified-operator-index:v4.19",
				"example.org/test/community-operator-index:v4.19",
				"example.org/test/community-operator-index:v4.18",
				"example.org/redhat/certified-operator-index:v4.19",
				"example.org/redhat/community-operator-index:v4.19",
				"another.example.org/redhat/redhat-operator-index:v4.19",
			},
			registryOverrides: map[string][]string{
				"registry.redhat.io": {
					"example.org",
					"another.example.org",
				},
			},
			expected: map[string]string{
				"certified-operators": "example.org/redhat/certified-operator-index:v4.19",
				"community-operators": "example.org/redhat/community-operator-index:v4.19",
				"redhat-operators":    "another.example.org/redhat/redhat-operator-index:v4.19",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			var lookups []string
			imageExists := func(image string) (bool, error) {
				if lookupErr, ok := tc.lookupErrors[image]; ok {
					return false, lookupErr
				}
				return slices.Contains(tc.existingImages, image), nil
			}
			if tc.olmCatalogPlacement != "" {
				hcp := &hyperv1.HostedControlPlane{
					Spec: hyperv1.HostedControlPlaneSpec{
						OLMCatalogPlacement: tc.olmCatalogPlacement,
					},
				}
				imageExists = imageExistsFn(t.Context(), hcp, nil, &testImageMetadataProvider{err: errors.New("unexpected registry lookup")})
			}
			result, err := computeCatalogImages(func() (*semver.Version, error) {
				return &tc.releaseVersion, nil
			}, func(image string) (bool, error) {
				lookups = append(lookups, image)
				return imageExists(image)
			}, tc.registryOverrides)
			if tc.expectedErr != "" {
				g.Expect(err).To(MatchError(tc.expectedErr))
				g.Expect(result).To(BeNil())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(result).To(Equal(tc.expected))
			}
			for indexName, expectedLookups := range tc.expectedLookups {
				var catalogLookups []string
				for _, image := range lookups {
					if strings.Contains(image, "/"+indexName+":") {
						catalogLookups = append(catalogLookups, image)
					}
				}
				g.Expect(catalogLookups).To(Equal(expectedLookups), "lookups for %s", indexName)
			}
		})
	}
}

func TestImagesCacheGetImages(t *testing.T) {
	tests := []struct {
		name      string
		cache     *imagesCache
		inputHash string
		expected  map[string]string
	}{
		{
			name:      "When cache is empty, it should return nil",
			cache:     &imagesCache{},
			inputHash: "1234",
			expected:  nil,
		},
		{
			name: "When cache has valid entry, it should return images",
			cache: &imagesCache{
				timeStamp: time.Now(),
				hash:      "4567",
				images: map[string]string{
					"foo":  "bar",
					"foo1": "bar1",
				},
			},
			inputHash: "4567",
			expected: map[string]string{
				"foo":  "bar",
				"foo1": "bar1",
			},
		},
		{
			name: "When hash does not match, it should return nil",
			cache: &imagesCache{
				timeStamp: time.Now(),
				hash:      "4567",
				images: map[string]string{
					"foo":  "bar",
					"foo1": "bar1",
				},
			},
			inputHash: "1234",
			expected:  nil,
		},
		{
			name: "When cache is expired, it should return nil",
			cache: &imagesCache{
				timeStamp: time.Now().Add(-30 * time.Minute),
				hash:      "4567",
				images: map[string]string{
					"foo":  "bar",
					"foo1": "bar1",
				},
			},
			inputHash: "4567",
			expected:  nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			result := tc.cache.getImages(tc.inputHash)
			g.Expect(result).To(Equal(tc.expected))
		})
	}
}

func TestImagesCacheSetImages(t *testing.T) {
	g := NewGomegaWithT(t)
	images := map[string]string{
		"foo":  "bar",
		"foo1": "bar1",
	}
	c := &imagesCache{}
	c.setImages(images, "12345")
	result := c.getImages("12345")
	g.Expect(result).To(Equal(images))
	result = c.getImages("45678")
	g.Expect(result).To(BeNil())
}

func TestGetCatalogImagesWithCache(t *testing.T) {
	cacheKeyFn := func() any { return "12345" }
	alternateCacheKeyFn := func() any { return "7890" }
	releaseVersioFn := func() (*semver.Version, error) {
		version := semver.MustParse("4.19.0")
		return &version, nil
	}
	imageExistsFn := func(img string) (bool, error) {
		return true, nil
	}

	only417ImgsExist := func(img string) (bool, error) {
		imgs := []string{
			"registry.redhat.io/redhat/certified-operator-index:v4.17",
			"registry.redhat.io/redhat/community-operator-index:v4.17",
			"registry.redhat.io/redhat/redhat-operator-index:v4.17",
		}
		return slices.Contains(imgs, img), nil
	}

	g := NewGomegaWithT(t)

	// First call should not use the cache
	result, err := getCatalogImagesWithCache(cacheKeyFn, releaseVersioFn, imageExistsFn, nil)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(result).To(Equal(
		map[string]string{
			"certified-operators": "registry.redhat.io/redhat/certified-operator-index:v4.19",
			"community-operators": "registry.redhat.io/redhat/community-operator-index:v4.19",
			"redhat-operators":    "registry.redhat.io/redhat/redhat-operator-index:v4.19",
		},
	))

	// Next call should use the cache, even if we pass an alternate imageExistsFn
	result, err = getCatalogImagesWithCache(cacheKeyFn, releaseVersioFn, only417ImgsExist, nil)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(result).To(Equal(
		map[string]string{
			"certified-operators": "registry.redhat.io/redhat/certified-operator-index:v4.19",
			"community-operators": "registry.redhat.io/redhat/community-operator-index:v4.19",
			"redhat-operators":    "registry.redhat.io/redhat/redhat-operator-index:v4.19",
		},
	))

	// If we change the cache key (such as different release), then the image lookup function should
	// be called again
	result, err = getCatalogImagesWithCache(alternateCacheKeyFn, releaseVersioFn, only417ImgsExist, nil)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(result).To(Equal(
		map[string]string{
			"certified-operators": "registry.redhat.io/redhat/certified-operator-index:v4.17",
			"community-operators": "registry.redhat.io/redhat/community-operator-index:v4.17",
			"redhat-operators":    "registry.redhat.io/redhat/redhat-operator-index:v4.17",
		},
	))
}

func TestImageLookupCacheKeyFn(t *testing.T) {
	g := NewGomegaWithT(t)

	hc := &hyperv1.HostedControlPlane{}
	hc.Spec.ReleaseImage = "registry.redhat.io/release:example"
	pullSecret := []byte("12345")
	registryOverrides := map[string][]string{
		"test": {"one", "two"},
	}

	// Test that hashes for the same input are the same
	fn1 := imageLookupCacheKeyFn(hc, pullSecret, registryOverrides)
	fn2 := imageLookupCacheKeyFn(hc, pullSecret, registryOverrides)
	hash1 := util.HashSimple(fn1())
	hash2 := util.HashSimple(fn2())
	g.Expect(hash1).To(Equal(hash2))

	// Test that if we change part of the key, the hashes will defer
	hc.Spec.ReleaseImage = hc.Spec.ReleaseImage + "v2"
	fn3 := imageLookupCacheKeyFn(hc, pullSecret, registryOverrides)
	hash3 := util.HashSimple(fn3())
	g.Expect(hash3).ToNot(Equal(hash1))

	registryOverrides = map[string][]string{
		"test": {"one", "two", "three"},
	}
	fn4 := imageLookupCacheKeyFn(hc, pullSecret, registryOverrides)
	hash4 := util.HashSimple(fn4())
	g.Expect(hash4).ToNot(Equal(hash3))
}

func TestImageExistsFnGuestCluster(t *testing.T) {
	ctx := t.Context()

	tests := []struct {
		name               string
		olmcatalog         hyperv1.OLMCatalogPlacement
		expectedExists     bool
		expectedError      bool
		imageMetadataError error
		pullSecret         []byte
	}{
		{
			name:           "When using guest cluster placement it should return true without checking image",
			olmcatalog:     hyperv1.GuestOLMCatalogPlacement,
			expectedExists: true,
			expectedError:  false,
			pullSecret:     []byte("12345"),
		},
		{
			name:               "When using management cluster placement and image is not found it should fail",
			olmcatalog:         hyperv1.ManagementOLMCatalogPlacement,
			expectedExists:     false,
			expectedError:      true,
			imageMetadataError: errors.New("image not found"),
			pullSecret:         []byte("12345"),
		},
		{
			name:               "When using management cluster placement and manifest is unknown it should return false",
			olmcatalog:         hyperv1.ManagementOLMCatalogPlacement,
			expectedExists:     false,
			expectedError:      false,
			imageMetadataError: errors.New("manifest unknown"),
			pullSecret:         []byte("12345"),
		},
		{
			name:               "When using management cluster placement and access is unauthorized it should return false",
			olmcatalog:         hyperv1.ManagementOLMCatalogPlacement,
			expectedExists:     false,
			expectedError:      false,
			imageMetadataError: errors.New("access to the requested resource is not authorized"),
			pullSecret:         []byte("12345"),
		},
		{
			name:           "When using management cluster placement and image check succeeds it should return true",
			olmcatalog:     hyperv1.ManagementOLMCatalogPlacement,
			expectedExists: true,
			expectedError:  false,
			pullSecret:     []byte("{\"auths\":{}}"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			hcp := &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					OLMCatalogPlacement: tc.olmcatalog,
				},
			}

			fakeMetadataProvider := &testImageMetadataProvider{
				FakeRegistryClientImageMetadataProvider: &fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
					Result:   &dockerv1client.DockerImageConfig{},
					Manifest: fakeimagemetadataprovider.FakeManifest{},
				},
				err: tc.imageMetadataError,
			}

			fn := imageExistsFn(ctx, hcp, tc.pullSecret, fakeMetadataProvider)
			exists, err := fn("test-image")

			if tc.expectedError {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(exists).To(Equal(tc.expectedExists))
			}
		})
	}
}
