package ignitionconsumer

import (
	"context"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/api"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestResolveAdoption(t *testing.T) {
	const legacyName = "user-data-np-1-legacyhash"
	current := hyperv1.PayloadReference{UserDataSecret: hyperv1.SecretReference{Name: "np-1-3"}, RolloutGeneration: 3, ConfigHash: "cfg3"}

	t.Run("brand-new pool is born on the canonical name at the current generation", func(t *testing.T) {
		g := NewWithT(t)
		np := testNodePool("np-1")
		d := resolveAdoption(np, current, liveWorkload{})
		g.Expect(d.UserDataSecretName).To(Equal("np-1-3"))
		g.Expect(d.InPlaceConfigVersion).To(Equal("cfg3"))
		g.Expect(d.copyContent).To(BeFalse())
		g.Expect(d.SweepInFlight).To(BeFalse())
		g.Expect(d.RolledOut).To(BeFalse())
		g.Expect(np.Annotations[DeployedGenerationAnnotation]).To(Equal("3"))
	})

	t.Run("first encounter of a provisioned pool adopts without a roll", func(t *testing.T) {
		g := NewWithT(t)
		np := testNodePool("np-1")
		d := resolveAdoption(np, current, liveWorkload{userDataSecretName: legacyName})
		// Keep the live name (no DataSecretName change ⇒ CAPI does not roll); copy new content under it;
		// do NOT stamp the InPlace config version (would reboot already-joined nodes); sweep in-flight.
		g.Expect(d.UserDataSecretName).To(Equal(legacyName))
		g.Expect(d.copyContent).To(BeTrue())
		g.Expect(d.SweepInFlight).To(BeTrue())
		g.Expect(d.SweepCutoff).ToNot(BeZero())
		g.Expect(d.InPlaceConfigVersion).To(BeEmpty())
		g.Expect(d.RolledOut).To(BeFalse())
		g.Expect(np.Annotations[DeployedGenerationAnnotation]).To(Equal("3"))
		// The sweep's stable cutoff is recorded so a failed pass is retried with the same cutoff.
		_, pending := np.Annotations[pendingSweepAnnotation]
		g.Expect(pending).To(BeTrue())
		// Adoption is no-roll: it never records a rollout.
		_, inplace := np.Annotations[PendingRolloutAnnotation]
		g.Expect(inplace).To(BeFalse())
	})

	t.Run("first adoption of a pool already at the payload's version (A→A) adopts without a roll", func(t *testing.T) {
		g := NewWithT(t)
		np := testNodePool("np-1")
		d := resolveAdoption(np, current, liveWorkload{userDataSecretName: legacyName, version: "4.22.0", payloadVersion: "4.22.0"})
		g.Expect(d.UserDataSecretName).To(Equal(legacyName))
		g.Expect(d.copyContent).To(BeTrue())
		g.Expect(d.InPlaceConfigVersion).To(BeEmpty(), "no upgrade pending: joined nodes are not rebooted")
		g.Expect(d.SweepInFlight).To(BeTrue())
		g.Expect(d.RolledOut).To(BeFalse())
		_, pending := np.Annotations[PendingRolloutAnnotation]
		g.Expect(pending).To(BeFalse())
	})

	t.Run("first adoption with a pending A→B upgrade delivers the rollout instead of absorbing it (Replace)", func(t *testing.T) {
		g := NewWithT(t)
		np := testNodePool("np-1")
		np.Spec.Management.UpgradeType = hyperv1.UpgradeTypeReplace
		d := resolveAdoption(np, current, liveWorkload{userDataSecretName: legacyName, version: "4.22.0", payloadVersion: "4.23.0"})
		g.Expect(d.UserDataSecretName).To(Equal("np-1-3"), "the pool re-points, so CAPI rolls the upgrade")
		g.Expect(d.copyContent).To(BeFalse())
		g.Expect(d.InPlaceConfigVersion).To(Equal("cfg3"))
		g.Expect(d.RolledOut).To(BeTrue())
		g.Expect(d.SweepInFlight).To(BeTrue(), "in-flight Machines from before the refresh are still swept")
		g.Expect(np.Annotations[DeployedGenerationAnnotation]).To(Equal("3"))
		g.Expect(np.Annotations[PendingRolloutAnnotation]).To(Equal("cfg3"), "the rollout is recorded until the workload accepts it")
	})

	t.Run("first adoption with a pending A→B upgrade delivers the rollout instead of absorbing it (InPlace)", func(t *testing.T) {
		g := NewWithT(t)
		np := testNodePool("np-1")
		np.Spec.Management.UpgradeType = hyperv1.UpgradeTypeInPlace
		d := resolveAdoption(np, current, liveWorkload{userDataSecretName: legacyName, version: "4.22.0", payloadVersion: "4.23.0"})
		g.Expect(d.UserDataSecretName).To(Equal("np-1-3"))
		g.Expect(d.InPlaceConfigVersion).To(Equal("cfg3"), "HCCO drives the upgrade before it can be reported complete")
		g.Expect(d.RolledOut).To(BeFalse(), "an InPlace rollout's nodes never re-fetch; the condition must stay preserved")
		g.Expect(np.Annotations[PendingRolloutAnnotation]).To(Equal("cfg3"))
	})

	t.Run("a generation advance after adoption re-points a Replace pool and flags the rollout", func(t *testing.T) {
		g := NewWithT(t)
		np := testNodePool("np-1")
		np.Spec.Management.UpgradeType = hyperv1.UpgradeTypeReplace
		np.Annotations = map[string]string{DeployedGenerationAnnotation: "2"}
		d := resolveAdoption(np, current, liveWorkload{userDataSecretName: legacyName})
		g.Expect(d.UserDataSecretName).To(Equal("np-1-3"))
		g.Expect(d.InPlaceConfigVersion).To(Equal("cfg3"))
		g.Expect(d.copyContent).To(BeFalse())
		g.Expect(d.RolledOut).To(BeTrue())
		g.Expect(np.Annotations[DeployedGenerationAnnotation]).To(Equal("3"))
		g.Expect(np.Annotations[PendingRolloutAnnotation]).To(Equal("cfg3"), "a decided rollout is recorded until the workload accepts it")
	})

	t.Run("an unaccepted Replace rollout on an adopted pool is re-derived from the pending marker", func(t *testing.T) {
		g := NewWithT(t)
		np := testNodePool("np-1")
		np.Spec.Management.UpgradeType = hyperv1.UpgradeTypeReplace
		// The baseline advanced when the rollout was decided, but the CAPI write failed and the
		// workload still carries its adopted legacy name — which never parses as a canonical
		// generation, so the name-based recovery cannot apply. The steady branch must re-derive
		// the rollout from the marker instead of losing it.
		np.Annotations = map[string]string{DeployedGenerationAnnotation: "3"}
		setPendingRollout(np, "cfg3")
		d := resolveAdoption(np, current, liveWorkload{userDataSecretName: legacyName})
		g.Expect(d.UserDataSecretName).To(Equal("np-1-3"))
		g.Expect(d.InPlaceConfigVersion).To(Equal("cfg3"))
		g.Expect(d.RolledOut).To(BeTrue())
		// Still unaccepted: the marker survives.
		g.Expect(np.Annotations[PendingRolloutAnnotation]).To(Equal("cfg3"))
	})

	t.Run("an accepted Replace rollout clears the pending marker", func(t *testing.T) {
		g := NewWithT(t)
		np := testNodePool("np-1")
		np.Spec.Management.UpgradeType = hyperv1.UpgradeTypeReplace
		np.Annotations = map[string]string{DeployedGenerationAnnotation: "3"}
		setPendingRollout(np, "cfg3")
		d := resolveAdoption(np, current, liveWorkload{userDataSecretName: "np-1-3"})
		g.Expect(d.UserDataSecretName).To(Equal("np-1-3"))
		g.Expect(d.copyContent).To(BeTrue())
		g.Expect(d.InPlaceConfigVersion).To(BeEmpty(), "an accepted rollout must not re-point")
		_, pending := np.Annotations[PendingRolloutAnnotation]
		g.Expect(pending).To(BeFalse(), "acceptance clears the marker")
	})

	t.Run("a generation advance after adoption records an InPlace rollout as pending", func(t *testing.T) {
		g := NewWithT(t)
		np := testNodePool("np-1")
		np.Spec.Management.UpgradeType = hyperv1.UpgradeTypeInPlace
		np.Annotations = map[string]string{DeployedGenerationAnnotation: "2"}
		d := resolveAdoption(np, current, liveWorkload{userDataSecretName: legacyName})
		g.Expect(d.UserDataSecretName).To(Equal("np-1-3"))
		g.Expect(d.InPlaceConfigVersion).To(Equal("cfg3"))
		g.Expect(d.RolledOut).To(BeFalse(), "an InPlace rollout's nodes never re-fetch; the condition must stay preserved")
		g.Expect(np.Annotations[PendingRolloutAnnotation]).To(Equal("cfg3"))
	})

	t.Run("an unaccepted InPlace rollout is re-derived from the pending marker", func(t *testing.T) {
		g := NewWithT(t)
		np := testNodePool("np-1")
		np.Spec.Management.UpgradeType = hyperv1.UpgradeTypeInPlace
		// The baseline advanced when the rollout was decided, but the preparation or CAPI apply
		// failed: the workload keeps the adopted legacy name and the MachineSet never carried the
		// decided version. The steady branch must re-derive the rollout instead of losing it.
		np.Annotations = map[string]string{DeployedGenerationAnnotation: "3"}
		setPendingRollout(np, "cfg3")
		d := resolveAdoption(np, current, liveWorkload{userDataSecretName: legacyName})
		g.Expect(d.UserDataSecretName).To(Equal("np-1-3"))
		g.Expect(d.InPlaceConfigVersion).To(Equal("cfg3"))
		g.Expect(d.RolledOut).To(BeFalse())
		// Still unaccepted: the marker survives.
		g.Expect(np.Annotations[PendingRolloutAnnotation]).To(Equal("cfg3"))
	})

	t.Run("an accepted InPlace rollout clears the pending marker", func(t *testing.T) {
		g := NewWithT(t)
		np := testNodePool("np-1")
		np.Spec.Management.UpgradeType = hyperv1.UpgradeTypeInPlace
		np.Annotations = map[string]string{DeployedGenerationAnnotation: "3"}
		setPendingRollout(np, "cfg3")
		d := resolveAdoption(np, current, liveWorkload{userDataSecretName: legacyName, inPlaceConfigVersion: "cfg3"})
		g.Expect(d.UserDataSecretName).To(Equal(legacyName))
		g.Expect(d.copyContent).To(BeTrue())
		g.Expect(d.InPlaceConfigVersion).To(BeEmpty(), "an accepted rollout must not re-stamp the version")
		_, pending := np.Annotations[PendingRolloutAnnotation]
		g.Expect(pending).To(BeFalse(), "acceptance clears the marker")
	})

	t.Run("a pending InPlace rollout targets the refreshed hash when the content moved", func(t *testing.T) {
		g := NewWithT(t)
		np := testNodePool("np-1")
		np.Spec.Management.UpgradeType = hyperv1.UpgradeTypeInPlace
		np.Annotations = map[string]string{DeployedGenerationAnnotation: "3"}
		setPendingRollout(np, "cfg3")
		refreshed := hyperv1.PayloadReference{UserDataSecret: hyperv1.SecretReference{Name: "np-1-3"}, RolloutGeneration: 3, ConfigHash: "cfg3-refreshed"}
		d := resolveAdoption(np, refreshed, liveWorkload{userDataSecretName: legacyName})
		g.Expect(d.InPlaceConfigVersion).To(Equal("cfg3-refreshed"), "the stamped version must name the payload this pass prepares the compatibility Secret for")
		g.Expect(np.Annotations[PendingRolloutAnnotation]).To(Equal("cfg3-refreshed"), "acceptance follows the re-stamped marker")
	})

	t.Run("an InPlace pool on an older canonical name does not flag a Replace rollout", func(t *testing.T) {
		g := NewWithT(t)
		np := testNodePool("np-1")
		np.Spec.Management.UpgradeType = hyperv1.UpgradeTypeInPlace
		np.Annotations = map[string]string{DeployedGenerationAnnotation: "3"}
		d := resolveAdoption(np, current, liveWorkload{userDataSecretName: "np-1-2"})
		g.Expect(d.UserDataSecretName).To(Equal("np-1-3"))
		g.Expect(d.RolledOut).To(BeFalse(), "an InPlace rollout's nodes never re-fetch; the condition must stay preserved")
	})

	t.Run("steady state keeps the live name without a roll", func(t *testing.T) {
		g := NewWithT(t)
		np := testNodePool("np-1")
		np.Annotations = map[string]string{DeployedGenerationAnnotation: "3"}
		d := resolveAdoption(np, current, liveWorkload{userDataSecretName: legacyName})
		g.Expect(d.UserDataSecretName).To(Equal(legacyName))
		g.Expect(d.copyContent).To(BeTrue())
		g.Expect(d.InPlaceConfigVersion).To(BeEmpty())
		g.Expect(d.SweepInFlight).To(BeFalse())
		g.Expect(d.RolledOut).To(BeFalse())
	})

	t.Run("a failed sweep is retried with its original cutoff", func(t *testing.T) {
		g := NewWithT(t)
		np := testNodePool("np-1")
		// The baseline was persisted but the sweep never completed (a Machine list or delete
		// failed), so the marker with its stable cutoff is all that is left behind.
		cutoff := time.Now().Add(-time.Minute)
		np.Annotations = map[string]string{DeployedGenerationAnnotation: "3"}
		setPendingSweep(np, cutoff)

		d := resolveAdoption(np, current, liveWorkload{userDataSecretName: legacyName})
		g.Expect(d.SweepInFlight).To(BeTrue(), "the sweep must be retried, not abandoned")
		g.Expect(d.SweepCutoff.Equal(cutoff)).To(BeTrue(), "the cutoff must not move between retries")
		g.Expect(d.UserDataSecretName).To(Equal(legacyName))
		g.Expect(d.copyContent).To(BeTrue())

		ClearPendingSweep(np)
		_, pending := np.Annotations[pendingSweepAnnotation]
		g.Expect(pending).To(BeFalse(), "a successful pass clears the marker")

		// With the marker cleared, the steady state no longer sweeps.
		d = resolveAdoption(np, current, liveWorkload{userDataSecretName: legacyName})
		g.Expect(d.SweepInFlight).To(BeFalse())
	})

	t.Run("a decided-but-unaccepted rollout is re-derived from the workload name", func(t *testing.T) {
		g := NewWithT(t)
		np := testNodePool("np-1")
		np.Spec.Management.UpgradeType = hyperv1.UpgradeTypeReplace
		// The baseline advanced to 3 when the rollout was decided, but the CAPI write failed and
		// the workload still references the previous canonical name: the steady branch must not
		// suppress the rollout until the next generation advances.
		np.Annotations = map[string]string{DeployedGenerationAnnotation: "3"}
		d := resolveAdoption(np, current, liveWorkload{userDataSecretName: "np-1-2"})
		g.Expect(d.UserDataSecretName).To(Equal("np-1-3"))
		g.Expect(d.InPlaceConfigVersion).To(Equal("cfg3"))
		g.Expect(d.copyContent).To(BeFalse())
		g.Expect(d.RolledOut).To(BeTrue())
	})

	t.Run("a brand-new pool ignores a stale pending sweep", func(t *testing.T) {
		g := NewWithT(t)
		np := testNodePool("np-1")
		np.Annotations = map[string]string{}
		setPendingSweep(np, time.Now().Add(-time.Hour))
		d := resolveAdoption(np, current, liveWorkload{})
		g.Expect(d.SweepInFlight).To(BeFalse(), "no Machine predates a brand-new pool's refresh")
	})
}

func TestCanonicalSecretGeneration(t *testing.T) {
	g := NewWithT(t)

	generation, ok := canonicalSecretGeneration("np-1", "np-1-3")
	g.Expect(ok).To(BeTrue())
	g.Expect(generation).To(Equal(int64(3)))

	// Adopted legacy names never parse: hash suffixes, prefixed names.
	_, ok = canonicalSecretGeneration("np-1", "user-data-np-1-legacyhash")
	g.Expect(ok).To(BeFalse())
	_, ok = canonicalSecretGeneration("np-1", "np-1-legacyhash")
	g.Expect(ok).To(BeFalse())
	_, ok = canonicalSecretGeneration("np-1", "other-np-1-3")
	g.Expect(ok).To(BeFalse())
}

func TestCopyUserDataSecret(t *testing.T) {
	ctx := context.Background()
	const ns = "clusters-hc"
	cr := &hyperv1.IgnitionPayload{ObjectMeta: metav1.ObjectMeta{Name: "np-1", Namespace: ns, UID: "cr-uid"}}
	canonical := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "np-1-1", Namespace: ns},
		Type:       corev1.SecretTypeOpaque,
		Data:       map[string][]byte{"value": []byte("jwt-pointer-ignition")},
	}

	t.Run("When the adopted Secret does not exist, it should create it and report a change", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(canonical).Build()
		changed, err := copyUserDataSecret(ctx, c, ns, "np-1-1", "user-data-np-1-legacy", cr)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(changed).To(BeTrue())
		adopted := &corev1.Secret{}
		g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns, Name: "user-data-np-1-legacy"}, adopted)).To(Succeed())
		g.Expect(adopted.Data).To(Equal(canonical.Data))
		g.Expect(metav1.IsControlledBy(adopted, cr)).To(BeTrue())
	})

	t.Run("When the adopted Secret carries stale content, it should refresh it and report a change", func(t *testing.T) {
		g := NewWithT(t)
		stale := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "user-data-np-1-legacy", Namespace: ns},
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{"value": []byte("legacy-opaque-token")},
		}
		stale.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(cr, hyperv1.GroupVersion.WithKind("IgnitionPayload"))}
		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(canonical, stale).Build()
		changed, err := copyUserDataSecret(ctx, c, ns, "np-1-1", "user-data-np-1-legacy", cr)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(changed).To(BeTrue())
		adopted := &corev1.Secret{}
		g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns, Name: "user-data-np-1-legacy"}, adopted)).To(Succeed())
		g.Expect(adopted.Data).To(Equal(canonical.Data))
	})

	t.Run("When the adopted Secret already carries the content, it should report no change", func(t *testing.T) {
		g := NewWithT(t)
		matched := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "user-data-np-1-legacy", Namespace: ns},
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{"value": []byte("jwt-pointer-ignition")},
		}
		matched.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(cr, hyperv1.GroupVersion.WithKind("IgnitionPayload"))}
		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(canonical, matched).Build()
		changed, err := copyUserDataSecret(ctx, c, ns, "np-1-1", "user-data-np-1-legacy", cr)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(changed).To(BeFalse(), "a converged re-copy must not move the sweep cutoff")
	})

	t.Run("When src and dst are the same Secret, it should report no change", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(canonical).Build()
		changed, err := copyUserDataSecret(ctx, c, ns, "np-1-1", "np-1-1", cr)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(changed).To(BeFalse())
	})
}
