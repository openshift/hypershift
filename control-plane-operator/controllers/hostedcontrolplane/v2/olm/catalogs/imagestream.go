package catalogs

import (
	"fmt"
	"maps"
	"slices"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/common"
	component "github.com/openshift/hypershift/support/controlplane-component"

	imagev1 "github.com/openshift/api/image/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// catalogsImageStreamName is the name of the ImageStream defined by the redhat-operators-catalog
	// imagestream.yaml asset.
	catalogsImageStreamName = "catalogs"

	// catalogImageStreamTagHistoryLimit bounds each status.tags[].items list of the catalogs ImageStream.
	// Scheduled imports prepend an entry every time a catalog image changes, and nothing on this path
	// removes old entries (a cluster image pruner may, if one is enabled), so the history can otherwise
	// grow without bound. The catalog deployments' image triggers resolve only entry 0, the current
	// image, and a catalog image change is imported as a new entry 0. Older entries stay resolvable by
	// digest only while they remain in the history, so a few are kept for pods of previous ReplicaSets
	// during rollouts.
	catalogImageStreamTagHistoryLimit = 5
)

func (c *catalogOptions) imageStreamPredicate(cpContext component.WorkloadContext) bool {
	if !c.capabilityImageStream || cpContext.HCP.Annotations[hyperv1.RedHatOperatorsCatalogImageAnnotation] != "" {
		return false
	}
	return true
}

func adaptImageStream(cpContext component.WorkloadContext, imageStream *imagev1.ImageStream) error {
	if imageStream.Spec.Tags == nil {
		imageStream.Spec.Tags = []imagev1.TagReference{}
	}

	pullSecret := common.PullSecret(cpContext.HCP.Namespace)
	if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(pullSecret), pullSecret); err != nil {
		return fmt.Errorf("failed to get pull secret: %w", err)
	}

	catalogImages, err := getCatalogImages(cpContext, pullSecret.Data[corev1.DockerConfigJsonKey])
	if err != nil {
		return fmt.Errorf("failed to get catalog images: %w", err)
	}

	// iterate over the sorted keys of catalogImages to ensure a consistent order in the ImageStream.
	for _, name := range slices.Sorted(maps.Keys(catalogImages)) {
		image := catalogImages[name]
		imageStream.Spec.Tags = append(imageStream.Spec.Tags, imagev1.TagReference{
			Name: name,
			From: &corev1.ObjectReference{
				Kind: "DockerImage",
				Name: image,
			},
			ReferencePolicy: imagev1.TagReferencePolicy{
				Type: imagev1.LocalTagReferencePolicy,
			},
			ImportPolicy: imagev1.TagImportPolicy{
				Scheduled:  true,
				ImportMode: imagev1.ImportModePreserveOriginal,
			},
		})
	}

	return nil
}

// reconcileImageStreamTagHistory bounds the tag history of the catalogs ImageStream. It does nothing
// unless both the catalog component and its ImageStream manifest are enabled, the ImageStream exists
// and is not being deleted, and at least one tag exceeds catalogImageStreamTagHistoryLimit.
//
// Only the status subresource is written, with a strategic merge patch that carries the read
// resourceVersion as a precondition: a concurrent change to the ImageStream, such as a new import,
// makes the patch fail with a conflict instead of being overwritten, and the conflict is returned so
// that the next reconcile retries from fresh state. Status tags merge by tag name, so besides the
// resourceVersion and the tag order the patch sends only the items list of each truncated tag; other
// tags and every tag's conditions are left to the server. The kept entries of a truncated tag are
// sent as decoded by this client, so any TagEvent field unknown to the vendored API would be dropped
// from those entries.
func (c *catalogOptions) reconcileImageStreamTagHistory(cpContext component.ControlPlaneContext) error {
	// Mirror the framework, which evaluates predicates with the WorkloadContext derived from the
	// ControlPlaneContext and bypasses the component predicate, but not manifest predicates, when
	// SkipPredicate is set.
	workloadContext := component.WorkloadContext{
		Context:                   cpContext.Context,
		Client:                    cpContext.Client,
		HCP:                       cpContext.HCP,
		ReleaseImageProvider:      cpContext.ReleaseImageProvider,
		UserReleaseImageProvider:  cpContext.UserReleaseImageProvider,
		ImageMetadataProvider:     cpContext.ImageMetadataProvider,
		InfraStatus:               cpContext.InfraStatus,
		SetDefaultSecurityContext: cpContext.SetDefaultSecurityContext,
		DefaultSecurityContextUID: cpContext.DefaultSecurityContextUID,
		EnableCIDebugOutput:       cpContext.EnableCIDebugOutput,
		MetricsSet:                cpContext.MetricsSet,
		EnableGMPMonitoring:       cpContext.EnableGMPMonitoring,
		SkipCertificateSigning:    cpContext.SkipCertificateSigning,
	}
	if !cpContext.SkipPredicate {
		enabled, err := catalogsPredicate(workloadContext)
		if err != nil {
			return err
		}
		if !enabled {
			return nil
		}
	}
	if !c.imageStreamPredicate(workloadContext) {
		return nil
	}

	imageStream := &imagev1.ImageStream{}
	key := client.ObjectKey{Namespace: cpContext.HCP.Namespace, Name: catalogsImageStreamName}
	if err := cpContext.Client.Get(cpContext, key, imageStream); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get %s ImageStream: %w", catalogsImageStreamName, err)
	}
	if !imageStream.DeletionTimestamp.IsZero() {
		return nil
	}

	original := imageStream.DeepCopy()
	truncatedTags := boundImageStreamTagHistory(imageStream)
	if len(truncatedTags) == 0 {
		return nil
	}
	if err := cpContext.Client.Status().Patch(cpContext, imageStream, client.StrategicMergeFrom(original, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("failed to bound %s ImageStream tag history: %w", catalogsImageStreamName, err)
	}
	ctrl.LoggerFrom(cpContext).Info("Bounded ImageStream tag history", "imageStream", key.String(), "tags", truncatedTags, "limit", catalogImageStreamTagHistoryLimit)
	return nil
}

// boundImageStreamTagHistory truncates every status tag history longer than
// catalogImageStreamTagHistoryLimit to its newest entries and returns the names of the truncated
// tags. Histories are ordered newest first, so the current image (items[0]) and the order of the
// kept entries are preserved; tags, their conditions and all other fields are left untouched.
func boundImageStreamTagHistory(imageStream *imagev1.ImageStream) []string {
	var truncatedTags []string
	for i := range imageStream.Status.Tags {
		if items := imageStream.Status.Tags[i].Items; len(items) > catalogImageStreamTagHistoryLimit {
			imageStream.Status.Tags[i].Items = slices.Clone(items[:catalogImageStreamTagHistoryLimit])
			truncatedTags = append(truncatedTags, imageStream.Status.Tags[i].Tag)
		}
	}
	return truncatedTags
}
