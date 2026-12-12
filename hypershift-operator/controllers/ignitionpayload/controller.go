package ignitionpayload

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	ignserver "github.com/openshift/hypershift/ignition-server/controllers"
	"github.com/openshift/hypershift/support/backwardcompat"
	payloadstore "github.com/openshift/hypershift/support/ignitionpayload"
	"github.com/openshift/hypershift/support/manifests"
	"github.com/openshift/hypershift/support/releaseinfo"
	"github.com/openshift/hypershift/support/statuspatching"
	supportutil "github.com/openshift/hypershift/support/util"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	// storeCleanupFinalizer is removed only after every PayloadStore entry for the CR has been
	// freed. It keeps store reclamation consumer-agnostic (the consumer owns its own finalizer
	// separately), so a Karpenter-created CR's entries are freed even though Karpenter, not the
	// NodePool controller, drives its deletion.
	storeCleanupFinalizer = "hypershift.openshift.io/ignition-payload-store-cleanup"

	// trustBundleKey is the ConfigMap data key holding the additional trust bundle, matching the
	// key GetPayload reads and hashes.
	trustBundleKey = "ca-bundle.crt"

	// defaultTokenTTL is how long a minted bearer token is valid. The re-issue timer re-mints at half
	// the TTL so a future CAPI instance created hours after the rollout still boots with a valid token.
	// CAPI bakes the token into an instance at creation, so the token can already be up to TTL/2 old
	// then; the instance's creation→first-fetch budget is therefore at least TTL/2 (6h), in line with
	// the legacy ignition-server's rotation (11h TTL, rotated at half). An instance that misses the
	// budget gets a terminal 401 and must be replaced (it cannot be re-issued bootstrap data).
	defaultTokenTTL = 12 * time.Hour

	// retentionCap is the most generations retained for one CR, current included. The generator
	// keeps every generation above the consumer's spec.retiredRolloutGeneration watermark, but never
	// more than this many: a consumer that stalls or never maintains the watermark has its oldest
	// generations freed, and RetentionLimitExceeded reports it. A consumer that honors the
	// PayloadGenerated gate lags by at most one generation, so in practice only current and the
	// generation being drained are retained.
	retentionCap int64 = 5
)

// errSpecChangedAtCommit aborts a rollout or rollout-hash rebaseline commit whose authoritative
// re-read finds the CR paused, or at a different metadata.generation than the one this reconcile
// processed: a consumer write pass started (or started and finished) after this reconcile read the
// CR, so the inputs it hashed may mix old and new inputs. The consumer's writes are spec changes,
// which trigger the reconcile that acts on the current inputs.
var errSpecChangedAtCommit = errors.New("the spec was paused or changed before the rollout commit")

// Reconciler generates ignition payloads for IgnitionPayload CRs: it reads the config the CR names,
// validates it, computes the payload-identity and rollout hashes, renders+stores payloads keyed by
// rollout identity (owner + rolloutGeneration), authors the pointer-ignition userData Secret, and
// advances status to drive rollouts.
type Reconciler struct {
	client.Client
	// APIReader is an uncached reader. Reconcile reads the CR through it once, so every decision —
	// the reclaim keep-set and the next rolloutGeneration — is made on committed status, never on an
	// informer that has not yet observed this controller's last commit. Two more inputs are read
	// through it, because watch streams for different kinds have no ordering between them:
	//   - the rollout ConfigMaps, which feed the rollout hash: a cached read could pair the CR's new
	//     spec with stale ConfigMap contents and commit a rollout of that mix, followed by a second
	//     rollout once the cache catches up;
	//   - the HostedControlPlane, whose configuration hash gates the render on the CPO's
	//     machine-config-server ConfigMap: a consumer only publishes a global-config rollout signal
	//     once the HostedControlPlane carries that configuration, so an uncached read guarantees
	//     the render is gated on a configuration at least as new as the signal.
	APIReader client.Reader
	Store     payloadstore.PayloadStore
	Generator *payloadGenerator
	Minter    TokenMinter
	// ReleaseProvider resolves a release-image pullspec to its OCP version for the rollout/identity
	// hashes (matching the deployed ConfigGenerator.Hash, which keys on releaseImage.Version()).
	ReleaseProvider releaseinfo.Provider
	Namespace       string

	// IgnitionCACert is the node-facing CA (PEM) embedded in authored userData so a booting node
	// trusts the serving tier. IgnitionServerEndpoint is the host[:port] the node fetches from.
	// Both are HCP-level facts injected at startup.
	IgnitionCACert         []byte
	IgnitionServerEndpoint string

	// TokenTTL bounds a minted token's validity; the userData token is re-issued once past half of
	// it. Defaults to defaultTokenTTL when zero.
	TokenTTL time.Duration

	// now is injectable for tests; defaults to time.Now.
	now func() time.Time
}

// ReconcilerConfig carries the dependencies the ignition-payload-controller wires into a Reconciler.
type ReconcilerConfig struct {
	Client client.Client
	// APIReader is an uncached reader (mgr.GetAPIReader()); see Reconciler.APIReader.
	APIReader              client.Reader
	Store                  payloadstore.PayloadStore
	Provider               ignserver.IgnitionProvider
	ReleaseProvider        releaseinfo.Provider
	Minter                 TokenMinter
	Namespace              string
	IgnitionCACert         []byte
	IgnitionServerEndpoint string
	TokenTTL               time.Duration
}

// NewReconciler builds a payload-controller Reconciler from its dependencies. It is the exported
// entry point for the ignition-payload-controller command.
func NewReconciler(cfg ReconcilerConfig) *Reconciler {
	return &Reconciler{
		Client:                 cfg.Client,
		APIReader:              cfg.APIReader,
		Store:                  cfg.Store,
		Generator:              &payloadGenerator{store: cfg.Store, provider: cfg.Provider},
		Minter:                 cfg.Minter,
		ReleaseProvider:        cfg.ReleaseProvider,
		Namespace:              cfg.Namespace,
		IgnitionCACert:         cfg.IgnitionCACert,
		IgnitionServerEndpoint: cfg.IgnitionServerEndpoint,
		TokenTTL:               cfg.TokenTTL,
	}
}

// Reconcile runs in a fixed order:
//
//  1. Read the CR uncached (APIReader), so every decision below is made on committed status.
//  2. Teardown / finalizer.
//  3. Reclaim, independent of the generation inputs: sweep every generation below the committed
//     retention floor (sweepOrphans), then commit a higher floor once the consumer's watermark has
//     moved (advanceFloor). Reclaim never waits on a healthy config, and a generation is freed only by
//     a reconcile whose authoritative read already has it below the floor — so a just-retired
//     generation is freed by the next reconcile, which the commit's own watch event drives.
//  4. Re-issue the tokens of every retained generation that are past half their TTL. This needs no
//     inputs, so it runs even when another step fails.
//  5. Read inputs, validate, hash. A failure records PayloadGenerated=False with the spec generation
//     it processed (so a consumer gated on observedGeneration can still write the fix) and stops.
//  6. While spec.reconciliation is RolloutsPaused and the rollout inputs changed: stop (the tokens were already
//     re-issued). Otherwise rebaseline, rollout (prepare -> commit), or refresh (repair -> commit).
//
// Steps 3, 4, and 5-6 each run whatever the others return; their errors are returned together. A
// reconcile that ends without an error is requeued within tokenRefreshInterval, so the tokens are
// renewed on time even when no event arrives.
//
// Every status commit goes through commitStatus, which re-reads the CR uncached and guards the
// mutation against the generation this reconcile decided on.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	cr := &hyperv1.IgnitionPayload{}
	if err := r.APIReader.Get(ctx, req.NamespacedName, cr); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	owner := payloadstore.OwnerRef{Namespace: cr.Namespace, Name: cr.Name}

	// Teardown: free every remaining store entry for the CR, then drop the finalizer. The authored
	// userData Secrets are CR-owned and cascade-delete once the CR is gone.
	if !cr.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(cr, storeCleanupFinalizer) {
			if err := r.freeAllGenerations(ctx, owner); err != nil {
				return ctrl.Result{}, err
			}
			controllerutil.RemoveFinalizer(cr, storeCleanupFinalizer)
			if err := r.Update(ctx, cr); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}

	// Ensure the store-cleanup finalizer is present before we write anything to the store.
	if !controllerutil.ContainsFinalizer(cr, storeCleanupFinalizer) {
		controllerutil.AddFinalizer(cr, storeCleanupFinalizer)
		if err := r.Update(ctx, cr); err != nil {
			return ctrl.Result{}, err
		}
	}

	// committedGen is the status.current generation this reconcile decides on; commitStatus refuses to
	// apply a mutation against any other.
	committedGen := cr.Status.Current.RolloutGeneration

	// Reclaim, token renewal, and generation are independent: each runs whatever the others return,
	// and their errors are returned together so the reconcile requeues. Reclaim runs first, before
	// (and regardless of) the generation inputs; a reclaim failure (for example a store entry that
	// refuses deletion) only leaves unadvertised generations in place, so it must not stop the tokens
	// of retained generations from being renewed or a rollout from being generated. The floor is
	// raised even when the sweep fails: raising it does not depend on the sweep, which the next
	// reconcile retries.
	sweepErr := r.sweepOrphans(ctx, owner, cr)
	floorErr := r.advanceFloor(ctx, cr, committedGen)
	// Keep every retained generation's token fresh before anything that can fail on an input (a
	// missing ConfigMap, an invalid config, a paused CR): re-issuing needs none of the inputs, and a
	// token must never expire because another step keeps failing.
	currentUserDataReady, tokenErr := r.reissueRetainedTokens(ctx, cr, owner)
	// observedGen is the spec generation that generate processes, recorded as PayloadGenerated's
	// observedGeneration so consumers can tell whether status.current reflects their latest spec. It
	// is captured after reclaim, whose floor commit can re-read a newer spec into cr, so it is the
	// spec generate reads; it is not read from cr inside a later status commit, whose re-read may
	// carry a newer spec this reconcile never rendered.
	observedGen := cr.Generation
	// Generation decides on committedGen. If the floor commit's re-read found status.current already
	// past it (another writer committed in between), skip generation: a refresh would re-render
	// committedGen — now a retained, non-current generation — from the newer inputs. The floor commit
	// returned that as an error, so the reconcile requeues and re-decides on the newer status.
	var result ctrl.Result
	var err error
	if cr.Status.Current.RolloutGeneration == committedGen {
		result, err = r.generate(ctx, cr, owner, committedGen, observedGen, currentUserDataReady)
	}
	err = errors.Join(sweepErr, floorErr, tokenErr, err)
	// However generation ended (an invalid config, a spec changed at commit, ...), the next token
	// renewal is never more than half a TTL away. An error already requeues with backoff.
	if err == nil && cr.Status.Current.RolloutGeneration > 0 &&
		(result.RequeueAfter == 0 || result.RequeueAfter > r.tokenRefreshInterval()) {
		result.RequeueAfter = r.tokenRefreshInterval()
	}
	return result, err
}

// generate reads and validates the inputs the CR names and then rebaselines, rolls out, or refreshes
// (steps 5 and 6 of Reconcile).
// currentUserDataReady reports whether token renewal ensured the current generation's userData
// Secret earlier in the reconcile.
func (r *Reconciler) generate(ctx context.Context, cr *hyperv1.IgnitionPayload, owner payloadstore.OwnerRef, committedGen, observedGen int64, currentUserDataReady bool) (ctrl.Result, error) {
	// Read the credential/global-config inputs the CR names. Read failures are transient (the
	// referenced object may not exist yet) and requeue.
	inputs, err := r.readInputs(ctx, cr)
	if err != nil {
		return r.generationFailed(ctx, cr, observedGen, hyperv1.IgnitionPayloadInputsUnavailableReason, err)
	}

	// Validation gate: a manifest that fails defaulting/validation sets PayloadGenerated=False and
	// stops (no hash advance, no token, no rollout). A transient read error (e.g. a ConfigMap that
	// is briefly absent) is NOT a validation failure and requeues instead.
	resolved, err := resolveAndValidate(ctx, r.APIReader, r.Client, cr)
	if err != nil {
		var ve *validationError
		if errors.As(err, &ve) {
			return ctrl.Result{}, statuspatching.PatchStatusCondition(ctx, r.Client, cr, &cr.Status.Conditions, metav1.Condition{
				Type:               hyperv1.IgnitionPayloadPayloadGeneratedCondition,
				Status:             metav1.ConditionFalse,
				Reason:             hyperv1.IgnitionPayloadInvalidConfigReason,
				Message:            conditionMessage(err),
				ObservedGeneration: observedGen,
			})
		}
		return r.generationFailed(ctx, cr, observedGen, hyperv1.IgnitionPayloadInputsUnavailableReason, err)
	}

	// Resolve the release pullspec to its OCP version for the hashes, matching the deployed
	// ConfigGenerator.Hash() which keys on releaseImage.Version() (not the pullspec). A Lookup failure
	// is transient and requeues; it is not a config-validation failure.
	releaseImage, err := r.ReleaseProvider.Lookup(ctx, cr.Spec.ReleaseImage, inputs.pullSecret)
	if err != nil {
		return r.generationFailed(ctx, cr, observedGen, hyperv1.IgnitionPayloadInputsUnavailableReason, fmt.Errorf("failed to resolve release image %q: %w", cr.Spec.ReleaseImage, err))
	}

	// The full cluster-configuration gate hash (what CPO writes into the machine-config-server
	// ConfigMap) and the cloud-provider config hash come from the HostedControlPlane in this
	// namespace, matching exactly what CPO renders from so GetPayload's freshness gate passes. A
	// missing HCP is transient.
	hcp, err := r.getHostedControlPlane(ctx)
	if err != nil {
		return r.generationFailed(ctx, cr, observedGen, hyperv1.IgnitionPayloadInputsUnavailableReason, err)
	}
	hcConfigHash, err := backwardcompat.GetBackwardCompatibleConfigHash(hcp.Spec.Configuration)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to hash hosted cluster configuration: %w", err)
	}
	cloudConfigHash, err := r.cloudConfigHash(ctx, hcp)
	if err != nil {
		return r.generationFailed(ctx, cr, observedGen, hyperv1.IgnitionPayloadInputsUnavailableReason, err)
	}

	in := hashInputs{
		resolved:                resolved,
		releaseVersion:          releaseImage.Version(),
		pullSecretName:          cr.Spec.PullSecret.Name,
		pullSecretContent:       inputs.pullSecret,
		trustBundleName:         cr.Spec.AdditionalTrustBundle.Name,
		trustBundleContent:      inputs.trustBundle,
		osImageStream:           cr.Spec.OSImageStream.Name,
		additionalRolloutInputs: cr.Spec.AdditionalRolloutInputs,
		hcConfigHash:            hcConfigHash,
		cloudConfigHash:         cloudConfigHash,
	}
	identity := payloadIdentityHash(in)
	ro := rolloutHash(in)

	gen := genInputs{
		releaseImage:   cr.Spec.ReleaseImage,
		customConfig:   joinManifests(resolved),
		pullSecretHash: supportutil.HashSimple(inputs.pullSecret),
		// HashSimple formats its argument with %v, so it is type-sensitive: HashSimple([]byte(nil))
		// hashes "[]" while HashSimple("") hashes "". The MCO provider (LocalIgnitionProvider.GetPayload)
		// validates this against HashSimple(string(...)) of the fetched trust bundle — matching the
		// legacy token path, which hashed a string. Hash the string form so the two agree; otherwise an
		// empty (or any) trust bundle never matches and generation fails with "additionalTrustBundle
		// does not match hash". The pull secret is []byte on both sides, so it needs no conversion.
		trustBundleHash:     supportutil.HashSimple(string(inputs.trustBundle)),
		hcConfigurationHash: hcConfigHash,
		osImageStream:       cr.Spec.OSImageStream.Name,
		cloudConfigHash:     cloudConfigHash,
	}

	paused := cr.Spec.Reconciliation == hyperv1.IgnitionPayloadReconciliationRolloutsPaused

	// Rebaseline: if the stored formula version is older than the binary's, rewrite the stored
	// rollout hash to the new-formula value WITHOUT advancing rolloutGeneration. Serving identity
	// (rolloutGeneration, the store entry, the userData Secret, the node header) is keyed on the
	// generation, not the hash, so the rebaseline never orphans a live payload. It never runs while
	// paused, and its commit re-checks the authoritative re-read like the rollout commit does: the
	// inputs it hashed may be a consumer's partial or newer write, and recording their hash as the
	// baseline would swallow the rollout that write needs.
	if !paused && cr.Status.Current.RolloutGeneration > 0 && cr.Status.RolloutHashVersion < rolloutHashFormulaVersion {
		err := r.commitStatus(ctx, cr, committedGen, func() error {
			if cr.Spec.Reconciliation == hyperv1.IgnitionPayloadReconciliationRolloutsPaused || cr.Generation != observedGen {
				return errSpecChangedAtCommit
			}
			cr.Status.Current.RolloutHash = ro
			cr.Status.RolloutHashVersion = rolloutHashFormulaVersion
			return nil
		})
		if errors.Is(err, errSpecChangedAtCommit) {
			// The consumer's writes are spec changes, which trigger the reconcile that rebaselines (or
			// rolls out) from the current inputs.
			return ctrl.Result{}, nil
		}
		return ctrl.Result{RequeueAfter: r.tokenRefreshInterval()}, err
	}

	if cr.Status.Current.RolloutGeneration == 0 || ro != cr.Status.Current.RolloutHash ||
		cr.Status.RolloutHashVersion < rolloutHashFormulaVersion {
		if paused {
			return r.waitWhilePaused(ctx, cr, committedGen, observedGen)
		}
		return r.rollout(ctx, cr, owner, committedGen, observedGen, identity, ro, gen)
	}
	return r.refresh(ctx, cr, owner, committedGen, observedGen, identity, gen, currentUserDataReady)
}

// commitStatus applies mutate through statuspatching.PatchStatus, re-reading the CR through the
// APIReader (see uncachedGetClient) rather than the cache: PatchStatus re-reads into cr, and a cached
// re-read that lags the reconcile's authoritative read would put a stale spec into cr — which the
// rest of the reconcile then reads its inputs from — whenever the mutation turns out to be a no-op
// and PatchStatus returns without writing. The mutation is only valid against the status this
// reconcile decided on, identified by status.current == committedGen:
//
//   - re-read behind committedGen: cannot happen with an uncached re-read (status.current never
//     decreases), but is still treated as a Conflict so PatchStatus re-reads and retries rather than
//     mutating, and possibly silently skipping, a commit against an older status.
//   - re-read ahead of committedGen: another writer (e.g. an overlapping leader) committed since the
//     authoritative read. Abort; the next reconcile re-decides on the newer status.
func (r *Reconciler) commitStatus(ctx context.Context, cr *hyperv1.IgnitionPayload, committedGen int64, mutate func() error) error {
	return statuspatching.PatchStatus(ctx, uncachedGetClient{Client: r.Client, reader: r.APIReader}, cr, func() error {
		switch got := cr.Status.Current.RolloutGeneration; {
		case got < committedGen:
			return apierrors.NewConflict(hyperv1.GroupVersion.WithResource("ignitionpayloads").GroupResource(), cr.Name,
				fmt.Errorf("re-read status.current is generation %d, behind committed generation %d", got, committedGen))
		case got > committedGen:
			return fmt.Errorf("status.current advanced to generation %d concurrently (expected %d)", got, committedGen)
		}
		return mutate()
	})
}

// uncachedGetClient serves Get from an uncached reader and everything else (Status().Patch in
// particular) from the embedded client. It lets statuspatching.PatchStatus re-read authoritative
// state each attempt without changing its optimistic-lock and conflict-retry behavior.
type uncachedGetClient struct {
	client.Client
	reader client.Reader
}

func (c uncachedGetClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return c.reader.Get(ctx, key, obj, opts...)
}

// rollout advances rolloutGeneration as a prepare -> commit sequence, so no failure at any step leaves
// status naming a generation whose payload or userData Secret is gone:
//
//   - prepare: generate+store the new generation and author its userData Secret. Both are idempotent
//     and invisible until committed, so a render failure leaves every retained generation untouched
//     and servable (nodes booting on an older generation keep being served, and the draining MachineSet's
//     userData Secret survives).
//   - commit: a single guarded, optimistic-locked status patch sets the new current, raises the
//     retention floor if the cap requires it, and resets IgnitionReached. The guard (commitStatus)
//     ensures newGen is still committedGen+1, so a generation number is never bound to two rollout
//     identities. The commit re-checks the authoritative re-read and aborts if the consumer paused,
//     or changed the spec at all, after this reconcile read the CR: the optimistic lock turns any such
//     write into a conflict, so the re-read always sees it.
//
// Generations that fall below the committed floor are no longer advertised; the next reconcile's
// sweepOrphans frees them.
func (r *Reconciler) rollout(ctx context.Context, cr *hyperv1.IgnitionPayload, owner payloadstore.OwnerRef, committedGen, observedGen int64, identity, ro string, gen genInputs) (ctrl.Result, error) {
	newGen := committedGen + 1

	if _, err := r.Generator.ensurePayload(ctx, owner, newGen, identity, gen); err != nil {
		return r.generationFailed(ctx, cr, observedGen, hyperv1.IgnitionPayloadRenderFailedReason, err)
	}
	userDataName, err := r.ensureUserDataSecret(ctx, cr, owner, newGen)
	if err != nil {
		return r.generationFailed(ctx, cr, observedGen, hyperv1.IgnitionPayloadUserDataUnavailableReason, err)
	}
	current := hyperv1.PayloadReference{
		ConfigHash:        identity,
		RolloutHash:       ro,
		UserDataSecret:    hyperv1.SecretReference{Name: userDataName},
		RolloutGeneration: newGen,
	}
	if err := r.commitStatus(ctx, cr, committedGen, func() error {
		if cr.Spec.Reconciliation == hyperv1.IgnitionPayloadReconciliationRolloutsPaused || cr.Generation != observedGen {
			return errSpecChangedAtCommit
		}
		cr.Status.Current = current
		cr.Status.RolloutHashVersion = rolloutHashFormulaVersion
		setRetention(cr)
		apimeta.SetStatusCondition(&cr.Status.Conditions, metav1.Condition{
			Type: hyperv1.IgnitionPayloadIgnitionReachedCondition, Status: metav1.ConditionFalse,
			Reason: hyperv1.IgnitionPayloadNewGenerationReason, Message: "a new payload generation has not yet been reached by a node",
		})
		setPayloadGenerated(cr, observedGen)
		return nil
	}); err != nil {
		if errors.Is(err, errSpecChangedAtCommit) {
			// The prepared generation stays in the store above current and is reused (or replaced)
			// by the rollout that follows the consumer's writes.
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: r.tokenRefreshInterval()}, nil
}

// refresh is the Policy A path: the rollout hash is unchanged. It ensures the bytes behind the current
// generation match the payload identity (re-rendering in place on a management-side or
// credential-content change) and updates only configHash — never advancing rolloutGeneration. The
// retained generations' tokens are kept fresh earlier in Reconcile, for every reconcile.
//
// ensurePayload compares against the store's recorded hash, not status.configHash, so it also repairs
// a store entry that diverged from status (e.g. a late Put from an overlapping leader); when the store
// already matches it costs one store read and no render.
func (r *Reconciler) refresh(ctx context.Context, cr *hyperv1.IgnitionPayload, owner payloadstore.OwnerRef, committedGen, observedGen int64, identity string, gen genInputs, currentUserDataReady bool) (ctrl.Result, error) {
	if _, err := r.Generator.ensurePayload(ctx, owner, committedGen, identity, gen); err != nil {
		return r.generationFailed(ctx, cr, observedGen, hyperv1.IgnitionPayloadRenderFailedReason, err)
	}
	// The acknowledgment below points the consumer at the current generation's userData Secret, so it
	// must exist. Renewal earlier in the reconcile already ensured it unless it failed (renewal keeps
	// going when a Secret fails); only then retry here. Ensuring it again after a successful renewal
	// could read a cache that has not yet seen renewal's write and conflict.
	if !currentUserDataReady {
		if _, err := r.ensureUserDataSecret(ctx, cr, owner, committedGen); err != nil {
			return r.generationFailed(ctx, cr, observedGen, hyperv1.IgnitionPayloadUserDataUnavailableReason, err)
		}
	}
	// Update only configHash (rolloutGeneration is unchanged); the field-scoped optimistic patch
	// preserves a concurrent serving-tier IgnitionReached write.
	mutate := func(cr *hyperv1.IgnitionPayload) {
		cr.Status.Current.ConfigHash = identity
		setPayloadGenerated(cr, observedGen)
	}
	// Most reconciles of a CR whose rollout inputs did not change land here with nothing to record.
	// Skip the commit, and its uncached re-read, when the authoritative read already matches.
	desired := cr.DeepCopy()
	mutate(desired)
	if equality.Semantic.DeepEqual(desired.Status, cr.Status) {
		return ctrl.Result{RequeueAfter: r.tokenRefreshInterval()}, nil
	}
	if err := r.commitStatus(ctx, cr, committedGen, func() error {
		mutate(cr)
		return nil
	}); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: r.tokenRefreshInterval()}, nil
}

// reconcileInputs are the credential bytes the CR names, read from its namespace.
type reconcileInputs struct {
	pullSecret  []byte
	trustBundle []byte
}

// readInputs reads the pull-secret and trust-bundle the CR references. A
// read failure is transient (the referenced object may not exist yet) and bubbles up as a requeue.
func (r *Reconciler) readInputs(ctx context.Context, cr *hyperv1.IgnitionPayload) (reconcileInputs, error) {
	pullSecret, err := r.readSecretKey(ctx, cr.Namespace, cr.Spec.PullSecret.Name, corev1.DockerConfigJsonKey)
	if err != nil {
		return reconcileInputs{}, err
	}
	trustBundle, err := readConfigMapKey(ctx, r.Client, cr.Namespace, cr.Spec.AdditionalTrustBundle.Name, trustBundleKey)
	if err != nil {
		return reconcileInputs{}, err
	}
	return reconcileInputs{pullSecret: pullSecret, trustBundle: trustBundle}, nil
}

// waitWhilePaused handles a reconcile whose rollout inputs changed while the consumer has the CR
// paused. It neither rolls out nor refreshes: a refresh would re-render the current generation's bytes
// from rollout inputs that differ from the ones it was committed with, and those inputs may be a
// partial write. It reports PayloadGenerated=False (Paused) for the spec generation it saw. The
// retained generations' tokens are kept fresh earlier in Reconcile, so a long or stuck pause never lets
// a bootstrap token expire.
func (r *Reconciler) waitWhilePaused(ctx context.Context, cr *hyperv1.IgnitionPayload, committedGen, observedGen int64) (ctrl.Result, error) {
	if err := r.commitStatus(ctx, cr, committedGen, func() error {
		apimeta.SetStatusCondition(&cr.Status.Conditions, metav1.Condition{
			Type: hyperv1.IgnitionPayloadPayloadGeneratedCondition, Status: metav1.ConditionFalse, Reason: hyperv1.IgnitionPayloadPausedReason,
			Message:            "rollout inputs changed while spec.reconciliation is RolloutsPaused; waiting for the consumer to set it to Active",
			ObservedGeneration: observedGen,
		})
		return nil
	}); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: r.tokenRefreshInterval()}, nil
}

// reissueRetainedTokens keeps the userData Secret of every retained generation (oldest retained
// through current) fresh, so a future CAPI instance created from any MachineSet still referencing one
// of them boots with a valid token. A status without a floor keeps only current fresh. It starts with
// current, which new machines use, and attempts every generation even when one fails (for example a
// Secret of that name controlled by another owner), returning the failures together. currentReady
// reports whether the current generation's Secret was ensured.
func (r *Reconciler) reissueRetainedTokens(ctx context.Context, cr *hyperv1.IgnitionPayload, owner payloadstore.OwnerRef) (currentReady bool, err error) {
	current := cr.Status.Current.RolloutGeneration
	if current == 0 {
		return false, nil
	}
	oldest := cr.Status.OldestRetainedRolloutGeneration
	if oldest == 0 {
		oldest = current
	}
	var errs []error
	for g := current; g >= oldest; g-- {
		if _, err := r.ensureUserDataSecret(ctx, cr, owner, g); err != nil {
			errs = append(errs, fmt.Errorf("failed to re-issue the token for generation %d: %w", g, err))
		} else if g == current {
			currentReady = true
		}
	}
	return currentReady, errors.Join(errs...)
}

// generationFailed records PayloadGenerated=False with reason for a failure to generate the payload
// for the spec generation this reconcile processed, then returns err so the reconcile requeues. It
// covers input failures (InputsUnavailable: a referenced object that does not exist yet, a release
// lookup failure, a missing HostedControlPlane), render failures (RenderFailed: the MCO rejects
// content validation accepted), and a new generation's userData Secret that cannot be written
// (UserDataUnavailable). Recording the observed generation lets a consumer that gates its
// writes on observedGeneration write the spec that fixes the failure (e.g. one that drops a reference
// to a deleted ConfigMap, or corrects a config the render rejects); status.current is left untouched
// and stays servable.
func (r *Reconciler) generationFailed(ctx context.Context, cr *hyperv1.IgnitionPayload, observedGen int64, reason string, err error) (ctrl.Result, error) {
	if patchErr := statuspatching.PatchStatusCondition(ctx, r.Client, cr, &cr.Status.Conditions, metav1.Condition{
		Type:               hyperv1.IgnitionPayloadPayloadGeneratedCondition,
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            conditionMessage(err),
		ObservedGeneration: observedGen,
	}); patchErr != nil {
		return ctrl.Result{}, errors.Join(err, patchErr)
	}
	return ctrl.Result{}, err
}

// maxConditionMessageLength bounds a PayloadGenerated failure message, well below the API's 32768
// character limit for a condition message: a render failure can carry a subprocess's full output,
// and a message over the limit would make the API reject the patch, leaving the failure — and the
// spec generation it was processed for — unacknowledged.
const maxConditionMessageLength = 4096

// conditionMessage returns err's text bounded to maxConditionMessageLength characters. The
// reconcile still returns the full error, so the controller logs it in full.
func conditionMessage(err error) string {
	const suffix = "... (truncated; see the ignition-payload-controller logs for the full error)"
	msg := []rune(err.Error())
	if len(msg) <= maxConditionMessageLength {
		return string(msg)
	}
	return string(msg[:maxConditionMessageLength-len([]rune(suffix))]) + suffix
}

// retainedFloor returns the lowest generation to retain for a CR whose current generation is
// current: everything above the consumer's watermark, but at most retentionCap generations, and never
// above current.
func retainedFloor(retired, current int64) int64 {
	floor := max(retired+1, current-retentionCap+1)
	return min(max(floor, 1), current)
}

// setRetention raises status.oldestRetainedRolloutGeneration to the floor the watermark and cap
// require for status.current, never lowering it (a stale watermark read by an overlapping leader
// cannot move it back), and sets RetentionLimitExceeded: True while the cap holds the floor above the
// watermark, i.e. generations the consumer has not released have been (or are about to be) freed.
func setRetention(cr *hyperv1.IgnitionPayload) {
	current := cr.Status.Current.RolloutGeneration
	if current == 0 {
		return
	}
	cr.Status.OldestRetainedRolloutGeneration = max(cr.Status.OldestRetainedRolloutGeneration,
		retainedFloor(cr.Spec.RetiredRolloutGeneration, current))
	cond := metav1.Condition{
		Type: hyperv1.IgnitionPayloadRetentionLimitExceededCondition, Status: metav1.ConditionFalse,
		Reason: hyperv1.AsExpectedReason, Message: "every generation above retiredRolloutGeneration is retained",
	}
	if cr.Status.OldestRetainedRolloutGeneration > cr.Spec.RetiredRolloutGeneration+1 {
		cond.Status = metav1.ConditionTrue
		cond.Reason = hyperv1.IgnitionPayloadRetentionCapExceededReason
		cond.Message = fmt.Sprintf("more than %d generations are above retiredRolloutGeneration %d; generations below %d are no longer retained",
			retentionCap, cr.Spec.RetiredRolloutGeneration, cr.Status.OldestRetainedRolloutGeneration)
	}
	apimeta.SetStatusCondition(&cr.Status.Conditions, cond)
}

// advanceFloor commits a higher retention floor once the consumer's watermark has moved (or records
// the floor for a status that has none yet). Like rollout it is commit-first: it only raises the
// floor; the next reconcile's sweepOrphans frees the released payloads and userData Secrets, so status
// never names a generation that has already been deleted.
func (r *Reconciler) advanceFloor(ctx context.Context, cr *hyperv1.IgnitionPayload, committedGen int64) error {
	if committedGen == 0 {
		return nil
	}
	desired := cr.DeepCopy()
	setRetention(desired)
	if equality.Semantic.DeepEqual(desired.Status, cr.Status) {
		return nil
	}
	return r.commitStatus(ctx, cr, committedGen, func() error {
		setRetention(cr)
		return nil
	})
}

func setPayloadGenerated(cr *hyperv1.IgnitionPayload, observedGen int64) {
	apimeta.SetStatusCondition(&cr.Status.Conditions, metav1.Condition{
		Type: hyperv1.IgnitionPayloadPayloadGeneratedCondition, Status: metav1.ConditionTrue, Reason: hyperv1.AsExpectedReason,
		Message: "payload generated for the current config", ObservedGeneration: observedGen,
	})
}

// freeAllGenerations deletes every store entry owned by owner.
func (r *Reconciler) freeAllGenerations(ctx context.Context, owner payloadstore.OwnerRef) error {
	gens, err := r.Store.ListByOwner(ctx, owner)
	if err != nil {
		return err
	}
	for _, g := range gens {
		if err := r.Store.Delete(ctx, owner, g); err != nil {
			return err
		}
	}
	return nil
}

// sweepOrphans is the reclaim step, run once at the start of every reconcile against the
// authoritative read: it deletes every store entry for owner and every CR-controlled userData Secret
// whose generation committed status no longer needs (see reclaimable). It is the only place
// generations are freed outside teardown, so eviction (rollout), retirement, and abandoned generations
// are all reclaimed the same way, and always by a reconcile whose committed status has already
// stopped naming them. It is level-triggered, single-active (the manager is leader-elected), and
// scoped to the one CR being reconciled.
func (r *Reconciler) sweepOrphans(ctx context.Context, owner payloadstore.OwnerRef, cr *hyperv1.IgnitionPayload) error {
	if err := r.sweepOrphanedUserDataSecrets(ctx, cr); err != nil {
		return err
	}
	gens, err := r.Store.ListByOwner(ctx, owner)
	if err != nil {
		return err
	}
	for _, g := range gens {
		if reclaimable(cr, g) {
			if err := r.Store.Delete(ctx, owner, g); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *Reconciler) tokenTTL() time.Duration {
	if r.TokenTTL > 0 {
		return r.TokenTTL
	}
	return defaultTokenTTL
}

// tokenRefreshInterval is how long the controller waits before re-reconciling to re-issue tokens; it
// is half the TTL so a token is always refreshed well before it expires.
func (r *Reconciler) tokenRefreshInterval() time.Duration {
	return r.tokenTTL() / 2
}

func (r *Reconciler) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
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

// getHostedControlPlane returns the single HostedControlPlane in the controller's namespace. Each
// PayloadController instance is scoped to one HCP namespace, so exactly one is expected; its absence
// is transient (requeue). Reading the in-namespace HCP keeps the generator consumer-agnostic — it is
// a namespace-level fact, not a back-reference to any one consumer's NodePool.
func (r *Reconciler) getHostedControlPlane(ctx context.Context) (*hyperv1.HostedControlPlane, error) {
	// Uncached: see Reconciler.APIReader.
	list := &hyperv1.HostedControlPlaneList{}
	if err := r.APIReader.List(ctx, list, client.InNamespace(r.Namespace)); err != nil {
		return nil, err
	}
	if len(list.Items) == 0 {
		return nil, fmt.Errorf("no HostedControlPlane found in namespace %q", r.Namespace)
	}
	return &list.Items[0], nil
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

func joinManifests(r ResolvedConfig) string {
	parts := make([]string, 0, 2)
	if r.RolloutManifests != "" {
		parts = append(parts, r.RolloutManifests)
	}
	if r.ManagementManifests != "" {
		parts = append(parts, r.ManagementManifests)
	}
	return strings.Join(parts, "\n---\n")
}

// ensureUserDataSecret creates-or-updates the CR-owned pointer-ignition userData Secret named
// <ignitionpayload-name>-<rolloutGeneration>. It mints a fresh token only when the Secret is missing
// or its token is past half its TTL, so re-issue never churns on every reconcile and never advances
// serving identity (the name, path, and header stay the same). It returns the Secret name.
func (r *Reconciler) ensureUserDataSecret(ctx context.Context, cr *hyperv1.IgnitionPayload, owner payloadstore.OwnerRef, rolloutGeneration int64) (string, error) {
	name := userDataSecretName(cr.Name, rolloutGeneration)
	secret := &corev1.Secret{}
	secret.Namespace = cr.Namespace
	secret.Name = name

	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, secret, func() error {
		if err := controllerutil.SetControllerReference(cr, secret, r.Scheme()); err != nil {
			return err
		}
		if secret.Annotations == nil {
			secret.Annotations = map[string]string{}
		}
		if r.tokenFresh(secret) && len(secret.Data[userDataValueKey]) > 0 {
			return nil
		}
		token, err := r.Minter.Mint(owner, r.tokenTTL())
		if err != nil {
			return err
		}
		value, err := marshalPointerIgnition(pointerIgnitionConfig(r.IgnitionCACert, token, r.IgnitionServerEndpoint, cr.Name, rolloutGeneration))
		if err != nil {
			return err
		}
		secret.Data = map[string][]byte{
			userDataDisableTemplatingKey: []byte(base64.StdEncoding.EncodeToString([]byte("true"))),
			userDataValueKey:             value,
		}
		secret.Annotations[tokenIssuedAtAnnotation] = r.clock().Format(time.RFC3339)
		return nil
	})
	if err != nil {
		return "", err
	}
	return name, nil
}

// tokenFresh reports whether the userData Secret's token was minted recently enough to not need
// re-issue yet (within the first half of its TTL).
func (r *Reconciler) tokenFresh(secret *corev1.Secret) bool {
	ts := secret.Annotations[tokenIssuedAtAnnotation]
	if ts == "" {
		return false
	}
	issued, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return false
	}
	return r.clock().Sub(issued) < r.tokenRefreshInterval()
}

// reclaimable reports whether generation g may be freed given committed status: only a generation
// below status.oldestRetainedRolloutGeneration. Every generation from the floor through current is
// advertised and kept. A generation above current is kept too: generations only increase and a
// rollout always prepares current+1, so anything above current is an uncommitted prepare that the next
// rollout reuses (skipping a re-render when its inputs match) or overwrites — at most one such
// generation can exist, so keeping it is bounded. A status without a floor frees nothing; the same
// reconcile's advanceFloor records one.
func reclaimable(cr *hyperv1.IgnitionPayload, g int64) bool {
	return g < cr.Status.OldestRetainedRolloutGeneration
}

// sweepOrphanedUserDataSecrets deletes the userData Secrets this CR controls whose generation is
// reclaimable. Ownership is matched by the controller reference (the CR's UID) rather than by name,
// since <name>-<generation> names of different CRs can overlap; the generation is parsed from the
// name, and a CR-controlled Secret that is not named <name>-<generation> is not a userData Secret this
// controller authored and is left alone. The List is served from the namespace cache; that is safe
// because the keep-set comes from committed status, so a lagging cache can only defer a deletion to
// the next reconcile, never delete a referenced Secret.
func (r *Reconciler) sweepOrphanedUserDataSecrets(ctx context.Context, cr *hyperv1.IgnitionPayload) error {
	secrets := &corev1.SecretList{}
	if err := r.List(ctx, secrets, client.InNamespace(cr.Namespace)); err != nil {
		return err
	}
	for i := range secrets.Items {
		secret := &secrets.Items[i]
		if !metav1.IsControlledBy(secret, cr) {
			continue
		}
		g, ok := userDataSecretGeneration(cr.Name, secret.Name)
		if !ok || !reclaimable(cr, g) {
			continue
		}
		if err := r.Delete(ctx, secret); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// userDataSecretGeneration is the inverse of userDataSecretName: it parses the rollout generation from
// a <payloadName>-<generation> Secret name.
func userDataSecretGeneration(payloadName, secretName string) (int64, bool) {
	suffix, ok := strings.CutPrefix(secretName, payloadName+"-")
	if !ok {
		return 0, false
	}
	g, err := strconv.ParseInt(suffix, 10, 64)
	if err != nil || g <= 0 {
		return 0, false
	}
	return g, true
}

func userDataSecretName(payloadName string, rolloutGeneration int64) string {
	return payloadName + "-" + strconv.FormatInt(rolloutGeneration, 10)
}
