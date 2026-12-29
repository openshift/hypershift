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
	"context"
	"net/netip"
	"net/url"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	cpomanifests "github.com/openshift/hypershift/pkg/manifests/cpo"
	"github.com/openshift/hypershift/support/netutil"
	"github.com/openshift/hypershift/test/e2e/v2/internal"
	"github.com/openshift/hypershift/test/e2e/v2/util/deterministiclb"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("[sig-hypershift][Jira:Hypershift][Feature:DeterministicLBIP] Agent Cilium deterministic LoadBalancer IP", Label("agent-cilium-deterministic-lb-ip", internal.InformingLabel), func() {
	// This annotation and condition pair requires Cilium v1.16 or newer.
	const (
		ipAnnotation        = "lbipam.cilium.io/ips"
		allocationCondition = "cilium.io/IPAMRequestSatisfied"
	)
	var tc *internal.TestContext
	var strategy *hyperv1.ServicePublishingStrategy
	var expectedIP string

	BeforeEach(func() {
		tc = internal.GetTestContext()
		Expect(tc).NotTo(BeNil(), "test context should be set up in BeforeSuite")
		hc, err := tc.GetHostedCluster()
		Expect(err).NotTo(HaveOccurred(), "read the HostedCluster")
		if hc.Spec.Platform.Type != hyperv1.AgentPlatform {
			Skip("requires an Agent guest")
		}
		strategy = netutil.ServicePublishingStrategyByTypeByHC(hc, hyperv1.APIServer)
		if strategy == nil || strategy.Type != hyperv1.LoadBalancer || strategy.LoadBalancer == nil ||
			strategy.LoadBalancer.ServiceAnnotations[ipAnnotation] == "" {
			Skip("requires APIServer LoadBalancer publishing with a Cilium IPAM address request")
		}
		reservedIP := internal.GetEnvVarValue("E2E_EXPECTED_DETERMINISTIC_LB_IP")
		if reservedIP == "" {
			Skip("requires a reserved address in the management cluster's Cilium LB IPAM pool")
		}
		ip, err := netip.ParseAddr(reservedIP)
		Expect(err).NotTo(HaveOccurred(), "parse the reserved Cilium IPv4 address")
		ip = ip.Unmap()
		if !ip.Is4() {
			Skip("requires an IPv4 Cilium LB IPAM pool")
		}
		expectedIP = ip.String()
	})

	It("should serve the guest API on the IPv4 address requested from Cilium LB IPAM", func() {
		requestedIPs := strategy.LoadBalancer.ServiceAnnotations[ipAnnotation]
		Expect(deterministiclb.AnnotationIPs(requestedIPs)).To(ContainElement(expectedIP), "the HostedCluster must request the reserved IPv4 address")
		service := cpomanifests.KubeAPIServerService(tc.ControlPlaneNamespace)
		Expect(tc.MgmtClient.Get(tc.Context, crclient.ObjectKeyFromObject(service), service)).To(Succeed(), "read the KAS Service")
		Expect(deterministiclb.CheckServiceConfiguration(service, strategy.LoadBalancer)).To(Succeed())
		Expect(deterministiclb.CheckOtherLBServices(tc.Context, tc.MgmtClient, service.Namespace, service.Name, strategy.LoadBalancer)).To(Succeed())
		Expect(service.Status.LoadBalancer.Ingress).To(ContainElement(HaveField("IP", expectedIP)))
		allocation := meta.FindStatusCondition(service.Status.Conditions, allocationCondition)
		Expect(allocation).NotTo(BeNil(), "Cilium must report the allocation on the KAS Service")
		Expect(allocation.Status).To(Equal(metav1.ConditionTrue), "%s: %s: %s", allocation.Type, allocation.Reason, allocation.Message)

		hc, err := tc.GetHostedCluster()
		Expect(err).NotTo(HaveOccurred(), "refresh the HostedCluster after reading the Service")
		for _, conditionType := range []hyperv1.ConditionType{hyperv1.SupportedHostedCluster, hyperv1.DeterministicLBIPSupported} {
			condition := meta.FindStatusCondition(hc.Status.Conditions, string(conditionType))
			Expect(condition).NotTo(BeNil(), "HostedCluster condition %s", conditionType)
			Expect(condition.Status).To(Equal(metav1.ConditionTrue), "%s: %s: %s", conditionType, condition.Reason, condition.Message)
		}
		Expect(hc.Status.ControlPlaneEndpoint.Host).To(Equal(expectedIP))

		guestConfig, err := tc.GetHostedClusterRESTConfig(hc)
		Expect(err).NotTo(HaveOccurred(), "load guest kubeconfig")
		endpoint, err := url.Parse(guestConfig.Host)
		Expect(err).NotTo(HaveOccurred(), "parse the guest kubeconfig endpoint")
		Expect(endpoint.Hostname()).To(Equal(expectedIP), "the guest request must exercise the Cilium VIP")
		guest, err := kubernetes.NewForConfig(guestConfig)
		Expect(err).NotTo(HaveOccurred(), "create the guest API client")
		ctx, cancel := context.WithTimeout(tc.Context, 30*time.Second)
		defer cancel()
		_, err = guest.CoreV1().Namespaces().Get(ctx, "kube-system", metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred(), "reach the guest API through the assigned Cilium VIP")
	})
})
