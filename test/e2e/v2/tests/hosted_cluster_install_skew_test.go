//go:build e2ev2

package tests

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/thirdparty/library-go/pkg/image/reference"
	"github.com/openshift/hypershift/test/e2e/v2/internal"

	configv1 "github.com/openshift/api/config/v1"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("[sig-hypershift][Jira:Hypershift][Feature:ControlPlaneUpgrade] Hosted cluster install-time release skew",
	Label("hosted-cluster-install-skew", internal.InformingLabel), func() {
		It("installs the selected control plane with the older data plane and workers", func() {
			tc := internal.GetTestContext()
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred(), "get HostedCluster %s/%s", tc.ClusterNamespace, tc.ClusterName)

			controlPlane := configv1.Release{
				Image:   installSkewEnvOrSkip("HOSTED_CLUSTER_CONTROL_PLANE_RELEASE_IMAGE"),
				Version: installSkewEnvOrSkip("HOSTED_CLUSTER_CONTROL_PLANE_RELEASE_VERSION"),
			}
			dataPlane := configv1.Release{
				Image:   installSkewEnvOrSkip("HOSTED_CLUSTER_DATA_PLANE_RELEASE_IMAGE"),
				Version: installSkewEnvOrSkip("HOSTED_CLUSTER_DATA_PLANE_RELEASE_VERSION"),
			}
			Expect(installReleaseDigest(controlPlane.Image)).NotTo(Equal(installReleaseDigest(dataPlane.Image)), "install-skew inputs must select distinct payload digests")
			Expect(controlPlane.Version).NotTo(Equal(dataPlane.Version), "install-skew inputs must select distinct versions")

			By("Checking the installed release and completed history for each hosted plane")
			expectInstalledPlaneReleases(Default, hc, controlPlane, dataPlane)

			By("Checking the installed worker release and Ready nodes")
			pools := &hyperv1.NodePoolList{}
			Expect(tc.MgmtClient.List(tc.Context, pools, crclient.InNamespace(hc.Namespace))).To(Succeed(), "list NodePools in namespace %s", hc.Namespace)
			Expect(pools.Items).NotTo(BeEmpty(), "expected NodePools in namespace %s", hc.Namespace)
			hosted, err := tc.GetHostedClusterClientWithContext(tc.Context, hc)
			Expect(err).NotTo(HaveOccurred(), "create client for HostedCluster %s/%s", hc.Namespace, hc.Name)
			foundPool, checkedFixedPool := false, false
			for i := range pools.Items {
				pool := &pools.Items[i]
				if pool.Spec.ClusterName != hc.Name {
					continue
				}
				foundPool = true
				if pool.Spec.AutoScaling != nil {
					continue
				}
				Expect(pool.Spec.Release.Image).To(Equal(dataPlane.Image), "NodePool %s desired release", pool.Name)
				Expect(pool.Status.Version).To(Equal(dataPlane.Version), "NodePool %s completed release", pool.Name)
				Expect(pool.Spec.Replicas).To(HaveValue(BeNumerically(">", 0)), "expected a fixed-size worker pool with replicas for NodePool %s", pool.Name)
				expectReadyNodesForPool(Default, tc.Context, hosted, pool, *pool.Spec.Replicas)
				checkedFixedPool = true
			}
			Expect(foundPool).To(BeTrue(), "expected at least one NodePool for HostedCluster %s/%s", hc.Namespace, hc.Name)
			if !checkedFixedPool {
				Skip("install skew worker checks require a fixed-size NodePool")
			}
		})
	})

func installSkewEnvOrSkip(name string) string {
	GinkgoHelper()
	value := internal.GetEnvVarValue(name)
	if value == "" {
		Skip("install-time release skew requires " + name)
	}
	return value
}

func installReleaseDigest(image string) string {
	GinkgoHelper()
	ref, err := reference.Parse(image)
	Expect(err).NotTo(HaveOccurred(), "parse release image %q", image)
	Expect(ref.ID).NotTo(BeEmpty(), "expected a digest-pinned release image, got %q", image)
	return ref.ID
}

func expectInstalledPlaneReleases(g Gomega, hc *hyperv1.HostedCluster, controlPlane, dataPlane configv1.Release) {
	GinkgoHelper()
	g.Expect(hc.Spec.ControlPlaneRelease).To(Equal(&hyperv1.Release{Image: controlPlane.Image}), "install skew requires spec.controlPlaneRelease to pin the hosted control-plane image")
	g.Expect(hc.Spec.Release.Image).To(Equal(dataPlane.Image), "configured hosted data-plane release image")
	expectHostedPlaneVersions(g, hc, controlPlane.Image, dataPlane.Image)
	if len(hc.Status.ControlPlaneVersion.History) > 0 {
		entry := hc.Status.ControlPlaneVersion.History[0]
		g.Expect(entry.Image).To(Equal(controlPlane.Image), "completed hosted control-plane image")
		g.Expect(entry.Version).To(Equal(controlPlane.Version), "completed hosted control-plane version")
	}
	if hc.Status.Version != nil && len(hc.Status.Version.History) > 0 {
		entry := hc.Status.Version.History[0]
		g.Expect(entry.Image).To(Equal(dataPlane.Image), "completed hosted data-plane image")
		g.Expect(entry.Version).To(Equal(dataPlane.Version), "completed hosted data-plane version")
	}
}
