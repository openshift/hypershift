package nodepool

import (
	"context"
	"fmt"
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/controllers/nodepool/ignitionconsumer"
	"github.com/openshift/hypershift/hypershift-operator/featuregate"
	"github.com/openshift/hypershift/support/capabilities"
	payloadstore "github.com/openshift/hypershift/support/ignitionpayload"
	"github.com/openshift/hypershift/support/releaseinfo"
	supportutil "github.com/openshift/hypershift/support/util"

	corev1 "k8s.io/api/core/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ignitionPayloadConsumerEnabled reports whether this NodePool takes the re-architected ignition path:
// the IgnitionPayloadSystem management feature gate is on (the HO deploys the split ignition
// components), the HostedCluster's CPO advertises support for it (it stands its own ignition
// components down), and the operator has not disabled ignition on the HostedCluster. When false, the
// legacy Token/CAPI path runs unchanged.
func ignitionPayloadConsumerEnabled(hcluster *hyperv1.HostedCluster, cpoSupportsIgnitionPayloadSystem bool) bool {
	if !featuregate.Gate().Enabled(featuregate.IgnitionPayloadSystem) {
		return false
	}
	// The HostedCluster annotation is the HyperShift Operator's latched take-over decision, set once
	// it observed the CPO's report. The take-over is one-way — a CPO that supports the split system
	// always supports it, its feature gate being fixed per image — so the CPO's report is never
	// consulted again: deleting it cannot flip a cluster back onto the legacy system, which nothing
	// supports once the components are taken over.
	_, latched := hcluster.Annotations[hyperv1.IgnitionPayloadSystemActiveAnnotation]
	if !latched {
		return false
	}
	// Without the CPO capability, the consumer must stay on the legacy path, or it would point
	// NodePools at a generator that never publishes their userData.
	if !cpoSupportsIgnitionPayloadSystem {
		return false
	}
	_, disabled := hcluster.Annotations[hyperv1.DisableIgnitionServerAnnotation]
	return !disabled
}

// ignitionConsumerOwnsConfig reports whether the re-architected ignition path owns this HostedCluster's
// node configuration: the management feature gate is on, the HyperShift Operator has latched the
// one-way take-over on the HostedCluster, and the operator has not disabled ignition. It is the
// client-free subset of ignitionPayloadConsumerEnabled, used where the CPO capability has already
// been folded into the latch: the latch is only ever set after the capability was confirmed, and a
// CPO that supports the split system always supports it. The disable-annotation check mirrors the
// full predicate: with ignition disabled the pool takes the legacy Token path, which renders from
// the core ConfigMaps the CPO no longer creates — skipping the check would silently drop the
// MissingCoreConfigError that keeps a disabled pool loudly blocked instead of misrendered.
func ignitionConsumerOwnsConfig(hcluster *hyperv1.HostedCluster) bool {
	if !featuregate.Gate().Enabled(featuregate.IgnitionPayloadSystem) {
		return false
	}
	_, latched := hcluster.Annotations[hyperv1.IgnitionPayloadSystemActiveAnnotation]
	if !latched {
		return false
	}
	_, disabled := hcluster.Annotations[hyperv1.DisableIgnitionServerAnnotation]
	return !disabled
}

// reconcileIgnitionPayloadConsumerForNodePool is the gate-ON live wiring: it gathers the resolved
// consumer inputs, drives ignitionconsumer.Reconcile (CR authoring + projection + no-roll adoption),
// and hands the resulting userdata decisions to CAPI (which bypasses the legacy hash-driven
// re-point while the consumer is active). It leaves token.Reconcile uncalled — the generator, not
// the Token, owns userdata on this path.
func (r *NodePoolReconciler) reconcileIgnitionPayloadConsumerForNodePool(ctx context.Context, capi *CAPI,
	nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster, configGenerator *ConfigGenerator,
	releaseImage *releaseinfo.ReleaseImage, osStream, haproxyRaw, controlPlaneNamespace string,
	sharedIngressEndpoint hyperv1.APIEndpoint) error {
	capi.ignitionPayloadConsumerActive = true

	existing, err := capi.currentUserDataSecretName(ctx)
	if err != nil {
		return fmt.Errorf("failed to read current userdata Secret name: %w", err)
	}
	// A pool whose workload already carries a bootstrap reference can keep managing machines while
	// the payload for a new spec is pending (see the CAPI reconciliation gate below); only a pool
	// with no workload at all must wait for its first publish.
	capi.hasExistingWorkload = existing != ""
	existingInPlaceConfigVersion, err := capi.currentInPlaceConfigVersion(ctx)
	if err != nil {
		return fmt.Errorf("failed to read the current InPlace config version: %w", err)
	}
	existingWorkloadVersion, err := capi.currentWorkloadVersion(ctx)
	if err != nil {
		return fmt.Errorf("failed to read the workload's current version: %w", err)
	}

	userConfigs, err := configGenerator.getUserConfigs(ctx)
	if err != nil {
		return fmt.Errorf("failed to get user configs: %w", err)
	}
	platformConfigs, err := configGenerator.getPlatformConfigs()
	if err != nil {
		return fmt.Errorf("failed to get platform configs: %w", err)
	}
	sshKey, err := r.sshAuthorizedKey(ctx, hcluster)
	if err != nil {
		return fmt.Errorf("failed to read the hosted cluster's SSH key: %w", err)
	}
	var ntoConfigs []corev1.ConfigMap
	if capabilities.IsNodeTuningCapabilityEnabled(hcluster.Spec.Capabilities) {
		ntoConfigs, err = getNTOGeneratedConfig(ctx, configGenerator)
		if err != nil {
			return fmt.Errorf("failed to get NTO configs: %w", err)
		}
	}
	tuningHash, err := r.tuningInputHash(ctx, nodePool)
	if err != nil {
		return fmt.Errorf("failed to compute the tuning input hash: %w", err)
	}
	additionalRolloutInputs, err := endpointConfigString(ctx, r.Client, hcluster, sharedIngressEndpoint)
	if err != nil {
		return fmt.Errorf("failed to compute endpoint rollout input: %w", err)
	}

	in := ignitionconsumer.Inputs{
		ReleaseVersion:               releaseImage.Version(),
		OSStream:                     osStream,
		AdditionalRolloutInputs:      additionalRolloutInputs,
		UserConfigs:                  userConfigs,
		PlatformConfigs:              platformConfigs,
		SSHKey:                       sshKey,
		NTOConfigs:                   ntoConfigs,
		TuningInputHash:              tuningHash,
		HAProxyRaw:                   haproxyRaw,
		MachineSetName:               nodePool.GetName(),
		ExistingUserDataSecretName:   existing,
		ExistingInPlaceConfigVersion: existingInPlaceConfigVersion,
		ExistingWorkloadVersion:      existingWorkloadVersion,
	}

	store := payloadstore.NewSecretBackedStoreForClient(r.Client, controlPlaneNamespace)
	decision, err := ignitionconsumer.Reconcile(ctx, r.Client, store, nodePool, hcluster, in)
	if err != nil {
		return err
	}

	capi.userDataSecretNameOverride = decision.UserDataSecretName
	capi.inPlaceConfigVersionOverride = decision.InPlaceConfigVersion

	// On the first adoption — and on every retry of it — recreate not-yet-joined Machines that
	// baked in stale userdata before the content was refreshed in place. The cutoff is recorded
	// when the sweep is first requested and stays stable across retries, so Machines created after
	// the refresh are never candidates; only a successful pass clears the pending marker, so a
	// failure above persists it and the next decision retries the sweep with the same cutoff.
	if decision.SweepInFlight {
		if err := capi.sweepInFlightMachines(ctx, r.apiReader, decision.SweepCutoff); err != nil {
			return fmt.Errorf("failed to sweep in-flight Machines during adoption: %w", err)
		}
		ignitionconsumer.ClearPendingSweep(nodePool)
	}
	// A publish can land between the reached-ignition condition's CR read earlier in this reconcile
	// and the adoption decision above, and the decision advances the deployed-generation baseline to
	// the published generation — so the condition's preserve rule would keep a True proven for the
	// previous generation through the whole rollout (gen == baseline never resets it). Re-derive the
	// condition from the CR now that the baseline reflects the rollout: the freshly published
	// generation has not been fetched yet, so this records the reset the preserve rule would skip.
	// Replace rollouts only: an InPlace rollout's nodes never re-fetch the endpoint, so their
	// condition must keep a previously proven True (see reachedIgnitionEndpointCondition).
	if decision.RolledOut {
		SetStatusCondition(&nodePool.Status.Conditions, *r.ignitionPayloadReachedCondition(ctx, nodePool, hcluster))
	}
	return nil
}

// sshAuthorizedKey returns the HostedCluster's authorized SSH key, or "" when it has none. The
// consumer embeds it in the core worker MachineConfigs it renders itself.
func (r *NodePoolReconciler) sshAuthorizedKey(ctx context.Context, hcluster *hyperv1.HostedCluster) (string, error) {
	if hcluster.Spec.SSHKey.Name == "" {
		return "", nil
	}
	secret := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: hcluster.Namespace, Name: hcluster.Spec.SSHKey.Name}, secret); err != nil {
		return "", err
	}
	return string(secret.Data["id_rsa.pub"]), nil
}

// tuningInputHash identifies the NodePool's tuning inputs: a hash over its spec.tuningConfig
// references and their contents. The consumer's NTO adopt/track/defer rule compares it with the
// recorded adoption state, to tell NTO output that follows the pool's own tuning change from output
// re-rendered by a control-plane upgrade.
func (r *NodePoolReconciler) tuningInputHash(ctx context.Context, nodePool *hyperv1.NodePool) (string, error) {
	var parts []string
	for _, ref := range nodePool.Spec.TuningConfig {
		cm := &corev1.ConfigMap{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: nodePool.Namespace, Name: ref.Name}, cm); err != nil {
			return "", err
		}
		parts = append(parts, ref.Name, supportutil.HashConfigMapData(cm.Data))
	}
	return supportutil.HashSimple(strings.Join(parts, ",")), nil
}
