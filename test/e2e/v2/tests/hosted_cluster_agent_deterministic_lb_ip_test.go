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
	"fmt"
	"net/netip"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	cpomanifests "github.com/openshift/hypershift/pkg/manifests/cpo"
	"github.com/openshift/hypershift/support/netutil"
	"github.com/openshift/hypershift/test/e2e/v2/internal"
	"github.com/openshift/hypershift/test/e2e/v2/util/deterministiclb"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("[sig-hypershift][Jira:Hypershift][Feature:DeterministicLBIP] Agent Hosted Cluster Deterministic LoadBalancer IP", Label("lifecycle", "agent-metallb-deterministic-lb-ip", internal.InformingLabel), func() {
	const ipAnnotation = "metallb.io/loadBalancerIPs"
	const poolAnnotation = "metallb.io/ip-allocated-from-pool"
	const lbClass = "metallb.io/metallb"
	var tc *internal.TestContext
	var strategy *hyperv1.ServicePublishingStrategy
	var expectedIP, poolName string

	BeforeEach(func() {
		tc = internal.GetTestContext()
		Expect(tc).NotTo(BeNil(), "test context should be set up in BeforeSuite")
		hc, err := tc.GetHostedCluster()
		Expect(err).NotTo(HaveOccurred(), "read the HostedCluster")
		if hc.Spec.Platform.Type != hyperv1.AgentPlatform {
			Skip(fmt.Sprintf("requires an Agent guest, got platform %s", hc.Spec.Platform.Type))
		}
		expectedIP = internal.GetEnvVarValue("E2E_EXPECTED_DETERMINISTIC_LB_IP")
		if expectedIP == "" {
			Skip("requires the IPv4 address reserved by the management cluster's MetalLB pool")
		}
		ip, err := netip.ParseAddr(expectedIP)
		Expect(err).NotTo(HaveOccurred(), "parse the reserved MetalLB IPv4 address")
		ip = ip.Unmap()
		Expect(ip.Is4()).To(BeTrue(), "the reserved MetalLB address must be IPv4")
		expectedIP = ip.String()
		poolName = internal.GetEnvVarValue("E2E_METALLB_IP_POOL")
		if poolName == "" {
			poolName = "deterministic-kas-ip" // Default pool in the dedicated Agent/MetalLB job.
		}

		strategy = netutil.ServicePublishingStrategyByTypeByHC(hc, hyperv1.APIServer)
		if strategy == nil || strategy.Type != hyperv1.LoadBalancer || strategy.LoadBalancer == nil ||
			strategy.LoadBalancer.ServiceAnnotations[ipAnnotation] == "" || strategy.LoadBalancer.LoadBalancerClass == "" {
			Skip("requires APIServer LoadBalancer publishing with a MetalLB IP request and loadBalancerClass")
		}
	})

	It("should preserve the fixed MetalLB IPv4 address, class and pool annotation across reconciliation", func() {
		requestedIP, err := netip.ParseAddr(strategy.LoadBalancer.ServiceAnnotations[ipAnnotation])
		Expect(err).NotTo(HaveOccurred(), "parse the MetalLB IP requested by the HostedCluster")
		Expect(requestedIP.Unmap().String()).To(Equal(expectedIP))
		Expect(strategy.LoadBalancer.LoadBalancerClass).To(Equal(lbClass))
		service := cpomanifests.KubeAPIServerService(tc.ControlPlaneNamespace)
		key := crclient.ObjectKeyFromObject(service)
		expectExclusiveIPRequest := func() {
			GinkgoHelper()
			services := &corev1.ServiceList{}
			Expect(tc.MgmtClient.List(tc.Context, services, crclient.InNamespace(key.Namespace))).To(Succeed())
			for _, other := range services.Items {
				if other.Name != key.Name {
					Expect(other.Annotations).NotTo(HaveKey(ipAnnotation), "unexpected KAS IP annotation on Service %s/%s", other.Namespace, other.Name)
				}
			}
		}
		Expect(tc.MgmtClient.Get(tc.Context, key, service)).To(Succeed(), "read the KAS Service")
		Expect(service.Spec.Type).To(Equal(corev1.ServiceTypeLoadBalancer))
		Expect(service.Spec.LoadBalancerClass).To(HaveValue(Equal(lbClass)))
		Expect(service.Annotations).To(HaveKeyWithValue(ipAnnotation, strategy.LoadBalancer.ServiceAnnotations[ipAnnotation]))
		Expect(service.Status.LoadBalancer.Ingress).To(ContainElement(HaveField("IP", expectedIP)))
		Expect(service.Annotations).To(HaveKeyWithValue(poolAnnotation, poolName))
		expectExclusiveIPRequest()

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
		guest, err := kubernetes.NewForConfig(guestConfig)
		Expect(err).NotTo(HaveOccurred(), "create the guest API client")
		ctx, cancel := context.WithTimeout(tc.Context, 30*time.Second)
		defer cancel()
		_, err = guest.CoreV1().Namespaces().Get(ctx, "kube-system", metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred(), "reach the guest API through MetalLB")

		Expect(deterministiclb.CheckReconciliation(tc.Context, tc.MgmtClient, hc, service, strategy.LoadBalancer, []string{expectedIP}, poolAnnotation)).To(Succeed(), "trigger and verify KAS Service reconciliation")
		Expect(tc.MgmtClient.Get(tc.Context, key, service)).To(Succeed(), "read the KAS Service after reconciliation")
		Expect(service.Annotations).To(HaveKeyWithValue(poolAnnotation, poolName))

		expectExclusiveIPRequest()
	})
})
