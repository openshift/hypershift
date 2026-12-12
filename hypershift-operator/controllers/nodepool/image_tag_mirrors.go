package nodepool

import (
	"bytes"
	"context"
	"fmt"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/pkg/manifests"
	"github.com/openshift/hypershift/support/globalconfig"
	"github.com/openshift/hypershift/support/imageregistry"
	"github.com/openshift/hypershift/support/pullsecret"
	"github.com/openshift/hypershift/support/releaseinfo"

	corev1 "k8s.io/api/core/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ControlPlaneOperatorSupportsImageTagMirrors reports whether the control plane operator of
// hostedCluster writes the core ignition config that carries spec.imageTagMirrors. The
// ConfigGenerator waits for that config only when this is true: a control plane operator that
// predates image tag mirrors never writes it.
//
// It returns false without looking anything up when the HostedCluster sets no imageTagMirrors,
// so a HostedCluster that does not use the field costs no image metadata lookup.
//
// controlPlaneNamespace is passed in rather than derived from hostedCluster because AutoNode
// hands in a synthetic HostedCluster whose namespace already is the control plane namespace.
func ControlPlaneOperatorSupportsImageTagMirrors(ctx context.Context, c client.Client, hostedCluster *hyperv1.HostedCluster, controlPlaneNamespace string, releaseProvider releaseinfo.Provider, imageMetadataProvider imageregistry.ImageMetadataProvider, hypershiftOperatorImage string) (bool, error) {
	if len(hostedCluster.Spec.ImageTagMirrors) == 0 {
		return false, nil
	}

	pullSecretBytes, cpPullSecretBytes, err := controlPlaneOperatorImagePullSecrets(ctx, c, hostedCluster, controlPlaneNamespace)
	if err != nil {
		return false, err
	}

	controlPlaneOperatorImage, cpoImagePullSecret, err := imageregistry.ResolveControlPlaneOperatorImage(ctx, hostedCluster, releaseProvider, hypershiftOperatorImage, pullSecretBytes, cpPullSecretBytes)
	if err != nil {
		return false, fmt.Errorf("failed to get controlPlaneOperatorImage: %w", err)
	}

	return imageSupportsImageTagMirrors(ctx, hostedCluster, controlPlaneOperatorImage, cpoImagePullSecret, imageMetadataProvider)
}

// ControlPlaneOperatorImageSupportsImageTagMirrors is ControlPlaneOperatorSupportsImageTagMirrors
// for a caller that is told which control plane operator image the HostedCluster runs, instead
// of resolving it.
//
// AutoNode needs this. It works on a HostedCluster rebuilt from the HostedControlPlane, which
// has neither the control plane operator image annotation nor the hypershift-operator's image
// overrides, so resolving the image there can name a different image than the one that runs
// and writes the core ignition configs.
func ControlPlaneOperatorImageSupportsImageTagMirrors(ctx context.Context, c client.Client, hostedCluster *hyperv1.HostedCluster, controlPlaneNamespace, controlPlaneOperatorImage string, imageMetadataProvider imageregistry.ImageMetadataProvider) (bool, error) {
	if len(hostedCluster.Spec.ImageTagMirrors) == 0 {
		return false, nil
	}
	if controlPlaneOperatorImage == "" {
		return false, fmt.Errorf("the control plane operator image is not known")
	}

	pullSecretBytes, cpPullSecretBytes, err := controlPlaneOperatorImagePullSecrets(ctx, c, hostedCluster, controlPlaneNamespace)
	if err != nil {
		return false, err
	}

	// Nothing here says whether the image came out of the control plane release payload, and
	// only then is the control plane release pull secret the right one: its credential replaces
	// the cluster's entry for the same registry host. So try it first and fall back to the
	// cluster pull secret.
	supported, err := imageSupportsImageTagMirrors(ctx, hostedCluster, controlPlaneOperatorImage, cpPullSecretBytes, imageMetadataProvider)
	if err != nil && !bytes.Equal(cpPullSecretBytes, pullSecretBytes) {
		return imageSupportsImageTagMirrors(ctx, hostedCluster, controlPlaneOperatorImage, pullSecretBytes, imageMetadataProvider)
	}
	return supported, err
}

// controlPlaneOperatorImagePullSecrets returns the pull secret of hostedCluster, and that pull
// secret with the credential of a privately hosted control plane release merged in.
func controlPlaneOperatorImagePullSecrets(ctx context.Context, c client.Client, hostedCluster *hyperv1.HostedCluster, controlPlaneNamespace string) (pullSecretBytes, controlPlaneReleasePullSecretBytes []byte, err error) {
	pullSecret := &corev1.Secret{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: hostedCluster.Namespace, Name: hostedCluster.Spec.PullSecret.Name}, pullSecret); err != nil {
		return nil, nil, fmt.Errorf("failed to get pull secret: %w", err)
	}
	pullSecretBytes, ok := pullSecret.Data[corev1.DockerConfigJsonKey]
	if !ok {
		return nil, nil, fmt.Errorf("expected %s key in pull secret", corev1.DockerConfigJsonKey)
	}
	// The CPO image is usually resolved out of the control plane release payload,
	// which may live in a private registry the cluster pull secret does not cover.
	controlPlaneReleasePullSecretBytes, err = pullsecret.ForHostedClusterInNamespace(ctx, c, hostedCluster, controlPlaneNamespace, pullSecretBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to resolve control plane release pull secret: %w", err)
	}
	return pullSecretBytes, controlPlaneReleasePullSecretBytes, nil
}

// imageSupportsImageTagMirrors reports whether controlPlaneOperatorImage carries the label that
// says its control plane operator writes the image tag mirrors core ignition config.
func imageSupportsImageTagMirrors(ctx context.Context, hostedCluster *hyperv1.HostedCluster, controlPlaneOperatorImage string, pullSecret []byte, imageMetadataProvider imageregistry.ImageMetadataProvider) (bool, error) {
	// Use the same label source as the HostedCluster controller, which honors the labels
	// annotation, so that this agrees with the ImageTagMirrorsSupported condition.
	labels, err := imageregistry.GetControlPlaneOperatorImageLabels(ctx, hostedCluster, controlPlaneOperatorImage, pullSecret, imageMetadataProvider)
	if err != nil {
		return false, fmt.Errorf("failed to look up image labels for %s: %w", controlPlaneOperatorImage, err)
	}

	_, supported := labels[globalconfig.ControlPlaneOperatorSupportsImageTagMirrorsLabel]
	return supported, nil
}

// imageTagMirrorsSupported is ControlPlaneOperatorSupportsImageTagMirrors for a HostedCluster
// read from the management cluster.
func (r *NodePoolReconciler) imageTagMirrorsSupported(ctx context.Context, hcluster *hyperv1.HostedCluster) (bool, error) {
	controlPlaneNamespace := manifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name)
	supported, err := ControlPlaneOperatorSupportsImageTagMirrors(ctx, r.Client, hcluster, controlPlaneNamespace, r.ReleaseProvider, r.ImageMetadataProvider, r.HypershiftOperatorImage)
	if err != nil {
		return false, fmt.Errorf("failed to resolve whether the control plane operator supports image tag mirrors: %w", err)
	}
	return supported, nil
}
