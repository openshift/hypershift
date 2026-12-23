package ignitionconsumer

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// DeployedGenerationAnnotation records the IgnitionPayload rolloutGeneration a NodePool's current
// nodes are on. It is the one-time baseline that makes gate enablement no-roll: the adoption decision
// compares status.current.rolloutGeneration against it rather than against any hash, so a
// legacy-vs-new rollout-hash-formula difference can never trigger a spurious fleet roll. It doubles
// as the no-roll signal outside the consumer: a published generation at or below it means the pool's
// Machines were never re-pointed.
// (Enhancement §"Adoption (no roll) and the deployed-generation baseline".)
const DeployedGenerationAnnotation = "hypershift.openshift.io/ignition-payload-deployed-generation"

// pendingSweepAnnotation marks that a pool's first-adoption in-flight Machine sweep has been
// requested but has not succeeded yet. Its value is the sweep's stable creationTimestamp cutoff
// (RFC3339Nano): the sweep is retried with the same cutoff until it succeeds, so Machines created
// after the adoption refresh never become candidates, and a failed Machine list or delete cannot
// leave stale-userdata Machines behind.
const pendingSweepAnnotation = "hypershift.openshift.io/ignition-payload-sweep-pending"

// PendingRolloutAnnotation records a decided-but-unaccepted genuine rollout: the config version the
// consumer decided to deliver. Acceptance is observed differently per upgrade type: a Replace
// rollout is accepted once the workload's userdata Secret name is the canonical current one, an
// InPlace rollout once the MachineSet's targetConfigVersion annotation carries the recorded
// version. Until then a preparation or apply failure must not suppress the rollout: the baseline
// advances when the rollout is decided, and on retry the steady branch would treat the pool as up
// to date, so the pending marker re-derives the rollout until acceptance is observed. The
// canonical-name re-derivation below only recovers workloads already on canonical names, so an
// adopted pool's first genuine rollout — whose workload keeps its legacy name until CAPI applies
// the re-point — is exactly the case the marker exists for. The recorded version — not the live
// configHash — is the InPlace acceptance reference, so a management-side refresh of the same
// generation cannot masquerade as an unaccepted rollout and reboot joined nodes.
const PendingRolloutAnnotation = "hypershift.openshift.io/ignition-payload-rollout-pending"

// AdoptionDecision is the outcome of the no-roll adoption algorithm for one NodePool.
type AdoptionDecision struct {
	// UserDataSecretName is the Secret name CAPI points the pool's Machines at: the adopted live name
	// (no roll) or the canonical <ignitionpayload-name>-<rolloutGeneration> (genuine rollout).
	UserDataSecretName string
	// InPlaceConfigVersion is the config version to stamp on an InPlace MachineSet's targetConfigVersion
	// annotation. Set only for a genuine rollout (or a brand-new pool); empty during adoption/steady so
	// HCCO does not reboot already-joined nodes.
	InPlaceConfigVersion string
	// copyContent is true when the generator-authored userdata content must be copied under
	// UserDataSecretName (the adopted live name). False when UserDataSecretName is already the
	// generator's canonical Secret.
	copyContent bool
	// SweepInFlight is true while the in-flight Machine sweep must run: on the first adoption of an
	// already-provisioned pool, and on every subsequent decision until the sweep has succeeded — a
	// failed Machine list or delete is retried rather than abandoned, so Machines with stale baked-in
	// userdata cannot linger.
	SweepInFlight bool
	// SweepCutoff is the stable creationTimestamp cutoff for the sweep. It is fixed when the sweep is
	// first requested and reused across retries, so Machines created after the adoption refresh are
	// never candidates.
	SweepCutoff time.Time
	// RolledOut is true when this decision re-points a Replace pool onto the current generation
	// (the first genuine rollout after adoption, or a re-derivation of one that CAPI has not
	// accepted yet). The caller uses it to re-derive the reached-ignition condition in the same
	// pass: a publish can land between the condition's CR read and this decision, and the advanced
	// baseline would otherwise let a preserved True outlive the generation it was proven for.
	// InPlace rollouts never set it: their nodes do not re-fetch the endpoint, so the condition's
	// preserve rule must keep a previously proven True.
	RolledOut bool
}

// liveWorkload carries the live CAPI state the adoption decision compares against the published
// payload, plus the release version that payload was generated for. The consumer wiring reads all
// of it up front (capi.currentUserDataSecretName / currentInPlaceConfigVersion /
// currentWorkloadVersion), so the algorithm itself stays client-free and unit-testable.
type liveWorkload struct {
	// userDataSecretName is the pool's live CAPI Bootstrap.DataSecretName ("" for a
	// never-provisioned pool).
	userDataSecretName string
	// inPlaceConfigVersion is the config version currently stamped on an InPlace pool's MachineSet
	// ("" when none is).
	inPlaceConfigVersion string
	// version is the release version the pool's live workload template declares ("" when no
	// workload exists yet).
	version string
	// payloadVersion is the release version status.current was generated for (the NodePool's
	// resolved release image version).
	payloadVersion string
}

// resolveAdoption implements the no-roll adoption algorithm and records the deployed-generation
// baseline on nodePool (persisted by the caller's NodePool patch). current is the generator's
// published status.current; the caller must only invoke this once current.UserDataSecret.Name is
// set.
func resolveAdoption(nodePool *hyperv1.NodePool, current hyperv1.PayloadReference, live liveWorkload) AdoptionDecision {
	canonical := current.UserDataSecret.Name
	existing, existingInPlaceConfigVersion := live.userDataSecretName, live.inPlaceConfigVersion
	baselineStr, hasBaseline := nodePool.GetAnnotations()[DeployedGenerationAnnotation]

	setBaseline := func() {
		if nodePool.Annotations == nil {
			nodePool.Annotations = map[string]string{}
		}
		nodePool.Annotations[DeployedGenerationAnnotation] = strconv.FormatInt(current.RolloutGeneration, 10)
	}

	baseline, _ := strconv.ParseInt(baselineStr, 10, 64)
	var decision AdoptionDecision
	switch {
	case existing == "":
		// Brand-new pool: nothing to adopt. Born on canonical naming at the current generation; a
		// fresh InPlace MachineSet initializes its config version so the first evaluation is a no-op.
		setBaseline()
		decision = AdoptionDecision{UserDataSecretName: canonical, InPlaceConfigVersion: current.ConfigHash}
	case !hasBaseline:
		// First encounter of an already-provisioned pool → adopt, no roll: keep the live name, copy the
		// new content under it, and sweep any in-flight Machine still carrying stale userdata. The
		// pending-sweep marker carries the cutoff so a failed pass is retried, not abandoned.
		//
		// EXCEPT when the workload's version is behind the payload's: an upgrade that was requested
		// while the legacy path was blocked (e.g. by MissingCoreConfigError during the standdown→latch
		// window, or racing it) must not be absorbed into the baseline — InPlace nodes would never
		// reboot onto the new release while Status.Version reports it, and a config-only Replace
		// change would be silently deferred. Deliver the upgrade as a genuine rollout instead (the
		// same shape as the generation > baseline case): re-point for Replace — CAPI rolls, the
		// version and userdata move together — and stamp the InPlace config version so HCCO drives
		// the upgrade before it can be reported complete. A version ALREADY propagated to the
		// workload template but not yet applied (a legacy rollout mid-flight at the latch)
		// self-completes through the legacy annotations and needs no decision here. A CONFIG-only
		// change pending at adoption stays undetectable — the legacy hash formula is incomparable
		// with the payload's and its inputs (the CPO's core ConfigMaps) are stood down — and is
		// absorbed into the baseline by design; it reaches new machines and lands at the next
		// genuine rollout.
		setBaseline()
		cutoff := time.Now()
		setPendingSweep(nodePool, cutoff)
		if live.version != "" && live.version != live.payloadVersion {
			setPendingRollout(nodePool, current.ConfigHash)
			decision = AdoptionDecision{UserDataSecretName: canonical, InPlaceConfigVersion: current.ConfigHash,
				RolledOut:     nodePool.Spec.Management.UpgradeType == hyperv1.UpgradeTypeReplace,
				SweepInFlight: true,
				SweepCutoff:   cutoff,
			}
		} else {
			decision = AdoptionDecision{UserDataSecretName: existing, copyContent: true, SweepInFlight: true, SweepCutoff: cutoff}
		}
	case current.RolloutGeneration > baseline:
		// Genuine rollout after adoption → re-point to the canonical name; CAPI rolls. Acceptance is
		// only observable after this decision returns (the workload's name, or the MachineSet's
		// config version), and CAPI applies it a reconcile later — record it so a failed preparation
		// or apply cannot lose the rollout to the steady branch on retry.
		setBaseline()
		setPendingRollout(nodePool, current.ConfigHash)
		decision = AdoptionDecision{UserDataSecretName: canonical, InPlaceConfigVersion: current.ConfigHash,
			RolledOut: nodePool.Spec.Management.UpgradeType == hyperv1.UpgradeTypeReplace}
	default:
		// Steady (generation == baseline, or a stale generation): keep the live name and keep its
		// content synced to the generator's (token re-issue, management-side refresh). No re-point, no
		// roll — EXCEPT when a decided rollout has not been accepted yet: the baseline advances when a
		// rollout is decided, before CAPI applies it, and the reconcile error path persists that
		// advance. First recover by the workload's name: an unaccepted rollout born on canonical
		// naming still references an older canonical generation. Then by the pending-rollout marker:
		// an adopted pool's first genuine rollout keeps its legacy name until CAPI applies the
		// re-point, so the name alone cannot recover it; the marker re-derives the rollout until the
		// workload shows acceptance (Replace: the canonical current name; InPlace: the MachineSet's
		// config version matches the recorded one).
		if generation, isCanonical := canonicalSecretGeneration(nodePool.GetName(), existing); isCanonical && generation < current.RolloutGeneration {
			decision = AdoptionDecision{UserDataSecretName: canonical, InPlaceConfigVersion: current.ConfigHash,
				RolledOut: nodePool.Spec.Management.UpgradeType == hyperv1.UpgradeTypeReplace}
		} else if version, pending := pendingRollout(nodePool); pending {
			accepted := existing == canonical
			if nodePool.Spec.Management.UpgradeType == hyperv1.UpgradeTypeInPlace {
				accepted = existingInPlaceConfigVersion == version
			}
			if accepted {
				// Accepted: clear the marker and stay put.
				ClearPendingRollout(nodePool)
				decision = AdoptionDecision{UserDataSecretName: existing, copyContent: true}
			} else {
				if version != current.ConfigHash {
					// A same-generation refresh moved the content while the rollout was pending
					// (token re-issue, management-side refresh): target the refreshed hash so the
					// InPlace version the decision stamps names the same payload this pass
					// prepares the compatibility Secret for. Acceptance follows the marker.
					version = current.ConfigHash
					setPendingRollout(nodePool, version)
				}
				decision = AdoptionDecision{UserDataSecretName: canonical, InPlaceConfigVersion: version,
					RolledOut: nodePool.Spec.Management.UpgradeType == hyperv1.UpgradeTypeReplace}
			}
		} else {
			decision = AdoptionDecision{UserDataSecretName: existing, copyContent: true}
		}
	}

	// A sweep that was requested but has not succeeded is retried on every subsequent decision with
	// its original cutoff (the marker is only cleared after a successful pass). Brand-new pools never
	// sweep: no Machine predates their refresh.
	if existing != "" && !decision.SweepInFlight {
		if cutoff, ok := pendingSweepCutoff(nodePool); ok {
			decision.SweepInFlight = true
			decision.SweepCutoff = cutoff
		}
	}
	return decision
}

// canonicalSecretGeneration parses name as the canonical <ignitionpayload-name>-<rolloutGeneration>
// userdata Secret name and reports its generation. The IgnitionPayload — and its canonical userdata
// Secret — is named after the NodePool, so only a decided-but-unaccepted rollout leaves the workload
// on an older canonical name; adopted legacy names (user-data-…/token-… prefixes, hash suffixes)
// never parse, which is what distinguishes a pending rollout from a name that must never roll.
func canonicalSecretGeneration(nodePoolName, name string) (int64, bool) {
	suffix, ok := strings.CutPrefix(name, nodePoolName+"-")
	if !ok {
		return 0, false
	}
	generation, err := strconv.ParseInt(suffix, 10, 64)
	if err != nil {
		return 0, false
	}
	return generation, true
}

func setPendingSweep(nodePool *hyperv1.NodePool, cutoff time.Time) {
	if nodePool.Annotations == nil {
		nodePool.Annotations = map[string]string{}
	}
	nodePool.Annotations[pendingSweepAnnotation] = cutoff.Format(time.RFC3339Nano)
}

func pendingSweepCutoff(nodePool *hyperv1.NodePool) (time.Time, bool) {
	value, ok := nodePool.GetAnnotations()[pendingSweepAnnotation]
	if !ok {
		return time.Time{}, false
	}
	cutoff, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, false
	}
	return cutoff, true
}

// ClearPendingSweep removes the pending-sweep marker once the in-flight Machine sweep has succeeded.
// The caller persists the NodePool, so the marker survives failed sweeps (which are retried with the
// same cutoff) and disappears only after a complete pass.
func ClearPendingSweep(nodePool *hyperv1.NodePool) {
	delete(nodePool.Annotations, pendingSweepAnnotation)
}

// setPendingRollout records version as the decided-but-unaccepted genuine rollout.
func setPendingRollout(nodePool *hyperv1.NodePool, version string) {
	if nodePool.Annotations == nil {
		nodePool.Annotations = map[string]string{}
	}
	nodePool.Annotations[PendingRolloutAnnotation] = version
}

// pendingRollout returns the decided-but-unaccepted rollout's config version, if any.
func pendingRollout(nodePool *hyperv1.NodePool) (string, bool) {
	version, ok := nodePool.GetAnnotations()[PendingRolloutAnnotation]
	return version, ok
}

// ClearPendingRollout removes the pending-rollout marker once the workload shows the rollout was
// accepted (Replace: the canonical current name; InPlace: the MachineSet's config version). The
// caller persists the NodePool, so the marker survives failed preparations (which re-derive the
// rollout) and disappears only after acceptance.
func ClearPendingRollout(nodePool *hyperv1.NodePool) {
	delete(nodePool.Annotations, PendingRolloutAnnotation)
}

// copyUserDataSecret mirrors the generator-authored userdata Secret (src) into a Secret named dst in
// the same namespace, owned by the IgnitionPayload CR so it is garbage-collected with the payload. It
// is the "refresh in place" half of adoption: dst keeps the live name CAPI already references (so no
// roll) while carrying the new-model content (pointer ignition to the reused endpoint + signed JWT),
// which a scale-up Machine reads. A no-op when src == dst (dst is already the generator's Secret).
// It reports whether the copied content changed, so the caller can anchor the in-flight sweep's
// cutoff to the moment the pool's userdata actually refreshed.
func copyUserDataSecret(ctx context.Context, c client.Client, namespace, src, dst string, owner *hyperv1.IgnitionPayload) (bool, error) {
	if src == dst {
		return false, nil
	}
	source := &corev1.Secret{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: src}, source); err != nil {
		return false, fmt.Errorf("failed to read generator userdata Secret %s/%s: %w", namespace, src, err)
	}

	target := &corev1.Secret{}
	target.Namespace = namespace
	target.Name = dst
	if err := c.Get(ctx, client.ObjectKeyFromObject(target), target); err == nil {
		if target.Type == source.Type && equality.Semantic.DeepEqual(target.Data, source.Data) && metav1.IsControlledBy(target, owner) {
			return false, nil
		}
	} else if !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("failed to read adopted userdata Secret %s/%s: %w", namespace, dst, err)
	}
	if _, err := controllerutil.CreateOrUpdate(ctx, c, target, func() error {
		target.Type = source.Type
		target.Data = source.Data
		return controllerutil.SetControllerReference(owner, target, c.Scheme())
	}); err != nil {
		return false, fmt.Errorf("failed to copy userdata content into adopted Secret %s/%s: %w", namespace, dst, err)
	}
	return true, nil
}
