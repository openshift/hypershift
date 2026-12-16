package ignitionpayload

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
)

func TestNextAction(t *testing.T) {
	const (
		storedHash = "stored"
		newHash    = "new"
	)
	tests := []struct {
		name           string
		generation     int64
		hashVersion    int64
		storedHash     string
		reconciliation hyperv1.IgnitionPayloadReconciliation
		rolloutHash    string
		want           generationAction
	}{
		{
			name:           "When no generation exists and the CR is active, it should roll out",
			generation:     0,
			reconciliation: hyperv1.IgnitionPayloadReconciliationActive,
			rolloutHash:    newHash,
			want:           actionRollout,
		},
		{
			name:           "When no generation exists and the CR is paused, it should wait",
			generation:     0,
			reconciliation: hyperv1.IgnitionPayloadReconciliationRolloutsPaused,
			rolloutHash:    newHash,
			want:           actionWaitWhilePaused,
		},
		{
			name:           "When the stored rollout hash is from an older formula and the CR is active, it should rebaseline",
			generation:     3,
			hashVersion:    rolloutHashFormulaVersion - 1,
			storedHash:     storedHash,
			reconciliation: hyperv1.IgnitionPayloadReconciliationActive,
			rolloutHash:    storedHash,
			want:           actionRebaseline,
		},
		{
			name:           "When the stored rollout hash is from an older formula and the rollout hash also changed, it should rebaseline",
			generation:     3,
			hashVersion:    rolloutHashFormulaVersion - 1,
			storedHash:     storedHash,
			reconciliation: hyperv1.IgnitionPayloadReconciliationActive,
			rolloutHash:    newHash,
			want:           actionRebaseline,
		},
		{
			name:           "When the stored rollout hash is from an older formula and the CR is paused, it should wait",
			generation:     3,
			hashVersion:    rolloutHashFormulaVersion - 1,
			storedHash:     storedHash,
			reconciliation: hyperv1.IgnitionPayloadReconciliationRolloutsPaused,
			rolloutHash:    storedHash,
			want:           actionWaitWhilePaused,
		},
		{
			name:           "When the rollout hash differs and the CR is active, it should roll out",
			generation:     3,
			hashVersion:    rolloutHashFormulaVersion,
			storedHash:     storedHash,
			reconciliation: hyperv1.IgnitionPayloadReconciliationActive,
			rolloutHash:    newHash,
			want:           actionRollout,
		},
		{
			name:           "When the rollout hash differs and the CR is paused, it should wait",
			generation:     3,
			hashVersion:    rolloutHashFormulaVersion,
			storedHash:     storedHash,
			reconciliation: hyperv1.IgnitionPayloadReconciliationRolloutsPaused,
			rolloutHash:    newHash,
			want:           actionWaitWhilePaused,
		},
		{
			name:           "When the rollout hash matches and the CR is active, it should refresh",
			generation:     3,
			hashVersion:    rolloutHashFormulaVersion,
			storedHash:     storedHash,
			reconciliation: hyperv1.IgnitionPayloadReconciliationActive,
			rolloutHash:    storedHash,
			want:           actionRefresh,
		},
		{
			name:           "When the rollout hash matches and the CR is paused, it should refresh",
			generation:     3,
			hashVersion:    rolloutHashFormulaVersion,
			storedHash:     storedHash,
			reconciliation: hyperv1.IgnitionPayloadReconciliationRolloutsPaused,
			rolloutHash:    storedHash,
			want:           actionRefresh,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := &hyperv1.IgnitionPayload{
				Spec: hyperv1.IgnitionPayloadSpec{Reconciliation: tt.reconciliation},
				Status: hyperv1.IgnitionPayloadStatus{
					Current:            hyperv1.PayloadReference{RolloutGeneration: tt.generation, RolloutHash: tt.storedHash},
					RolloutHashVersion: tt.hashVersion,
				},
			}
			NewWithT(t).Expect(nextAction(cr, tt.rolloutHash)).To(Equal(tt.want))
		})
	}
}
