package ignitionpayload

import (
	"context"
	"errors"
	"fmt"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/backwardcompat"
	"github.com/openshift/hypershift/support/globalconfig"
	"github.com/openshift/hypershift/support/manifests"
	supportutil "github.com/openshift/hypershift/support/util"

	configv1 "github.com/openshift/api/config/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// trustBundleKey is the ConfigMap data key holding the additional trust bundle, matching the
// key GetPayload reads and hashes.
const trustBundleKey = "ca-bundle.crt"

// generationInputs is what generatePayload acts on: the two hashes of the CR's inputs and the
// arguments to render the payload from them.
type generationInputs struct {
	identityHash string
	rolloutHash  string
	render       renderInputs
}

// collectGenerationInputs reads the inputs the CR names, validates its config, and computes the
// hashes. A read failure is retried, because the referenced object may not exist yet. An invalid
// config is not retried, because the same input would fail again; the fix triggers its own
// reconcile.
func (r *Reconciler) collectGenerationInputs(ctx context.Context, cr *hyperv1.IgnitionPayload) (generationInputs, *generationError) {
	pullSecret, err := r.readSecretKey(ctx, cr.Namespace, cr.Spec.PullSecret.Name, corev1.DockerConfigJsonKey)
	if err != nil {
		return generationInputs{}, generationFailure(hyperv1.IgnitionPayloadInputsUnavailableReason, err)
	}
	trustBundle, err := readConfigMapKey(ctx, r.Client, cr.Namespace, cr.Spec.AdditionalTrustBundle.Name, trustBundleKey)
	if err != nil {
		return generationInputs{}, generationFailure(hyperv1.IgnitionPayloadInputsUnavailableReason, err)
	}

	resolved, err := resolveAndValidate(ctx, r.APIReader, r.Client, cr)
	if err != nil {
		var ve *validationError
		if errors.As(err, &ve) {
			return generationInputs{}, invalidConfigFailure(err)
		}
		return generationInputs{}, generationFailure(hyperv1.IgnitionPayloadInputsUnavailableReason, err)
	}

	// The hashes key on the release's OCP version, not its pullspec, matching the NodePool
	// ConfigGenerator.Hash.
	releaseImage, err := r.ReleaseProvider.Lookup(ctx, cr.Spec.ReleaseImage, pullSecret)
	if err != nil {
		return generationInputs{}, generationFailure(hyperv1.IgnitionPayloadInputsUnavailableReason, fmt.Errorf("failed to resolve release image %q: %w", cr.Spec.ReleaseImage, err))
	}

	// The cluster-configuration and cloud-config hashes come from the HostedControlPlane in this
	// namespace, exactly what the CPO renders the machine-config-server ConfigMap from, so the
	// render's freshness gate passes.
	hcp, err := r.getHostedControlPlane(ctx)
	if err != nil {
		return generationInputs{}, generationFailure(hyperv1.IgnitionPayloadInputsUnavailableReason, err)
	}
	hcConfigHash, err := backwardcompat.GetBackwardCompatibleConfigHash(hcp.Spec.Configuration)
	if err != nil {
		return generationInputs{}, generationFailure(hyperv1.IgnitionPayloadInputsUnavailableReason, fmt.Errorf("failed to hash hosted cluster configuration: %w", err))
	}
	cloudConfigHash, err := r.cloudConfigHash(ctx, hcp)
	if err != nil {
		return generationInputs{}, generationFailure(hyperv1.IgnitionPayloadInputsUnavailableReason, err)
	}

	hashes := hashInputs{
		resolved:                resolved,
		releaseVersion:          releaseImage.Version(),
		pullSecretName:          cr.Spec.PullSecret.Name,
		pullSecretContent:       pullSecret,
		trustBundleName:         cr.Spec.AdditionalTrustBundle.Name,
		trustBundleContent:      trustBundle,
		osImageStream:           cr.Spec.OSImageStream.Name,
		additionalRolloutInputs: cr.Spec.AdditionalRolloutInputs,
		hcConfigHash:            hcConfigHash,
		cloudConfigHash:         cloudConfigHash,
	}
	return generationInputs{
		identityHash: payloadIdentityHash(hashes),
		rolloutHash:  rolloutHash(hashes),
		render: renderInputs{
			releaseImage:   cr.Spec.ReleaseImage,
			customConfig:   joinManifests(resolved),
			pullSecretHash: supportutil.HashSimple(pullSecret),
			// HashSimple formats with %v, so HashSimple([]byte(nil)) is "[]" while HashSimple("") is "".
			// The MCO provider checks this against HashSimple(string(...)) of the trust bundle it
			// fetches, so hash the string form; the pull secret is []byte on both sides.
			trustBundleHash:     supportutil.HashSimple(string(trustBundle)),
			hcConfigurationHash: hcConfigHash,
			osImageStream:       cr.Spec.OSImageStream.Name,
			cloudConfigHash:     cloudConfigHash,
		},
	}, nil
}

// readSecretKey returns the bytes under key in the named Secret, or nil if name is empty.
func (r *Reconciler) readSecretKey(ctx context.Context, ns, name, key string) ([]byte, error) {
	if name == "" {
		return nil, nil
	}
	s := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, s); err != nil {
		return nil, err
	}
	return s.Data[key], nil
}

// readConfigMapKey returns the bytes under key in the named ConfigMap, or nil if name is empty.
func readConfigMapKey(ctx context.Context, reader client.Reader, ns, name, key string) ([]byte, error) {
	if name == "" {
		return nil, nil
	}
	cm := &corev1.ConfigMap{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, cm); err != nil {
		return nil, err
	}
	return []byte(cm.Data[key]), nil
}

// getHostedControlPlane returns the HostedControlPlane in the controller's namespace, read uncached
// (see "Committed-status reads" in the package doc). Each controller instance serves one HCP
// namespace, so exactly one is expected, and its absence is transient. Reading it from the
// namespace, not through the consumer, keeps the generator consumer-agnostic.
func (r *Reconciler) getHostedControlPlane(ctx context.Context) (*hyperv1.HostedControlPlane, error) {
	list := &hyperv1.HostedControlPlaneList{}
	if err := r.APIReader.List(ctx, list, client.InNamespace(r.Namespace)); err != nil {
		return nil, err
	}
	if len(list.Items) == 0 {
		return nil, fmt.Errorf("no HostedControlPlane found in namespace %q", r.Namespace)
	}
	return &list.Items[0], nil
}

// effectiveProxy returns the cluster-wide proxy settings the authored pointer ignition carries: the
// pointer is a booting node's FIRST fetch, so a node that can only reach the serving endpoint
// through the cluster's proxy fails to boot without them. It mirrors the legacy Token path's
// ignConfig, which renders ReconcileProxyConfigWithStatusFromHostedCluster — the same computation
// over the HostedControlPlane, whose configuration the HyperShift Operator mirrors from the
// HostedCluster, including the platform-defaulted noProxy (defaultProxyStatus). A cluster without
// proxy settings yields empty settings and ignition fetches directly, as it did before.
func (r *Reconciler) effectiveProxy(ctx context.Context) (*configv1.Proxy, error) {
	hcp, err := r.getHostedControlPlane(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to read the HostedControlPlane for the effective proxy: %w", err)
	}
	proxy := globalconfig.ProxyConfig()
	globalconfig.ReconcileProxyConfigWithStatus(proxy, hcp)
	return proxy, nil
}

// cloudConfigHash returns the hash of the platform cloud-provider config ConfigMap, mirroring
// ConfigGenerator.GetCloudConfigHash: a value for Azure/OpenStack, "" for platforms without one
// (e.g. AWS/None) or when the ConfigMap is not yet present.
func (r *Reconciler) cloudConfigHash(ctx context.Context, hcp *hyperv1.HostedControlPlane) (string, error) {
	var cm *corev1.ConfigMap
	switch hcp.Spec.Platform.Type {
	case hyperv1.AzurePlatform:
		cm = manifests.AzureProviderConfig(r.Namespace)
	case hyperv1.OpenStackPlatform:
		cm = manifests.OpenStackProviderConfig(r.Namespace)
	default:
		return "", nil
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(cm), cm); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("failed to get cloud config ConfigMap %s/%s: %w", cm.Namespace, cm.Name, err)
	}
	return supportutil.HashConfigMapData(cm.Data), nil
}
