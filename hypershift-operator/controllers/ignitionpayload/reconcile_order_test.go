package ignitionpayload

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	payloadstore "github.com/openshift/hypershift/support/ignitionpayload"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// TestReconciler_OrderOfOperations covers the reconcile ordering contract:
//   - status decisions are made on an authoritative (uncached) read of the CR;
//   - reclaim (sweep + floor advance) runs first, independent of the generation inputs;
//   - the sweep keeps every generation from the committed floor up, including anything above current
//     (uncommitted), and frees the rest;
//   - the committed floor never decreases, even when a commit re-reads a floor another leader raised;
//   - every status commit re-reads uncached, so a lagging informer never feeds a commit or the rest of
//     the reconcile, and is guarded against a re-read ahead of the generation the reconcile decided on
//     (concurrent commit: aborted);
//   - the refresh path repairs a stored current payload that diverges from status.
func TestReconciler_OrderOfOperations(t *testing.T) {
	t.Run("When the rollout config reverts while the informer lags, it should not reclaim the committed current generation", scenarioStaleRevertKeepsCurrent)
	t.Run("When the rollout config changes while the informer lags, it should not overwrite the committed current generation", scenarioStaleRolloutKeepsCurrent)
	t.Run("When a floor advance is committed while the informer lags, it should still raise the floor", scenarioStaleRetireStillCommits)
	t.Run("When status.current advanced concurrently, it should abort the commit without overwriting it", scenarioConcurrentAdvanceAborts)
	t.Run("When the config inputs are unavailable, it should still raise the floor and reclaim below it", scenarioReclaimIndependentOfInputs)
	t.Run("When the committed floor is above the computed one, it should not lower it", scenarioFloorNeverDecreases)
	t.Run("When an input is missing, it should still re-issue the retained generations' tokens", scenarioTokensReissuedDespiteMissingInput)
	t.Run("When one retained generation's Secret cannot be written, it should still renew the others and keep generating", scenarioTokenFailureDoesNotBlock)
	t.Run("When the spec changed after the reconcile read it, it should abort the rollout commit and reuse the prepared generation", scenarioSpecChangedAtCommitAborts)
	t.Run("When an interrupted rollout left the next generation uncommitted, it should keep it and reuse it without re-rendering", scenarioUncommittedNextGenerationReused)
	t.Run("When a generation is below the floor, it should reclaim its payload and only CR-controlled generation Secrets", scenarioReclaimBelowCurrent)
	t.Run("When the stored current payload diverges from status, it should re-render it", scenarioRefreshRepairsDivergedStore)
	t.Run("When the informer lags a spec that also moves the watermark, it should generate from the authoritative spec", scenarioFloorCommitKeepsAuthoritativeSpec)
	t.Run("When reclaiming a released generation fails, it should still renew the retained tokens and keep generating", scenarioReclaimFailureDoesNotBlock)
	t.Run("When nothing changed, it should not commit status", scenarioSteadyStateSkipsCommit)
	t.Run("When the config is invalid, it should still requeue for the next token renewal", scenarioInvalidConfigRequeuesForTokens)
	t.Run("When the floor commit finds status.current advanced, it should not re-render the generation it decided on", scenarioAdvancedAtFloorCommitSkipsGeneration)
	t.Run("When raising the floor keeps failing, it should still renew the generations the committed floor retains", scenarioFailedFloorCommitKeepsRenewing)
	t.Run("When the floor commit re-reads a newer spec, it should acknowledge the spec it generates from", scenarioFloorCommitNewerSpecAcknowledged)
	t.Run("When renewal re-issued the current token and the cache has not seen it, it should still acknowledge a refresh", scenarioRenewedCurrentSecretNotReensured)
}

func scenarioRenewedCurrentSecretNotReensured(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	r, c, _ := newTestReconciler(t, coreObjs()...)
	now := time.Now()
	r.now = func() time.Time { return now }
	reconcileCR(t, r) // gen 1

	// The cache keeps serving generation 1's Secret as it was before this reconcile's renewal.
	stale := &corev1.Secret{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: testNS, Name: "np-1-1"}, stale)).To(Succeed())
	r.Client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, wc client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if secret, ok := obj.(*corev1.Secret); ok && key.Name == "np-1-1" {
				stale.DeepCopyInto(secret)
				return nil
			}
			return wc.Get(ctx, key, obj, opts...)
		},
	})
	now = now.Add(r.tokenTTL())                    // the current token is past its re-issue point
	updateCM(t, c, "haproxy", mc("00-haproxy-v2")) // management-only: refresh path
	reconcileCR(t, r)

	cr := getCR(t, c)
	g.Expect(apimeta.IsStatusConditionTrue(cr.Status.Conditions, hyperv1.IgnitionPayloadPayloadGeneratedCondition)).To(BeTrue(), "the refresh is acknowledged")
	renewed := &corev1.Secret{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: testNS, Name: "np-1-1"}, renewed)).To(Succeed())
	g.Expect(renewed.Annotations[tokenIssuedAtAnnotation]).To(Equal(now.Format(time.RFC3339)), "the current token is renewed")
}

func scenarioFloorCommitNewerSpecAcknowledged(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	r, c, _ := newTestReconciler(t, coreObjs()...)
	reconcileCR(t, r) // gen 1
	updateCM(t, c, "user-a", mc("00-user-a-v2"))
	reconcileCR(t, r) // gen 2, floor 1

	cr := getCR(t, c)
	cr.Spec.RetiredRolloutGeneration = 1 // the floor is committed
	g.Expect(c.Update(ctx, cr)).To(Succeed())
	readGen := getCR(t, c).Generation

	// Between the reconcile's read and the floor commit's re-read, the consumer writes a newer spec
	// that references a missing ConfigMap.
	reads := 0
	r.APIReader = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, wc client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*hyperv1.IgnitionPayload); ok {
				if reads++; reads == 2 {
					newer := &hyperv1.IgnitionPayload{}
					g.Expect(wc.Get(ctx, key, newer)).To(Succeed())
					newer.Generation = readGen + 1
					newer.Spec.RolloutConfigMaps = append(newer.Spec.RolloutConfigMaps, hyperv1.ConfigMapReference{Name: "missing"})
					g.Expect(wc.Update(ctx, newer)).To(Succeed())
				}
			}
			return wc.Get(ctx, key, obj, opts...)
		},
	})
	g.Expect(reconcileErr(r)).To(HaveOccurred(), "the missing ConfigMap requeues")

	cr = getCR(t, c)
	cond := apimeta.FindStatusCondition(cr.Status.Conditions, hyperv1.IgnitionPayloadPayloadGeneratedCondition)
	g.Expect(cond).ToNot(BeNil())
	g.Expect(cond.Reason).To(Equal("InputsUnavailable"))
	g.Expect(cond.ObservedGeneration).To(Equal(readGen+1), "the failure is acknowledged for the spec it was read from")
}

func scenarioAdvancedAtFloorCommitSkipsGeneration(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	r, c, fp := newTestReconciler(t, coreObjs()...)
	reconcileCR(t, r) // gen 1
	updateCM(t, c, "user-a", mc("00-user-a-v2"))
	reconcileCR(t, r) // gen 2, floor 1
	_, gen2Hash, err := r.Store.Get(ctx, testOwner, 2)
	g.Expect(err).ToNot(HaveOccurred())
	rendersBefore := fp.calls

	// The watermark moves (so the floor is committed) and a management-only input changes (so a
	// refresh of the decided-on generation would re-render it). The floor commit's re-read shows
	// another writer already committed generation 3 with the same rollout hash.
	cr := getCR(t, c)
	cr.Spec.RetiredRolloutGeneration = 1
	g.Expect(c.Update(ctx, cr)).To(Succeed())
	updateCM(t, c, "haproxy", mc("00-haproxy-v2"))
	commitTimeView(t, r, c, func(live *hyperv1.IgnitionPayload) *hyperv1.IgnitionPayload {
		live.Status.Current.RolloutGeneration++
		return live
	})
	g.Expect(reconcileErr(r)).To(HaveOccurred(), "the concurrent commit requeues")

	_, hash, err := r.Store.Get(ctx, testOwner, 2)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(hash).To(Equal(gen2Hash), "generation 2's bytes are not re-rendered from the newer inputs")
	g.Expect(fp.calls).To(Equal(rendersBefore))
}

func scenarioFailedFloorCommitKeepsRenewing(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	r, c, _ := newTestReconciler(t, coreObjs()...)
	now := time.Now()
	r.now = func() time.Time { return now }
	reconcileCR(t, r) // gen 1
	updateCM(t, c, "user-a", mc("00-user-a-v2"))
	reconcileCR(t, r) // gen 2, floor 1

	cr := getCR(t, c)
	cr.Spec.RetiredRolloutGeneration = 1
	g.Expect(c.Update(ctx, cr)).To(Succeed())
	// Every status patch fails, so the floor stays at 1 and generation 1 stays advertised.
	r.Client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
			return errors.New("apiserver unavailable")
		},
	})
	now = now.Add(r.tokenTTL()) // every token is past its re-issue point
	g.Expect(reconcileErr(r)).To(MatchError(ContainSubstring("apiserver unavailable")))

	g.Expect(getCR(t, c).Status.OldestRetainedRolloutGeneration).To(Equal(int64(1)))
	gen1 := &corev1.Secret{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: testNS, Name: "np-1-1"}, gen1)).To(Succeed())
	g.Expect(gen1.Annotations[tokenIssuedAtAnnotation]).To(Equal(now.Format(time.RFC3339)), "generation 1's token is renewed while it is still advertised")
	g.Expect(storedGens(t, r)).To(ContainElement(int64(1)), "generation 1's payload is kept while it is still advertised")
}

func scenarioFloorCommitKeepsAuthoritativeSpec(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	r, c, _ := newTestReconciler(t, append(coreObjs(), cfgMap(testNS, "user-b", mc("00-user-b")))...)
	reconcileCR(t, r) // gen 1
	updateCM(t, c, "user-a", mc("00-user-a-v2"))
	reconcileCR(t, r) // gen 2, floor 1
	afterGen2 := getCR(t, c)

	// The consumer releases generation 1 and swaps a rollout input in one spec write. The informer has
	// not seen it: a floor commit whose re-read came from the cache would be a no-op against the stale
	// watermark and leave the stale spec (user-a) for generation to read.
	cr := getCR(t, c)
	cr.Spec.RetiredRolloutGeneration = 1
	cr.Spec.RolloutConfigMaps = []hyperv1.ConfigMapReference{{Name: "user-b"}, {Name: "core-fips"}}
	g.Expect(c.Update(ctx, cr)).To(Succeed())
	cachedView(t, r, c, staleFor(100, afterGen2))
	reconcileCR(t, r)

	cr = getCR(t, c)
	g.Expect(cr.Status.OldestRetainedRolloutGeneration).To(Equal(int64(2)), "the floor is raised")
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(3)), "the swapped input rolls out in the same reconcile")
	cond := apimeta.FindStatusCondition(cr.Status.Conditions, hyperv1.IgnitionPayloadPayloadGeneratedCondition)
	g.Expect(cond).ToNot(BeNil())
	g.Expect(cond.ObservedGeneration).To(Equal(cr.Generation))
}

// failingDeleteStore is a PayloadStore whose Delete always fails.
type failingDeleteStore struct {
	payloadstore.PayloadStore
}

func (failingDeleteStore) Delete(context.Context, payloadstore.OwnerRef, int64) error {
	return errors.New("delete refused")
}

func scenarioReclaimFailureDoesNotBlock(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	r, c, _ := newTestReconciler(t, coreObjs()...)
	now := time.Now()
	r.now = func() time.Time { return now }
	reconcileCR(t, r) // gen 1
	updateCM(t, c, "user-a", mc("00-user-a-v2"))
	reconcileCR(t, r) // gen 2, floor 1

	cr := getCR(t, c)
	cr.Spec.RetiredRolloutGeneration = 1
	g.Expect(c.Update(ctx, cr)).To(Succeed())
	reconcileCR(t, r) // floor 2 committed; generation 1 is freed by the next reconcile
	g.Expect(getCR(t, c).Status.OldestRetainedRolloutGeneration).To(Equal(int64(2)))

	// Freeing generation 1 now fails on every attempt.
	r.Store = failingDeleteStore{PayloadStore: r.Store}
	now = now.Add(r.tokenTTL()) // every token is past its re-issue point
	updateCM(t, c, "user-a", mc("00-user-a-v3"))
	g.Expect(reconcileErr(r)).To(MatchError(ContainSubstring("delete refused")), "the reclaim failure is reported, so the reconcile retries")

	gen2 := &corev1.Secret{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: testNS, Name: "np-1-2"}, gen2)).To(Succeed())
	g.Expect(gen2.Annotations[tokenIssuedAtAnnotation]).To(Equal(now.Format(time.RFC3339)), "generation 2's token is renewed despite the reclaim failure")
	g.Expect(getCR(t, c).Status.Current.RolloutGeneration).To(Equal(int64(3)), "the rollout still happens")
}

func scenarioSteadyStateSkipsCommit(t *testing.T) {
	g := NewWithT(t)
	r, c, _ := newTestReconciler(t, coreObjs()...)
	reconcileCR(t, r) // gen 1

	// Count IgnitionPayload reads on both the cached client and the APIReader.
	patches, crReads := 0, 0
	countCRReads := func(ctx context.Context, wc client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*hyperv1.IgnitionPayload); ok {
			crReads++
		}
		return wc.Get(ctx, key, obj, opts...)
	}
	r.Client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Get: countCRReads,
		SubResourcePatch: func(ctx context.Context, sc client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			patches++
			return sc.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})
	r.APIReader = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{Get: countCRReads})
	reconcileCR(t, r)
	g.Expect(patches).To(BeZero(), "nothing to record")
	g.Expect(crReads).To(Equal(1), "only the reconcile's authoritative read; no commit re-read")
}

func scenarioInvalidConfigRequeuesForTokens(t *testing.T) {
	g := NewWithT(t)
	r, c, _ := newTestReconciler(t, coreObjs()...)
	reconcileCR(t, r) // gen 1

	updateCM(t, c, "user-a", "apiVersion: v1\nkind: NotAThing\n")
	res, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKey{Namespace: testNS, Name: "np-1"}})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(apimeta.FindStatusCondition(getCR(t, c).Status.Conditions, hyperv1.IgnitionPayloadPayloadGeneratedCondition).Reason).To(Equal("InvalidConfig"))
	g.Expect(res.RequeueAfter).To(Equal(r.tokenRefreshInterval()), "the retained tokens are renewed on time while the config stays invalid")
}

var testOwner = payloadstore.OwnerRef{Namespace: testNS, Name: "np-1"}

func reconcileErr(r *Reconciler) error {
	_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKey{Namespace: testNS, Name: "np-1"}})
	return err
}

func storedGens(t *testing.T, r *Reconciler) []int64 {
	t.Helper()
	gens, err := r.Store.ListByOwner(context.Background(), testOwner)
	NewWithT(t).Expect(err).ToNot(HaveOccurred())
	return gens
}

// cachedView makes the reconciler's cached client serve view(call, live) for IgnitionPayload Gets,
// where call counts those Gets from 1 and live is the API's current object. A nil view passes through.
// The uncached APIReader stays the fake client itself, as in production.
func cachedView(t *testing.T, r *Reconciler, c client.Client, view func(call int, live *hyperv1.IgnitionPayload) *hyperv1.IgnitionPayload) {
	t.Helper()
	calls := 0
	r.Client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, wc client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			cr, ok := obj.(*hyperv1.IgnitionPayload)
			if !ok {
				return wc.Get(ctx, key, obj, opts...)
			}
			calls++
			live := &hyperv1.IgnitionPayload{}
			if err := wc.Get(ctx, key, live, opts...); err != nil {
				return err
			}
			if v := view(calls, live); v != nil {
				v.DeepCopyInto(cr)
				return nil
			}
			live.DeepCopyInto(cr)
			return nil
		},
	})
}

// commitTimeView makes every uncached IgnitionPayload re-read after the reconcile's first
// (authoritative) read serve view(live), where live is the API's current object: a write another
// actor (the consumer, an overlapping leader) made between the reconcile's read and its status
// commit, whose re-read goes through the APIReader. Reset with r.APIReader = c.
func commitTimeView(t *testing.T, r *Reconciler, c client.Client, view func(live *hyperv1.IgnitionPayload) *hyperv1.IgnitionPayload) {
	t.Helper()
	calls := 0
	r.APIReader = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, wc client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			cr, ok := obj.(*hyperv1.IgnitionPayload)
			if !ok {
				return wc.Get(ctx, key, obj, opts...)
			}
			if err := wc.Get(ctx, key, cr, opts...); err != nil {
				return err
			}
			if calls++; calls > 1 {
				view(cr.DeepCopy()).DeepCopyInto(cr)
			}
			return nil
		},
	})
}

// staleFor serves snapshot for the first n cached IgnitionPayload Gets, then catches up — an
// informer that lags the API for a bounded time, as it does in production.
func staleFor(n int, snapshot *hyperv1.IgnitionPayload) func(int, *hyperv1.IgnitionPayload) *hyperv1.IgnitionPayload {
	return func(call int, _ *hyperv1.IgnitionPayload) *hyperv1.IgnitionPayload {
		if call <= n {
			return snapshot
		}
		return nil
	}
}

// rollToThree drives the CR to generation 3 (user-a v1 -> v2 -> v3), returning the status snapshots
// observed after generations 1 and 2.
func rollToThree(t *testing.T, r *Reconciler, c client.Client) (afterGen1, afterGen2 *hyperv1.IgnitionPayload) {
	t.Helper()
	g := NewWithT(t)
	reconcileCR(t, r)
	afterGen1 = getCR(t, c)
	updateCM(t, c, "user-a", mc("00-user-a-v2"))
	reconcileCR(t, r)
	afterGen2 = getCR(t, c)
	updateCM(t, c, "user-a", mc("00-user-a-v3"))
	reconcileCR(t, r)
	g.Expect(getCR(t, c).Status.Current.RolloutGeneration).To(Equal(int64(3)))
	return afterGen1, afterGen2
}

func scenarioStaleRevertKeepsCurrent(t *testing.T) {
	g := NewWithT(t)
	r, c, _ := newTestReconciler(t, coreObjs()...)
	_, afterGen2 := rollToThree(t, r, c)
	cachedView(t, r, c, staleFor(2, afterGen2))

	// Revert to generation 2's rollout config. Against the stale view this is a no-op refresh of gen 2
	// whose sweep would reclaim gen 3; against the API it is a rollout to gen 4 superseding gen 3.
	updateCM(t, c, "user-a", mc("00-user-a-v2"))
	reconcileCR(t, r)

	cr := getCR(t, c)
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(4)))
	g.Expect(cr.Status.OldestRetainedRolloutGeneration).To(Equal(int64(1)))
	g.Expect(storedGens(t, r)).To(ContainElements(int64(3), int64(4)))
	g.Expect(userDataExists(t, c, "np-1-3")).To(BeTrue())
	g.Expect(userDataExists(t, c, "np-1-4")).To(BeTrue())
}

func scenarioStaleRolloutKeepsCurrent(t *testing.T) {
	g := NewWithT(t)
	r, c, _ := newTestReconciler(t, coreObjs()...)
	_, afterGen2 := rollToThree(t, r, c)
	_, gen3Hash, err := r.Store.Get(context.Background(), testOwner, 3)
	g.Expect(err).ToNot(HaveOccurred())
	cachedView(t, r, c, staleFor(2, afterGen2))

	// A new rollout config. Against the stale view the next generation is 3 again, so the generator
	// would overwrite the committed gen 3 entry with gen 4's content; it must allocate gen 4 instead.
	updateCM(t, c, "user-a", mc("00-user-a-v4"))
	reconcileCR(t, r)

	cr := getCR(t, c)
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(4)))
	g.Expect(cr.Status.OldestRetainedRolloutGeneration).To(Equal(int64(1)))
	_, hash, err := r.Store.Get(context.Background(), testOwner, 3)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(hash).To(Equal(gen3Hash), "committed generation 3 must not be overwritten")
}

func scenarioStaleRetireStillCommits(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	r, c, _ := newTestReconciler(t, coreObjs()...)
	reconcileCR(t, r) // gen 1
	afterGen1 := getCR(t, c)
	updateCM(t, c, "user-a", mc("00-user-a-v2"))
	reconcileCR(t, r) // gen 2, floor 1

	cr := getCR(t, c)
	cr.Spec.RetiredRolloutGeneration = 1
	g.Expect(c.Update(ctx, cr)).To(Succeed())

	// The cache still shows generation 1; the floor commit re-reads uncached, so it is applied to the
	// committed object, never to the stale one.
	cachedView(t, r, c, staleFor(2, afterGen1))
	reconcileCR(t, r)

	cr = getCR(t, c)
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(2)))
	g.Expect(cr.Status.OldestRetainedRolloutGeneration).To(Equal(int64(2)), "floor committed despite the lagging cache")
}

func scenarioConcurrentAdvanceAborts(t *testing.T) {
	g := NewWithT(t)
	r, c, _ := newTestReconciler(t, coreObjs()...)
	reconcileCR(t, r) // gen 1
	updateCM(t, c, "user-a", mc("00-user-a-v2"))
	reconcileCR(t, r) // gen 2, floor 1

	// Every commit-time re-read reports a status.current one generation past what this reconcile
	// decided on — another writer (e.g. an overlapping leader) committed in between.
	commitTimeView(t, r, c, func(live *hyperv1.IgnitionPayload) *hyperv1.IgnitionPayload {
		ahead := live.DeepCopy()
		ahead.Status.Current.RolloutGeneration = live.Status.Current.RolloutGeneration + 1
		return ahead
	})
	updateCM(t, c, "user-a", mc("00-user-a-v3"))
	g.Expect(reconcileErr(r)).To(HaveOccurred(), "the commit must abort, not overwrite the newer status")

	cr := getCR(t, c)
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(2)))
	g.Expect(cr.Status.OldestRetainedRolloutGeneration).To(Equal(int64(1)))
}

func scenarioReclaimIndependentOfInputs(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	r, c, _ := newTestReconciler(t, coreObjs()...)
	rollToThree(t, r, c) // current = 3, floor 1

	cr := getCR(t, c)
	cr.Spec.RetiredRolloutGeneration = 2
	g.Expect(c.Update(ctx, cr)).To(Succeed())
	// Break a generation input: a referenced rollout ConfigMap disappears.
	g.Expect(c.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "user-a"}})).To(Succeed())

	g.Expect(reconcileErr(r)).To(HaveOccurred(), "missing input still requeues")
	cr = getCR(t, c)
	g.Expect(cr.Status.OldestRetainedRolloutGeneration).To(Equal(int64(3)), "the floor advance does not wait on generation inputs")
	cond := apimeta.FindStatusCondition(cr.Status.Conditions, hyperv1.IgnitionPayloadPayloadGeneratedCondition)
	g.Expect(cond).ToNot(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("InputsUnavailable"))
	g.Expect(cond.ObservedGeneration).To(Equal(cr.Generation), "the failure is recorded for the spec it processed")

	// The next reconcile (driven in production by the floor commit's own watch event) reclaims the
	// released generations, still with the input broken.
	g.Expect(reconcileErr(r)).To(HaveOccurred())
	g.Expect(storedGens(t, r)).To(ConsistOf(int64(3)))
	g.Expect(userDataExists(t, c, "np-1-1")).To(BeFalse())
	g.Expect(userDataExists(t, c, "np-1-2")).To(BeFalse())
	g.Expect(userDataExists(t, c, "np-1-3")).To(BeTrue())
}

func scenarioFloorNeverDecreases(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	r, c, _ := newTestReconciler(t, coreObjs()...)
	reconcileCR(t, r) // gen 1
	updateCM(t, c, "user-a", mc("00-user-a-v2"))
	reconcileCR(t, r) // gen 2, floor 1

	// The committed floor is already 2 (e.g. another leader committed it from a watermark this
	// reconcile's computation does not reproduce). Recomputing from watermark 0 and cap K yields 1;
	// the rollout commit must keep 2.
	cr := getCR(t, c)
	cr.Status.OldestRetainedRolloutGeneration = 2
	g.Expect(c.Status().Update(ctx, cr)).To(Succeed())

	updateCM(t, c, "user-a", mc("00-user-a-v3"))
	reconcileCR(t, r)

	cr = getCR(t, c)
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(3)))
	g.Expect(cr.Status.OldestRetainedRolloutGeneration).To(Equal(int64(2)))
}

func scenarioTokensReissuedDespiteMissingInput(t *testing.T) {
	for _, paused := range []bool{false, true} {
		t.Run(fmt.Sprintf("paused=%t", paused), func(t *testing.T) {
			g := NewWithT(t)
			ctx := context.Background()
			r, c, _ := newTestReconciler(t, coreObjs()...)
			now := time.Now()
			r.now = func() time.Time { return now }
			reconcileCR(t, r) // gen 1
			updateCM(t, c, "user-a", mc("00-user-a-v2"))
			reconcileCR(t, r) // gen 2, gen 1 retained

			if paused {
				cr := getCR(t, c)
				cr.Spec.Reconciliation = hyperv1.IgnitionPayloadReconciliationRolloutsPaused
				g.Expect(c.Update(ctx, cr)).To(Succeed())
			}
			// A referenced rollout ConfigMap disappears, and every token is past its re-issue point.
			g.Expect(c.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "user-a"}})).To(Succeed())
			now = now.Add(r.tokenTTL())

			g.Expect(reconcileErr(r)).To(HaveOccurred(), "the missing input still fails the reconcile")
			for _, name := range []string{"np-1-1", "np-1-2"} {
				secret := &corev1.Secret{}
				g.Expect(c.Get(ctx, client.ObjectKey{Namespace: testNS, Name: name}, secret)).To(Succeed())
				g.Expect(secret.Annotations[tokenIssuedAtAnnotation]).To(Equal(now.Format(time.RFC3339)), "token for %s re-issued despite the missing input", name)
			}
		})
	}
}

func scenarioTokenFailureDoesNotBlock(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	r, c, _ := newTestReconciler(t, coreObjs()...)
	now := time.Now()
	r.now = func() time.Time { return now }
	reconcileCR(t, r) // gen 1
	updateCM(t, c, "user-a", mc("00-user-a-v2"))
	reconcileCR(t, r) // gen 2
	updateCM(t, c, "user-a", mc("00-user-a-v3"))
	reconcileCR(t, r) // gen 3; gens 1 and 2 retained

	// The middle generation's Secret is now controlled by someone else, so it can never be re-issued.
	// Renewal visits current first, so a writable generation on each side of it shows that one
	// failure stops neither the newer nor the older renewals.
	stuck := &corev1.Secret{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: testNS, Name: "np-1-2"}, stuck)).To(Succeed())
	stuck.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "other", UID: "other-uid", Controller: ptr.To(true)}}
	g.Expect(c.Update(ctx, stuck)).To(Succeed())

	now = now.Add(r.tokenTTL()) // every token is past its re-issue point
	updateCM(t, c, "user-a", mc("00-user-a-v4"))
	err := reconcileErr(r)
	g.Expect(err).To(MatchError(ContainSubstring("generation 2")), "the stuck Secret is reported, so the reconcile retries")

	for _, name := range []string{"np-1-3", "np-1-1"} {
		renewed := &corev1.Secret{}
		g.Expect(c.Get(ctx, client.ObjectKey{Namespace: testNS, Name: name}, renewed)).To(Succeed())
		g.Expect(renewed.Annotations[tokenIssuedAtAnnotation]).To(Equal(now.Format(time.RFC3339)), "%s's token is renewed despite generation 2", name)
	}
	g.Expect(getCR(t, c).Status.Current.RolloutGeneration).To(Equal(int64(4)), "the rollout still happens")
}

func scenarioSpecChangedAtCommitAborts(t *testing.T) {
	g := NewWithT(t)
	r, c, fp := newTestReconciler(t, coreObjs()...)
	reconcileCR(t, r) // gen 1

	// The reconcile's authoritative read is at the CR's current generation; every commit-time re-read
	// is one generation ahead and unpaused, as when a consumer pauses, writes its inputs, and unpauses
	// while this reconcile renders.
	commitTimeView(t, r, c, func(live *hyperv1.IgnitionPayload) *hyperv1.IgnitionPayload {
		live.Generation++
		return live
	})
	updateCM(t, c, "user-a", mc("00-user-a-v2"))
	g.Expect(reconcileErr(r)).ToNot(HaveOccurred(), "the abort is not an error: the consumer's writes trigger the next reconcile")
	g.Expect(getCR(t, c).Status.Current.RolloutGeneration).To(Equal(int64(1)), "commit aborted")
	g.Expect(storedGens(t, r)).To(ContainElement(int64(2)), "the prepared generation is kept above current")
	rendersAfterPrepare := fp.calls

	// The next reconcile reads the current spec and commits, reusing the prepared payload.
	r.APIReader = c
	reconcileCR(t, r)
	g.Expect(getCR(t, c).Status.Current.RolloutGeneration).To(Equal(int64(2)))
	g.Expect(fp.calls).To(Equal(rendersAfterPrepare))
}

func scenarioUncommittedNextGenerationReused(t *testing.T) {
	g := NewWithT(t)
	r, c, fp := newTestReconciler(t, coreObjs()...)
	reconcileCR(t, r) // gen 1

	// Interrupt a rollout to gen 2 between prepare and commit: the status patch fails once.
	failed := false
	r.Client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, sc client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if !failed {
				failed = true
				return errors.New("apiserver unavailable")
			}
			return sc.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})
	updateCM(t, c, "user-a", mc("00-user-a-v2"))
	g.Expect(reconcileErr(r)).To(MatchError(ContainSubstring("apiserver unavailable")))
	g.Expect(getCR(t, c).Status.Current.RolloutGeneration).To(Equal(int64(1)))
	rendersAfterPrepare := fp.calls

	// The config reverts, so the next reconcile is a plain refresh of gen 1. The uncommitted gen 2 sits
	// above current and must survive the sweep.
	updateCM(t, c, "user-a", mc("00-user-a"))
	reconcileCR(t, r)
	g.Expect(storedGens(t, r)).To(ContainElement(int64(2)), "uncommitted next generation kept")
	g.Expect(userDataExists(t, c, "np-1-2")).To(BeTrue(), "uncommitted next generation's userData kept")

	// The rollout comes back: gen 2 is reused as-is, with no second render.
	updateCM(t, c, "user-a", mc("00-user-a-v2"))
	reconcileCR(t, r)
	g.Expect(getCR(t, c).Status.Current.RolloutGeneration).To(Equal(int64(2)))
	g.Expect(fp.calls).To(Equal(rendersAfterPrepare), "the prepared payload is reused, not re-rendered")
}

func scenarioReclaimBelowCurrent(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	r, c, _ := newTestReconciler(t, coreObjs()...)
	rollToThree(t, r, c) // current = 3, floor 1
	cr := getCR(t, c)
	cr.Spec.RetiredRolloutGeneration = 1
	g.Expect(c.Update(ctx, cr)).To(Succeed())
	reconcileCR(t, r) // commits floor 2
	cr = getCR(t, c)
	g.Expect(cr.Status.OldestRetainedRolloutGeneration).To(Equal(int64(2)))

	// A CR-controlled Secret whose name is not <name>-<generation> is not a generation Secret the
	// generator authored; a Secret the CR does not control is never the generator's to delete.
	unparsable := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "np-1-extra"}}
	g.Expect(controllerutil.SetControllerReference(cr, unparsable, c.Scheme())).To(Succeed())
	g.Expect(c.Create(ctx, unparsable)).To(Succeed())
	unowned := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "np-1-0"}}
	g.Expect(c.Create(ctx, unowned)).To(Succeed())

	reconcileCR(t, r)
	g.Expect(storedGens(t, r)).To(ConsistOf(int64(2), int64(3)))
	g.Expect(userDataExists(t, c, "np-1-1")).To(BeFalse(), "generation below the floor reclaimed")
	g.Expect(userDataExists(t, c, "np-1-2")).To(BeTrue(), "retained generation kept")
	g.Expect(userDataExists(t, c, "np-1-3")).To(BeTrue(), "current kept")
	g.Expect(userDataExists(t, c, "np-1-extra")).To(BeTrue(), "non-generation Secret left alone")
	g.Expect(userDataExists(t, c, "np-1-0")).To(BeTrue(), "Secret not controlled by the CR left alone")
	g.Expect(userDataExists(t, c, "ps")).To(BeTrue(), "pull secret untouched")
}

func scenarioRefreshRepairsDivergedStore(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	r, c, fp := newTestReconciler(t, coreObjs()...)
	reconcileCR(t, r) // gen 1
	g.Expect(fp.calls).To(Equal(1))

	// The bytes behind gen 1 no longer match what status records (e.g. a losing writer's late Put).
	g.Expect(r.Store.Put(ctx, testOwner, 1, "diverged", []byte("stale-bytes"))).To(Succeed())

	reconcileCR(t, r)
	cr := getCR(t, c)
	payload, hash, err := r.Store.Get(ctx, testOwner, 1)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(hash).To(Equal(cr.Status.Current.ConfigHash))
	g.Expect(payload).To(Equal([]byte("PAYLOAD")))
	g.Expect(fp.calls).To(Equal(2), "the diverged payload is re-rendered")
}
