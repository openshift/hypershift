package ignitionpayload

import (
	"context"
	"fmt"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
)

func TestRetainedFloor(t *testing.T) {
	tests := []struct {
		name             string
		retired, current int64
		want             int64
	}{
		{name: "When nothing is generated yet, it should clamp to 0", retired: 0, current: 0, want: 0},
		{name: "When the first generation is current, it should be 1", retired: 0, current: 1, want: 1},
		{name: "When fewer than the cap are unreleased, it should keep all of them", retired: 0, current: retentionCap, want: 1},
		{name: "When more than the cap are unreleased, it should keep only the cap", retired: 0, current: retentionCap + 2, want: 3},
		{name: "When the watermark is above the cap floor, it should follow the watermark", retired: 6, current: 8, want: 7},
		{name: "When the watermark reaches current, it should still keep current", retired: 9, current: 8, want: 8},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			NewWithT(t).Expect(retainedFloor(tt.retired, tt.current)).To(Equal(tt.want))
		})
	}
}

// TestReconciler_RetentionCap covers the backstop for a consumer that does not release generations: at
// most retentionCap generations are retained, the oldest is freed past that, RetentionLimitExceeded
// reports it, and the condition clears once the watermark catches up.
func TestReconciler_RetentionCap(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	r, c, _ := newTestReconciler(t, coreObjs()...)
	reconcileCR(t, r) // gen 1
	for i := 2; i <= int(retentionCap)+1; i++ {
		updateCM(t, c, "user-a", mc(fmt.Sprintf("00-user-a-v%d", i)))
		reconcileCR(t, r)
	}

	cr := getCR(t, c)
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(retentionCap + 1))
	g.Expect(cr.Status.OldestRetainedRolloutGeneration).To(Equal(int64(2)), "the cap forces the floor past the unreleased generation 1")
	g.Expect(apimeta.IsStatusConditionTrue(cr.Status.Conditions, hyperv1.IgnitionPayloadRetentionLimitExceededCondition)).To(BeTrue())

	// Simulate an interrupted rollout that left the next generation prepared but uncommitted: it sits
	// above current and must survive the sweep alongside the retained range.
	g.Expect(r.Store.Put(ctx, testOwner, retentionCap+2, "prepared", []byte("PAYLOAD"))).To(Succeed())
	reconcileCR(t, r) // sweep
	g.Expect(storedGens(t, r)).To(ConsistOf(int64(2), int64(3), int64(4), int64(5), int64(6), int64(7)))
	g.Expect(userDataExists(t, c, "np-1-1")).To(BeFalse())

	// The consumer catches up: the condition clears and the floor follows the watermark.
	cr = getCR(t, c)
	cr.Spec.RetiredRolloutGeneration = retentionCap
	g.Expect(c.Update(ctx, cr)).To(Succeed())
	reconcileCR(t, r)
	cr = getCR(t, c)
	g.Expect(cr.Status.OldestRetainedRolloutGeneration).To(Equal(retentionCap + 1))
	g.Expect(apimeta.IsStatusConditionFalse(cr.Status.Conditions, hyperv1.IgnitionPayloadRetentionLimitExceededCondition)).To(BeTrue())
}
