package ignitionconsumer

import (
	"context"
	"fmt"
	"strings"
	"time"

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
	"k8s.io/utils/ptr"

	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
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
// provisioning Machine, minus 1. It is not the generation the caller just finished draining,
// because rollouts can overtake each other and leave generations the pool never pointed at, which
// only the watermark (or the generator's retention cap) releases.
//
// It is level-triggered and monotonic. The guard is evaluated against a freshly read object and the
// patch carries an optimistic lock, so the contract holds even when the caller passes a stale cr: a
// gen at or below the server value never regresses it, and a concurrent writer causes a conflict
// the caller can retry. The caller's cr is synced to the resulting value.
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

// previousGenerationDrained reports whether the Replace rollout onto currentUserData has fully
// completed — the MachineSet on the current userdata is fully rolled out, no other MachineSet still
// runs Machines, and the MachineDeployment status is observed for the latest spec generation. Only
// then are the superseded generation's Machines gone and its payload can be retired. It is the
// trigger for advancing retiredRolloutGeneration: after a full drain every Machine is on the current
// generation, so the watermark is the lowest referenced generation minus one. InPlace pools upgrade
// Machines in place (no MachineDeployment rollout) and are out of scope here; their superseded
// payloads stay bounded by the generator's retention cap.
func previousGenerationDrained(ctx context.Context, c client.Client, hcpNamespace, nodePoolName string, upgradeType hyperv1.UpgradeType, currentUserData string) (bool, error) {
	if upgradeType != hyperv1.UpgradeTypeReplace {
		return false, nil
	}
	md := &capiv1.MachineDeployment{ObjectMeta: metav1.ObjectMeta{Namespace: hcpNamespace, Name: nodePoolName}}
	if err := c.Get(ctx, client.ObjectKeyFromObject(md), md); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	// The MD must actually be pointed at the current userdata; otherwise "up-to-date" would count
	// replicas still on the previous generation as current.
	if ptr.Deref(md.Spec.Template.Spec.Bootstrap.DataSecretName, "") != currentUserData || md.Spec.Replicas == nil {
		return false, nil
	}
	want := *md.Spec.Replicas
	s := md.Status
	if s.ObservedGeneration < md.Generation ||
		ptr.Deref(s.Replicas, -1) != want ||
		ptr.Deref(s.AvailableReplicas, -1) != want {
		return false, nil
	}
	// upToDateReplicas is deliberately not consulted: since upstream CAPI v1.14.0 the Machine
	// UpToDate condition behind it compares Node.status.nodeInfo.kubeletVersion against
	// Machine.spec.version, which HyperShift sets to the OCP release version, so it can never be true
	// for Replace pools and the counter stays at zero forever
	// (https://github.com/kubernetes-sigs/cluster-api/issues/14086; the nodepool package's
	// MachineDeploymentComplete avoids it for the same reason). Derive the drain from the
	// MachineSets instead: the rollout has drained when the MachineSet on the current userdata is
	// fully rolled out and no other MachineSet still runs Machines on a superseded one.
	machineSets := &capiv1.MachineSetList{}
	if err := c.List(ctx, machineSets,
		client.InNamespace(hcpNamespace),
		client.MatchingLabels{capiv1.MachineDeploymentNameLabel: nodePoolName},
	); err != nil {
		return false, err
	}
	// Aggregated across the MachineSets on the current userdata: an infrastructure-template change
	// rolls a new MachineSet without changing the userdata, leaving an empty same-userdata MachineSet
	// behind, and a per-MachineSet equality check would block retirement on it forever. Machines on
	// the current userdata are on the current generation wherever they run, so only the aggregate
	// must match the MachineDeployment's counters.
	var currentReplicas, currentAvailable int32
	for i := range machineSets.Items {
		ms := &machineSets.Items[i]
		if ptr.Deref(ms.Spec.Template.Spec.Bootstrap.DataSecretName, "") == currentUserData {
			currentReplicas += ptr.Deref(ms.Status.Replicas, 0)
			currentAvailable += ptr.Deref(ms.Status.AvailableReplicas, 0)
			continue
		}
		if ptr.Deref(ms.Status.Replicas, 0) > 0 {
			return false, nil
		}
	}
	return currentReplicas == want && currentAvailable == want, nil
}

// joinAdditionalRolloutInputs joins the rollout-input terms that live outside the referenced
// ConfigMaps into the single spec.additionalRolloutInputs string. Empty terms are skipped, so a
// cluster without an endpoint term, global-config term, or trust-bundle reference contributes
// nothing.
func joinAdditionalRolloutInputs(terms ...string) string {
	nonEmpty := make([]string, 0, len(terms))
	for _, term := range terms {
		if term != "" {
			nonEmpty = append(nonEmpty, term)
		}
	}
	return strings.Join(nonEmpty, ",")
}

// Inputs carries the resolved inputs the NodePool reconcile's consumer wiring supplies: the gathered
// config ConfigMaps, the release-derived values, and the endpoint-identity rollout input. Release-image
// resolution, HAProxy generation, the endpoint derivation (endpointConfigString), and reading the
// HostedCluster's SSH key Secret happen in the wiring (reconcileIgnitionPayloadConsumerForNodePool);
// here they are inputs so the orchestration is unit-testable. Node-facing userData authoring and token
// minting are the generator's job.
type Inputs struct {
	ReleaseVersion string
	OSStream       string
	// AdditionalRolloutInputs is the API-server endpoint identity (endpointConfigString) folded into
	// the rollout hash so an endpoint change rolls running nodes. Reconcile appends the global-config
	// term to it before writing spec.additionalRolloutInputs.
	AdditionalRolloutInputs string
	UserConfigs             []corev1.ConfigMap
	// PlatformConfigs are the platform-specific MachineConfig ConfigMaps for this NodePool (today
	// only the KubeVirt multus-IPv6 network override; empty for every other pool). They are
	// projected as CR-owned rollout ConfigMaps, so a platform-config change rolls the pool's nodes
	// — the legacy Token path folds the same content into its payload via getPlatformConfigs.
	PlatformConfigs []corev1.ConfigMap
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
	// ExistingUserDataSecretName is the pool's live CAPI Bootstrap.DataSecretName ("" for a
	// never-provisioned pool). Adoption keys off this live name so an already-provisioned pool keeps
	// its exact userdata name across gate enablement (no roll).
	ExistingUserDataSecretName string
	// ExistingInPlaceConfigVersion is the config version currently stamped on an InPlace pool's
	// MachineSet ("" when none is). Adoption compares it with a decided InPlace rollout to tell an
	// accepted rollout from one a preparation or apply failure left unaccepted.
	ExistingInPlaceConfigVersion string
	// ExistingWorkloadVersion is the release version the pool's live CAPI workload template declares
	// ("" when no workload exists yet). Adoption compares it with ReleaseVersion to detect a version
	// upgrade that was requested before the gate latched and never propagated: it must be delivered
	// as a genuine rollout, not absorbed into the deployed-generation baseline.
	ExistingWorkloadVersion string
}

// Reconcile drives one NodePool's IgnitionPayload under the consumer contract (see the package
// doc):
//
//  1. Write the management-only ConfigMaps, without a gate.
//  2. Wait for the write gate, unless the CR is paused.
//  3. If anything differs from what exists, run a write pass.
//  4. Otherwise status.current was generated from these inputs: resolve the no-roll adoption
//     decision for it (which userdata Secret the machines point at, and the InPlace config version
//     to stamp). For InPlace pools, also write the legacy compat Secret.
//
// It returns the zero AdoptionDecision while there is nothing new to point the machines at, and the
// caller keeps them on the userData they already use. It returns
// ErrHostedControlPlaneConfigurationPending until the HostedControlPlane carries the HostedCluster's
// configuration; the caller requeues.
func Reconcile(ctx context.Context, c client.Client, store payloadstore.PayloadStore,
	nodePool *hyperv1.NodePool, hc *hyperv1.HostedCluster, in Inputs) (AdoptionDecision, error) {
	rec, err := newConsumerReconcile(ctx, c, store, nodePool, hc, in)
	if err != nil {
		return AdoptionDecision{}, err
	}
	cr, err := rec.getIgnitionPayload(ctx)
	if err != nil {
		return AdoptionDecision{}, err
	}
	nto, err := decideNTOCopies(ctx, c, rec.hcpNamespace, cr, rec.hcp, nodePool.GetName(), in.TuningInputHash, in.NTOConfigs)
	if err != nil {
		return AdoptionDecision{}, err
	}
	desired := rec.buildDesiredState(nto)

	// A new CR is created paused, because its ConfigMaps need it as their owner; its first write pass
	// writes them and unpauses it.
	created := cr == nil
	if created {
		if cr, err = createIgnitionPayloadCR(ctx, c, rec.hcpNamespace, nodePool, desired.spec, nto.annotations); err != nil {
			return AdoptionDecision{}, err
		}
	}
	if err := writeConfigMaps(ctx, c, rec.hcpNamespace, cr, desired.projection.mgmtWrites, false); err != nil {
		return AdoptionDecision{}, err
	}
	if created {
		return AdoptionDecision{}, rec.writeInputsUnderPause(ctx, cr, desired)
	}

	// The generator does not report a paused spec as processed, so an interrupted write pass is
	// finished without waiting for it.
	if !isPaused(cr) && !generatorObservedSpec(cr) {
		return AdoptionDecision{}, nil
	}
	changes, err := rec.pendingChanges(ctx, cr, desired)
	if err != nil {
		return AdoptionDecision{}, err
	}
	if changes.rollout && desired.nto.deferred {
		// The pool rolls for another reason anyway: take NTO's current output with it, rather than
		// leaving a deferred control-plane-only re-render for a later rollout. A change that does not
		// roll the pool (a metadata repair, a management ConfigMap reference) keeps the deferral.
		desired = rec.buildDesiredState(takeLiveNTOOutput(nodePool.GetName(), in.NTOConfigs))
	}
	if isPaused(cr) || changes.rollout || changes.other {
		return AdoptionDecision{}, rec.writeInputsUnderPause(ctx, cr, desired)
	}

	if !payloadGeneratedForSpec(cr) || cr.Status.Current.UserDataSecret.Name == "" {
		return AdoptionDecision{}, nil
	}
	return rec.currentAdoptionDecision(ctx, cr)
}

// consumerReconcile is what one consumer Reconcile works on.
type consumerReconcile struct {
	c            client.Client
	store        payloadstore.PayloadStore
	hcpNamespace string
	nodePool     *hyperv1.NodePool
	hc           *hyperv1.HostedCluster
	hcp          *hyperv1.HostedControlPlane
	in           Inputs
	// coreConfig is the pool's rendered core MachineConfigs.
	coreConfig string
	// globalConfigInput is the global-config term of additionalRolloutInputs.
	globalConfigInput string
	// trustBundleRefInput is the trust-bundle reference term of additionalRolloutInputs (see
	// trustBundleRefInput).
	trustBundleRefInput string
}

// newConsumerReconcile reads the HostedControlPlane and derives the inputs every write pass shares.
func newConsumerReconcile(ctx context.Context, c client.Client, store payloadstore.PayloadStore,
	nodePool *hyperv1.NodePool, hc *hyperv1.HostedCluster, in Inputs) (*consumerReconcile, error) {
	hcpNamespace := pkgmanifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name)
	hcp := controlplaneoperator.HostedControlPlane(hcpNamespace, hc.Name)
	if err := c.Get(ctx, client.ObjectKeyFromObject(hcp), hcp); err != nil {
		return nil, fmt.Errorf("failed to get HostedControlPlane %s/%s: %w", hcp.Namespace, hcp.Name, err)
	}
	globalConfigInput, err := globalConfigRolloutInput(hc, hcp, in.ReleaseVersion)
	if err != nil {
		return nil, err
	}
	coreConfig, err := renderCoreConfig(hc, in.SSHKey)
	if err != nil {
		return nil, fmt.Errorf("failed to render core MachineConfigs: %w", err)
	}
	return &consumerReconcile{
		c:                   c,
		store:               store,
		hcpNamespace:        hcpNamespace,
		nodePool:            nodePool,
		hc:                  hc,
		hcp:                 hcp,
		in:                  in,
		coreConfig:          coreConfig,
		globalConfigInput:   globalConfigInput,
		trustBundleRefInput: trustBundleRefInput(hc),
	}, nil
}

// getIgnitionPayload returns the NodePool's IgnitionPayload, or nil if it does not exist yet.
func (rec *consumerReconcile) getIgnitionPayload(ctx context.Context) (*hyperv1.IgnitionPayload, error) {
	cr := &hyperv1.IgnitionPayload{}
	if err := rec.c.Get(ctx, client.ObjectKey{Namespace: rec.hcpNamespace, Name: rec.nodePool.GetName()}, cr); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get IgnitionPayload %s/%s: %w", rec.hcpNamespace, rec.nodePool.GetName(), err)
	}
	return cr, nil
}

// desiredState is everything a write pass writes for one NTO decision.
type desiredState struct {
	nto        ntoDecision
	projection configMapProjection
	spec       hyperv1.IgnitionPayloadSpec
}

// buildDesiredState builds the state a write pass would write with the given NTO decision.
func (rec *consumerReconcile) buildDesiredState(nto ntoDecision) desiredState {
	proj := buildProjection(rec.nodePool.GetName(), rec.in.UserConfigs, rec.coreConfig, rec.in.PlatformConfigs, nto.set, rec.in.HAProxyRaw)
	spec := ignitionPayloadSpec(rec.nodePool, rec.hc, proj.rolloutRefs, proj.mgmtRefs, rec.in.OSStream,
		joinAdditionalRolloutInputs(rec.in.AdditionalRolloutInputs, rec.globalConfigInput, rec.trustBundleRefInput))
	return desiredState{nto: nto, projection: proj, spec: spec}
}

// writeInputsUnderPause runs a write pass (see "Write pass" in the package doc).
//
// The pause Update is issued even when cr already shows paused: it carries cr's resourceVersion, so
// a stale cached CR (still showing an earlier pass's pause after the live CR was unpaused) fails
// with a conflict before any rollout ConfigMap is written. Against a current, already paused CR it
// is a no-op.
func (rec *consumerReconcile) writeInputsUnderPause(ctx context.Context, cr *hyperv1.IgnitionPayload, desired desiredState) error {
	if err := pauseIgnitionPayloadCR(ctx, rec.c, cr); err != nil {
		return err
	}
	if err := writeConfigMaps(ctx, rec.c, rec.hcpNamespace, cr, desired.projection.rolloutWrites, false); err != nil {
		return err
	}
	if err := writeConfigMaps(ctx, rec.c, rec.hcpNamespace, cr, desired.projection.ntoWrites, true); err != nil {
		return err
	}
	if err := completeIgnitionPayloadCR(ctx, rec.c, cr, rec.nodePool, desired.spec, desired.nto.annotations); err != nil {
		return err
	}
	// Only now, with the spec no longer referencing them, can superseded NTO copies go. cr is the
	// completing Update's response, so the keep-set is the spec just written — never a cached CR
	// that lags it, which could name a copy the live spec no longer references and miss one it does.
	//
	// Pruning is best effort: a failure is logged, not returned, so cleanup never holds back handing
	// a ready payload to the machines. A copy a failed or interrupted prune leaves behind is pruned
	// by the next write pass, and the copies are CR-owned, so even one that can never be deleted is
	// collected with the CR.
	if err := pruneNTOCopies(ctx, rec.c, rec.hcpNamespace, cr); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to prune superseded NTO copies; retrying on the next write pass", "ignitionPayload", client.ObjectKeyFromObject(cr))
	}
	return nil
}

// pendingChangeKinds classifies what a write pass would change.
type pendingChangeKinds struct {
	// rollout: an input that feeds the rollout hash would change (a rollout-relevant spec field, or
	// the content of a rollout or NTO ConfigMap), so writing it rolls the pool.
	rollout bool
	// other: only what does not roll the pool would change (the CR's metadata, its
	// managementConfigMaps references, or the controller reference of a ConfigMap whose content
	// already matches).
	other bool
}

// pendingChanges reports what a write pass of desired would change in the CR's spec and metadata
// and in its rollout and NTO ConfigMaps.
func (rec *consumerReconcile) pendingChanges(ctx context.Context, cr *hyperv1.IgnitionPayload, desired desiredState) (pendingChangeKinds, error) {
	var changes pendingChangeKinds
	want, have := withUnownedSpecFields(cr, desired.spec), cr.Spec
	if !equality.Semantic.DeepEqual(want.ManagementConfigMaps, have.ManagementConfigMaps) {
		changes.other = true
	}
	// managementConfigMaps feed only the payload identity, never the rollout hash.
	want.ManagementConfigMaps, have.ManagementConfigMaps = nil, nil
	if !equality.Semantic.DeepEqual(want, have) {
		changes.rollout = true
	}
	if setIgnitionPayloadMetadata(cr.DeepCopy(), rec.nodePool, desired.nto.annotations) {
		changes.other = true
	}
	for _, writes := range []map[string]map[string]string{desired.projection.rolloutWrites, desired.projection.ntoWrites} {
		state, err := compareConfigMaps(ctx, rec.c, rec.hcpNamespace, cr, writes)
		if err != nil {
			return pendingChangeKinds{}, err
		}
		changes.rollout = changes.rollout || !state.contentMatches
		changes.other = changes.other || !state.controlled
	}
	return changes, nil
}

// currentAdoptionDecision resolves the no-roll adoption decision for status.current (see adoption.go)
// and, while the decision keeps the pool's live userdata name, copies the generator's content under it
// so scale-up Machines boot new-model userdata without rolling the pool. For InPlace pools it also
// writes the legacy Secret the HCCO reads directly, pairing status.current's payload with the
// consumer's ReleaseVersion. That pairing is only correct for a payload generated from the latest
// spec, which the caller has checked.
func (rec *consumerReconcile) currentAdoptionDecision(ctx context.Context, cr *hyperv1.IgnitionPayload) (AdoptionDecision, error) {
	decision := resolveAdoption(rec.nodePool, cr.Status.Current, liveWorkload{
		userDataSecretName:   rec.in.ExistingUserDataSecretName,
		inPlaceConfigVersion: rec.in.ExistingInPlaceConfigVersion,
		version:              rec.in.ExistingWorkloadVersion,
		payloadVersion:       rec.in.ReleaseVersion,
	})
	if decision.copyContent {
		changed, err := copyUserDataSecret(ctx, rec.c, rec.hcpNamespace, cr.Status.Current.UserDataSecret.Name, decision.UserDataSecretName, cr)
		if err != nil {
			return AdoptionDecision{}, err
		}
		// The sweep cutoff must reflect the moment the pool's userdata content actually refreshed,
		// not the moment the adoption was decided: while a failed copy is being retried, CAPI can
		// create Machines off the not-yet-refreshed Secret, and those bake stale content that must
		// be swept. Re-anchor the marker on every content-changing copy while a sweep is pending;
		// once the content matches, retries leave the cutoff alone (stability across sweep
		// failures), and Machines created after the refresh are never candidates.
		if changed && decision.SweepInFlight {
			cutoff := time.Now()
			setPendingSweep(rec.nodePool, cutoff)
			decision.SweepCutoff = cutoff
		}
	}
	if err := reconcileLegacyInPlaceSecret(ctx, rec.c, rec.store, rec.in.MachineSetName,
		rec.nodePool.Spec.Management.UpgradeType, rec.in.ReleaseVersion, cr.Status.Current, cr); err != nil {
		return AdoptionDecision{}, err
	}

	// Once the Replace rollout onto the current generation has drained every superseded one, advance
	// the retiredRolloutGeneration watermark: the generator's retention floor follows the watermark,
	// so it frees the superseded payloads and userData Secrets. After a full drain every Machine is
	// on the current generation, so the watermark is the lowest referenced generation minus one.
	// Level-triggered and monotonic; a no-op until the drain, and never below what a superseding
	// rollout still references. InPlace pools are out of scope (see previousGenerationDrained).
	if cr.Status.Current.RolloutGeneration > cr.Status.OldestRetainedRolloutGeneration {
		drained, err := previousGenerationDrained(ctx, rec.c, rec.hcpNamespace, rec.nodePool.GetName(),
			rec.nodePool.Spec.Management.UpgradeType, cr.Status.Current.UserDataSecret.Name)
		if err != nil {
			return AdoptionDecision{}, err
		}
		if drained {
			if err := AdvanceRetiredRolloutGeneration(ctx, rec.c, cr, cr.Status.Current.RolloutGeneration-1); err != nil {
				return AdoptionDecision{}, err
			}
		}
	}
	return decision, nil
}

// generatorObservedSpec reports whether the generator has processed the CR's latest spec, whether or
// not it generated a payload for it: PayloadGenerated's observedGeneration matches
// metadata.generation.
func generatorObservedSpec(cr *hyperv1.IgnitionPayload) bool {
	cond := apimeta.FindStatusCondition(cr.Status.Conditions, hyperv1.IgnitionPayloadPayloadGeneratedCondition)
	return cond != nil && cond.ObservedGeneration == cr.Generation
}

// RolloutPending reports whether a decided-but-unaccepted genuine rollout is recorded on the
// NodePool (the pending-rollout marker; see adoption.go). The NodePool conditions use it to report
// a config rollout in progress on the consumer path, replacing the legacy rollout-hash comparison.
func RolloutPending(nodePool *hyperv1.NodePool) bool {
	_, pending := nodePool.GetAnnotations()[PendingRolloutAnnotation]
	return pending
}

// SpecProcessed reports whether the generator has processed the CR's latest spec (see
// generatorObservedSpec). The NodePool conditions use it on the consumer path to report a config
// change whose payload has not been published yet.
func SpecProcessed(cr *hyperv1.IgnitionPayload) bool {
	return generatorObservedSpec(cr)
}

// PayloadGenerated reports whether the generator generated status.current from the CR's latest
// spec (see payloadGeneratedForSpec). The NodePool conditions use it on the consumer path in place
// of the legacy token Secret existence check.
func PayloadGenerated(cr *hyperv1.IgnitionPayload) bool {
	return payloadGeneratedForSpec(cr)
}

// payloadGeneratedForSpec reports whether the generator has generated status.current from the CR's
// latest spec: it processed that spec and PayloadGenerated is True.
func payloadGeneratedForSpec(cr *hyperv1.IgnitionPayload) bool {
	return generatorObservedSpec(cr) && apimeta.IsStatusConditionTrue(cr.Status.Conditions, hyperv1.IgnitionPayloadPayloadGeneratedCondition)
}

// RemoveConsumerFinalizer removes the consumer finalizer from the NodePool's IgnitionPayload, so
// the CR and the objects it owns can be garbage-collected once the generator's store-cleanup
// finalizer also clears. Other finalizers are left intact, and an absent CR is a no-op.
func RemoveConsumerFinalizer(ctx context.Context, c client.Client, hcpNamespace, nodePoolName string) error {
	cr := &hyperv1.IgnitionPayload{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: hcpNamespace, Name: nodePoolName}, cr); err != nil {
		if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
			// Nothing to finalize: the CR is gone, or the kind is not installed (the CRD ships
			// gated by the TechPreviewNoUpgrade feature set, so Default installations never have
			// it — the same tolerance the hostedcluster controller applies).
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
