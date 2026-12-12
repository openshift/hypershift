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
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	cpconst "github.com/openshift/hypershift/pkg/controlplane"
	"github.com/openshift/hypershift/support/conditions"
	"github.com/openshift/hypershift/support/imageregistry"
	hyperutil "github.com/openshift/hypershift/support/util"
	e2eutil "github.com/openshift/hypershift/test/e2e/util"
	"github.com/openshift/hypershift/test/e2e/v2/internal"
	v2util "github.com/openshift/hypershift/test/e2e/v2/util"

	configv1 "github.com/openshift/api/config/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/kubernetes"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// RegisterHostedClusterHealthTests registers all hosted cluster health test specs.
func RegisterHostedClusterHealthTests(getTestCtx internal.TestContextGetter) {
	ValidateHostedClusterConditionsTest(getTestCtx)
	EnsureCAPIFinalizersTest(getTestCtx)
	EnsureFeatureGateStatusTest(getTestCtx)
	EnsurePayloadArchSetCorrectlyTest(getTestCtx)
	ValidateConfigurationStatusTest(getTestCtx)
	EnsureNodeCountMatchesNodePoolReplicasTest(getTestCtx)
	EnsureOAPIMountsTrustBundleTest(getTestCtx)
}

func ValidateHostedClusterConditionsTest(getTestCtx internal.TestContextGetter) {
	When("hosted cluster is operational", func() {
		It("should have all expected conditions with correct status", Label("hosted-cluster-conditions"), func() {
			tc := getTestCtx()
			hostedCluster, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())

			expectedConditions := conditions.ExpectedHCConditions(hostedCluster)
			delete(expectedConditions, hyperv1.KubeVirtNodesLiveMigratable)
			if !tc.VersionAtLeast(e2eutil.Version421) {
				delete(expectedConditions, hyperv1.DataPlaneConnectionAvailable)
			}
			if !tc.VersionAtLeast(e2eutil.Version422) {
				delete(expectedConditions, hyperv1.ControlPlaneConnectionAvailable)
				delete(expectedConditions, hyperv1.ValidKubeVirtInfraNetworkPolicyRBAC)
			}
			if !tc.VersionAtLeast(e2eutil.Version423) {
				delete(expectedConditions, hyperv1.ConfigOperatorReconciliationSucceeded)
			}

			Expect(expectedConditions).NotTo(BeEmpty(), "expected conditions for hosted cluster %s/%s", hostedCluster.Namespace, hostedCluster.Name)
			Eventually(func(g Gomega) {
				hc := &hyperv1.HostedCluster{}
				g.Expect(tc.MgmtClient.Get(tc.Context, crclient.ObjectKeyFromObject(hostedCluster), hc)).To(Succeed())
				for condType, expectedStatus := range expectedConditions {
					condition := meta.FindStatusCondition(hc.Status.Conditions, string(condType))
					g.Expect(condition).NotTo(BeNil(), "condition %s should be present on hosted cluster %s/%s", condType, hostedCluster.Namespace, hostedCluster.Name)
					g.Expect(condition.Status).To(Equal(expectedStatus), "condition %s should have status %s on hosted cluster %s/%s", condType, expectedStatus, hostedCluster.Namespace, hostedCluster.Name)
				}
			}, 10*time.Minute, 10*time.Second).Should(Succeed())
		})
	})
}

func EnsureCAPIFinalizersTest(getTestCtx internal.TestContextGetter) {
	When("CAPI components are deployed", func() {
		It("should have component finalizers on all CAPI deployments", func() {
			tc := getTestCtx()
			tc.SkipIfVersionBelow(e2eutil.Version422)
			Expect(cpconst.CAPIComponents).NotTo(BeEmpty(),
				"expected CAPI components to be defined in HostedControlPlaneConfiguration")
			for _, name := range cpconst.CAPIComponents {
				deployment := &appsv1.Deployment{}
				Expect(tc.MgmtClient.Get(tc.Context, crclient.ObjectKey{
					Name:      name,
					Namespace: tc.ControlPlaneNamespace,
				}, deployment)).To(Succeed(), "failed to get CAPI deployment %s", name)
				Expect(controllerutil.ContainsFinalizer(deployment, cpconst.ControlPlaneComponentFinalizer)).To(BeTrue(),
					"CAPI deployment %s should have finalizer %s", name, cpconst.ControlPlaneComponentFinalizer)
			}
		})
	})
}

func EnsureFeatureGateStatusTest(getTestCtx internal.TestContextGetter) {
	When("hosted cluster version is completed", func() {
		It("should have feature gate status matching cluster version", func() {
			tc := getTestCtx()
			tc.SkipIfVersionBelow(e2eutil.Version419)
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			hcClient, err := tc.GetHostedClusterClient(hc)
			Expect(err).NotTo(HaveOccurred())

			var currentVersion string
			Eventually(func(g Gomega) {
				cv := &configv1.ClusterVersion{}
				g.Expect(hcClient.Get(tc.Context, crclient.ObjectKey{Name: "version"}, cv)).To(Succeed())
				g.Expect(cv.Status.History).NotTo(BeEmpty())
				g.Expect(cv.Status.History[0].State).To(Equal(configv1.CompletedUpdate))
				currentVersion = cv.Status.History[0].Version
			}, 30*time.Minute, 30*time.Second).Should(Succeed())

			Eventually(func(g Gomega) {
				fg := &configv1.FeatureGate{}
				g.Expect(hcClient.Get(tc.Context, crclient.ObjectKey{Name: "cluster"}, fg)).To(Succeed())
				found := false
				for _, details := range fg.Status.FeatureGates {
					if details.Version == currentVersion {
						found = true
						break
					}
				}
				g.Expect(found).To(BeTrue(), "version %s not found in FeatureGate status", currentVersion)
			}, 10*time.Minute, 10*time.Second).Should(Succeed())
		})
	})
}

func EnsurePayloadArchSetCorrectlyTest(getTestCtx internal.TestContextGetter) {
	When("hosted cluster has a release image", func() {
		It("should set payload arch status correctly", func() {
			tc := getTestCtx()
			hostedCluster, err := getTestCtx().GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())

			imageMetadataProvider := &imageregistry.RegistryClientImageMetadataProvider{}
			Eventually(func(g Gomega) {
				hc := &hyperv1.HostedCluster{}
				g.Expect(tc.MgmtClient.Get(tc.Context, crclient.ObjectKeyFromObject(hostedCluster), hc)).To(Succeed())
				g.Expect(hc.Status.PayloadArch).NotTo(BeEmpty(), "PayloadArch should be set")
				payloadArch, err := hyperutil.DetermineHostedClusterPayloadArch(tc.Context, tc.MgmtClient, hc, imageMetadataProvider)
				g.Expect(err).NotTo(HaveOccurred(), "failed to determine payload arch")
				g.Expect(payloadArch).To(Equal(hc.Status.PayloadArch))
			}, 30*time.Minute, time.Minute).Should(Succeed())
		})
	})
}

func ValidateConfigurationStatusTest(getTestCtx internal.TestContextGetter) {
	When("hosted cluster authentication is configured", func() {
		It("should propagate configuration status consistently", func() {
			tc := getTestCtx()
			hostedCluster, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			tc.SkipIfVersionBelow(e2eutil.Version421)

			hcClient, err := tc.GetHostedClusterClient(hostedCluster)
			Expect(err).NotTo(HaveOccurred())

			Eventually(func(g Gomega) {
				var hostedClusterAuth configv1.Authentication
				g.Expect(hcClient.Get(tc.Context, crclient.ObjectKey{Name: "cluster"}, &hostedClusterAuth)).To(Succeed())

				var hcp hyperv1.HostedControlPlane
				g.Expect(tc.MgmtClient.Get(tc.Context, crclient.ObjectKey{
					Name:      hostedCluster.Name,
					Namespace: tc.ControlPlaneNamespace,
				}, &hcp)).To(Succeed())
				g.Expect(hcp.Status.Configuration).NotTo(BeNil(), "HCP configuration status not set")

				var hc hyperv1.HostedCluster
				g.Expect(tc.MgmtClient.Get(tc.Context, crclient.ObjectKeyFromObject(hostedCluster), &hc)).To(Succeed())
				g.Expect(hc.Status.Configuration).NotTo(BeNil(), "HC configuration status not set")

				g.Expect(hcp.Status.Configuration.Authentication).To(Equal(hostedClusterAuth.Status),
					"HCP authentication status should match hosted cluster Authentication resource")
				g.Expect(hc.Status.Configuration.Authentication).To(Equal(hostedClusterAuth.Status),
					"HC authentication status should match hosted cluster Authentication resource")
				g.Expect(hcp.Status.Configuration.Authentication).To(Equal(hc.Status.Configuration.Authentication),
					"HCP and HC authentication status should be consistent")
			}, 10*time.Minute, 10*time.Second).Should(Succeed())
		})
	})
}

func EnsureNodeCountMatchesNodePoolReplicasTest(getTestCtx internal.TestContextGetter) {
	When("a HostedCluster has ready NodePools", func() {
		BeforeEach(func() {
			getTestCtx().SkipIfPlatform(hyperv1.NonePlatform)
		})

		It("should have one ready guest node per NodePool replica", Label(internal.InformingLabel), func() {
			tc := getTestCtx()
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred(), "failed to get HostedCluster for node-count validation")

			guestClient, err := tc.GetHostedClusterClientWithContext(tc.Context, hc)
			Expect(err).NotTo(HaveOccurred(), "failed to create the guest client for node-count validation")

			nodePools := &hyperv1.NodePoolList{}
			Expect(tc.MgmtClient.List(tc.Context, nodePools, crclient.InNamespace(hc.Namespace))).To(Succeed(),
				"failed to list NodePools for HostedCluster %s/%s", hc.Namespace, hc.Name)

			clusterNodePools := make([]hyperv1.NodePool, 0, len(nodePools.Items))
			for _, nodePool := range nodePools.Items {
				if nodePool.Spec.ClusterName == hc.Name && nodePool.DeletionTimestamp.IsZero() {
					clusterNodePools = append(clusterNodePools, nodePool)
				}
			}
			if len(clusterNodePools) == 0 {
				Skip(fmt.Sprintf("HostedCluster %s/%s has no matching NodePools", hc.Namespace, hc.Name))
			}

			for _, nodePool := range clusterNodePools {
				guestNodes := &corev1.NodeList{}
				Expect(guestClient.List(tc.Context, guestNodes, crclient.MatchingLabels{
					hyperv1.NodePoolLabel: nodePool.Name,
				})).To(Succeed(), "failed to list guest nodes for NodePool %s/%s", nodePool.Namespace, nodePool.Name)

				readyNodes := 0
				for _, node := range guestNodes.Items {
					isReady := false
					for _, condition := range node.Status.Conditions {
						if condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue {
							isReady = true
							break
						}
					}
					Expect(isReady).To(BeTrue(), "guest node %s for NodePool %s/%s should be Ready", node.Name, nodePool.Namespace, nodePool.Name)
					if isReady {
						readyNodes++
					}
				}

				if nodePool.Spec.AutoScaling != nil {
					minReplicas := 0
					if nodePool.Spec.AutoScaling.Min != nil {
						minReplicas = int(*nodePool.Spec.AutoScaling.Min)
					}
					Expect(readyNodes).To(BeNumerically(">=", minReplicas),
						"autoscaled NodePool %s/%s should have at least its minimum ready nodes", nodePool.Namespace, nodePool.Name)
					Expect(readyNodes).To(BeNumerically("<=", int(nodePool.Spec.AutoScaling.Max)),
						"autoscaled NodePool %s/%s should not exceed its maximum ready nodes", nodePool.Namespace, nodePool.Name)
					continue
				}

				expectedReplicas := 0
				if nodePool.Spec.Replicas != nil {
					expectedReplicas = int(*nodePool.Spec.Replicas)
				}
				Expect(readyNodes).To(Equal(expectedReplicas),
					"NodePool %s/%s should have one ready guest node per replica", nodePool.Namespace, nodePool.Name)
			}
		})
	})
}

func EnsureOAPIMountsTrustBundleTest(getTestCtx internal.TestContextGetter) {
	When("the hosted control plane runs OpenShift API pods", func() {
		It("should mount the expected CA bundle in OpenShift API pods", Label(internal.InformingLabel), func() {
			tc := getTestCtx()
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred(), "failed to get HostedCluster for OpenShift API trust validation")
			mgmtClientset, err := kubernetes.NewForConfig(tc.MgmtRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to create management clientset for OpenShift API trust validation")

			podList := &corev1.PodList{}
			Expect(tc.MgmtClient.List(tc.Context, podList,
				crclient.InNamespace(tc.ControlPlaneNamespace),
				crclient.MatchingLabels{"app": "openshift-apiserver"},
			)).To(Succeed(), "failed to list OpenShift API pods")

			runningPods := make([]corev1.Pod, 0, len(podList.Items))
			for _, pod := range podList.Items {
				if pod.Status.Phase == corev1.PodRunning && pod.DeletionTimestamp.IsZero() {
					runningPods = append(runningPods, pod)
				}
			}
			Expect(runningPods).NotTo(BeEmpty(), "running OpenShift API pods should exist in %s", tc.ControlPlaneNamespace)

			for _, pod := range runningPods {
				volumeNames := make(map[string]struct{}, len(pod.Spec.Volumes))
				for _, volume := range pod.Spec.Volumes {
					volumeNames[volume.Name] = struct{}{}
				}
				if hc.Spec.AdditionalTrustBundle != nil && hc.Spec.AdditionalTrustBundle.Name != "" {
					Expect(volumeNames).To(HaveKey("additional-trust-bundle"),
						"OpenShift API pod %s should mount the additional trust bundle", pod.Name)
				}
				if hc.Spec.Configuration != nil && hc.Spec.Configuration.Proxy != nil && hc.Spec.Configuration.Proxy.TrustedCA.Name != "" {
					Expect(volumeNames).To(HaveKey("proxy-additional-trust-bundle"),
						"OpenShift API pod %s should mount the proxy trust bundle", pod.Name)
				}
				_, err := v2util.RunCommandInPod(tc.Context, mgmtClientset, tc.MgmtRESTConfig,
					tc.ControlPlaneNamespace, pod.Name, "openshift-apiserver", "test", "-f", "/etc/pki/tls/certs/ca-bundle.crt")
				Expect(err).NotTo(HaveOccurred(), "OpenShift API pod %s should contain the system CA bundle", pod.Name)
			}
		})
	})
}

var _ = Describe("[sig-hypershift][Jira:Hypershift][Feature:Health] Hosted Cluster Health", Label("hosted-cluster-health"), func() {
	var testCtx *internal.TestContext

	BeforeEach(func() {
		testCtx = internal.GetTestContext()
		Expect(testCtx).NotTo(BeNil(), "test context should be set up in BeforeSuite")
	})

	RegisterHostedClusterHealthTests(func() *internal.TestContext { return testCtx })
})
