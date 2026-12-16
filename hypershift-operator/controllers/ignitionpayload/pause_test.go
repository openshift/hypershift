package ignitionpayload

import (
	"context"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// TestReconciler_Pause covers spec.reconciliation: the generator never commits a rollout while a
// consumer has the CR paused (so a partially written set of inputs is never published), keeps
// refreshing for unchanged rollout inputs, and keeps the retained generations' tokens fresh.
func TestReconciler_Pause(t *testing.T) {
	t.Run("When the rollout inputs change while paused, it should not roll out until unpaused", scenarioPausedHoldsRollout)
	t.Run("When only management inputs change while paused, it should refresh in place", scenarioPausedStillRefreshes)
	t.Run("When the consumer pauses after the reconcile read the CR, it should abort the commit and reuse the prepared generation", scenarioPausedAtCommitAborts)
	t.Run("When paused with an older rollout hash formula, it should not rebaseline", scenarioPausedSkipsRebaseline)
	t.Run("When the consumer pauses or changes the spec after the reconcile read it, it should abort the rebaseline commit", scenarioSpecChangedAtRebaselineAborts)
	t.Run("When paused with changed rollout inputs, it should keep re-issuing the retained tokens", scenarioPausedReissuesTokens)
	t.Run("When a consumer pass changes several rollout ConfigMaps under a pause, it should produce exactly one generation", scenarioPausedMultiConfigMapPassOneGeneration)
	t.Run("When paused before the first generation, it should not requeue until activated", scenarioPausedBeforeFirstGenerationDoesNotRequeue)
}

func setPaused(t *testing.T, c client.Client, paused bool) {
	t.Helper()
	cr := getCR(t, c)
	cr.Spec.Reconciliation = hyperv1.IgnitionPayloadReconciliationActive
	if paused {
		cr.Spec.Reconciliation = hyperv1.IgnitionPayloadReconciliationRolloutsPaused
	}
	NewWithT(t).Expect(c.Update(context.Background(), cr)).To(Succeed())
}

func scenarioPausedHoldsRollout(t *testing.T) {
	g := NewWithT(t)
	r, c, fp := newTestReconciler(t, coreObjs()...)
	reconcileCR(t, r) // gen 1
	g.Expect(fp.calls).To(Equal(1))

	setPaused(t, c, true)
	updateCM(t, c, "user-a", mc("00-user-a-v2"))
	reconcileCR(t, r)

	cr := getCR(t, c)
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(1)), "no rollout while paused")
	g.Expect(fp.calls).To(Equal(1), "no render while paused: the current payload is not re-rendered from changed rollout inputs")
	cond := apimeta.FindStatusCondition(cr.Status.Conditions, hyperv1.IgnitionPayloadPayloadGeneratedCondition)
	g.Expect(cond).ToNot(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("Paused"))
	g.Expect(cond.ObservedGeneration).To(Equal(cr.Generation))

	setPaused(t, c, false)
	reconcileCR(t, r)
	cr = getCR(t, c)
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(2)), "the unpause rolls out")
	g.Expect(apimeta.IsStatusConditionTrue(cr.Status.Conditions, hyperv1.IgnitionPayloadPayloadGeneratedCondition)).To(BeTrue())
}

func scenarioPausedStillRefreshes(t *testing.T) {
	g := NewWithT(t)
	r, c, fp := newTestReconciler(t, coreObjs()...)
	reconcileCR(t, r) // gen 1
	before := getCR(t, c).Status.Current.ConfigHash

	setPaused(t, c, true)
	updateCM(t, c, "haproxy", mc("00-haproxy-v2"))
	reconcileCR(t, r)

	cr := getCR(t, c)
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(1)))
	g.Expect(cr.Status.Current.ConfigHash).ToNot(Equal(before), "management-only change refreshed while paused")
	g.Expect(fp.calls).To(Equal(2))
}

func scenarioPausedAtCommitAborts(t *testing.T) {
	g := NewWithT(t)
	r, c, fp := newTestReconciler(t, coreObjs()...)
	reconcileCR(t, r) // gen 1

	// The reconcile's authoritative read sees the CR active; every commit-time re-read sees it paused,
	// as when the consumer pauses (then writes its ConfigMaps) while this reconcile renders.
	commitTimeView(t, r, c, func(live *hyperv1.IgnitionPayload) *hyperv1.IgnitionPayload {
		live.Spec.Reconciliation = hyperv1.IgnitionPayloadReconciliationRolloutsPaused
		return live
	})
	updateCM(t, c, "user-a", mc("00-user-a-v2"))
	reconcileCR(t, r)
	g.Expect(getCR(t, c).Status.Current.RolloutGeneration).To(Equal(int64(1)), "commit aborted")
	g.Expect(storedGens(t, r)).To(ContainElement(int64(2)), "the prepared generation is kept above current")
	rendersAfterPrepare := fp.calls

	// The pause clears: the next reconcile commits the prepared generation without re-rendering it.
	r.APIReader = c
	reconcileCR(t, r)
	g.Expect(getCR(t, c).Status.Current.RolloutGeneration).To(Equal(int64(2)))
	g.Expect(fp.calls).To(Equal(rendersAfterPrepare))
}

func scenarioPausedSkipsRebaseline(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	r, c, _ := newTestReconciler(t, coreObjs()...)
	reconcileCR(t, r) // gen 1

	cr := getCR(t, c)
	cr.Status.RolloutHashVersion = rolloutHashFormulaVersion - 1
	cr.Status.Current.RolloutHash = "0ld"
	g.Expect(c.Status().Update(ctx, cr)).To(Succeed())
	setPaused(t, c, true)

	reconcileCR(t, r)
	cr = getCR(t, c)
	g.Expect(cr.Status.RolloutHashVersion).To(Equal(rolloutHashFormulaVersion-1), "no rebaseline while paused")
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(1)))

	setPaused(t, c, false)
	reconcileCR(t, r)
	cr = getCR(t, c)
	g.Expect(cr.Status.RolloutHashVersion).To(Equal(rolloutHashFormulaVersion), "rebaselined once active")
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(1)), "the rebaseline does not roll")
}

func scenarioSpecChangedAtRebaselineAborts(t *testing.T) {
	for name, view := range map[string]func(live *hyperv1.IgnitionPayload){
		"paused": func(cr *hyperv1.IgnitionPayload) {
			cr.Spec.Reconciliation = hyperv1.IgnitionPayloadReconciliationRolloutsPaused
		},
		"generation ahead": func(cr *hyperv1.IgnitionPayload) { cr.Generation++ },
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := context.Background()
			r, c, _ := newTestReconciler(t, coreObjs()...)
			reconcileCR(t, r) // gen 1

			cr := getCR(t, c)
			cr.Status.RolloutHashVersion = rolloutHashFormulaVersion - 1
			cr.Status.Current.RolloutHash = "0ld"
			g.Expect(c.Status().Update(ctx, cr)).To(Succeed())

			// The reconcile's authoritative read is unpaused at the current generation; the
			// commit-time re-read shows the consumer's pause or completed write pass.
			commitTimeView(t, r, c, func(live *hyperv1.IgnitionPayload) *hyperv1.IgnitionPayload {
				view(live)
				return live
			})
			g.Expect(reconcileErr(r)).ToNot(HaveOccurred(), "the abort is not an error")
			cr = getCR(t, c)
			g.Expect(cr.Status.RolloutHashVersion).To(Equal(rolloutHashFormulaVersion-1), "no rebaseline from inputs the consumer may be rewriting")
			g.Expect(cr.Status.Current.RolloutHash).To(Equal("0ld"))

			// The next reconcile reads the current spec and rebaselines.
			r.APIReader = c
			reconcileCR(t, r)
			g.Expect(getCR(t, c).Status.RolloutHashVersion).To(Equal(rolloutHashFormulaVersion))
		})
	}
}

func scenarioPausedReissuesTokens(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	r, c, _ := newTestReconciler(t, coreObjs()...)
	now := time.Now()
	r.now = func() time.Time { return now }
	reconcileCR(t, r) // gen 1
	updateCM(t, c, "user-a", mc("00-user-a-v2"))
	reconcileCR(t, r) // gen 2, gen 1 retained

	setPaused(t, c, true)
	updateCM(t, c, "user-a", mc("00-user-a-v3"))
	now = now.Add(r.tokenTTL()) // past the re-issue point for every token
	reconcileCR(t, r)

	g.Expect(getCR(t, c).Status.Current.RolloutGeneration).To(Equal(int64(2)))
	for _, name := range []string{"np-1-1", "np-1-2"} {
		secret := &corev1.Secret{}
		g.Expect(c.Get(ctx, client.ObjectKey{Namespace: testNS, Name: name}, secret)).To(Succeed())
		g.Expect(secret.Annotations[tokenIssuedAtAnnotation]).To(Equal(now.Format(time.RFC3339)), "token for %s re-issued while paused", name)
	}
}

// scenarioPausedMultiConfigMapPassOneGeneration is the CNTRLPLANE-5117 acceptance scenario: a consumer
// write pass that changes two rollout ConfigMaps, with a generator reconcile between the writes,
// produces exactly one new generation because the pass is bracketed by a pause.
func scenarioPausedMultiConfigMapPassOneGeneration(t *testing.T) {
	g := NewWithT(t)
	r, c, _ := newTestReconciler(t, coreObjs()...)
	reconcileCR(t, r) // gen 1

	setPaused(t, c, true)
	updateCM(t, c, "user-a", mc("00-user-a-v2"))
	reconcileCR(t, r) // between the writes
	updateCM(t, c, "core-fips", mc("00-core-fips-v2"))
	reconcileCR(t, r)
	g.Expect(getCR(t, c).Status.Current.RolloutGeneration).To(Equal(int64(1)))

	setPaused(t, c, false)
	reconcileCR(t, r)
	reconcileCR(t, r)
	g.Expect(getCR(t, c).Status.Current.RolloutGeneration).To(Equal(int64(2)), "exactly one generation for the whole pass")
}

// scenarioPausedBeforeFirstGenerationDoesNotRequeue: a CR created paused has no generation and so no
// token to renew, so its reconcile schedules no token-refresh requeue; activating it (a spec change,
// which triggers the next reconcile) commits generation 1, which does schedule one.
func scenarioPausedBeforeFirstGenerationDoesNotRequeue(t *testing.T) {
	g := NewWithT(t)
	r, c, fp := newTestReconciler(t, coreObjs()...)
	req := reconcile.Request{NamespacedName: client.ObjectKey{Namespace: testNS, Name: "np-1"}}

	setPaused(t, c, true)
	res, err := r.Reconcile(context.Background(), req)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(res.RequeueAfter).To(BeZero(), "no generation, so no token to renew")
	cr := getCR(t, c)
	g.Expect(cr.Status.Current.RolloutGeneration).To(BeZero())
	g.Expect(fp.calls).To(BeZero(), "nothing is rendered while paused")
	cond := apimeta.FindStatusCondition(cr.Status.Conditions, hyperv1.IgnitionPayloadPayloadGeneratedCondition)
	g.Expect(cond).ToNot(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(hyperv1.IgnitionPayloadPausedReason))

	setPaused(t, c, false)
	res, err = r.Reconcile(context.Background(), req)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(getCR(t, c).Status.Current.RolloutGeneration).To(Equal(int64(1)), "activating commits the first generation")
	g.Expect(res.RequeueAfter).To(Equal(r.tokenRefreshInterval()), "with a generation, token renewal is scheduled")
}
