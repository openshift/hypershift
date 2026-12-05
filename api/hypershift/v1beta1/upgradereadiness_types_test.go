package v1beta1

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestUpgradeReadinessSerialization(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	checkedAt := metav1.NewTime(time.Unix(3600, 0))
	expiresAt := metav1.NewTime(checkedAt.Add(5 * time.Minute))

	tests := []struct {
		name   string
		spec   UpgradeReadinessSpec
		status UpgradeReadinessStatus
	}{
		{
			name: "When observation has not been enabled, it should round trip an empty specification and status",
		},
		{
			name: "When an observation has a finding, it should round trip the observation and feedback",
			spec: UpgradeReadinessSpec{ObservationPolicy: UpgradeReadinessObservationPolicyEnabled},
			status: UpgradeReadinessStatus{
				HostedControlPlaneUID: "61f993bb-f899-4b73-8427-12006ceb20e6",
				ObservedGeneration:    2,
				Checks: []UpgradeReadinessCheck{{
					Name:      UpgradeReadinessStructuralPodDisruptionBudgetDrain,
					CheckedAt: checkedAt,
					ExpiresAt: expiresAt,
					Coverage:  UpgradeReadinessCoverageComplete,
					Findings: []UpgradeReadinessFinding{{
						Namespace: "payments",
						Name:      "checkout",
					}},
				}},
				FeedbackSnapshot: `{"version":1}`,
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			report := &UpgradeReadiness{
				TypeMeta: metav1.TypeMeta{
					APIVersion: GroupVersion.String(),
					Kind:       "UpgradeReadiness",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      UpgradeReadinessName,
					Namespace: "clusters-trial",
				},
				Spec:   test.spec,
				Status: test.status,
			}
			data, err := json.Marshal(report)
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := scheme.New(GroupVersion.WithKind(report.Kind))
			if err != nil {
				t.Fatal(err)
			}
			result, ok := decoded.(*UpgradeReadiness)
			if !ok {
				t.Fatalf("decoded object has type %T, expected UpgradeReadiness", decoded)
			}
			if err := json.Unmarshal(data, result); err != nil {
				t.Fatal(err)
			}
			roundTrip, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(roundTrip, data) {
				t.Fatalf("round trip changed the report: got %s, expected %s", roundTrip, data)
			}
		})
	}
}
