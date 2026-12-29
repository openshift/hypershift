package backwardcompat

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/openshift/hypershift/api/hypershift/v1beta1"
	hyperconfigv1alpha1 "github.com/openshift/hypershift/api/openshift/config/v1alpha1"
	"github.com/openshift/hypershift/support/releaseinfo"
	"github.com/openshift/hypershift/support/util"

	v1 "github.com/openshift/api/config/v1"
	imagev1 "github.com/openshift/api/image/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/blang/semver"
)

func TestNormalizeV1Alpha1ClusterImagePolicy(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name: "When manifest is a v1alpha1 ClusterImagePolicy, it should rewrite apiVersion to v1",
			input: `apiVersion: config.openshift.io/v1alpha1
kind: ClusterImagePolicy
metadata:
  name: test-policy
spec:
  scopes:
    - example.com
`,
			expected: `apiVersion: config.openshift.io/v1
kind: ClusterImagePolicy
metadata:
  name: test-policy
spec:
  scopes:
    - example.com
`,
		},
		{
			name: "When manifest is already v1 ClusterImagePolicy, it should return it unchanged",
			input: `apiVersion: config.openshift.io/v1
kind: ClusterImagePolicy
metadata:
  name: test-policy
`,
			expected: `apiVersion: config.openshift.io/v1
kind: ClusterImagePolicy
metadata:
  name: test-policy
`,
		},
		{
			name: "When manifest is a v1alpha1 ImagePolicy, it should return it unchanged",
			input: `apiVersion: config.openshift.io/v1alpha1
kind: ImagePolicy
metadata:
  name: test-policy
`,
			expected: `apiVersion: config.openshift.io/v1alpha1
kind: ImagePolicy
metadata:
  name: test-policy
`,
		},
		{
			name: "When manifest is a different resource, it should return it unchanged",
			input: `apiVersion: v1
kind: ConfigMap
metadata:
  name: test-cm
`,
			expected: `apiVersion: v1
kind: ConfigMap
metadata:
  name: test-cm
`,
		},
		{
			name:     "When manifest is invalid YAML, it should return it unchanged",
			input:    `not: valid: yaml: [`,
			expected: `not: valid: yaml: [`,
		},
		{
			name:     "When manifest is empty, it should return it unchanged",
			input:    ``,
			expected: ``,
		},
		{
			name: "When manifest has v1alpha1 in a value, it should only replace the apiVersion occurrence",
			input: `apiVersion: config.openshift.io/v1alpha1
kind: ClusterImagePolicy
metadata:
  name: test-policy
  annotations:
    source: config.openshift.io/v1alpha1
`,
			expected: `apiVersion: config.openshift.io/v1
kind: ClusterImagePolicy
metadata:
  name: test-policy
  annotations:
    source: config.openshift.io/v1alpha1
`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := NormalizeV1Alpha1ClusterImagePolicy([]byte(tt.input))
			if string(result) != tt.expected {
				t.Errorf("NormalizeV1Alpha1ClusterImagePolicy() =\n%s\nwant:\n%s", string(result), tt.expected)
			}
		})
	}
}

// mockReleaseProvider is a mock implementation of releaseinfo.Provider for testing.
type mockReleaseProvider struct {
	components map[string]string
	err        error
}

func (m *mockReleaseProvider) Lookup(_ context.Context, _ string, _ []byte) (*releaseinfo.ReleaseImage, error) {
	if m.err != nil {
		return nil, m.err
	}
	tags := make([]imagev1.TagReference, 0, len(m.components))
	for name, image := range m.components {
		tags = append(tags, imagev1.TagReference{
			Name: name,
			From: &corev1.ObjectReference{Name: image},
		})
	}
	return &releaseinfo.ReleaseImage{
		ImageStream: &imagev1.ImageStream{
			ObjectMeta: metav1.ObjectMeta{Name: "4.22.15"},
			Spec: imagev1.ImageStreamSpec{
				Tags: tags,
			},
		},
	}, nil
}

func TestGetBackwardCompatibleCAPIImage(t *testing.T) {
	tests := []struct {
		name           string
		releaseVersion semver.Version
		component      string
		provider       *mockReleaseProvider
		expectedImage  string
		expectError    bool
	}{
		{
			name:           "When version is 4.21.0 or above, it should return empty string",
			releaseVersion: semver.MustParse("4.21.0"),
			component:      "cluster-capi-controllers",
			provider: &mockReleaseProvider{
				components: map[string]string{
					"cluster-capi-controllers": "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:abc123",
				},
			},
			expectedImage: "",
			expectError:   false,
		},
		{
			name:           "When version is below 4.21.0, it should return the pinned image",
			releaseVersion: semver.MustParse("4.18.0"),
			component:      "cluster-capi-controllers",
			provider: &mockReleaseProvider{
				components: map[string]string{
					"cluster-capi-controllers": "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:abc123",
				},
			},
			expectedImage: "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:abc123",
			expectError:   false,
		},
		{
			name:           "When version is 4.16.0, it should return the pinned image",
			releaseVersion: semver.MustParse("4.16.0"),
			component:      "cluster-capi-controllers",
			provider: &mockReleaseProvider{
				components: map[string]string{
					"cluster-capi-controllers": "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:def456",
				},
			},
			expectedImage: "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:def456",
			expectError:   false,
		},
		{
			name:           "When the release version has a prerelease, it should be normalized before comparing",
			releaseVersion: semver.MustParse("4.20.0-ec.3"),
			component:      "cluster-capi-controllers",
			provider: &mockReleaseProvider{
				components: map[string]string{
					"cluster-capi-controllers": "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:abc123",
				},
			},
			expectedImage: "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:abc123",
			expectError:   false,
		},
		{
			name:           "When provider returns error, it should propagate the error",
			releaseVersion: semver.MustParse("4.18.0"),
			component:      "cluster-capi-controllers",
			provider: &mockReleaseProvider{
				err: fmt.Errorf("lookup failed"),
			},
			expectedImage: "",
			expectError:   true,
		},
		{
			name:           "When component does not exist, it should return error",
			releaseVersion: semver.MustParse("4.18.0"),
			component:      "nonexistent-component",
			provider: &mockReleaseProvider{
				components: map[string]string{
					"cluster-capi-controllers": "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:abc123",
				},
			},
			expectedImage: "",
			expectError:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			pullSecret := []byte(`{"auths":{}}`)

			image, err := GetBackwardCompatibleCAPIImage(ctx, pullSecret, tt.provider, tt.releaseVersion, tt.component)
			if tt.expectError && err == nil {
				t.Errorf("GetBackwardCompatibleCAPIImage() expected error but got none")
				return
			}
			if !tt.expectError && err != nil {
				t.Errorf("GetBackwardCompatibleCAPIImage() unexpected error: %v", err)
				return
			}
			if image != tt.expectedImage {
				t.Errorf("GetBackwardCompatibleCAPIImage() = %q, want %q", image, tt.expectedImage)
			}
		})
	}
}

func TestGetBackwardCompatibleConfigHash(t *testing.T) {
	tests := []struct {
		name                string
		input               v1beta1.ClusterConfiguration
		expectedHashedJSONE string
	}{
		{
			name: "When config has no image, it should preserve the legacy hash",
			input: v1beta1.ClusterConfiguration{
				Proxy: &v1.ProxySpec{
					HTTPProxy: "http://proxy.example.com",
				},
			},
			expectedHashedJSONE: `{"proxy":{"httpProxy":"http://proxy.example.com","trustedCA":{"name":""}}}`,
		},
		{
			name: "When config has image but no imageStreamImportMode, it should preserve the legacy hash",
			input: v1beta1.ClusterConfiguration{
				Proxy: &v1.ProxySpec{
					HTTPProxy: "http://proxy.example.com",
				},
				Image: &v1.ImageSpec{
					RegistrySources: v1.RegistrySources{
						InsecureRegistries: []string{"registry.example.com"},
					},
				},
			},
			expectedHashedJSONE: `{"image":{"additionalTrustedCA":{"name":""},"registrySources":{"insecureRegistries":["registry.example.com"]}},"proxy":{"httpProxy":"http://proxy.example.com","trustedCA":{"name":""}}}`,
		},
		{
			name: "When config has image with empty imageStreamImportMode, it should preserve the legacy hash",
			input: v1beta1.ClusterConfiguration{
				Proxy: &v1.ProxySpec{
					HTTPProxy: "http://proxy.example.com",
				},
				Image: &v1.ImageSpec{
					RegistrySources: v1.RegistrySources{
						InsecureRegistries: []string{"registry.example.com"},
					},
					ImageStreamImportMode: "",
				},
			},
			expectedHashedJSONE: `{"image":{"additionalTrustedCA":{"name":""},"registrySources":{"insecureRegistries":["registry.example.com"]}},"proxy":{"httpProxy":"http://proxy.example.com","trustedCA":{"name":""}}}`,
		},
		{
			name: "When config has pki, it should hash as if pki was not set",
			input: v1beta1.ClusterConfiguration{
				Proxy: &v1.ProxySpec{
					HTTPProxy: "http://proxy.example.com",
				},
				PKI: testPKISpec(),
			},
			expectedHashedJSONE: `{"proxy":{"httpProxy":"http://proxy.example.com","trustedCA":{"name":""}}}`,
		},
		{
			name: "When config has only pki, it should hash as an empty config",
			input: v1beta1.ClusterConfiguration{
				PKI: testPKISpec(),
			},
			expectedHashedJSONE: `{}`,
		},
		{
			name:                "When config is empty, it should preserve the legacy hash",
			input:               v1beta1.ClusterConfiguration{},
			expectedHashedJSONE: `{}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original := tt.input.DeepCopy()
			withBackwardCompat, err := GetBackwardCompatibleConfigHash(&tt.input)
			if err != nil {
				t.Errorf("GetBackwardCompatibleConfigHash() error = %v", err)
				return
			}
			if !reflect.DeepEqual(&tt.input, original) {
				t.Errorf("GetBackwardCompatibleConfigHash() changed its input: got %+v, want %+v", tt.input, *original)
			}
			// The API now omits an empty imageStreamImportMode itself. Compare
			// against the legacy JSON instead of requiring the mapper to change it.
			want, err := util.HashBytes([]byte(tt.expectedHashedJSONE))
			if err != nil {
				t.Errorf("error hashing wanted config: %v", err)
				return
			}
			if withBackwardCompat != want {
				t.Errorf("GetBackwardCompatibleConfigHash() = %v, want %v", withBackwardCompat, want)
			}
		})
	}

	t.Run("When config is nil, it should hash it like before pki was added", func(t *testing.T) {
		got, err := GetBackwardCompatibleConfigHash(nil)
		if err != nil {
			t.Fatalf("GetBackwardCompatibleConfigHash() error = %v", err)
		}
		want, err := util.HashStructWithJSONMapper((*v1beta1.ClusterConfiguration)(nil), util.NewOmitFieldIfEmptyJSONMapper(ImageStreamImportModeField))
		if err != nil {
			t.Fatalf("error hashing nil config: %v", err)
		}
		if got != want {
			t.Errorf("GetBackwardCompatibleConfigHash() = %v, want %v", got, want)
		}
	})
}

// testPKISpec returns a pki configuration that sets every part of the policy
// GetBackwardCompatibleConfigHash has to leave out of the hash.
func testPKISpec() *hyperconfigv1alpha1.PKISpec {
	rsa := hyperconfigv1alpha1.PKIKeyConfig{
		Algorithm: hyperconfigv1alpha1.PKIKeyAlgorithmRSA,
		RSA:       hyperconfigv1alpha1.PKIRSAKeyConfig{KeySize: 4096},
	}
	return &hyperconfigv1alpha1.PKISpec{
		Certificates: hyperconfigv1alpha1.PKICertificatePolicy{
			Defaults: hyperconfigv1alpha1.PKIDefaultCertificateConfig{Key: rsa},
			NamedCertificates: []hyperconfigv1alpha1.PKINamedCertificateConfig{{
				Name:                 "openshift.io/service-ca.service-serving-signer",
				PKICertificateConfig: hyperconfigv1alpha1.PKICertificateConfig{Key: rsa},
			}},
		},
		Keys: hyperconfigv1alpha1.PKIKeyPolicy{
			NamedKeys: []hyperconfigv1alpha1.PKINamedKeyConfig{{
				Name: "openshift.io/kube-apiserver.bound-service-account-token-signer",
				Key:  rsa,
			}},
		},
	}
}
