package hostedcontrolplane

import (
	"context"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/featuregates"
	"github.com/openshift/hypershift/support/api"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	fgtesting "k8s.io/component-base/featuregate/testing"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestEnsureIgnitionPayloadSystemAnnotation(t *testing.T) {
	newHCP := func(active bool) *hyperv1.HostedControlPlane {
		hcp := &hyperv1.HostedControlPlane{ObjectMeta: metav1.ObjectMeta{Namespace: "hcp-ns", Name: "hcp"}}
		if active {
			hcp.Annotations = map[string]string{hyperv1.IgnitionPayloadSystemActiveAnnotation: "true"}
		}
		return hcp
	}
	reported := func(t *testing.T, hcp *hyperv1.HostedControlPlane) *hyperv1.HostedControlPlane {
		t.Helper()
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcp).Build()
		r := &HostedControlPlaneReconciler{Client: c}
		g.Expect(r.ensureIgnitionPayloadSystemAnnotation(context.Background(), hcp)).To(Succeed())
		out := &hyperv1.HostedControlPlane{}
		g.Expect(c.Get(context.Background(), client.ObjectKeyFromObject(hcp), out)).To(Succeed())
		return out
	}

	t.Run("When the gate is enabled, it should set the annotation", func(t *testing.T) {
		fgtesting.SetFeatureGateDuringTest(t, featuregates.Gate(), featuregates.IgnitionPayloadSystem, true)
		g := NewWithT(t)
		g.Expect(reported(t, newHCP(false)).Annotations).To(HaveKey(hyperv1.IgnitionPayloadSystemActiveAnnotation))
	})

	t.Run("When the gate is enabled and the annotation is already set, it should keep it", func(t *testing.T) {
		fgtesting.SetFeatureGateDuringTest(t, featuregates.Gate(), featuregates.IgnitionPayloadSystem, true)
		g := NewWithT(t)
		g.Expect(reported(t, newHCP(true)).Annotations).To(HaveKey(hyperv1.IgnitionPayloadSystemActiveAnnotation))
	})

	t.Run("When the gate is disabled and the annotation is set, it should remove it", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(reported(t, newHCP(true)).Annotations).ToNot(HaveKey(hyperv1.IgnitionPayloadSystemActiveAnnotation))
	})

	t.Run("When the gate is disabled and the annotation is absent, it should keep it absent", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(reported(t, newHCP(false)).Annotations).ToNot(HaveKey(hyperv1.IgnitionPayloadSystemActiveAnnotation))
	})
}
