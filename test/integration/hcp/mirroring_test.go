//go:build hcpsim

package hcp

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/k8sutil"
	"github.com/openshift/hypershift/test/integration/internal/hcpsim"
	"github.com/openshift/hypershift/test/internal/mirroring"

	operatorv1alpha1 "github.com/openshift/api/operator/v1alpha1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

//go:embed assets/mirroring/legacy-icsp.yaml
var legacyICSPManifest string

var _ = Describe("[sig-hypershift][Jira:Hypershift][Feature:ImageMirroring] HostedCluster image mirroring", Label("hosted-mirrors"), func() {
	It("propagates imageContentSources, restores a deleted guest IDMS and cleans up both outputs", func(ctx SpecContext) {
		hc := hostedClusterFixture()
		sources := []hyperv1.ImageContentSource{
			{Source: "source.example.invalid/release", Mirrors: []string{"mirror.example.invalid/release", "secondary.example.invalid/release"}},
			{Source: "source.example.invalid/operators", Mirrors: []string{"mirror.example.invalid/operators"}},
		}
		hc.Spec.ImageContentSources = sources
		legacy := &operatorv1alpha1.ImageContentSourcePolicy{}
		Expect(k8sutil.DeserializeResource(legacyICSPManifest, legacy, api.Scheme)).To(Succeed(), "decode legacy guest ICSP fixture")
		scenario := hostedMirrors(hc)
		scenario.GuestObjects = []client.Object{legacy}
		env, demo := startScenario(ctx, scenario)

		By("converging management and guest resources from the HostedCluster input")
		expectMirrors(ctx, env, sources)
		Expect(apierrors.IsNotFound(env.Guest.Get(ctx, client.ObjectKeyFromObject(legacy), legacy))).To(BeTrue())
		configView := managementView("-n", env.ControlPlaneNamespace, "get", "configmap", mirroring.IgnitionConfigName, "-o", "yaml")
		idmsView := guestView("get", "imagedigestmirrorset", "cluster", "-o", "yaml")
		demo.checkpoint(ctx, "Hosted policy: initial propagation", "HO updates the HCP, CPO renders the ignition fragment and HCCO writes the guest IDMS.", configView, idmsView)

		By("reducing the policy on an existing HostedCluster")
		updateHostedCluster(ctx, env, func(hc *hyperv1.HostedCluster) { hc.Spec.ImageContentSources = sources[:1] })
		expectMirrors(ctx, env, sources[:1])
		demo.checkpoint(ctx, "Hosted policy: reduced to one source", "Both outputs keep the same two mirrors for the remaining source, in order.", configView, idmsView)

		By("deleting the guest IDMS without changing the management inputs")
		oldUID, newUID := expectPolicyRecovery(ctx, env, sources[:1])
		demo.checkpoint(ctx, "Hosted policy: deleted guest IDMS recovered",
			fmt.Sprintf("HCCO recreated the IDMS with the same mappings. HC and HCP generations did not change.\n  Deleted UID:  %s\n  Restored UID: %s\nThe simulator requeues after %s; production requeues after 60s on success.", oldUID, newUID, hcpsim.GuestPolicyRequeue), idmsView)

		By("removing the policy and observing cleanup in management and guest")
		updateHostedCluster(ctx, env, func(hc *hyperv1.HostedCluster) { hc.Spec.ImageContentSources = nil })
		expectMirrorRemoval(ctx, env)
		demo.checkpoint(ctx, "Hosted policy: removed", "CPO deleted the ignition fragment. HCCO retained the IDMS and cleared its mappings.", absentConfigView(env), idmsView)
	})

	It("updates guest policy but cannot produce ignition configuration when the CPO step is omitted", func(ctx SpecContext) {
		hc := hostedClusterFixture()
		sources := []hyperv1.ImageContentSource{{
			Source: "source.example.invalid/without-cpo", Mirrors: []string{"mirror.example.invalid/without-cpo"},
		}}
		hc.Spec.ImageContentSources = sources
		env, demo := startScenario(ctx, hcpsim.Scenario{
			Topology:      hcpsim.Topology{HostedControlPlane: true, Guest: true, GuestImagePolicy: true},
			HostedCluster: hc,
		})
		Eventually(func(g Gomega, ctx context.Context) {
			expectGuestMirrors(g, ctx, env, sources)
		}).WithContext(ctx).WithTimeout(hcpsim.EventuallyTimeout).Should(Succeed())
		Consistently(func(ctx context.Context) bool {
			_, err := mirroring.GetConfigMap(ctx, env.Management, env.ControlPlaneNamespace)
			return apierrors.IsNotFound(err)
		}).WithContext(ctx).WithTimeout(2 * time.Second).Should(BeTrue())
		demo.checkpoint(ctx, "Hosted policy: CPO step disabled", "HCCO still publishes the guest IDMS. No producer runs for the ignition fragment.",
			absentConfigView(env), guestView("get", "imagedigestmirrorset", "cluster", "-o", "yaml"))
	})

	It("renders the worker mirror fragment without a guest API", func(ctx SpecContext) {
		hc := hostedClusterFixture()
		sources := []hyperv1.ImageContentSource{{
			Source: "source.example.invalid/release", Mirrors: []string{"mirror.example.invalid/release"},
		}}
		hc.Spec.ImageContentSources = sources
		env, demo := startScenario(ctx, hcpsim.Scenario{
			Topology: hcpsim.Topology{HostedControlPlane: true, IgnitionConfig: true}, HostedCluster: hc,
		})
		Expect(env.Guest).To(BeNil())
		Eventually(func(g Gomega, ctx context.Context) {
			expectIgnitionMirrors(g, ctx, env, sources)
		}).WithContext(ctx).WithTimeout(hcpsim.EventuallyTimeout).Should(Succeed())
		demo.checkpoint(ctx, "Hosted policy: ignition rendered without a guest", "HO and CPO produced the ignition fragment using only the management API.",
			managementView("-n", env.ControlPlaneNamespace, "get", "configmap", mirroring.IgnitionConfigName, "-o", "yaml"))
	})
})

func expectMirrors(ctx context.Context, env *hcpsim.Environment, sources []hyperv1.ImageContentSource) {
	GinkgoHelper()
	Eventually(func(g Gomega, ctx context.Context) {
		hcp := &hyperv1.HostedControlPlane{}
		g.Expect(env.Management.Get(ctx, client.ObjectKey{Namespace: env.ControlPlaneNamespace, Name: env.HostedCluster.Name}, hcp)).To(Succeed())
		g.Expect(hcp.Spec.ImageContentSources).To(Equal(sources))
		expectGuestMirrors(g, ctx, env, sources)
		expectIgnitionMirrors(g, ctx, env, sources)
	}).WithContext(ctx).WithTimeout(hcpsim.EventuallyTimeout).Should(Succeed())
}

func expectIgnitionMirrors(g Gomega, ctx context.Context, env *hcpsim.Environment, sources []hyperv1.ImageContentSource) {
	GinkgoHelper()
	configs, err := mirroring.GetConfigMap(ctx, env.Management, env.ControlPlaneNamespace)
	g.Expect(err).NotTo(HaveOccurred())
	done, reason, err := mirroring.CheckConfigMap(configs, env.ControlPlaneNamespace, sources)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(done).To(BeTrue(), reason)
}

func expectGuestMirrors(g Gomega, ctx context.Context, env *hcpsim.Environment, sources []hyperv1.ImageContentSource) {
	GinkgoHelper()
	objects, err := mirroring.GetIDMS(ctx, env.Guest)
	g.Expect(err).NotTo(HaveOccurred())
	done, reason, err := mirroring.CheckIDMS(objects, sources)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(done).To(BeTrue(), reason)
}

func expectPolicyRecovery(ctx context.Context, env *hcpsim.Environment, sources []hyperv1.ImageContentSource) (string, string) {
	GinkgoHelper()
	hc, hcp := &hyperv1.HostedCluster{}, &hyperv1.HostedControlPlane{}
	hcpKey := client.ObjectKey{Namespace: env.ControlPlaneNamespace, Name: env.HostedCluster.Name}
	Expect(env.Management.Get(ctx, env.HostedCluster, hc)).To(Succeed())
	Expect(env.Management.Get(ctx, hcpKey, hcp)).To(Succeed())
	hcGeneration, hcpGeneration := hc.Generation, hcp.Generation
	objects, err := mirroring.GetIDMS(ctx, env.Guest)
	Expect(err).NotTo(HaveOccurred())
	oldUID := objects[0].UID
	Expect(env.Guest.Delete(ctx, objects[0], client.Preconditions{UID: &oldUID})).To(Succeed())
	var newUID string
	Eventually(func(g Gomega, ctx context.Context) {
		restored, err := mirroring.GetIDMS(ctx, env.Guest)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(restored[0].UID).NotTo(Equal(oldUID))
		done, reason, err := mirroring.CheckIDMS(restored, sources)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(done).To(BeTrue(), reason)
		newUID = string(restored[0].UID)
	}).WithContext(ctx).WithTimeout(hcpsim.EventuallyTimeout).Should(Succeed())
	Expect(env.Management.Get(ctx, env.HostedCluster, hc)).To(Succeed())
	Expect(env.Management.Get(ctx, hcpKey, hcp)).To(Succeed())
	Expect(hc.Generation).To(Equal(hcGeneration))
	Expect(hcp.Generation).To(Equal(hcpGeneration))
	return string(oldUID), newUID
}

func expectMirrorRemoval(ctx context.Context, env *hcpsim.Environment) {
	GinkgoHelper()
	Eventually(func(g Gomega, ctx context.Context) {
		hcp := &hyperv1.HostedControlPlane{}
		g.Expect(env.Management.Get(ctx, client.ObjectKey{Namespace: env.ControlPlaneNamespace, Name: env.HostedCluster.Name}, hcp)).To(Succeed())
		g.Expect(hcp.Spec.ImageContentSources).To(BeEmpty())
		objects, err := mirroring.GetIDMS(ctx, env.Guest)
		g.Expect(err).NotTo(HaveOccurred())
		done, reason := mirroring.CheckEmptyIDMS(objects)
		g.Expect(done).To(BeTrue(), reason)
		_, err = mirroring.GetConfigMap(ctx, env.Management, env.ControlPlaneNamespace)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "ignition fragment should be absent: %v", err)
	}).WithContext(ctx).WithTimeout(hcpsim.EventuallyTimeout).Should(Succeed())
}

func absentConfigView(env *hcpsim.Environment) simulatorView {
	return managementView("-n", env.ControlPlaneNamespace, "get", "configmap", mirroring.IgnitionConfigName, "--ignore-not-found")
}
