package backwardcompat

import (
	"bytes"
	"context"
	"fmt"

	"github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/imageregistry"
	"github.com/openshift/hypershift/support/releaseinfo"
	supportutil "github.com/openshift/hypershift/support/util"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	sigyaml "sigs.k8s.io/yaml"

	"github.com/blang/semver"
)

const ImageStreamImportModeField = "imageStreamImportMode"

// GetBackwardCompatibleConfigString returns a ClusterConfiguration which is backward-compatible with older CPO versions
func GetBackwardCompatibleConfigString(stringData string) string {
	// This PR https://github.com/openshift/api/pull/1928 introduced a string field which has no omitempty tag.
	// This results in our mashaling transparently changing. This produces a different configuration Hash.
	// This drops the field when it shows up as empty in the mashaled string to keep backward compatibility.
	// Implementing this at the marshal operation level might result in undesired impact as we might potentially modify other fields and ordering is not deterministic
	return supportutil.RemoveEmptyJSONField(stringData, ImageStreamImportModeField)
}

// GetBackwardCompatibleConfigHash returns a hash of ClusterConfiguration which is backward-compatible with CPO versions that doesn't
// hash the ImageSpec.
func GetBackwardCompatibleConfigHash(config *v1beta1.ClusterConfiguration) (string, error) {
	// Strip pki unconditionally — it is not part of the ignition payload identity
	// and must not cause hash skew between new HO and older CPO. Do it on the
	// struct (preserving field order) instead of via a JSON map which sorts keys.
	if config != nil {
		config = config.DeepCopy()
		config.PKI = nil
	}

	// This PR https://github.com/openshift/api/pull/1928 introduced a string field which has no omitempty tag.
	// This results in our mashaling transparently changing. This produces a different configuration Hash.
	// We need to drop the field when it shows up as empty in the marshaled string to keep backward compatibility.
	// Implementing this at the marshal operation level might result in undesired impact as we might potentially modify other fields and ordering is not deterministic
	return supportutil.HashStructWithJSONMapper(config, supportutil.NewOmitFieldIfEmptyJSONMapper(ImageStreamImportModeField))
}

// GetBackwardCompatibleCAPIImage returns a CAPI image pinned to a version that
// writes status through the v1beta2 API. Payloads at 4.20 or below ship a CAPI
// controller that writes via v1beta1; the v1beta1→v1beta2 conversion
// causes high congestion on big envs and drops the phase field, leaving it permanently empty.
// The pinned image is the given component from the pinned OCP 4.22 release payload,
// which includes CAPI 1.13. The image is resolved through the release provider
// so registry overrides (ICSP/IDMS) are respected.
func GetBackwardCompatibleCAPIImage(ctx context.Context, pullSecret []byte, releaseProvider releaseinfo.Provider, releaseVersion semver.Version, component string) (string, error) {
	const (
		pinnedRelease        = "quay.io/openshift-release-dev/ocp-release@sha256:1dbbdfdde4bb3f3ed4bca965e810a2990a3913990fb4a57072764b771f604554"
		minUnaffectedVersion = "4.21.0-0" // 4.20 was the last version to use CAPI v1beta1.
	)

	releaseVersion.Pre = nil
	if releaseVersion.LT(semver.MustParse(minUnaffectedVersion)) {
		imageOverride, err := imageregistry.GetPayloadImageFromRelease(ctx, releaseProvider, pinnedRelease, component, pullSecret)
		if err != nil {
			return "", fmt.Errorf("error getting backwards compatible image for %s:%s: %w", component, pinnedRelease, err)
		}

		return imageOverride, nil
	}

	return "", nil
}

// NormalizeV1Alpha1ClusterImagePolicy rewrites the apiVersion of ClusterImagePolicy
// manifests from config.openshift.io/v1alpha1 to config.openshift.io/v1.
//
// The ClusterImagePolicy type was promoted from v1alpha1 to v1 in openshift/api and the
// Go type no longer exists in the v1alpha1 package. Without this normalization, existing
// NodePools that reference v1alpha1 ClusterImagePolicy configs would fail to decode after
// a HyperShift Operator upgrade, breaking reconciliation for those clusters.
func NormalizeV1Alpha1ClusterImagePolicy(manifest []byte) []byte {
	var meta metav1.TypeMeta
	if err := sigyaml.Unmarshal(manifest, &meta); err != nil {
		return manifest
	}
	if meta.APIVersion == "config.openshift.io/v1alpha1" && meta.Kind == "ClusterImagePolicy" {
		manifest = bytes.Replace(manifest, []byte("config.openshift.io/v1alpha1"), []byte("config.openshift.io/v1"), 1)
	}
	return manifest
}
