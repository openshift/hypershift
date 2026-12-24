package nodepool

import (
	"context"
	"fmt"
	"strings"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/featuregate"
	"github.com/openshift/hypershift/pkg/manifests"
	karpenterutil "github.com/openshift/hypershift/support/karpenter"
	supportutil "github.com/openshift/hypershift/support/util"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/blang/semver"
)

// secretJanitor reconciles secrets and determines which secrets should remain in the cluster and which should be cleaned up.
// Any secret annotated with a nodePool name should only be on the cluster if the nodePool continues to exist
// and if our current calculation for the inputs to the name matches what the secret is named.
type secretJanitor struct {
	*NodePoolReconciler

	now func() time.Time
}

func (r *secretJanitor) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	log := ctrl.LoggerFrom(ctx).WithValues("secret", req.String())

	secret := &corev1.Secret{}
	if err := r.Client.Get(ctx, req.NamespacedName, secret); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("not found", "request", req.String())
			return ctrl.Result{}, nil
		}
		log.Error(err, "error getting secret")
		return ctrl.Result{}, err
	}

	// only handle secrets that are associated with a NodePool
	nodePoolName, annotated := secret.Annotations[nodePoolAnnotation]
	if !annotated {
		return ctrl.Result{}, nil
	}
	log = log.WithValues("nodePool", nodePoolName)

	// only handle secret types that we know about explicitly
	shouldHandle := false
	for _, prefix := range []string{TokenSecretPrefix, UserDataSecrePrefix} {
		if strings.HasPrefix(secret.Name, prefix) {
			shouldHandle = true
			break
		}
	}
	if !shouldHandle {
		return ctrl.Result{}, nil
	}

	nodePool := &hyperv1.NodePool{}
	if err := r.Client.Get(ctx, supportutil.ParseNamespacedName(nodePoolName), nodePool); err != nil && !apierrors.IsNotFound(err) {
		log.Error(err, "error getting nodepool")
		return ctrl.Result{}, err
	} else if apierrors.IsNotFound(err) {
		// this is expected, don't delete the secret.
		labels := secret.GetLabels()
		if labels != nil && labels[karpenterutil.ManagedByKarpenterLabel] == "true" {
			return ctrl.Result{}, nil
		}

		log.Info("removing secret as nodePool is missing")
		return ctrl.Result{}, client.IgnoreNotFound(r.Client.Delete(ctx, secret))

	}

	hcluster, err := GetHostedClusterByName(ctx, r.Client, nodePool.GetNamespace(), nodePool.Spec.ClusterName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("removing secret as hosted cluster is missing")
			return ctrl.Result{}, r.cleanupSecretForDeletion(ctx, secret)
		}
		return ctrl.Result{}, err
	}

	if !hcluster.DeletionTimestamp.IsZero() {
		log.Info("removing secret as hosted cluster is being deleted")
		return ctrl.Result{}, r.cleanupSecretForDeletion(ctx, secret)
	}

	// On the IgnitionPayloadSystem path the consumer (not the legacy Token) owns this NodePool's
	// userdata and InPlace compat Secrets — including the adopted Secret that keeps its legacy
	// user-data-/token- name but is now IgnitionPayload-owned. Their names no longer match the legacy
	// expected set, so the validity check below would wrongly delete the live, CR-owned adopted Secret
	// and strand the pool. Skip it; these Secrets are garbage-collected with the IgnitionPayload CR on
	// NodePool teardown. The orphan-cleanup branches above (missing NodePool / deleting HostedCluster)
	// still run. The CPO-capability gate matches the main reconcile so the janitor's view of the active
	// path agrees with it: the consumer path is only taken when the CPO advertises support for the split
	// ignition system.
	cpoCapabilities, err := r.detectCPOCapabilities(ctx, hcluster)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to detect CPO capabilities: %w", err)
	}
	if ignitionPayloadConsumerEnabled(hcluster, cpoCapabilities.SupportsIgnitionPayloadSystem) {
		log.V(3).Info("Skipping secretJanitor validity check on the IgnitionPayload path")
		return ctrl.Result{}, nil
	}

	shouldKeepOldUserData, err := r.shouldKeepOldUserData(ctx, hcluster)
	if err != nil {
		return ctrl.Result{}, err
	}
	if shouldKeepOldUserData {
		log.V(3).Info("Skipping secretJanitor reconciliation and keeping old user data secret")
		return ctrl.Result{}, nil
	}

	releaseImage, err := r.getReleaseImage(ctx, hcluster, nodePool.Status.Version, nodePool.Spec.Release.Image)
	if err != nil {
		return ctrl.Result{}, err
	}
	sharedIngressEndpoint, err := r.sharedIngressWorkerAPIEndpoint(ctx, hcluster)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to resolve shared ingress worker API endpoint: %w", err)
	}
	haproxyRawConfig, err := r.generateHAProxyRawConfig(ctx, nodePool, hcluster, releaseImage, sharedIngressEndpoint)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to generate HAProxy raw config: %w", err)
	}

	controlPlaneNamespace := manifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name)
	osStreamsEnabled := featuregate.Gate().Enabled(featuregate.OSStreams)
	resolvedRHELStream, err := GetRHELStreamForBootImage(ctx, r.Client, nodePool, releaseImage, osStreamsEnabled)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to resolve RHEL stream for boot image: %w", err)
	}
	configGenerator, err := NewConfigGenerator(ctx, r.Client, hcluster, nodePool, releaseImage, haproxyRawConfig, controlPlaneNamespace, sharedIngressEndpoint, resolvedRHELStream)
	if err != nil {
		return ctrl.Result{}, err
	}
	token, err := NewToken(ctx, configGenerator, cpoCapabilities)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to create token: %w", err)
	}

	valid, cleanup, names, err := r.checkSecretValidity(ctx, secret, token, nodePool, controlPlaneNamespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	if valid {
		return ctrl.Result{}, nil
	}

	log.WithValues("options", names, "valid", valid).Info("removing secret as it does not match the expected set of names")
	return ctrl.Result{}, cleanup(ctx, r.Client, secret)
}

type secretCleanupFunc func(context.Context, client.Client, *corev1.Secret) error

func (r *secretJanitor) checkSecretValidity(ctx context.Context, secret *corev1.Secret, token *Token, nodePool *hyperv1.NodePool, controlPlaneNamespace string) (bool, secretCleanupFunc, []string, error) {
	synchronousCleanup := secretCleanupFunc(func(ctx context.Context, c client.Client, secret *corev1.Secret) error {
		if err := c.Delete(ctx, secret); err != nil {
			return err
		}
		ctrl.LoggerFrom(ctx).Info("Deleted secret", "secret", client.ObjectKeyFromObject(secret).String())
		return nil
	})
	type nodePoolSecret struct {
		expectedName   string
		matchingPrefix string
		cleanup        secretCleanupFunc
	}

	options := []nodePoolSecret{
		{
			expectedName:   token.TokenSecret().GetName(),
			matchingPrefix: TokenSecretPrefix,
			cleanup: func(ctx context.Context, c client.Client, secret *corev1.Secret) error {
				return setExpirationTimestampOnToken(ctx, c, secret, r.now)
			},
		},
		{
			expectedName:   token.UserDataSecret().GetName(),
			matchingPrefix: UserDataSecrePrefix,
			cleanup:        synchronousCleanup,
		},
	}

	completedHash := nodePool.Annotations[nodePoolAnnotationCurrentConfigVersion]
	if completedHash != "" && completedHash != token.Hash() {
		completedTokenSecret, completedUserDataSecret := token.secretsForHash(completedHash)
		options = append(options,
			nodePoolSecret{
				expectedName:   completedTokenSecret.GetName(),
				matchingPrefix: TokenSecretPrefix,
				cleanup: func(ctx context.Context, c client.Client, secret *corev1.Secret) error {
					return setExpirationTimestampOnToken(ctx, c, secret, r.now)
				},
			},
			nodePoolSecret{
				expectedName:   completedUserDataSecret.GetName(),
				matchingPrefix: UserDataSecrePrefix,
				cleanup:        synchronousCleanup,
			},
		)
	}

	activeBootstrapHash, err := r.activeBootstrapHashFromWorkload(ctx, nodePool, controlPlaneNamespace)
	if err != nil {
		return false, nil, nil, err
	}
	if activeBootstrapHash != "" && activeBootstrapHash != token.Hash() && activeBootstrapHash != completedHash {
		activeTokenSecret, activeUserDataSecret := token.secretsForHash(activeBootstrapHash)
		options = append(options,
			nodePoolSecret{
				expectedName:   activeTokenSecret.GetName(),
				matchingPrefix: TokenSecretPrefix,
				cleanup: func(ctx context.Context, c client.Client, secret *corev1.Secret) error {
					return setExpirationTimestampOnToken(ctx, c, secret, r.now)
				},
			},
			nodePoolSecret{
				expectedName:   activeUserDataSecret.GetName(),
				matchingPrefix: UserDataSecrePrefix,
				cleanup:        synchronousCleanup,
			},
		)
	}

	valid := false
	cleanup := synchronousCleanup
	var names []string
	for _, option := range options {
		names = append(names, option.expectedName)
		if secret.Name == option.expectedName {
			valid = true
		}
		if strings.HasPrefix(secret.Name, option.matchingPrefix) {
			cleanup = option.cleanup
		}
	}

	return valid, cleanup, names, nil
}

// shouldKeepOldUserData determines if the old user data should be kept.
// KubeVirt: the Secret is shared by all VMs in the NodePool generation and must
// survive until the rollout completes and all old VMs are gone. This is an
// architectural requirement, not a temporary workaround.
// AWS: deletion fails on CAPA < v2.2.0 (OCP < 4.16) because of
// https://github.com/kubernetes-sigs/cluster-api-provider-aws/pull/3805.
// TODO (Alberto): remove the AWS guard when OCP < 4.16 support is dropped.
func (r *NodePoolReconciler) shouldKeepOldUserData(ctx context.Context, hc *hyperv1.HostedCluster) (bool, error) {
	switch hc.Spec.Platform.Type {
	case hyperv1.KubevirtPlatform:
		return true, nil
	case hyperv1.AWSPlatform:
		return r.shouldKeepOldUserDataAWS(ctx, hc)
	default:
		return false, nil
	}
}

// shouldKeepOldUserDataAWS checks whether the AWS hosted cluster version is old
// enough to require preserving the previous userdata Secret during rollout.
func (r *NodePoolReconciler) shouldKeepOldUserDataAWS(ctx context.Context, hc *hyperv1.HostedCluster) (bool, error) {
	// If there's a current version in status, be conservative and assume that one is the one running CAPA.
	releaseImage := hc.Spec.Release.Image
	if hc.Status.Version != nil {
		if len(hc.Status.Version.History) > 0 {
			releaseImage = hc.Status.Version.History[0].Image
		}
	}

	pullSecretBytes, err := r.getPullSecretBytes(ctx, hc)
	if err != nil {
		return true, fmt.Errorf("failed to get pull secret bytes: %w", err)
	}

	releaseInfo, err := r.ReleaseProvider.Lookup(ctx, releaseImage, pullSecretBytes)
	if err != nil {
		return true, fmt.Errorf("failed to lookup release image: %w", err)
	}
	hostedClusterVersion, err := semver.Parse(releaseInfo.Version())
	if err != nil {
		return true, err
	}

	if hostedClusterVersion.LT(semver.MustParse("4.16.0")) {
		return true, nil
	}

	return false, nil
}

// activeBootstrapHashFromWorkload extracts the hash from the active CAPI workload's bootstrap
// secret reference, returning an empty string if the workload does not exist or has no reference.
func (r *secretJanitor) activeBootstrapHashFromWorkload(ctx context.Context, nodePool *hyperv1.NodePool, controlPlaneNamespace string) (string, error) {
	switch nodePool.Spec.Management.UpgradeType {
	case hyperv1.UpgradeTypeReplace:
		md := &capiv1.MachineDeployment{}
		md.Name = nodePool.GetName()
		md.Namespace = controlPlaneNamespace
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(md), md); err != nil {
			if apierrors.IsNotFound(err) {
				return "", nil
			}
			return "", fmt.Errorf("failed to get MachineDeployment for active bootstrap hash: %w", err)
		}
		if md.Spec.Template.Spec.Bootstrap.DataSecretName != nil {
			return extractHashFromSecretName(*md.Spec.Template.Spec.Bootstrap.DataSecretName), nil
		}
	case hyperv1.UpgradeTypeInPlace:
		ms := &capiv1.MachineSet{}
		ms.Name = nodePool.GetName()
		ms.Namespace = controlPlaneNamespace
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(ms), ms); err != nil {
			if apierrors.IsNotFound(err) {
				return "", nil
			}
			return "", fmt.Errorf("failed to get MachineSet for active bootstrap hash: %w", err)
		}
		if ms.Spec.Template.Spec.Bootstrap.DataSecretName != nil {
			return extractHashFromSecretName(*ms.Spec.Template.Spec.Bootstrap.DataSecretName), nil
		}
	}
	return "", nil
}

// cleanupSecretForDeletion handles secret cleanup when the HostedCluster is missing or being deleted.
// Token secrets get an expiration annotation; userdata secrets get deleted directly.
func (r *secretJanitor) cleanupSecretForDeletion(ctx context.Context, secret *corev1.Secret) error {
	if strings.HasPrefix(secret.Name, TokenSecretPrefix) {
		return client.IgnoreNotFound(setExpirationTimestampOnToken(ctx, r.Client, secret, r.now))
	}
	return client.IgnoreNotFound(r.Client.Delete(ctx, secret))
}
