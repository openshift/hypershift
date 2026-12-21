package cvowithchecker

import (
	"testing"

	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/crdcompatibility"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/cvo"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/stretchr/testify/require"
)

func TestCoordinator_NeedsMigration(t *testing.T) {
	for _, tt := range []struct {
		name       string
		management client.Object
		guest      client.Object
		want       bool
	}{
		{
			name: "When there are no prior writers, it should allow direct activation",
		},
		{
			name:       "When an unfiltered CVO ReplicaSet outlives its Deployment, it should require migration",
			management: &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "old-cvo", Namespace: "hcp", Labels: map[string]string{"k8s-app": cvo.ComponentName}}},
			want:       true,
		},
		{
			name:  "When the legacy operator Deployment exists, it should require migration",
			guest: &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: legacyOperator, Namespace: crdcompatibility.GuestNamespace}},
			want:  true,
		},
		{
			name:  "When a legacy Pod outlives its Deployment, it should require migration",
			guest: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "old-checker", Namespace: crdcompatibility.GuestNamespace, Labels: map[string]string{"k8s-app": legacyOperand}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}},
			want:  true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cp := newHandoffTestContext(t)
			if tt.management != nil {
				require.NoError(t, cp.Client.Create(cp, tt.management))
			}
			guest := fake.NewClientBuilder().Build()
			if tt.guest != nil {
				require.NoError(t, guest.Create(cp, tt.guest))
			}
			r := &coordinator{apiReader: cp.Client}
			got, err := r.needsMigration(cp, cp, guest, nil)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}
