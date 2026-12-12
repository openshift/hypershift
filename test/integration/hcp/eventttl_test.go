//go:build hcpsim

package hcp

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/pkg/manifests"
	cpomanifests "github.com/openshift/hypershift/pkg/manifests/cpo"
	"github.com/openshift/hypershift/support/config"
	"github.com/openshift/hypershift/support/imageprovider"
	"github.com/openshift/hypershift/support/releaseinfo"
	"github.com/openshift/hypershift/test/integration/internal/hcpsim"
	"github.com/openshift/hypershift/test/internal/kasconfig"

	configv1 "github.com/openshift/api/config/v1"
	imagev1 "github.com/openshift/api/image/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("[sig-hypershift][Jira:Hypershift][Feature:EventTTL] KAS event TTL configuration", Label("event-ttl"), func() {
	It("renders and restores the event TTL without a guest", func(ctx SpecContext) {
		hc := hostedClusterFixture()
		hc.Spec.Release.Image = "release.example.invalid/ocp:5.1.0"
		scenario := hostedControlPlane(hc)
		scenario.FeatureSet = configv1.TechPreviewNoUpgrade
		scenario.Topology.KubeAPIServerConfig = true
		scenario.ReleaseImages = imageprovider.New(&releaseinfo.ReleaseImage{ImageStream: &imagev1.ImageStream{
			Spec: imagev1.ImageStreamSpec{Tags: []imagev1.TagReference{{
				Name:        "hyperkube",
				From:        &corev1.ObjectReference{Kind: "DockerImage", Name: "release.example.invalid/hyperkube:1.36.3"},
				Annotations: map[string]string{"io.openshift.build.versions": "kubernetes=1.36.3"},
			}}},
		}})
		scenario.ManagementObjects = []client.Object{&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      config.FeatureGateConfigMapName,
				Namespace: manifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name),
			},
			Data: map[string]string{config.FeatureGateConfigKey: `apiVersion: config.openshift.io/v1
kind: FeatureGate
metadata:
  name: cluster
spec:
  featureSet: TechPreviewNoUpgrade
status:
  featureGates:
  - version: 5.1.0
    enabled:
    - name: DRADeviceTaintRules
    - name: KubeAPIServerEventTTL
`},
		}}
		env, demo := startScenario(ctx, scenario)
		Expect(env.Guest).To(BeNil())
		view := managementView("-n", env.ControlPlaneNamespace, "get", "configmap",
			cpomanifests.KubeAPIServerConfigMap(env.ControlPlaneNamespace).Name, "-o", "yaml")
		checkTTL := func(expected string) {
			GinkgoHelper()
			Eventually(func(g Gomega, ctx context.Context) {
				ttl, err := kasconfig.EventTTL(ctx, env.Management, env.ControlPlaneNamespace)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(ttl).To(Equal(expected))
			}).WithContext(ctx).WithTimeout(hcpsim.EventuallyTimeout).Should(Succeed())
		}

		By("observing the rendered default")
		checkTTL("180m")
		hcpKey := client.ObjectKey{Namespace: env.ControlPlaneNamespace, Name: hc.Name}
		original := &hyperv1.HostedControlPlane{}
		Expect(env.Management.Get(ctx, hcpKey, original)).To(Succeed())
		updateHostedCluster(ctx, env, func(hc *hyperv1.HostedCluster) {
			hc.Spec.OperatorConfiguration = &hyperv1.OperatorConfiguration{
				KubeAPIServer: hyperv1.KubeAPIServerOperatorSpec{EventTTLMinutes: 30},
			}
		})
		By("observing the new value in the ConfigMap rendered by CPO")
		checkTTL("30m")
		current := &hyperv1.HostedControlPlane{}
		Expect(env.Management.Get(ctx, hcpKey, current)).To(Succeed())
		Expect(current.UID).To(Equal(original.UID), "a day-2 change must preserve the control plane object")
		demo.checkpoint(ctx, "KAS config: event TTL changed", "HO propagated the HostedCluster input and the production KAS adapter rendered event-ttl: 30m. No guest KAS workload is running.", view)

		updateHostedCluster(ctx, env, func(hc *hyperv1.HostedCluster) { hc.Spec.OperatorConfiguration = nil })
		By("observing the default after clearing the input")
		checkTTL("180m")
		demo.checkpoint(ctx, "KAS config: default event TTL restored", "The production KAS adapter restored event-ttl: 180m after the day-2 update.", view)
	})
})
