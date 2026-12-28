package catalogs

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/common"
	"github.com/openshift/hypershift/support/catalogs"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/imageregistry"
	"github.com/openshift/hypershift/support/podspec"
	"github.com/openshift/hypershift/support/thirdparty/library-go/pkg/image/reference"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	rebuildCacheContainerName = "rebuild-cache"
	rebuildCacheTmpVolumeName = "rebuild-cache-tmp"
	catalogContentVolumeName  = "catalog-content"
	imageTriggersAnnotation   = "image.openshift.io/triggers"
	// imageStreamPlaceholder is a non-empty placeholder image for containers whose real image is
	// populated by the OpenShift image-trigger controller from the catalogs ImageStreamTag.
	imageStreamPlaceholder = "from:imagestream"
)

// rebuildCacheScript validates the opm cache shipped in the catalog image against the extracted
// /configs and rebuilds it only when it is missing or stale. oc-mirror v2 filtered catalogs
// (OCPBUGS-109376) ship a stale cache that fails the integrity check, which otherwise crash-loops
// the registry container ("cache requires rebuild"). A valid shipped cache is kept as-is, because
// opm's cache loader tolerates catalog content its cache builder rejects (e.g. a malformed
// relatedImages pull spec), so an unconditional rebuild would needlessly fail such catalogs.
//
// The rebuild is non-destructive: it builds into a sibling directory and swaps it into place only
// after opm succeeds, so a transient failure (OOM, SIGTERM during drain, unreadable /configs)
// never deletes a usable shipped cache. This matters because the kubelet restarts a failed init
// container in place without re-running extract-content, so a deleted shipped cache cannot be
// recovered for the life of the pod.
//
// opm and sh are resolved via PATH rather than absolute paths so the script also works on catalog
// images that do not ship /bin/sh or /bin/opm (the FBC base-image contract only guarantees opm and
// grpc_health_probe, not a shell at a fixed path).
const rebuildCacheScript = `set -e
catalog=/extracted-catalog/catalog
cache=/extracted-catalog/cache
if opm serve "$catalog" --cache-dir="$cache" --cache-only --cache-enforce-integrity=true; then
  echo "opm cache is consistent with the extracted catalog; keeping shipped cache"
else
  echo "opm cache missing or stale; rebuilding from the extracted catalog"
  rebuilt="${cache}.rebuild"
  rm -rf "$rebuilt"
  mkdir -p "$rebuilt"
  opm serve "$catalog" --cache-dir="$rebuilt" --cache-only --cache-enforce-integrity=false
  rm -rf "$cache"
  mv "$rebuilt" "$cache"
fi
`

func (c *catalogOptions) adaptCatalogDeployment(cpContext component.WorkloadContext, deployment *appsv1.Deployment) error {
	catalogSource := deployment.Spec.Template.Labels["olm.catalogSource"]

	// Build the rebuild-cache init container (and its scratch volume) once here instead of
	// duplicating the ~40-line definition across the three catalog deployment assets, so the
	// redhat/community/certified catalogs cannot silently diverge.
	addRebuildCacheContainer(deployment)

	imageOverrides, err := getCatalogImagesOverrides(cpContext, c.capabilityImageStream)
	if err != nil {
		return err
	}

	var image string
	if imageOverride := imageOverrides[catalogSource]; imageOverride != "" {
		image = imageOverride
		delete(deployment.Annotations, imageTriggersAnnotation)
	} else {
		// In the ImageStream flow the image-trigger controller populates the container images from
		// the catalogs ImageStreamTag; extend the trigger annotation so it also keeps the
		// Go-constructed rebuild-cache container in sync.
		if err := addRebuildCacheTrigger(deployment, catalogSource); err != nil {
			return err
		}
		existingDeployment := &appsv1.Deployment{}
		if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(deployment), existingDeployment); err != nil {
			if !apierrors.IsNotFound(err) {
				return fmt.Errorf("failed to get existing deployment: %w", err)
			}
		} else if registry := podspec.FindContainer("registry", existingDeployment.Spec.Template.Spec.Containers); registry != nil {
			// If the deployment already exists, the imagestream tag will already have populated the
			// registry container image; carry it to the other opm containers. Address the container
			// by name rather than by index so a future container-order change cannot mis-image the pod.
			image = registry.Image
		}
	}

	if image != "" {
		podspec.UpdateContainer("registry", deployment.Spec.Template.Spec.Containers, func(c *corev1.Container) {
			c.Image = image
		})
		podspec.UpdateContainer("extract-content", deployment.Spec.Template.Spec.InitContainers, func(c *corev1.Container) {
			c.Image = image
		})
		podspec.UpdateContainer(rebuildCacheContainerName, deployment.Spec.Template.Spec.InitContainers, func(c *corev1.Container) {
			c.Image = image
		})
	}

	return nil
}

// addRebuildCacheContainer appends the rebuild-cache init container and its writable /tmp scratch
// volume to the deployment. It runs after extract-content (which populates /extracted-catalog), so
// appending keeps it last in the init sequence.
func addRebuildCacheContainer(deployment *appsv1.Deployment) {
	podSpec := &deployment.Spec.Template.Spec
	podSpec.InitContainers = append(podSpec.InitContainers, corev1.Container{
		Name:    rebuildCacheContainerName,
		Image:   imageStreamPlaceholder,
		Command: []string{"sh", "-c"},
		Args:    []string{rebuildCacheScript},
		// Rebuilding the opm cache is the most memory- and disk-intensive step in the pod. Requests
		// are sized from an in-pod measurement of a full unfiltered redhat-operators rebuild
		// (~540MiB peak RSS, ~1511MiB peak disk while old and new caches coexist). Init-container
		// requests contribute to the pod request as max(max(init requests), sum(regular requests)),
		// so the higher memory request raises the pod request above the registry container's 420Mi
		// while letting the scheduler account for a rebuild. No limits: a limit could OOMKill a
		// valid rebuild; eviction under node disk pressure is the intended backstop.
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:              resource.MustParse("10m"),
				corev1.ResourceMemory:           resource.MustParse("600Mi"),
				corev1.ResourceEphemeralStorage: resource.MustParse("2Gi"),
			},
		},
		SecurityContext: &corev1.SecurityContext{
			ReadOnlyRootFilesystem: ptr.To(true),
		},
		TerminationMessagePath:   "/dev/termination-log",
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		VolumeMounts: []corev1.VolumeMount{
			{Name: catalogContentVolumeName, MountPath: "/extracted-catalog"},
			// opm writes scratch files under /tmp while rebuilding. readOnlyRootFilesystem is set on
			// this container, and the framework only mounts its tmp-dir emptyDir on regular
			// containers (not init containers), so declare a dedicated writable /tmp here rather than
			// relying on the framework-injected volume by name.
			{Name: rebuildCacheTmpVolumeName, MountPath: "/tmp"},
		},
	})
	podSpec.Volumes = append(podSpec.Volumes, corev1.Volume{
		Name:         rebuildCacheTmpVolumeName,
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
	})
}

type imageTrigger struct {
	From      imageTriggerFrom `json:"from"`
	FieldPath string           `json:"fieldPath"`
}

type imageTriggerFrom struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// addRebuildCacheTrigger extends the deployment's image-trigger annotation so the image-trigger
// controller resolves the rebuild-cache container image from the same catalogs ImageStreamTag as
// the registry and extract-content containers. The annotation entry is derived here rather than
// hand-written in each asset, keeping it in sync with the Go-constructed container.
func addRebuildCacheTrigger(deployment *appsv1.Deployment, catalogSource string) error {
	raw, ok := deployment.Annotations[imageTriggersAnnotation]
	if !ok {
		return nil
	}
	// Decode the existing entries as opaque JSON so fields this code does not model pass through
	// byte-for-byte. The image-trigger controller writes back lastTriggeredImage (and entries may
	// carry paused), and a typed round-trip would silently drop them; only the one entry we add is
	// typed.
	var triggers []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &triggers); err != nil {
		return fmt.Errorf("failed to parse %s annotation: %w", imageTriggersAnnotation, err)
	}
	entry, err := json.Marshal(imageTrigger{
		From:      imageTriggerFrom{Kind: "ImageStreamTag", Name: "catalogs:" + catalogSource},
		FieldPath: fmt.Sprintf(`spec.template.spec.initContainers[?(@.name=="%s")].image`, rebuildCacheContainerName),
	})
	if err != nil {
		return fmt.Errorf("failed to marshal rebuild-cache trigger entry: %w", err)
	}
	triggers = append(triggers, entry)
	out, err := json.Marshal(triggers)
	if err != nil {
		return fmt.Errorf("failed to marshal %s annotation: %w", imageTriggersAnnotation, err)
	}
	deployment.Annotations[imageTriggersAnnotation] = string(out)
	return nil
}

func getCatalogImagesOverrides(cpContext component.WorkloadContext, capabilityImageStream bool) (map[string]string, error) {
	hcp := cpContext.HCP
	catalogOverrides := map[string]string{
		"redhat-operators":    hcp.Annotations[hyperv1.RedHatOperatorsCatalogImageAnnotation],
		"community-operators": hcp.Annotations[hyperv1.CommunityOperatorsCatalogImageAnnotation],
		"certified-operators": hcp.Annotations[hyperv1.CertifiedOperatorsCatalogImageAnnotation],
	}

	overrideImages, err := checkCatalogImageOverides(catalogOverrides)
	if err != nil {
		return nil, err
	}
	if overrideImages {
		// annotations overrides , return.
		return catalogOverrides, nil
	}

	if capabilityImageStream {
		// imageStream triggers take presedence if they exist.
		return nil, nil
	}

	pullSecret := common.PullSecret(cpContext.HCP.Namespace)
	if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(pullSecret), pullSecret); err != nil {
		return nil, fmt.Errorf("failed to get pull secret: %w", err)
	}

	catalogImages, err := getCatalogImages(cpContext, pullSecret.Data[corev1.DockerConfigJsonKey])
	if err != nil {
		return nil, fmt.Errorf("failed to get catalog images: %w", err)
	}

	for name, catalog := range catalogImages {
		imageRef, err := reference.Parse(catalog)
		if err != nil {
			return nil, fmt.Errorf("failed to parse catalog image %s: %w", catalog, err)
		}

		digest, _, err := cpContext.ImageMetadataProvider.GetDigest(cpContext, imageRef.Exact(), pullSecret.Data[corev1.DockerConfigJsonKey])
		if err != nil {
			return nil, fmt.Errorf("failed to get manifest for image %s: %w", imageRef.Exact(), err)
		}
		imageRef.ID = digest.String()

		catalogOverrides[name] = imageRef.Exact()
	}

	return catalogOverrides, nil
}

func getCatalogImages(cpContext component.WorkloadContext, pullSecret []byte) (map[string]string, error) {
	registryOverrides := imageregistry.ConvertImageRegistryOverrideStringToMap(cpContext.HCP.Annotations[hyperv1.OLMCatalogsISRegistryOverridesAnnotation])
	return catalogs.GetCatalogImages(cpContext, *cpContext.HCP, pullSecret, cpContext.ImageMetadataProvider, registryOverrides)
}

func checkCatalogImageOverides(images map[string]string) (bool, error) {
	override := false
	for _, image := range images {
		if image != "" {
			override = true
			if !strings.Contains(image, "@sha256:") {
				return false, errors.New("images for OLM catalogs should be referenced only by digest")
			}
		}
	}
	if override {
		for _, image := range images {
			if image == "" {
				return false, errors.New("if OLM catalog images are overridden, all the values for the 3 default catalogs should be provided")
			}
		}
	}
	return override, nil
}
