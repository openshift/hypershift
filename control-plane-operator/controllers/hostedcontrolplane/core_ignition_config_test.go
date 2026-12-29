package hostedcontrolplane

import (
	"context"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	"github.com/openshift/hypershift/control-plane-operator/featuregates"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/upsert"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	fgtesting "k8s.io/component-base/featuregate/testing"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestReconcileCoreIgnitionConfig(t *testing.T) {
	const ns = "hcp-ns"
	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "hcp", Namespace: ns},
		Spec: hyperv1.HostedControlPlaneSpec{
			FIPS:                true,
			ImageContentSources: []hyperv1.ImageContentSource{{Source: "quay.io/ocp", Mirrors: []string{"mirror.example.com/ocp"}}},
		},
	}
	coreConfigMaps := func() []*corev1.ConfigMap {
		return []*corev1.ConfigMap{
			manifests.IgnitionFIPSConfig(ns),
			manifests.IgnitionWorkerSSHConfig(ns),
			manifests.ImageContentPolicyIgnitionConfig(ns),
		}
	}

	t.Run("When IgnitionPayloadSystem is disabled, it should write the core ignition ConfigMaps", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcp.DeepCopy()).Build()
		r := &HostedControlPlaneReconciler{Client: c}

		g.Expect(r.reconcileCoreIgnitionConfig(ctx, hcp, upsert.New(false).CreateOrUpdate)).To(Succeed())
		for _, cm := range coreConfigMaps() {
			g.Expect(c.Get(ctx, client.ObjectKeyFromObject(cm), cm)).To(Succeed(), "%s written", cm.Name)
		}
	})

	t.Run("When IgnitionPayloadSystem is enabled, it should remove the core ignition ConfigMaps", func(t *testing.T) {
		fgtesting.SetFeatureGateDuringTest(t, featuregates.Gate(), featuregates.IgnitionPayloadSystem, true)
		g := NewWithT(t)
		ctx := context.Background()
		objs := []client.Object{hcp.DeepCopy()}
		for _, cm := range coreConfigMaps() {
			objs = append(objs, cm)
		}
		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objs...).Build()
		r := &HostedControlPlaneReconciler{Client: c}

		g.Expect(r.reconcileCoreIgnitionConfig(ctx, hcp, upsert.New(false).CreateOrUpdate)).To(Succeed())
		for _, cm := range coreConfigMaps() {
			err := c.Get(ctx, client.ObjectKeyFromObject(cm), cm)
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "%s removed", cm.Name)
		}
		// Idempotent once they are gone.
		g.Expect(r.reconcileCoreIgnitionConfig(ctx, hcp, upsert.New(false).CreateOrUpdate)).To(Succeed())
	})
}
