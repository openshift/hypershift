package util

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	hyperapi "github.com/openshift/hypershift/support/api"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	karpenterv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
)

func TestMonitorPinnedKarpenterNode(t *testing.T) {
	const interval = 3 * time.Second
	const duration = 5 * time.Minute
	for _, tc := range []struct {
		name       string
		driftAfter bool
	}{
		{name: "When replacement finishes early, it should wait for the full observation period"},
		{name: "When replacement is still pending after the observation period, it should keep checking for drift", driftAfter: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "pinned-worker", UID: "pinned-worker-uid"}}
				claim := &karpenterv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: "pinned-claim", UID: "pinned-claim-uid"}}
				client := fake.NewClientBuilder().WithScheme(hyperapi.Scheme).WithObjects(node, claim).WithStatusSubresource(claim).Build()

				start := time.Now()
				finish, stop := MonitorPinnedKarpenterNode(ctx, client, node, claim, interval, duration)
				defer stop()

				if tc.driftAfter {
					synctest.Wait()
					time.Sleep(duration + interval)
					claimUpdate := claim.DeepCopy()
					claimUpdate.StatusConditions().SetTrue(karpenterv1.ConditionTypeDrifted)
					if err := client.Status().Update(ctx, claimUpdate); err != nil {
						t.Fatalf("set drift on pinned NodeClaim: %v", err)
					}
					time.Sleep(interval)
					if err := finish(); err == nil || !strings.Contains(err.Error(), "pinned NodeClaim pinned-claim drifted") {
						t.Fatalf("expected pinned drift to fail the monitor, got %v", err)
					}
					return
				}

				if err := finish(); err != nil {
					t.Fatalf("monitor unchanged pinned worker: %v", err)
				}
				if elapsed := time.Since(start); elapsed < duration {
					t.Fatalf("observation ended after %s, want at least %s", elapsed, duration)
				}
			})
		})
	}
}
