//go:build hcpsim && hcpsim_negative

package hcp

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/test/integration/internal/hcpsim"
)

var _ = Describe("[sig-hypershift][Jira:Hypershift][Feature:ImageMirroring] Intentional failure: stale guest mirror expectation", Label("negative-demo"), func() {
	It("expects the old guest mirror after HCCO reconciles a HostedCluster edit", func(ctx SpecContext) {
		const source = "source.example.invalid/release"
		original := []hyperv1.ImageContentSource{{Source: source, Mirrors: []string{"old-mirror.example.invalid/release"}}}
		updated := []hyperv1.ImageContentSource{{Source: source, Mirrors: []string{"new-mirror.example.invalid/release"}}}
		hc := hostedClusterFixture()
		hc.Spec.ImageContentSources = original
		env, demo := startScenario(ctx, hostedMirrors(hc))
		idmsView := guestView("get", "imagedigestmirrorset", "cluster", "-o", "yaml")

		By("waiting for the original guest policy")
		Eventually(func(g Gomega, ctx context.Context) {
			expectGuestMirrors(g, ctx, env, original)
		}).WithContext(ctx).WithTimeout(hcpsim.EventuallyTimeout).Should(Succeed())
		demo.checkpoint(ctx, "HCCO published the original guest mirror", "Press Enter to update the HostedCluster through the management API.", idmsView)

		By("updating the HostedCluster and observing HCCO write the new mirror")
		updateHostedCluster(ctx, env, func(hc *hyperv1.HostedCluster) {
			hc.Spec.ImageContentSources = updated
		})
		Eventually(func(g Gomega, ctx context.Context) {
			expectGuestMirrors(g, ctx, env, updated)
		}).WithContext(ctx).WithTimeout(hcpsim.EventuallyTimeout).Should(Succeed())
		demo.checkpoint(ctx, "HCCO published the new guest mirror", "The next assertion deliberately expects the old mirror and will fail.", idmsView)

		By("checking the intentionally stale mirror expectation against the reconciled guest IDMS")
		expectGuestMirrors(Default, ctx, env, original)
	})
})
