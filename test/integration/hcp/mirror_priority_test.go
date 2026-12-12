//go:build hcpsim

package hcp

import (
	_ "embed"
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/k8sutil"
)

//go:embed assets/mirror-priority/hostedcluster.yaml
var mirrorPriorityHostedClusterManifest string

var _ = Describe("[sig-hypershift][Jira:Hypershift][Feature:ImageMirroring] Hosted mirror priority", Label("hosted-mirrors"), func() {
	It("preserves mirror priority after a day-2 edit", func(ctx SpecContext) {
		hc := &hyperv1.HostedCluster{}
		Expect(k8sutil.DeserializeResource(mirrorPriorityHostedClusterManifest, hc, api.Scheme)).To(Succeed(), "decode the initial HostedCluster")
		Expect(hc.Spec.ImageContentSources).To(HaveLen(1))
		mirrors := hc.Spec.ImageContentSources[0].Mirrors
		Expect(mirrors).To(HaveLen(2))
		Expect(mirrors[0]).NotTo(Equal(mirrors[1]), "the fixture must have two distinct priorities")

		By("observing the initial priority in the guest policy and ignition configuration")
		env, demo := startScenario(ctx, hostedMirrors(hc))
		expectMirrors(ctx, env, hc.Spec.ImageContentSources)

		By("reversing the desired priority on the HostedCluster and waiting for reconciliation")
		reordered := hc.DeepCopy().Spec.ImageContentSources
		slices.Reverse(reordered[0].Mirrors)
		updateHostedCluster(ctx, env, func(hc *hyperv1.HostedCluster) {
			hc.Spec.ImageContentSources = reordered
		})
		expectMirrors(ctx, env, reordered)
		demo.checkpoint(ctx, "Hosted mirror priority updated", "The guest IDMS preserves the new mirror order from the HostedCluster.",
			guestView("get", "imagedigestmirrorset", "cluster", "-o", "yaml"))
	})
})
