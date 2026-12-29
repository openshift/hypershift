//go:build e2ev2

/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package tests

import (
	"net/netip"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/netutil"
	"github.com/openshift/hypershift/test/e2e/v2/internal"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("[sig-hypershift][Jira:Hypershift][Feature:DeterministicLBIP] Azure Hosted Cluster Deterministic LoadBalancer IP", Label("azure-deterministic-lb-ip", internal.InformingLabel), func() {
	It("should serve the guest API on the reserved IPv4 address through kube-apiserverlb", func() {
		const ipAnnotation = "service.beta.kubernetes.io/azure-load-balancer-ipv4"
		const publicServiceName = "kube-apiserverlb"
		const publicServicePort int32 = 7443
		tc := internal.GetTestContext()
		Expect(tc).NotTo(BeNil(), "test context should be set up in BeforeSuite")
		hc, err := tc.GetHostedCluster()
		Expect(err).NotTo(HaveOccurred(), "read the HostedCluster")
		if hc.Spec.Platform.Type != hyperv1.AzurePlatform {
			Skip("requires an Azure guest")
		}
		Expect(hc.Spec.Platform.Azure).NotTo(BeNil())
		if hc.Spec.Platform.Azure.Topology != hyperv1.AzureTopologyPublic {
			Skip("requires an Azure guest with public-only endpoint access")
		}

		expectedIP := internal.GetEnvVarValue("E2E_EXPECTED_DETERMINISTIC_LB_IP")
		if expectedIP == "" {
			Skip("requires E2E_EXPECTED_DETERMINISTIC_LB_IP from the Azure public IP reservation")
		}
		ip, err := netip.ParseAddr(expectedIP)
		Expect(err).NotTo(HaveOccurred(), "E2E_EXPECTED_DETERMINISTIC_LB_IP must contain the reserved Azure IP")
		Expect(ip.Is4()).To(BeTrue(), "the reserved Azure IP must be IPv4")

		strategy := netutil.ServicePublishingStrategyByTypeByHC(hc, hyperv1.APIServer)
		Expect(strategy).NotTo(BeNil(), "APIServer publishing strategy")
		Expect(strategy.Type).To(Equal(hyperv1.LoadBalancer))
		Expect(strategy.LoadBalancer).NotTo(BeNil())
		Expect(strategy.LoadBalancer.ServiceAnnotations).To(HaveKeyWithValue(ipAnnotation, expectedIP))
		supported := meta.FindStatusCondition(hc.Status.Conditions, string(hyperv1.DeterministicLBIPSupported))
		Expect(supported).NotTo(BeNil(), "DeterministicLBIPSupported condition")
		Expect(supported.Status).To(Equal(metav1.ConditionTrue), "DeterministicLBIPSupported: %s: %s", supported.Reason, supported.Message)

		publicService := &corev1.Service{}
		Expect(tc.MgmtClient.Get(tc.Context, crclient.ObjectKey{Namespace: tc.ControlPlaneNamespace, Name: publicServiceName}, publicService)).To(Succeed())
		Expect(publicService.Spec.Type).To(Equal(corev1.ServiceTypeLoadBalancer))
		Expect(publicService.Spec.Ports).To(ContainElement(HaveField("Port", publicServicePort)))
		Expect(publicService.Annotations).To(HaveKeyWithValue(ipAnnotation, expectedIP))
		Expect(publicService.Status.LoadBalancer.Ingress).To(ContainElement(HaveField("IP", expectedIP)))

		services := &corev1.ServiceList{}
		Expect(tc.MgmtClient.List(tc.Context, services, crclient.InNamespace(tc.ControlPlaneNamespace))).To(Succeed())
		Expect(services.Items).To(ContainElement(And(HaveField("Name", "kube-apiserver"), HaveField("Spec.Type", corev1.ServiceTypeClusterIP))))
		Expect(services.Items).NotTo(ContainElement(HaveField("Name", "kube-apiserver-private")), "a public guest must not create a private KAS Service")
		Expect(services.Items).NotTo(ContainElement(And(
			Not(HaveField("Name", publicServiceName)),
			HaveField("Annotations", HaveKey(ipAnnotation)),
		)), "only %s may receive the Azure IPv4 annotation", publicServiceName)

		Expect(hc.Status.ControlPlaneEndpoint.Host).To(Equal(expectedIP))
		Expect(hc.Status.ControlPlaneEndpoint.Port).To(Equal(publicServicePort))
		guest, err := tc.GetHostedClusterClientWithContext(tc.Context, hc)
		Expect(err).NotTo(HaveOccurred(), "load guest kubeconfig")
		Expect(guest.Get(tc.Context, crclient.ObjectKey{Name: "kube-system"}, &corev1.Namespace{})).To(Succeed(), "reach the guest API")
	})
})
