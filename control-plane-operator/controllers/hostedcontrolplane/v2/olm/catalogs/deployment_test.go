package catalogs

import (
	"errors"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/common"
	assets "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/assets"
	"github.com/openshift/hypershift/control-plane-operator/hostedclusterconfigoperator/api"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/podspec"
	"github.com/openshift/hypershift/support/thirdparty/library-go/pkg/image/dockerv1client"
	"github.com/openshift/hypershift/support/util/fakeimagemetadataprovider"

	"github.com/openshift/api/image/docker10"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestCheckCatalogImageOverrides(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name             string
		images           map[string]string
		expectedOverride bool
		expectedError    error
	}{
		{
			name: "When all images are empty, it should return false with no error",
			images: map[string]string{
				"redhat-operators":    "",
				"community-operators": "",
				"certified-operators": "",
			},
			expectedOverride: false,
			expectedError:    nil,
		},
		{
			name: "When all images are provided with sha256, it should return true with no error",
			images: map[string]string{
				"redhat-operators":    "registry.io/repo@sha256:abc123",
				"community-operators": "registry.io/repo@sha256:ghi789",
				"certified-operators": "registry.io/repo@sha256:jkl012",
			},
			expectedOverride: true,
			expectedError:    nil,
		},
		{
			name: "When image is provided without sha256, it should return error",
			images: map[string]string{
				"redhat-operators":    "registry.io/repo:latest",
				"community-operators": "",
				"certified-operators": "",
			},
			expectedOverride: false,
			expectedError:    errors.New("images for OLM catalogs should be referenced only by digest"),
		},
		{
			name: "When some images are missing, it should return error",
			images: map[string]string{
				"redhat-operators":    "registry.io/repo@sha256:abc123",
				"community-operators": "",
				"certified-operators": "",
			},
			expectedOverride: false,
			expectedError:    errors.New("if OLM catalog images are overridden, all the values for the 3 default catalogs should be provided"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			override, err := checkCatalogImageOverides(tc.images)

			g.Expect(override).To(Equal(tc.expectedOverride))
			if tc.expectedError != nil {
				g.Expect(err).To(MatchError(tc.expectedError.Error()))
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}
		})
	}
}

func TestGetCatalogImagesOverrides(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name                  string
		annotations           map[string]string
		capabilityImageStream bool
		// releaseImage, when set, exercises the capabilityImageStream:false path: the catalog images
		// are resolved from the release version and pinned to a digest via the ImageMetadataProvider.
		releaseImage string
		validate     func(g Gomega, result map[string]string, err error)
	}{
		{
			name: "When all catalog annotations are set with sha256, it should return overrides",
			annotations: map[string]string{
				hyperv1.RedHatOperatorsCatalogImageAnnotation:    "registry.io/redhat@sha256:abc",
				hyperv1.CommunityOperatorsCatalogImageAnnotation: "registry.io/community@sha256:ghi",
				hyperv1.CertifiedOperatorsCatalogImageAnnotation: "registry.io/certified@sha256:jkl",
			},
			capabilityImageStream: false,
			validate: func(g Gomega, result map[string]string, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(result).To(HaveKeyWithValue("redhat-operators", "registry.io/redhat@sha256:abc"))
				g.Expect(result).To(HaveKeyWithValue("community-operators", "registry.io/community@sha256:ghi"))
				g.Expect(result).To(HaveKeyWithValue("certified-operators", "registry.io/certified@sha256:jkl"))
			},
		},
		{
			name: "When annotations are incomplete, it should return error",
			annotations: map[string]string{
				hyperv1.RedHatOperatorsCatalogImageAnnotation: "registry.io/redhat@sha256:abc",
			},
			capabilityImageStream: false,
			validate: func(g Gomega, result map[string]string, err error) {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring("if OLM catalog images are overridden"))
			},
		},
		{
			name: "When annotations use tags instead of digests, it should return error",
			annotations: map[string]string{
				hyperv1.RedHatOperatorsCatalogImageAnnotation: "registry.io/redhat:latest",
			},
			capabilityImageStream: false,
			validate: func(g Gomega, result map[string]string, err error) {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring("should be referenced only by digest"))
			},
		},
		{
			name:                  "When no annotations are set and capabilityImageStream is true, it should return nil",
			annotations:           map[string]string{},
			capabilityImageStream: true,
			validate: func(g Gomega, result map[string]string, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(result).To(BeNil())
			},
		},
		{
			name:                  "When no annotations are set and capabilityImageStream is false, it should resolve catalog image digests via the image metadata provider",
			annotations:           map[string]string{},
			capabilityImageStream: false,
			releaseImage:          "registry.example.com/release@sha256:" + strings.Repeat("d", 64),
			validate: func(g Gomega, result map[string]string, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(result).To(HaveLen(3))
				for _, name := range []string{"redhat-operators", "community-operators", "certified-operators"} {
					g.Expect(result).To(HaveKey(name))
					g.Expect(result[name]).To(ContainSubstring("@sha256:"), "resolved catalog image should be digest-pinned")
				}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-hcp",
					Namespace:   "test-namespace",
					Annotations: tc.annotations,
				},
			}

			cpContext := component.WorkloadContext{
				Context: t.Context(),
				HCP:     hcp,
			}

			// The capabilityImageStream:false path reads the pull secret, extracts the release
			// version from the release image, and resolves each catalog image to a digest, so wire a
			// pull secret and a fake ImageMetadataProvider when exercising it.
			if tc.releaseImage != "" {
				hcp.Spec.ReleaseImage = tc.releaseImage
				pullSecret := common.PullSecret(hcp.Namespace)
				pullSecret.Data = map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{}}`)}
				cpContext.Client = fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(pullSecret).Build()
				cpContext.ImageMetadataProvider = &fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
					Result: &dockerv1client.DockerImageConfig{
						Config: &docker10.DockerConfig{Labels: map[string]string{"io.openshift.release": "5.0.0"}},
					},
					Digest: "sha256:" + strings.Repeat("a", 64),
				}
			}

			result, err := getCatalogImagesOverrides(cpContext, tc.capabilityImageStream)
			tc.validate(g, result, err)
		})
	}
}

// TestCatalogDeploymentManifests asserts the asset-level invariants of every catalog deployment:
// extract-content copies both the /configs and the opm cache shipped in the catalog image, and the
// registry container serves that extracted cache. The rebuild-cache init container that validates
// and conditionally rebuilds the cache is constructed in Go by adaptCatalogDeployment (see
// TestAdaptCatalogDeployment), not in these assets, so the three catalog definitions cannot diverge.
func TestCatalogDeploymentManifests(t *testing.T) {
	t.Parallel()

	componentNames := []string{
		redhatOperatorsCatalogComponentName,
		communityOperatorsCatalogComponentName,
		certifiedOperatorsCatalogComponentName,
	}

	for _, componentName := range componentNames {
		t.Run("When the "+componentName+" asset is loaded, it should copy the shipped opm cache and serve it from the extracted cache dir", func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			deployment, err := assets.LoadDeploymentManifest(componentName)
			g.Expect(err).ToNot(HaveOccurred())

			initContainers := deployment.Spec.Template.Spec.InitContainers

			// extract-content copies both the /configs and the opm cache shipped in the image, so the
			// rebuild-cache init container can validate the shipped cache before deciding whether to
			// rebuild it.
			extractContent := podspec.FindContainer("extract-content", initContainers)
			g.Expect(extractContent).ToNot(BeNil(), "extract-content init container should exist")
			g.Expect(extractContent.Args).To(ContainElements(
				"--catalog.from=/configs",
				"--catalog.to=/extracted-catalog/catalog",
				"--cache.from=/tmp/cache",
				"--cache.to=/extracted-catalog/cache",
			))

			// The registry container serves the extracted cache.
			registry := podspec.FindContainer("registry", deployment.Spec.Template.Spec.Containers)
			g.Expect(registry).ToNot(BeNil(), "registry container should exist")
			g.Expect(registry.Args).To(ContainElement("--cache-dir=/extracted-catalog/cache"))
		})
	}
}

// TestAdaptCatalogDeployment verifies that adaptCatalogDeployment constructs the rebuild-cache init
// container, resolves the catalog image and applies it to every container that runs opm (including
// rebuild-cache), and handles the imagestream trigger annotation correctly for both the override and
// the normal ImageStream flows.
func TestAdaptCatalogDeployment(t *testing.T) {
	t.Parallel()

	const overrideImage = "quay.io/openshift-release-dev/ocp-release@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const resolvedImage = "registry.example.com/redhat-operator-index@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	testCases := []struct {
		name string
		// annotations are set on the HCP; the override catalog image annotations drive the override path.
		annotations map[string]string
		// existingRegistryImage, when set, seeds an already-created catalog Deployment whose registry
		// container carries the ImageStream-resolved image, exercising the existing-Deployment branch.
		existingRegistryImage string
		// expectedImage is the image the rebuild-cache container should end up with.
		expectedImage string
		// expectImagePropagation is whether the resolved image is also propagated to the registry and
		// extract-content containers (true on the override and existing-Deployment paths; false on the
		// first ImageStream reconcile, where the image stays empty and only the trigger resolves it).
		expectImagePropagation bool
		// expectTriggerAnnotation is whether the imagestream trigger annotation should survive.
		expectTriggerAnnotation bool
	}{
		{
			name: "When catalog images are overridden via annotations, it should apply the override to every opm container and drop the imagestream trigger",
			annotations: map[string]string{
				hyperv1.RedHatOperatorsCatalogImageAnnotation:    overrideImage,
				hyperv1.CommunityOperatorsCatalogImageAnnotation: overrideImage,
				hyperv1.CertifiedOperatorsCatalogImageAnnotation: overrideImage,
			},
			expectedImage:           overrideImage,
			expectImagePropagation:  true,
			expectTriggerAnnotation: false,
		},
		{
			name:                    "When no override annotations are set, it should carry the existing ImageStream-resolved image into every opm container and extend the imagestream trigger to rebuild-cache",
			existingRegistryImage:   resolvedImage,
			expectedImage:           resolvedImage,
			expectImagePropagation:  true,
			expectTriggerAnnotation: true,
		},
		{
			// First ImageStream reconcile on cluster creation: no override annotations and no existing
			// Deployment yet, so getCatalogImagesOverrides returns no image and the Get finds nothing.
			// rebuild-cache must stay on the from:imagestream placeholder, and addRebuildCacheTrigger is
			// the only thing that makes its image resolvable in-cluster — a regression there (early
			// return, wrong fieldPath/tag) would surface as a pod pulling an image named "from:imagestream".
			name:                    "When there is neither an override nor an existing Deployment, it should leave rebuild-cache on the placeholder and still add its imagestream trigger",
			expectedImage:           imageStreamPlaceholder,
			expectImagePropagation:  false,
			expectTriggerAnnotation: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "hcp",
					Namespace:   "hcp-namespace",
					Annotations: tc.annotations,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					OLMCatalogPlacement: hyperv1.ManagementOLMCatalogPlacement,
				},
			}

			deployment, err := assets.LoadDeploymentManifest(redhatOperatorsCatalogComponentName)
			g.Expect(err).ToNot(HaveOccurred())
			deployment.Namespace = hcp.Namespace

			cpContext := component.WorkloadContext{
				Context: t.Context(),
				HCP:     hcp,
			}

			// The non-override paths look up the existing catalog Deployment, so always wire a client;
			// seed it with a Deployment whose registry carries the ImageStream-resolved image only when
			// the case wants the existing-Deployment branch, and leave it empty for the first reconcile.
			clientBuilder := fake.NewClientBuilder().WithScheme(api.Scheme)
			if tc.existingRegistryImage != "" {
				existingDeployment := &appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      deployment.Name,
						Namespace: deployment.Namespace,
					},
					Spec: appsv1.DeploymentSpec{
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{Name: "registry", Image: tc.existingRegistryImage},
								},
							},
						},
					},
				}
				clientBuilder = clientBuilder.WithObjects(existingDeployment)
			}
			cpContext.Client = clientBuilder.Build()

			c := &catalogOptions{capabilityImageStream: true}

			err = c.adaptCatalogDeployment(cpContext, deployment)
			g.Expect(err).ToNot(HaveOccurred())

			initContainers := deployment.Spec.Template.Spec.InitContainers

			// adaptCatalogDeployment builds the rebuild-cache init container in Go (shared across the
			// three catalog assets): it should exist, carry the expected image, run after
			// extract-content, and mount the catalog content plus its own writable /tmp.
			rebuildCache := podspec.FindContainer(rebuildCacheContainerName, initContainers)
			g.Expect(rebuildCache).ToNot(BeNil(), "rebuild-cache init container should be added")
			g.Expect(rebuildCache.Image).To(Equal(tc.expectedImage))
			g.Expect(rebuildCache.Command).To(Equal([]string{"sh", "-c"}))
			g.Expect(rebuildCache.Args).To(HaveLen(1), "rebuild-cache should run a single shell script")
			g.Expect(rebuildCache.VolumeMounts).To(ContainElements(
				corev1.VolumeMount{Name: catalogContentVolumeName, MountPath: "/extracted-catalog"},
				corev1.VolumeMount{Name: rebuildCacheTmpVolumeName, MountPath: "/tmp"},
			))

			extractContentIdx := slices.IndexFunc(initContainers, func(c corev1.Container) bool { return c.Name == "extract-content" })
			rebuildCacheIdx := slices.IndexFunc(initContainers, func(c corev1.Container) bool { return c.Name == rebuildCacheContainerName })
			g.Expect(extractContentIdx).To(BeNumerically(">=", 0))
			g.Expect(rebuildCacheIdx).To(BeNumerically(">", extractContentIdx), "extract-content must run before rebuild-cache")

			// rebuild-cache needs a writable /tmp despite readOnlyRootFilesystem, so adapt declares a
			// dedicated emptyDir rather than depending on the framework-injected tmp-dir volume.
			g.Expect(deployment.Spec.Template.Spec.Volumes).To(ContainElement(corev1.Volume{
				Name:         rebuildCacheTmpVolumeName,
				VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
			}))

			// rebuild-cache must reserve memory and node disk for a full cache rebuild (old and new
			// cache coexist during the swap), and must not set limits that could OOMKill it.
			g.Expect(rebuildCache.Resources.Requests.Memory().Cmp(resource.MustParse("600Mi"))).To(Equal(0))
			g.Expect(rebuildCache.Resources.Requests.StorageEphemeral().Cmp(resource.MustParse("2Gi"))).To(Equal(0))
			g.Expect(rebuildCache.Resources.Limits).To(BeEmpty())

			// The override and existing-Deployment paths propagate the resolved image to the registry and
			// extract-content containers too, so all opm containers run the same image. On the first
			// ImageStream reconcile there is no image to propagate: rebuild-cache stays on the placeholder
			// (asserted above) and the trigger annotation is what resolves it in-cluster.
			if tc.expectImagePropagation {
				registry := podspec.FindContainer("registry", deployment.Spec.Template.Spec.Containers)
				g.Expect(registry).ToNot(BeNil())
				g.Expect(registry.Image).To(Equal(tc.expectedImage))
				extractContent := podspec.FindContainer("extract-content", initContainers)
				g.Expect(extractContent).ToNot(BeNil())
				g.Expect(extractContent.Image).To(Equal(tc.expectedImage))
			}

			// An override image must drop the imagestream trigger annotation so it is not overwritten
			// by the imagestream controller, while the ImageStream flow must preserve it and extend it
			// to keep rebuild-cache's image in sync on future image updates.
			if tc.expectTriggerAnnotation {
				g.Expect(deployment.Annotations).To(HaveKey(imageTriggersAnnotation))
				g.Expect(deployment.Annotations[imageTriggersAnnotation]).To(ContainSubstring(`@.name==\"rebuild-cache\"`))
			} else {
				g.Expect(deployment.Annotations).ToNot(HaveKey(imageTriggersAnnotation))
			}
		})
	}
}
