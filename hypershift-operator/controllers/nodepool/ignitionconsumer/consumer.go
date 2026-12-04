package ignitionconsumer

import (
	"context"
	"fmt"
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/controllers/manifests/controlplaneoperator"
	pkgmanifests "github.com/openshift/hypershift/pkg/manifests"
	payloadstore "github.com/openshift/hypershift/support/ignitionpayload"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// EnqueueNodePool maps an IgnitionPayload CR back to its owning NodePool via the
// back-reference annotation (ns/name). CRs without a well-formed annotation (foreign consumers,
// hand-created objects) are ignored.
func EnqueueNodePool(_ context.Context, obj client.Object) []reconcile.Request {
	val, ok := obj.GetAnnotations()[nodePoolAnnotation]
	if !ok {
		return nil
	}
	parts := strings.SplitN(val, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: parts[0], Name: parts[1]}}}
}

// AdvanceRetiredRolloutGeneration moves the spec.retiredRolloutGeneration watermark forward to gen.
// The watermark asserts that none of the pool's machines uses any generation at or below it, so the
// caller computes gen as the lowest generation referenced by any MachineSet (or InPlace target) or
// provisioning Machine, minus 1 — not the generation it just finished draining, because rollouts can
// overtake each other and leave generations the pool never pointed at, which only the watermark (or
// the generator's retention cap) releases. It is level-triggered and monotonic. The guard is evaluated against a
// freshly-read object and the patch carries an optimistic lock, so the contract holds even when the
// caller passes a stale cr: a gen at or below the server value never regresses it, and a concurrent
// writer causes a conflict the caller can retry. The caller's cr is synced to the resulting value.
func AdvanceRetiredRolloutGeneration(ctx context.Context, c client.Client, cr *hyperv1.IgnitionPayload, gen int64) error {
	fresh := &hyperv1.IgnitionPayload{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(cr), fresh); err != nil {
		return fmt.Errorf("failed to read IgnitionPayload before advancing retiredRolloutGeneration: %w", err)
	}
	if gen <= fresh.Spec.RetiredRolloutGeneration {
		cr.Spec.RetiredRolloutGeneration = fresh.Spec.RetiredRolloutGeneration
		return nil
	}
	patch := client.MergeFromWithOptions(fresh.DeepCopy(), client.MergeFromWithOptimisticLock{})
	fresh.Spec.RetiredRolloutGeneration = gen
	if err := c.Patch(ctx, fresh, patch); err != nil {
		return fmt.Errorf("failed to advance retiredRolloutGeneration to %d: %w", gen, err)
	}
	cr.Spec.RetiredRolloutGeneration = gen
	return nil
}

// rolloutInputs combines the caller's additionalRolloutInputs with the global-config term,
// comma-separated like the endpoint identity terms.
func rolloutInputs(additional, globalConfig string) string {
	if additional == "" {
		return globalConfig
	}
	return additional + "," + globalConfig
}

// Inputs carries the resolved inputs the Phase-5 live reconcile supplies to the consumer: the
// gathered config ConfigMaps, the release-derived values, and the endpoint-identity rollout input.
// Release-image resolution, HAProxy generation, the
// endpoint derivation (endpointConfigString), and reading the HostedCluster's SSH key Secret are the
// live-reconcile wiring deferred to Phase 5; here they are inputs so the orchestration is
// unit-testable. Node-facing userData authoring and token minting are the generator's job.
type Inputs struct {
	ReleaseVersion string
	OSStream       string
	// AdditionalRolloutInputs is the API-server endpoint identity (endpointConfigString) folded into
	// the rollout hash so an endpoint change rolls running nodes. Reconcile appends the global-config
	// term to it before writing spec.additionalRolloutInputs.
	AdditionalRolloutInputs string
	UserConfigs             []corev1.ConfigMap
	// SSHKey is the authorized key from the HostedCluster's SSH key Secret (its id_rsa.pub), or ""
	// when the HostedCluster has none. It feeds the consumer-rendered core MachineConfigs.
	SSHKey string
	// NTOConfigs are the live NTO-generated MachineConfig ConfigMaps for this NodePool. The consumer
	// copies them when it adopts or tracks NTO output (see decideNTOCopies).
	NTOConfigs []corev1.ConfigMap
	// TuningInputHash identifies the NodePool's tuning inputs (its tuningConfig ConfigMaps). A change
	// to it makes the consumer adopt the NTO output that follows.
	TuningInputHash string
	HAProxyRaw      string
	MachineSetName  string
}

// Reconcile drives one NodePool's IgnitionPayload under the consumer contract: only the consumer's
// own writes change the rollout inputs, at most one write pass is processed by the generator at a
// time, and the generator never publishes a partially written set of inputs:
//
//  1. Management-only inputs (the HAProxy config) are written first and unconditionally: a change to
//     them only refreshes the current payload in place, never rolls nodes, so it needs no gate.
//  2. Write gate: new rollout inputs are written only once the generator has processed the latest
//     spec (PayloadGenerated.observedGeneration == metadata.generation, whatever its status, so a
//     failing spec can still be fixed). Until then the consumer waits and returns "". A paused CR —
//     an interrupted write pass — is always completed first.
//  3. Write pass: if any rollout input differs from what exists, set spec.reconciliation to RolloutsPaused, write every
//     rollout ConfigMap, then write the spec, the NTO adoption state, and reconciliation=Active in one
//     Update. The generator never commits a rollout while paused, so one pass yields at most one new
//     generation however many ConfigMaps it changes.
//  4. Otherwise the inputs are what status.current was generated from, and the consumer returns its
//     userData Secret for the caller to point the machines at.
//
// A pending change supersedes a generation the machines have not adopted yet: if the inputs changed
// again (for example, a user corrects a mistaken edit) while the previous pass was being rendered,
// the consumer writes the new inputs instead of first re-pointing the machines at the payload it no
// longer wants, so the pool rolls once, straight to the corrected configuration. The skipped
// generation is never referenced by a machine; it stays retained until the floor passes it, so the
// pool can lag status.current by more than one generation, bounded by the generator's retention cap.
//
// It returns status.current's userData Secret name only when the generator has generated
// status.current from the latest spec (PayloadGenerated True with observedGeneration ==
// metadata.generation) and no newer input is pending; otherwise "", and the caller keeps machines on
// the userdata they already use. For InPlace pools it also writes the legacy compat Secret for
// status.current. NOT wired into the live reconcile in this phase.
func Reconcile(ctx context.Context, c client.Client, store payloadstore.PayloadStore,
	nodePool *hyperv1.NodePool, hc *hyperv1.HostedCluster, in Inputs) (string, error) {
	hcpNamespace := pkgmanifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name)

	// The global-config rollout signal is published only once the HostedControlPlane carries the
	// HostedCluster's configuration (see globalConfigRolloutInput); until then this returns
	// ErrHostedControlPlaneConfigurationPending and the caller requeues.
	hcp := controlplaneoperator.HostedControlPlane(hcpNamespace, hc.Name)
	if err := c.Get(ctx, client.ObjectKeyFromObject(hcp), hcp); err != nil {
		return "", fmt.Errorf("failed to get HostedControlPlane %s/%s: %w", hcp.Namespace, hcp.Name, err)
	}
	globalConfigInput, err := globalConfigRolloutInput(hc, hcp, in.ReleaseVersion)
	if err != nil {
		return "", err
	}

	var cr *hyperv1.IgnitionPayload
	existing := &hyperv1.IgnitionPayload{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: hcpNamespace, Name: nodePool.GetName()}, existing); err != nil {
		if !apierrors.IsNotFound(err) {
			return "", fmt.Errorf("failed to get IgnitionPayload %s/%s: %w", hcpNamespace, nodePool.GetName(), err)
		}
	} else {
		cr = existing
	}

	coreConfig, err := renderCoreConfig(hc, in.SSHKey)
	if err != nil {
		return "", fmt.Errorf("failed to render core MachineConfigs: %w", err)
	}
	nto, err := decideNTOCopies(ctx, c, hcpNamespace, cr, hcp, nodePool.GetName(), in.TuningInputHash, in.NTOConfigs)
	if err != nil {
		return "", err
	}
	plan := func(nto ntoDecision) (projection, hyperv1.IgnitionPayloadSpec) {
		p := buildProjection(nodePool.GetName(), in.UserConfigs, coreConfig, nto.set, in.HAProxyRaw)
		return p, ignitionPayloadSpec(nodePool, hc, p.rolloutRefs, p.mgmtRefs, in.OSStream,
			rolloutInputs(in.AdditionalRolloutInputs, globalConfigInput))
	}
	p, spec := plan(nto)

	// First pass: create the CR paused (its ConfigMaps need it as owner), write every ConfigMap, then
	// unpause with the full spec.
	if cr == nil {
		if cr, err = createIgnitionPayloadCR(ctx, c, hcpNamespace, nodePool, spec, nto.annotations); err != nil {
			return "", err
		}
		if err := writeConfigMaps(ctx, c, hcpNamespace, cr, p.mgmtWrites, false); err != nil {
			return "", err
		}
		return "", writePass(ctx, c, hcpNamespace, cr, nodePool, spec, nto.annotations, p)
	}

	if err := writeConfigMaps(ctx, c, hcpNamespace, cr, p.mgmtWrites, false); err != nil {
		return "", err
	}

	// An interrupted write pass left the CR paused: it is finished below, before anything else. The
	// generator does not report the paused spec as processed, so waiting for it would wait forever.
	if !isPaused(cr) && !generatorObservedSpec(cr) {
		return "", nil
	}

	// A pending change is written before anything is re-pointed, so it supersedes a generation the
	// machines have not adopted yet instead of rolling them through it.
	changes, err := pendingChanges(ctx, c, hcpNamespace, cr, nodePool, spec, nto.annotations, p)
	if err != nil {
		return "", err
	}
	if changes.rollout && nto.deferred {
		// The pool rolls for another reason anyway: take NTO's current output with it, rather than
		// leaving a deferred control-plane-only re-render for a later rollout. The recorded release
		// stays as it is (see adoptWithRollout). A change that does not roll the pool (a metadata
		// repair, a management ConfigMap reference) keeps the deferral: adopting with it would roll
		// the pool for a control-plane-only change.
		nto = adoptWithRollout(nodePool.GetName(), in.NTOConfigs)
		p, spec = plan(nto)
	}
	if isPaused(cr) || changes.rollout || changes.other {
		return "", writePass(ctx, c, hcpNamespace, cr, nodePool, spec, nto.annotations, p)
	}

	if !payloadGeneratedForSpec(cr) || cr.Status.Current.UserDataSecret.Name == "" {
		return "", nil
	}
	return currentUserData(ctx, c, store, nodePool, in, cr)
}

// writePass writes a full set of rollout inputs under a pause: spec.reconciliation=RolloutsPaused, every rollout
// ConfigMap, then the spec, metadata, and reconciliation=Active in one Update. The caller writes the
// management ConfigMaps, outside the pause: they never feed the rollout hash.
//
// The pause Update is issued even when cr already shows paused (an interrupted pass): it carries
// cr's resourceVersion, so a stale cached CR — one still showing an earlier pass's pause after the
// live CR was unpaused — fails with a conflict before any rollout ConfigMap is written, instead of
// writing them to an unpaused CR the generator may render mid-write. Against a current CR that is
// already paused, it is a no-op.
func writePass(ctx context.Context, c client.Client, hcpNamespace string, cr *hyperv1.IgnitionPayload,
	nodePool *hyperv1.NodePool, spec hyperv1.IgnitionPayloadSpec, annotations map[string]string, p projection) error {
	if err := pauseIgnitionPayloadCR(ctx, c, cr); err != nil {
		return err
	}
	if err := writeConfigMaps(ctx, c, hcpNamespace, cr, p.rolloutWrites, false); err != nil {
		return err
	}
	if err := writeConfigMaps(ctx, c, hcpNamespace, cr, p.ntoWrites, true); err != nil {
		return err
	}
	if err := completeIgnitionPayloadCR(ctx, c, cr, nodePool, spec, annotations); err != nil {
		return err
	}
	// Only now, with the spec no longer referencing them, can superseded NTO copies go. cr is the
	// completing Update's response, so the keep-set is the spec just written — never a cached CR
	// that lags it, which could name a copy the live spec no longer references and miss one it does.
	pruneSupersededNTOCopies(ctx, c, hcpNamespace, cr)
	return nil
}

// pruneSupersededNTOCopies deletes the NTO copies the CR no longer references, best effort: a
// failure is logged, not returned, so cleanup never holds back handing a ready payload to the
// machines. It runs only at the end of a write pass, against the spec that pass wrote; a copy a
// failed or interrupted prune leaves behind is pruned by the next write pass, and the copies are
// CR-owned, so even one that can never be deleted is collected with the CR.
func pruneSupersededNTOCopies(ctx context.Context, c client.Client, hcpNamespace string, cr *hyperv1.IgnitionPayload) {
	if err := pruneNTOCopies(ctx, c, hcpNamespace, cr); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to prune superseded NTO copies; retrying on the next pass", "ignitionPayload", client.ObjectKeyFromObject(cr))
	}
}

// writeChanges classifies what a write pass would change.
type writeChanges struct {
	// rollout: an input that feeds the rollout hash would change (a rollout-relevant spec field, or
	// the content of a rollout or NTO ConfigMap), so writing it rolls the pool.
	rollout bool
	// other: only what does not roll the pool would change (the CR's metadata, its
	// managementConfigMaps references, or the controller reference of a ConfigMap whose content
	// already matches).
	other bool
}

// pendingChanges reports what a write pass would change in the CR's spec and metadata and in its
// rollout and NTO ConfigMaps.
func pendingChanges(ctx context.Context, c client.Client, hcpNamespace string, cr *hyperv1.IgnitionPayload,
	nodePool *hyperv1.NodePool, spec hyperv1.IgnitionPayloadSpec, annotations map[string]string, p projection) (writeChanges, error) {
	var changes writeChanges
	desired, current := desiredSpec(cr, spec), cr.Spec
	if !equality.Semantic.DeepEqual(desired.ManagementConfigMaps, current.ManagementConfigMaps) {
		changes.other = true
	}
	// managementConfigMaps feed only the payload identity, never the rollout hash.
	desired.ManagementConfigMaps, current.ManagementConfigMaps = nil, nil
	if !equality.Semantic.DeepEqual(desired, current) {
		changes.rollout = true
	}
	if setCRMetadata(cr.DeepCopy(), nodePool, annotations) {
		changes.other = true
	}
	for _, writes := range []map[string]map[string]string{p.rolloutWrites, p.ntoWrites} {
		state, err := configMapsState(ctx, c, hcpNamespace, cr, writes)
		if err != nil {
			return writeChanges{}, err
		}
		changes.rollout = changes.rollout || !state.contentMatches
		changes.other = changes.other || !state.controlled
	}
	return changes, nil
}

// currentUserData returns status.current's userData Secret name for the caller to point machines at.
// For InPlace pools it first writes the byte-compatible legacy Secret the HCCO reads directly (no
// HTTP fetch), pairing status.current's payload with the consumer's ReleaseVersion — only correct for
// a payload generated from the latest spec, which the caller has checked.
func currentUserData(ctx context.Context, c client.Client, store payloadstore.PayloadStore,
	nodePool *hyperv1.NodePool, in Inputs, cr *hyperv1.IgnitionPayload) (string, error) {
	if err := reconcileLegacyInPlaceSecret(ctx, c, store, in.MachineSetName,
		nodePool.Spec.Management.UpgradeType, in.ReleaseVersion, cr.Status.Current, cr); err != nil {
		return "", err
	}
	return cr.Status.Current.UserDataSecret.Name, nil
}

// generatorObservedSpec reports whether the generator has processed the CR's latest spec, whether or
// not it generated a payload for it: PayloadGenerated's observedGeneration matches
// metadata.generation.
func generatorObservedSpec(cr *hyperv1.IgnitionPayload) bool {
	cond := apimeta.FindStatusCondition(cr.Status.Conditions, hyperv1.IgnitionPayloadPayloadGeneratedCondition)
	return cond != nil && cond.ObservedGeneration == cr.Generation
}

// payloadGeneratedForSpec reports whether the generator has generated status.current from the CR's
// latest spec: PayloadGenerated is True and its observedGeneration matches metadata.generation.
func payloadGeneratedForSpec(cr *hyperv1.IgnitionPayload) bool {
	cond := apimeta.FindStatusCondition(cr.Status.Conditions, hyperv1.IgnitionPayloadPayloadGeneratedCondition)
	return cond != nil && cond.Status == metav1.ConditionTrue && cond.ObservedGeneration == cr.Generation
}

// Finalize removes the consumer finalizer from the NodePool's IgnitionPayload
// CR so it (and its owned ConfigMaps + the generator-authored userData Secrets, via owner-reference
// garbage collection, once the generator's store-cleanup finalizer also clears) can be reclaimed.
// Other controllers' finalizers are left intact. An absent CR is a no-op.
func Finalize(ctx context.Context, c client.Client, hcpNamespace, nodePoolName string) error {
	cr := &hyperv1.IgnitionPayload{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: hcpNamespace, Name: nodePoolName}, cr); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if !sets.New(cr.Finalizers...).Has(consumerFinalizer) {
		return nil
	}
	// A merge patch replaces the whole finalizers list, so it carries an optimistic lock: without it,
	// a finalizer added after the read (e.g. the generator's store-cleanup finalizer) would be dropped
	// and the CR could be deleted before the store is cleaned up. A conflict is returned and the next
	// reconcile re-reads.
	patch := client.MergeFromWithOptions(cr.DeepCopy(), client.MergeFromWithOptimisticLock{})
	cr.Finalizers = sets.List(sets.New(cr.Finalizers...).Delete(consumerFinalizer))
	if err := c.Patch(ctx, cr, patch); err != nil {
		return fmt.Errorf("failed to remove consumer finalizer from IgnitionPayload %s/%s: %w", hcpNamespace, nodePoolName, err)
	}
	return nil
}
