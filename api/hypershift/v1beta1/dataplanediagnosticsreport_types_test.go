package v1beta1

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestDataPlaneDiagnosticsReportSerialization(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	checkedAt := metav1.NewTime(time.Unix(3600, 0))
	expiresAt := metav1.NewTime(checkedAt.Add(5 * time.Minute))

	tests := []struct {
		name   string
		spec   DataPlaneDiagnosticsReportSpec
		status DataPlaneDiagnosticsReportStatus
	}{
		{
			name: "When observation has not been enabled, it should round trip an empty specification and status",
		},
		{
			name: "When an observation has a finding, it should round trip the observation and feedback",
			spec: DataPlaneDiagnosticsReportSpec{ObservationPolicy: DataPlaneDiagnosticsReportObservationPolicyEnabled},
			status: DataPlaneDiagnosticsReportStatus{
				HostedControlPlaneUID: "61f993bb-f899-4b73-8427-12006ceb20e6",
				ObservedGeneration:    2,
				Checks: []DataPlaneDiagnosticsReportCheck{{
					Name:      DataPlaneDiagnosticsReportStructuralPodDisruptionBudgetDrain,
					CheckedAt: checkedAt,
					ExpiresAt: expiresAt,
					Coverage:  DataPlaneDiagnosticsReportCoverageComplete,
					Findings: []DataPlaneDiagnosticsReportFinding{{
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
			report := &DataPlaneDiagnosticsReport{
				TypeMeta: metav1.TypeMeta{
					APIVersion: GroupVersion.String(),
					Kind:       "DataPlaneDiagnosticsReport",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      DataPlaneDiagnosticsReportName,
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
			result, ok := decoded.(*DataPlaneDiagnosticsReport)
			if !ok {
				t.Fatalf("decoded object has type %T, expected DataPlaneDiagnosticsReport", decoded)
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
