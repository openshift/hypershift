package crdcompatibility

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/stretchr/testify/require"
)

func TestStopLegacyCheckers(t *testing.T) {
	t.Run("When migrating, it should fence CVO and stop the operator before the operand", func(t *testing.T) {
		ctx := t.Context()
		deployment := func(name string) *appsv1.Deployment {
			return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: guestNamespace, UID: types.UID(name)}}
		}
		pod := func(name string) *corev1.Pod {
			return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: name + "-pod", Namespace: guestNamespace,
				Labels: map[string]string{"k8s-app": name}, Finalizers: []string{"test.io/stop"},
			}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
		}
		operator, operand := deployment(legacyOperator), deployment(legacyOperand)
		operatorPod, operandPod := pod(legacyOperator), pod(legacyOperand)
		operandSet := &appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{Name: "operand-set", Namespace: guestNamespace, Labels: operandPod.Labels},
			Spec:       appsv1.ReplicaSetSpec{Replicas: ptr.To[int32](1)},
		}
		guest := fake.NewClientBuilder().WithObjects(operator, operand, operatorPod, operandPod, operandSet).Build()
		reconcile := func(fenced bool) bool {
			stopped, err := stopLegacyCheckers(ctx, guest, fenced)
			require.NoError(t, err)
			return stopped
		}
		getDeployment := func(dep *appsv1.Deployment) error {
			return guest.Get(ctx, client.ObjectKeyFromObject(dep), &appsv1.Deployment{})
		}
		finishPod := func(p *corev1.Pod) {
			require.NoError(t, guest.Get(ctx, client.ObjectKeyFromObject(p), p))
			p.Finalizers = nil
			require.NoError(t, guest.Update(ctx, p))
		}

		require.False(t, reconcile(false))
		require.NoError(t, getDeployment(operator))
		require.NoError(t, getDeployment(operand))

		// The CVO fence can pass with a filtered Pod still in bootstrap.
		require.False(t, reconcile(true))
		require.True(t, apierrors.IsNotFound(getDeployment(operator)))
		require.NoError(t, guest.Delete(ctx, operatorPod))
		require.False(t, reconcile(true))
		require.NoError(t, getDeployment(operand), "a terminating operator Pod can still recreate the operand")

		finishPod(operatorPod)
		require.False(t, reconcile(true))
		require.True(t, apierrors.IsNotFound(getDeployment(operand)))
		require.NoError(t, guest.Delete(ctx, operandPod))
		require.False(t, reconcile(true))
		require.NoError(t, guest.Delete(ctx, operandSet))
		require.False(t, reconcile(true), "a terminating operand Pod can still write")
		finishPod(operandPod)
		require.True(t, reconcile(true))
		require.True(t, reconcile(true), "a later reconcile must reach the same decision")
	})
}
