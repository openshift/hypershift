//go:build hcpsim

package hcp

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/test/integration/internal/hcpsim"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("[sig-hypershift][Jira:Hypershift][Feature:HostedClusterMetadata] HostedCluster metadata", Label("hosted-cluster"), func() {
	It("propagates changes to management labels to the HostedControlPlane", func(ctx SpecContext) {
		hc := hostedClusterFixture()
		const managed = "api.openshift.com/limited-support"
		const unrelated = "example.invalid/owner"
		hc.Labels = map[string]string{managed: "true", unrelated: "do-not-copy"}
		env, demo := startScenario(ctx, hostedControlPlane(hc))

		key := client.ObjectKey{Namespace: env.ControlPlaneNamespace, Name: hc.Name}
		Eventually(func(g Gomega, ctx context.Context) {
			hcp := &hyperv1.HostedControlPlane{}
			g.Expect(env.Management.Get(ctx, key, hcp)).To(Succeed())
			g.Expect(hcp.Labels).To(HaveKeyWithValue(managed, "true"))
			g.Expect(hcp.Labels).NotTo(HaveKey(unrelated))
		}).WithContext(ctx).WithTimeout(hcpsim.EventuallyTimeout).Should(Succeed())
		labelView := managementView("-n", env.ControlPlaneNamespace, "get", "hostedcontrolplane", hc.Name, "--show-labels")
		demo.checkpoint(ctx, "HostedCluster metadata: management label propagated",
			"HO copied api.openshift.com/limited-support from the HostedCluster to the HostedControlPlane. This scenario only uses the management API.", labelView)

		updateHostedCluster(ctx, env, func(hc *hyperv1.HostedCluster) { delete(hc.Labels, managed) })
		Eventually(func(g Gomega, ctx context.Context) {
			hcp := &hyperv1.HostedControlPlane{}
			g.Expect(env.Management.Get(ctx, key, hcp)).To(Succeed())
			g.Expect(hcp.Labels).NotTo(HaveKey(managed))
		}).WithContext(ctx).WithTimeout(hcpsim.EventuallyTimeout).Should(Succeed())
		demo.checkpoint(ctx, "HostedCluster metadata: management label removed",
			"HO removed the label from the HostedControlPlane after Ginkgo removed it from the HostedCluster.", labelView)
	})
})
