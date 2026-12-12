package nodepool

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/globalconfig"
	"github.com/openshift/hypershift/support/pullsecret"
	"github.com/openshift/hypershift/support/thirdparty/library-go/pkg/image/dockerv1client"
	"github.com/openshift/hypershift/support/util/fakeimagemetadataprovider"

	"github.com/openshift/api/image/docker10"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// countingImageMetadataProvider counts the image metadata lookups it serves.
type countingImageMetadataProvider struct {
	fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider
	lookups int
}

func (p *countingImageMetadataProvider) ImageMetadata(ctx context.Context, imageRef string, pullSecret []byte) (*dockerv1client.DockerImageConfig, error) {
	p.lookups++
	return p.FakeRegistryClientImageMetadataProvider.ImageMetadata(ctx, imageRef, pullSecret)
}

func TestControlPlaneOperatorSupportsImageTagMirrors(t *testing.T) {
	const (
		namespace             = "clusters"
		controlPlaneNamespace = "clusters-example"
	)
	tagMirrors := []hyperv1.ImageTagMirror{{Source: "quay.io/team", Mirrors: []string{"mirror.example.com/team"}}}
	pullSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "pull-secret", Namespace: namespace},
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{}}`)},
	}
	hostedCluster := func(imageTagMirrors []hyperv1.ImageTagMirror, annotations map[string]string) *hyperv1.HostedCluster {
		all := map[string]string{
			// Pin the control plane operator image so that no release payload lookup is needed.
			hyperv1.ControlPlaneOperatorImageAnnotation: "quay.io/hypershift/hypershift:latest",
		}
		for k, v := range annotations {
			all[k] = v
		}
		return &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: namespace, Annotations: all},
			Spec: hyperv1.HostedClusterSpec{
				PullSecret:      corev1.LocalObjectReference{Name: "pull-secret"},
				ImageTagMirrors: imageTagMirrors,
			},
		}
	}
	supportLabels := map[string]string{globalconfig.ControlPlaneOperatorSupportsImageTagMirrorsLabel: "true"}

	testCases := []struct {
		name            string
		hostedCluster   *hyperv1.HostedCluster
		objects         []crclient.Object
		imageLabels     map[string]string
		expected        bool
		expectedLookups int
		expectedError   string
	}{
		{
			// No pull secret exists here: nothing may be read for a HostedCluster without tag mirrors.
			name:            "When imageTagMirrors is not set, it should report false without any lookup",
			hostedCluster:   hostedCluster(nil, nil),
			imageLabels:     supportLabels,
			expected:        false,
			expectedLookups: 0,
		},
		{
			name:            "When imageTagMirrors is set and the image carries the label, it should report true",
			hostedCluster:   hostedCluster(tagMirrors, nil),
			objects:         []crclient.Object{pullSecret},
			imageLabels:     supportLabels,
			expected:        true,
			expectedLookups: 1,
		},
		{
			name:            "When imageTagMirrors is set and the image does not carry the label, it should report false",
			hostedCluster:   hostedCluster(tagMirrors, nil),
			objects:         []crclient.Object{pullSecret},
			imageLabels:     map[string]string{"io.openshift.hypershift.control-plane-operator-skips-haproxy": "true"},
			expected:        false,
			expectedLookups: 1,
		},
		{
			name: "When the image labels annotation carries the label, it should report true without reading the image",
			hostedCluster: hostedCluster(tagMirrors, map[string]string{
				hyperv1.ControlPlaneOperatorImageLabelsAnnotation: globalconfig.ControlPlaneOperatorSupportsImageTagMirrorsLabel + "=true",
			}),
			objects:         []crclient.Object{pullSecret},
			expected:        true,
			expectedLookups: 0,
		},
		{
			name:          "When imageTagMirrors is set and the pull secret is missing, it should fail",
			hostedCluster: hostedCluster(tagMirrors, nil),
			imageLabels:   supportLabels,
			expectedError: "failed to get pull secret",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			client := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tc.objects...).Build()
			metadataProvider := &countingImageMetadataProvider{
				FakeRegistryClientImageMetadataProvider: fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
					Result: &dockerv1client.DockerImageConfig{Config: &docker10.DockerConfig{Labels: tc.imageLabels}},
				},
			}

			supported, err := ControlPlaneOperatorSupportsImageTagMirrors(t.Context(), client, tc.hostedCluster, controlPlaneNamespace, nil, metadataProvider, "hypershift-operator-image")
			if tc.expectedError != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tc.expectedError)))
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(supported).To(Equal(tc.expected))
			g.Expect(metadataProvider.lookups).To(Equal(tc.expectedLookups))
		})
	}
}

// recordingImageMetadataProvider serves labels per image and records each lookup. A lookup
// whose pull secret contains rejectPullSecretContaining fails, like a registry that refuses
// that credential.
type recordingImageMetadataProvider struct {
	fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider
	labelsByImage              map[string]map[string]string
	rejectPullSecretContaining string
	lookedUpImages             []string
}

func (p *recordingImageMetadataProvider) ImageMetadata(_ context.Context, imageRef string, pullSecret []byte) (*dockerv1client.DockerImageConfig, error) {
	p.lookedUpImages = append(p.lookedUpImages, imageRef)
	if p.rejectPullSecretContaining != "" && bytes.Contains(pullSecret, []byte(p.rejectPullSecretContaining)) {
		return nil, fmt.Errorf("unauthorized")
	}
	return &dockerv1client.DockerImageConfig{Config: &docker10.DockerConfig{Labels: p.labelsByImage[imageRef]}}, nil
}

func TestControlPlaneOperatorImageSupportsImageTagMirrors(t *testing.T) {
	const (
		// AutoNode hands in a HostedCluster whose namespace is the control plane namespace.
		controlPlaneNamespace = "clusters-example"
		deployedImage         = "quay.io/hypershift/hypershift:deployed"
		privateCredential     = "private-release-credential"
	)
	tagMirrors := []hyperv1.ImageTagMirror{{Source: "quay.io/team", Mirrors: []string{"mirror.example.com/team"}}}
	pullSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "pull-secret", Namespace: controlPlaneNamespace},
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{}}`)},
	}
	controlPlaneReleasePullSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pullsecret.SyncedControlPlaneReleaseSecretName,
			Namespace: controlPlaneNamespace,
			Labels:    map[string]string{pullsecret.ManagedByLabel: "true"},
		},
		Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"quay.io":{"auth":"` + privateCredential + `"}}}`)},
	}
	// The HostedCluster has no control plane operator image annotation, as when AutoNode
	// rebuilds it from the HostedControlPlane.
	hostedCluster := func(imageTagMirrors []hyperv1.ImageTagMirror, controlPlaneRelease *hyperv1.Release) *hyperv1.HostedCluster {
		return &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: controlPlaneNamespace},
			Spec: hyperv1.HostedClusterSpec{
				PullSecret:          corev1.LocalObjectReference{Name: "pull-secret"},
				ImageTagMirrors:     imageTagMirrors,
				ControlPlaneRelease: controlPlaneRelease,
			},
		}
	}
	supportLabels := map[string]string{globalconfig.ControlPlaneOperatorSupportsImageTagMirrorsLabel: "true"}

	testCases := []struct {
		name                       string
		hostedCluster              *hyperv1.HostedCluster
		controlPlaneOperatorImage  string
		objects                    []crclient.Object
		labelsByImage              map[string]map[string]string
		rejectPullSecretContaining string
		expected                   bool
		expectedLookedUpImages     []string
		expectedError              string
	}{
		{
			// No pull secret exists here: nothing may be read for a HostedCluster without tag mirrors.
			name:                      "When imageTagMirrors is not set, it should report false without any lookup",
			hostedCluster:             hostedCluster(nil, nil),
			controlPlaneOperatorImage: deployedImage,
			labelsByImage:             map[string]map[string]string{deployedImage: supportLabels},
			expected:                  false,
		},
		{
			name:                      "When the given image carries the label, it should report true",
			hostedCluster:             hostedCluster(tagMirrors, nil),
			controlPlaneOperatorImage: deployedImage,
			objects:                   []crclient.Object{pullSecret},
			labelsByImage:             map[string]map[string]string{deployedImage: supportLabels},
			expected:                  true,
			expectedLookedUpImages:    []string{deployedImage},
		},
		{
			name:                      "When the given image does not carry the label, it should report false",
			hostedCluster:             hostedCluster(tagMirrors, nil),
			controlPlaneOperatorImage: deployedImage,
			objects:                   []crclient.Object{pullSecret},
			labelsByImage:             map[string]map[string]string{"quay.io/other/image:latest": supportLabels},
			expected:                  false,
			expectedLookedUpImages:    []string{deployedImage},
		},
		{
			name:                       "When the control plane release pull secret is refused, it should retry with the cluster pull secret",
			hostedCluster:              hostedCluster(tagMirrors, &hyperv1.Release{Image: "quay.io/private/release:4.22.0"}),
			controlPlaneOperatorImage:  deployedImage,
			objects:                    []crclient.Object{pullSecret, controlPlaneReleasePullSecret},
			labelsByImage:              map[string]map[string]string{deployedImage: supportLabels},
			rejectPullSecretContaining: privateCredential,
			expected:                   true,
			expectedLookedUpImages:     []string{deployedImage, deployedImage},
		},
		{
			name:          "When imageTagMirrors is set and no image is given, it should fail",
			hostedCluster: hostedCluster(tagMirrors, nil),
			objects:       []crclient.Object{pullSecret},
			expectedError: "the control plane operator image is not known",
		},
		{
			name:                      "When imageTagMirrors is set and the pull secret is missing, it should fail",
			hostedCluster:             hostedCluster(tagMirrors, nil),
			controlPlaneOperatorImage: deployedImage,
			expectedError:             "failed to get pull secret",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			client := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tc.objects...).Build()
			metadataProvider := &recordingImageMetadataProvider{
				labelsByImage:              tc.labelsByImage,
				rejectPullSecretContaining: tc.rejectPullSecretContaining,
			}

			supported, err := ControlPlaneOperatorImageSupportsImageTagMirrors(t.Context(), client, tc.hostedCluster, controlPlaneNamespace, tc.controlPlaneOperatorImage, metadataProvider)
			if tc.expectedError != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tc.expectedError)))
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(supported).To(Equal(tc.expected))
			g.Expect(metadataProvider.lookedUpImages).To(Equal(tc.expectedLookedUpImages))
		})
	}
}
