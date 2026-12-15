package attest

import (
	"testing"
	"time"

	. "github.com/onsi/gomega"

	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestLeaseReplayGuard_Allow(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = coordinationv1.AddToScheme(scheme)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	t.Run("When a machine UID is attested on replica 1, it should create a Machine-owned Lease and reject replays on replica 2", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(scheme).Build()

		replica1 := NewLeaseReplayGuard(c, "clusters-test", 12*time.Hour)
		replica1.now = func() time.Time { return now }
		replica2 := NewLeaseReplayGuard(c, "clusters-test", 12*time.Hour)
		replica2.now = func() time.Time { return now }

		matched := &MatchedMachine{Name: "machine-ha-1", UID: "uid-ha-machine-1"}
		allowed, err := replica1.Allow(t.Context(), matched)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(allowed).To(BeTrue())

		// Verify Lease persisted in HCP namespace and owned by the CAPI Machine for GC cleanup.
		lease := &coordinationv1.Lease{}
		g.Expect(c.Get(t.Context(), client.ObjectKey{Namespace: "clusters-test", Name: "node-attest-uid-ha-machine-1"}, lease)).To(Succeed())
		g.Expect(lease.Spec.HolderIdentity).ToNot(BeNil())
		g.Expect(*lease.Spec.HolderIdentity).To(Equal("uid-ha-machine-1"))
		g.Expect(lease.OwnerReferences).To(HaveLen(1))
		g.Expect(lease.OwnerReferences[0].APIVersion).To(Equal(capiv1.GroupVersion.String()))
		g.Expect(lease.OwnerReferences[0].Kind).To(Equal("Machine"))
		g.Expect(lease.OwnerReferences[0].Name).To(Equal("machine-ha-1"))
		g.Expect(lease.OwnerReferences[0].UID).To(Equal(types.UID("uid-ha-machine-1")))

		// Second replica sees AlreadyExists and rejects the replay.
		allowed, err = replica2.Allow(t.Context(), matched)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(allowed).To(BeFalse())
	})

	t.Run("When machine UID is empty, it should reject without creating a Lease", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		guard := NewLeaseReplayGuard(c, "clusters-test", 12*time.Hour)
		guard.now = func() time.Time { return now }

		allowed, err := guard.Allow(t.Context(), &MatchedMachine{Name: "machine-empty-uid", UID: ""})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(allowed).To(BeFalse())

		var list coordinationv1.LeaseList
		g.Expect(c.List(t.Context(), &list)).To(Succeed())
		g.Expect(list.Items).To(BeEmpty())
	})

	t.Run("When Release is called after reserving a UID, it should delete the Lease and allow retry", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		guard := NewLeaseReplayGuard(c, "clusters-test", 12*time.Hour)
		guard.now = func() time.Time { return now }

		matched := &MatchedMachine{Name: "machine-retry-1", UID: "uid-retry-1"}
		allowed, err := guard.Allow(t.Context(), matched)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(allowed).To(BeTrue())

		g.Expect(guard.Release(t.Context(), "uid-retry-1")).To(Succeed())
		// Idempotent on missing lease.
		g.Expect(guard.Release(t.Context(), "uid-retry-1")).To(Succeed())

		allowed, err = guard.Allow(t.Context(), matched)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(allowed).To(BeTrue())
	})
}
