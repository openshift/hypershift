//go:build e2ev2

package tests

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
	awskarpenterv1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/blang/semver"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	hyperkarpenterv1 "github.com/openshift/hypershift/api/karpenter/v1"
	awsutil "github.com/openshift/hypershift/cmd/infra/aws/util"
	karpenterassets "github.com/openshift/hypershift/karpenter-operator/controllers/karpenter/assets"
	cpconst "github.com/openshift/hypershift/pkg/controlplane"
	"github.com/openshift/hypershift/pkg/manifests"
	npmetrics "github.com/openshift/hypershift/pkg/metrics/nodepool"
	supportawsutil "github.com/openshift/hypershift/support/awsutil"
	karpenterutil "github.com/openshift/hypershift/support/karpenter"
	"github.com/openshift/hypershift/support/releaseinfo"
	"github.com/openshift/hypershift/support/supportedversion"
	e2eutil "github.com/openshift/hypershift/test/e2e/util"
	"github.com/openshift/hypershift/test/e2e/v2/internal"
	v2util "github.com/openshift/hypershift/test/e2e/v2/util"
	dto "github.com/prometheus/client_model/go"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/wait"
	kubeclient "k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	karpenterv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/yaml"
)

//go:embed assets/karpenter-kubelet-checker-pod.yaml
var kubeletCheckerPodRaw []byte

var kubeletCheckerPodTemplate = func() *corev1.Pod {
	pod := &corev1.Pod{}
	if err := yaml.Unmarshal(kubeletCheckerPodRaw, pod); err != nil {
		panic(err)
	}
	return pod
}()

func RegisterKarpenterTests(getTestCtx internal.TestContextGetter) {
	// Note: in the v1 tests, parallel subtests that provision nodes must create
	// their own OpenshiftEC2NodeClass rather than using the "default" class, because
	// the instance-profile test mutates the default EC2NodeClass which would trigger
	// NodeClassDrift on any NodeClaims referencing it.
	//
	// In v2, all the tests are serialized within a cluster. The note on parallelism
	// is preserved to help inform future refactors.

	KarpenterPlumbingTests(getTestCtx)
	KarpenterARM64ProvisioningTest(getTestCtx)
	KarpenterInstanceProfileTest(getTestCtx)
	KarpenterNodeClassVersionTest(getTestCtx)
	KarpenterCapacityReservationTest(getTestCtx)
	KarpenterArbitrarySubnetTest(getTestCtx)
	KarpenterKubeletPropagationTest(getTestCtx)
	KarpenterAutoNodeLifecycleTest(getTestCtx)
	KarpenterCPUOptionsNestedVirtualization(getTestCtx)
	KarpenterInterruptionQueueTest(getTestCtx)
	// This test intentionally leaves dangling resources so cluster teardown must
	// force-terminate nodes despite a blocking PDB. It must run last.
	KarpenterBillingConsolidationTest(getTestCtx)
}

var _ = Describe("[sig-hypershift][Jira:Hypershift] Karpenter",
	Label("lifecycle", "karpenter", internal.InformingLabel), Ordered, func() {
		var testCtx *internal.TestContext

		BeforeEach(func() {
			testCtx = internal.GetTestContext()
			Expect(testCtx).NotTo(BeNil(), "test context should be set up in BeforeSuite")

			testCtx.SkipIfVersionBelow(v2util.Version422)
		})

		RegisterKarpenterTests(func() *internal.TestContext { return testCtx })
	})

// ---------------------------------------------------------------------------
// Plumbing tests — stateless validation of Karpenter infrastructure
// ---------------------------------------------------------------------------

func KarpenterPlumbingTests(getTestCtx internal.TestContextGetter) {
	Context("[Feature:AutoNode] Karpenter Plumbing", func() {
		BeforeEach(func() {
			tc := getTestCtx()
			tc.SkipIfNotPlatform(hyperv1.AWSPlatform)
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			if !karpenterutil.IsKarpenterEnabled(hc.Spec.AutoNode) {
				Skip("AutoNode not configured on hosted cluster")
			}
		})

		It("should expose Karpenter metrics", func() {
			tc := getTestCtx()
			ctx := tc.Context
			t := GinkgoTB()
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())

			karpenterMetrics := []string{
				karpenterassets.KarpenterBuildInfoMetricName,
				karpenterassets.KarpenterOperatorInfoMetricName,
			}
			karpenterNamespace := manifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name)

			By("Waiting for Karpenter and Karpenter operator metrics to be exposed")
			err = wait.PollUntilContextTimeout(ctx, 10*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
				kmf, err := e2eutil.GetMetricsFromPod(ctx, tc.MgmtClient, cpconst.KarpenterComponentName, cpconst.KarpenterComponentName, karpenterNamespace, "8080")
				if err != nil {
					GinkgoWriter.Printf("Unable to get Karpenter metrics: %v\n", err)
					return false, nil
				}
				komf, err := e2eutil.GetMetricsFromPod(ctx, tc.MgmtClient, cpconst.KarpenterOperatorComponentName, cpconst.KarpenterOperatorComponentName, karpenterNamespace, "8080")
				if err != nil {
					GinkgoWriter.Printf("Unable to get Karpenter metrics: %v\n", err)
					return false, nil
				}
				combined := map[string]*dto.MetricFamily{}
				if kmf != nil {
					maps.Copy(combined, kmf)
				}
				if komf != nil {
					maps.Copy(combined, komf)
				}
				for _, metricName := range karpenterMetrics {
					if !e2eutil.ValidateMetricPresence(t, combined, metricName, "", "", metricName, true) {
						return false, nil
					}
				}

				GinkgoWriter.Printf("Expected metrics are exposed: %v\n", karpenterMetrics)
				return true, nil
			})
			Expect(err).NotTo(HaveOccurred(), "failed to validate Karpenter metrics")
		})

		It("should report AutoNode vCPUs status as 0 when no Karpenter nodes are provisioned", func() {
			tc := getTestCtx()
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			v2util.WaitForAutoNodeStatusVCPUs(Default, tc.Context, tc.MgmtClient, hc, 0)
		})

		It("should have Karpenter CRDs installed in the hosted cluster", func() {
			tc := getTestCtx()
			ctx := tc.Context
			t := GinkgoTB()
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			hcClient, err := tc.GetHostedClusterClient(hc)
			Expect(err).NotTo(HaveOccurred())

			expectedCRDs := []string{
				"ec2nodeclasses.karpenter.k8s.aws",
				"openshiftec2nodeclasses.karpenter.hypershift.openshift.io",
				"nodepools.karpenter.sh",
				"nodeclaims.karpenter.sh",
			}
			for _, crdName := range expectedCRDs {
				e2eutil.EventuallyObject(t, ctx, fmt.Sprintf("CRD %s to exist in the hosted cluster", crdName),
					func(ctx context.Context) (*apiextensionsv1.CustomResourceDefinition, error) {
						crd := &apiextensionsv1.CustomResourceDefinition{}
						err := hcClient.Get(ctx, crclient.ObjectKey{Name: crdName}, crd)
						return crd, err
					},
					nil,
					e2eutil.WithTimeout(2*time.Minute),
				)
			}
		})

		It("should have default OpenshiftEC2NodeClass with correct subnet and security group selectors", func() {
			tc := getTestCtx()
			ctx := tc.Context
			t := GinkgoTB()
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			hcClient, err := tc.GetHostedClusterClient(hc)
			Expect(err).NotTo(HaveOccurred())

			By("Validating default OpenshiftEC2NodeClass exists with expected values")
			infraID := hc.Spec.InfraID
			e2eutil.EventuallyObject(t, ctx, "default OpenshiftEC2NodeClass to have expected spec",
				func(ctx context.Context) (*hyperkarpenterv1.OpenshiftEC2NodeClass, error) {
					nc := &hyperkarpenterv1.OpenshiftEC2NodeClass{}
					err := hcClient.Get(ctx, crclient.ObjectKey{Name: karpenterassets.EC2NodeClassDefault}, nc)
					return nc, err
				},
				[]e2eutil.Predicate[*hyperkarpenterv1.OpenshiftEC2NodeClass]{
					func(nc *hyperkarpenterv1.OpenshiftEC2NodeClass) (bool, string, error) {
						if len(nc.Spec.SubnetSelectorTerms) == 0 {
							return false, "SubnetSelectorTerms is empty", nil
						}
						subnetTags := nc.Spec.SubnetSelectorTerms[0].Tags
						internalELBTagKey := "kubernetes.io/role/internal-elb"
						if subnetTags[internalELBTagKey] != "1" {
							return false, fmt.Sprintf("expected subnet tag %s=1, got %v", internalELBTagKey, subnetTags), nil
						}
						clusterTagKey := fmt.Sprintf("kubernetes.io/cluster/%s", infraID)
						if subnetTags[clusterTagKey] != "*" {
							return false, fmt.Sprintf("expected subnet tag %s=*, got %v", clusterTagKey, subnetTags), nil
						}
						if len(nc.Spec.SecurityGroupSelectorTerms) == 0 {
							return false, "SecurityGroupSelectorTerms is empty", nil
						}
						sgTags := nc.Spec.SecurityGroupSelectorTerms[0].Tags
						discoveryTagKey := "karpenter.sh/discovery"
						if sgTags[discoveryTagKey] != infraID {
							return false, fmt.Sprintf("expected SG tag %s=%s, got %v", discoveryTagKey, infraID, sgTags), nil
						}
						return true, "default OpenshiftEC2NodeClass has expected fields set", nil
					},
				},
				e2eutil.WithTimeout(1*time.Minute),
			)
		})

		It("should have default EC2NodeClass with immutable service-owned fields", func() {
			tc := getTestCtx()
			ctx := tc.Context
			t := GinkgoTB()
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			hcClient, err := tc.GetHostedClusterClient(hc)
			Expect(err).NotTo(HaveOccurred())

			expectedTags := v2util.ExpectedPlatformTags(Default, hc)
			Expect(expectedTags).NotTo(BeEmpty(), "HostedCluster has no non-restricted resource tags; cluster setup must include at least one propagatable tag for this test to be meaningful")

			By("Validating default EC2NodeClass has immutable service-owned fields set")
			e2eutil.EventuallyObject(t, ctx, "EC2NodeClass to have service-owned fields populated",
				func(ctx context.Context) (*awskarpenterv1.EC2NodeClass, error) {
					nc := &awskarpenterv1.EC2NodeClass{}
					err := hcClient.Get(ctx, crclient.ObjectKey{Name: karpenterassets.EC2NodeClassDefault}, nc)
					return nc, err
				},
				[]e2eutil.Predicate[*awskarpenterv1.EC2NodeClass]{
					func(nc *awskarpenterv1.EC2NodeClass) (bool, string, error) {
						if len(nc.Spec.AMISelectorTerms) == 0 {
							return false, "AMISelectorTerms is empty", nil
						}
						if nc.Spec.AMIFamily == nil || *nc.Spec.AMIFamily != "Custom" {
							return false, fmt.Sprintf("expected AMIFamily=Custom, got %v", nc.Spec.AMIFamily), nil
						}
						if nc.Spec.UserData == nil || strings.TrimSpace(*nc.Spec.UserData) == "" {
							return false, "UserData is empty", nil
						}
						for k, v := range expectedTags {
							if nc.Spec.Tags[k] != v {
								return false, fmt.Sprintf("expected tag %s=%s, got %v", k, v, nc.Spec.Tags[k]), nil
							}
						}
						return true, "default EC2NodeClass has expected fields set", nil
					},
				},
				e2eutil.WithTimeout(1*time.Minute),
			)
		})

		It("should block direct deletion of EC2NodeClass", func() {
			tc := getTestCtx()
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			hcClient, err := tc.GetHostedClusterClient(hc)
			Expect(err).NotTo(HaveOccurred())

			ec2NodeClass := &awskarpenterv1.EC2NodeClass{}
			Expect(hcClient.Get(tc.Context, crclient.ObjectKey{Name: karpenterassets.EC2NodeClassDefault}, ec2NodeClass)).To(Succeed())
			Expect(hcClient.Delete(tc.Context, ec2NodeClass)).To(MatchError(ContainSubstring("EC2NodeClass resource can't be created/updated/deleted directly, please use OpenshiftEC2NodeClass resource instead")))
		})

		It("should block direct mutation of EC2NodeClass", func() {
			tc := getTestCtx()
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			hcClient, err := tc.GetHostedClusterClient(hc)
			Expect(err).NotTo(HaveOccurred())

			ec2NodeClass := &awskarpenterv1.EC2NodeClass{}
			Expect(hcClient.Get(tc.Context, crclient.ObjectKey{Name: karpenterassets.EC2NodeClassDefault}, ec2NodeClass)).To(Succeed())
			ec2NodeClassCopy := ec2NodeClass.DeepCopy()
			ec2NodeClassCopy.Spec.AMISelectorTerms = []awskarpenterv1.AMISelectorTerm{{ID: "ami-fake123"}}
			Expect(hcClient.Update(tc.Context, ec2NodeClassCopy)).To(MatchError(ContainSubstring("EC2NodeClass resource can't be created/updated/deleted directly, please use OpenshiftEC2NodeClass resource instead")))
		})

		It("should have AutoNodeEnabled condition set to True", func() {
			tc := getTestCtx()
			ctx := tc.Context
			t := GinkgoTB()
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())

			e2eutil.EventuallyObject(t, ctx, fmt.Sprintf("HostedCluster %s/%s to have AutoNodeEnabled condition", hc.Namespace, hc.Name),
				func(ctx context.Context) (*hyperv1.HostedCluster, error) {
					obj := &hyperv1.HostedCluster{}
					err := tc.MgmtClient.Get(ctx, crclient.ObjectKeyFromObject(hc), obj)
					return obj, err
				},
				[]e2eutil.Predicate[*hyperv1.HostedCluster]{
					e2eutil.ConditionPredicate[*hyperv1.HostedCluster](e2eutil.Condition{
						Type:   string(hyperv1.AutoNodeEnabled),
						Status: metav1.ConditionTrue,
						Reason: hyperv1.AsExpectedReason,
					}),
				},
				e2eutil.WithTimeout(2*time.Minute),
			)
		})
	})
}

func KarpenterARM64ProvisioningTest(getTestCtx internal.TestContextGetter) {
	Context("[Feature:AutoNode] ARM64 instance provisioning", func() {
		BeforeEach(func() {
			tc := getTestCtx()
			tc.SkipIfNotPlatform(hyperv1.AWSPlatform)
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			if !karpenterutil.IsKarpenterEnabled(hc.Spec.AutoNode) {
				Skip("AutoNode not configured on hosted cluster")
			}
			if hc.Status.PayloadArch != hyperv1.Multi {
				Skip("ARM64 provisioning test requires a multi-arch release image")
			}
		})

		It("should provision and deprovision ARM64 nodes", func() {
			tc := getTestCtx()
			ctx := tc.Context
			t := GinkgoTB()
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			hcClient, err := tc.GetHostedClusterClient(hc)
			Expect(err).NotTo(HaveOccurred())

			armNodeClass := &hyperkarpenterv1.OpenshiftEC2NodeClass{
				ObjectMeta: metav1.ObjectMeta{Name: "arm-nodeclass"},
				Spec: hyperkarpenterv1.OpenshiftEC2NodeClassSpec{
					SubnetSelectorTerms: []hyperkarpenterv1.SubnetSelectorTerm{
						{Tags: map[string]string{"karpenter.sh/discovery": hc.Spec.InfraID}},
					},
					SecurityGroupSelectorTerms: []hyperkarpenterv1.SecurityGroupSelectorTerm{
						{Tags: map[string]string{"karpenter.sh/discovery": hc.Spec.InfraID}},
					},
				},
			}
			By(fmt.Sprintf("Creating OpenshiftEC2NodeClass %q for ARM64", armNodeClass.Name))
			Expect(hcClient.Create(ctx, armNodeClass)).To(Succeed())
			DeferCleanup(func() {
				if err := hcClient.Delete(ctx, armNodeClass); err != nil && !apierrors.IsNotFound(err) {
					Expect(err).NotTo(HaveOccurred(), "cleanup: failed to delete OpenshiftEC2NodeClass %s", armNodeClass.Name)
				}
			})

			armNodePool := v2util.BaseNodePool("arm-nodepool", armNodeClass.Name)
			armNodePool.Spec.Template.Spec.Requirements = []karpenterv1.NodeSelectorRequirementWithMinValues{
				{Key: "node.kubernetes.io/instance-type", Operator: corev1.NodeSelectorOpIn, Values: []string{"m6g.xlarge"}},
				{Key: "kubernetes.io/arch", Operator: corev1.NodeSelectorOpIn, Values: []string{"arm64"}},
				{Key: karpenterv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{karpenterv1.CapacityTypeOnDemand}},
			}
			// quay.io/openshift/origin-pod does not support arm64
			armWorkLoads := v2util.TestWorkloadWithImage("arm-app", 1, map[string]string{karpenterv1.NodePoolLabelKey: armNodePool.Name}, "registry.access.redhat.com/ubi10/ubi-minimal:10.1")

			armNodeLabels := map[string]string{
				karpenterv1.NodePoolLabelKey: armNodePool.Name,
				"kubernetes.io/arch":         "arm64",
			}

			v2util.CreateKarpenterNodePoolAndWorkload(Default, ctx, hcClient, hc.Spec.Platform.Type, armNodePool, armWorkLoads, armNodeLabels, false)

			nodes := e2eutil.WaitForReadyNodesByLabels(t, ctx, hcClient, hc.Spec.Platform.Type, 1, armNodeLabels)
			v2util.WaitForReadyKarpenterPods(Default, ctx, hcClient, nodes, nil, 1, map[string]string{"app": "arm-app"})
		})
	})
}

func KarpenterInstanceProfileTest(getTestCtx internal.TestContextGetter) {
	Context("[Feature:AutoNode] Instance profile annotation propagation", func() {
		BeforeEach(func() {
			tc := getTestCtx()
			tc.SkipIfNotPlatform(hyperv1.AWSPlatform)
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			if !karpenterutil.IsKarpenterEnabled(hc.Spec.AutoNode) {
				Skip("AutoNode not configured on hosted cluster")
			}
		})

		It("should propagate instance profile annotation to EC2NodeClass and EC2 instances", func() {
			tc := getTestCtx()
			ctx := tc.Context
			t := GinkgoTB()
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			hcClient, err := tc.GetHostedClusterClient(hc)
			Expect(err).NotTo(HaveOccurred())
			awsCredsFile := internal.GetEnvVarValue("AWS_GUEST_INFRA_CREDENTIALS_FILE")
			awsRegion := hc.Spec.Platform.AWS.Region

			workerInstanceProfile := hc.Spec.InfraID + "-worker"

			var origInstanceProfile string
			By(fmt.Sprintf("Applying HostedCluster annotation %s=%s", hyperv1.AWSKarpenterDefaultInstanceProfile, workerInstanceProfile))
			err = e2eutil.UpdateObject(t, ctx, tc.MgmtClient, hc, func(obj *hyperv1.HostedCluster) {
				if obj.Annotations == nil {
					obj.Annotations = make(map[string]string)
				}
				if existingProfile, hasExistingProfile := obj.Annotations[hyperv1.AWSKarpenterDefaultInstanceProfile]; hasExistingProfile {
					origInstanceProfile = existingProfile
				}
				obj.Annotations[hyperv1.AWSKarpenterDefaultInstanceProfile] = workerInstanceProfile
			})
			Expect(err).NotTo(HaveOccurred())

			DeferCleanup(func() {
				// Remove the annotation and verify it gets cleared from EC2NodeClass
				current := &hyperv1.HostedCluster{}
				Expect(tc.MgmtClient.Get(ctx, crclient.ObjectKeyFromObject(hc), current)).To(Succeed(),
					"cleanup: failed to get HostedCluster %s/%s", hc.Namespace, hc.Name)
				Expect(e2eutil.UpdateObject(t, ctx, tc.MgmtClient, current, func(obj *hyperv1.HostedCluster) {
					if len(origInstanceProfile) > 0 {
						if obj.Annotations == nil {
							obj.Annotations = make(map[string]string)
						}
						obj.Annotations[hyperv1.AWSKarpenterDefaultInstanceProfile] = origInstanceProfile
						GinkgoWriter.Printf("Restored annotation %s=%s to HostedCluster\n", hyperv1.AWSKarpenterDefaultInstanceProfile, origInstanceProfile)
					} else {
						delete(obj.Annotations, hyperv1.AWSKarpenterDefaultInstanceProfile)
						GinkgoWriter.Printf("Removed annotation %s from HostedCluster\n", hyperv1.AWSKarpenterDefaultInstanceProfile)
					}
				})).To(Succeed(), "cleanup: failed to remove instance profile annotation from HostedCluster %s/%s", hc.Namespace, hc.Name)

				By("Waiting for EC2NodeClass InstanceProfile to be cleared")
				Eventually(func(g Gomega) {
					ec2NodeClass := &awskarpenterv1.EC2NodeClass{}
					g.Expect(hcClient.Get(ctx, crclient.ObjectKey{Name: "default"}, ec2NodeClass)).To(Succeed())
					g.Expect(ec2NodeClass.Spec.InstanceProfile).To(BeNil(), "InstanceProfile should be cleared after annotation removal")
				}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
			})

			By(fmt.Sprintf("Waiting for EC2NodeClass InstanceProfile to be set to %s", workerInstanceProfile))
			Eventually(func(g Gomega) {
				ec2NodeClass := &awskarpenterv1.EC2NodeClass{}
				err := hcClient.Get(ctx, crclient.ObjectKey{Name: "default"}, ec2NodeClass)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(ec2NodeClass.Spec.InstanceProfile).NotTo(BeNil(), "InstanceProfile should be set")
				g.Expect(*ec2NodeClass.Spec.InstanceProfile).To(Equal(workerInstanceProfile))
			}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())

			// Now provision actual nodes to verify EC2 instances get the instance profile
			testNodePool := v2util.BaseNodePool("instance-profile-test", "default")
			testWorkLoads := v2util.TestWorkload("instance-profile-web-app", 1, map[string]string{
				karpenterv1.NodePoolLabelKey: testNodePool.Name,
			})
			testNodeLabels := map[string]string{karpenterv1.NodePoolLabelKey: testNodePool.Name}

			v2util.CreateKarpenterNodePoolAndWorkload(Default, ctx, hcClient, hc.Spec.Platform.Type, testNodePool, testWorkLoads, testNodeLabels, false)

			nodes := e2eutil.WaitForReadyNodesByLabels(t, ctx, hcClient, hc.Spec.Platform.Type, 1, testNodeLabels)

			// Verify global-pull-secret-syncer DaemonSet pod is scheduled and running on the Karpenter node
			Expect(nodes[0].Labels).NotTo(HaveKey("hypershift.openshift.io/nodepool-globalps-enabled"),
				"Karpenter node should not have legacy globalps workaround label")
			v2util.WaitForGlobalPSSyncerOnNode(Default, ctx, hcClient, nodes[0].Name)

			// Verify EC2 instances have the correct instance profile
			ec2client := v2util.NewEC2Client(ctx, awsCredsFile, awsRegion)
			for _, node := range nodes {
				instance, instanceID := v2util.DescribeEC2Instance(Default, ctx, ec2client, node)
				GinkgoWriter.Printf("Checking instance profile for node %s (instance %s)\n", node.Name, instanceID)
				Expect(instance.IamInstanceProfile).NotTo(BeNil(), "instance should have an IAM instance profile")

				// Extract instance profile name from ARN (format: arn:aws:iam::account-id:instance-profile/profile-name)
				profileArn := *instance.IamInstanceProfile.Arn
				profileParts := strings.Split(profileArn, "/")
				Expect(profileParts).To(HaveLen(2), "instance profile ARN should have 2 parts")
				Expect(profileParts[1]).To(Equal(workerInstanceProfile),
					"instance %s should have instance profile %s", instanceID, workerInstanceProfile)
			}
		})
	})
}

func KarpenterNodeClassVersionTest(getTestCtx internal.TestContextGetter) {
	Context("[Feature:AutoNode] OpenshiftEC2NodeClass version field and MetadataOptions", Label("karpenter-2"), func() {
		BeforeEach(func() {
			tc := getTestCtx()
			tc.SkipIfNotPlatform(hyperv1.AWSPlatform)
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			if !karpenterutil.IsKarpenterEnabled(hc.Spec.AutoNode) {
				Skip("AutoNode not configured on hosted cluster")
			}
			pullSecretFile := internal.GetEnvVarValue("PULL_SECRET_FILE")
			if pullSecretFile == "" {
				Skip("PULL_SECRET_FILE not set")
			}
		})

		It("should resolve version, propagate MetadataOptions, and provision node with correct kubelet version", func() {
			tc := getTestCtx()
			ctx := tc.Context
			t := GinkgoTB()
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			hcClient, err := tc.GetHostedClusterClient(hc)
			Expect(err).NotTo(HaveOccurred())
			awsCredsFile := internal.GetEnvVarValue("AWS_GUEST_INFRA_CREDENTIALS_FILE")
			awsRegion := hc.Spec.Platform.AWS.Region
			pullSecretFile := internal.GetEnvVarValue("PULL_SECRET_FILE")

			Expect(hc.Status.Version).NotTo(BeNil(), "hostedCluster.Status.Version should not be nil")
			Expect(hc.Status.Version.Desired.Version).NotTo(BeEmpty())

			cpVersion, err := semver.Parse(hc.Status.Version.Desired.Version)
			Expect(err).NotTo(HaveOccurred(), "failed to parse control plane version")
			GinkgoWriter.Printf("Control plane version: %s\n", cpVersion.String())

			// Verify default OpenshiftEC2NodeClass uses control plane release image
			By("Verifying default OpenshiftEC2NodeClass uses control plane release image")
			e2eutil.EventuallyObject(t, ctx, "default OpenshiftEC2NodeClass to have VersionResolved=True",
				func(ctx context.Context) (*hyperkarpenterv1.OpenshiftEC2NodeClass, error) {
					nc := &hyperkarpenterv1.OpenshiftEC2NodeClass{}
					err := hcClient.Get(ctx, crclient.ObjectKey{Name: "default"}, nc)
					return nc, err
				},
				[]e2eutil.Predicate[*hyperkarpenterv1.OpenshiftEC2NodeClass]{
					e2eutil.ConditionPredicate[*hyperkarpenterv1.OpenshiftEC2NodeClass](e2eutil.Condition{
						Type:   hyperkarpenterv1.ConditionTypeVersionResolved,
						Status: metav1.ConditionTrue,
						Reason: "VersionNotSpecified",
					}),
					e2eutil.ConditionPredicate[*hyperkarpenterv1.OpenshiftEC2NodeClass](e2eutil.Condition{
						Type:   hyperkarpenterv1.ConditionTypeSupportedVersionSkew,
						Status: metav1.ConditionTrue,
						Reason: "VersionNotSpecified",
					}),
					func(nc *hyperkarpenterv1.OpenshiftEC2NodeClass) (bool, string, error) {
						if nc.Status.ReleaseImage == "" {
							return false, "status.releaseImage is empty", nil
						}
						if nc.Status.ReleaseImage != hc.Spec.Release.Image {
							return false, fmt.Sprintf("expected status.releaseImage %q to match hostedCluster.Spec.Release.Image %q", nc.Status.ReleaseImage, hc.Spec.Release.Image), nil
						}
						return true, fmt.Sprintf("status.releaseImage matches control plane: %s", nc.Status.ReleaseImage), nil
					},
				},
				e2eutil.WithTimeout(2*time.Minute),
			)

			// Use a previous minor version (n-2) to test a genuinely different version.
			prevMajor, prevMinor, err := supportedversion.PreviousMinorVersion(cpVersion, 2)
			Expect(err).NotTo(HaveOccurred())
			nodeClassVersion := fmt.Sprintf("%d.%d.0", prevMajor, prevMinor)

			// Create a custom OpenshiftEC2NodeClass with the version field set to the n-2 previous minor version.
			nc := &hyperkarpenterv1.OpenshiftEC2NodeClass{
				ObjectMeta: metav1.ObjectMeta{Name: "version-test"},
				Spec: hyperkarpenterv1.OpenshiftEC2NodeClassSpec{
					Version: nodeClassVersion,
					SubnetSelectorTerms: []hyperkarpenterv1.SubnetSelectorTerm{
						{Tags: map[string]string{"karpenter.sh/discovery": hc.Spec.InfraID}},
					},
					SecurityGroupSelectorTerms: []hyperkarpenterv1.SecurityGroupSelectorTerm{
						{Tags: map[string]string{"karpenter.sh/discovery": hc.Spec.InfraID}},
					},
					MetadataOptions: hyperkarpenterv1.MetadataOptions{
						Access:                  hyperkarpenterv1.MetadataAccessHTTPEndpoint,
						HTTPIPProtocol:          hyperkarpenterv1.MetadataHTTPProtocolIPv4,
						HTTPPutResponseHopLimit: 2,
						HTTPTokens:              hyperkarpenterv1.MetadataHTTPTokensStateRequired,
					},
				},
			}
			By(fmt.Sprintf("Creating OpenshiftEC2NodeClass %q with version %s (control plane %s)", nc.Name, nodeClassVersion, cpVersion))
			Expect(hcClient.Create(ctx, nc)).To(Succeed())
			DeferCleanup(func() {
				if err := hcClient.Delete(ctx, nc); err != nil && !apierrors.IsNotFound(err) {
					Expect(err).NotTo(HaveOccurred(), "cleanup: failed to delete OpenshiftEC2NodeClass %s", nc.Name)
				}
			})

			// Wait for version resolution and get the resolved release image
			var resolvedReleaseImage string
			By("Waiting for OpenshiftEC2NodeClass version resolution")
			e2eutil.EventuallyObject(t, ctx, "OpenshiftEC2NodeClass version-test to resolve version",
				func(ctx context.Context) (*hyperkarpenterv1.OpenshiftEC2NodeClass, error) {
					result := &hyperkarpenterv1.OpenshiftEC2NodeClass{}
					err := hcClient.Get(ctx, crclient.ObjectKey{Name: nc.Name}, result)
					return result, err
				},
				[]e2eutil.Predicate[*hyperkarpenterv1.OpenshiftEC2NodeClass]{
					e2eutil.ConditionPredicate[*hyperkarpenterv1.OpenshiftEC2NodeClass](e2eutil.Condition{
						Type:   hyperkarpenterv1.ConditionTypeVersionResolved,
						Status: metav1.ConditionTrue,
						Reason: "VersionResolved",
					}),
					e2eutil.ConditionPredicate[*hyperkarpenterv1.OpenshiftEC2NodeClass](e2eutil.Condition{
						Type:   hyperkarpenterv1.ConditionTypeSupportedVersionSkew,
						Status: metav1.ConditionTrue,
						Reason: "AsExpected",
					}),
					func(nc *hyperkarpenterv1.OpenshiftEC2NodeClass) (bool, string, error) {
						if nc.Status.ReleaseImage == "" {
							return false, "status.releaseImage is empty", nil
						}
						resolvedReleaseImage = nc.Status.ReleaseImage
						return true, fmt.Sprintf("status.releaseImage resolved to: %s", nc.Status.ReleaseImage), nil
					},
				},
				e2eutil.WithTimeout(5*time.Minute),
			)

			// Verify MetadataOptions propagated to downstream EC2NodeClass
			By("Verifying MetadataOptions propagated to EC2NodeClass")
			e2eutil.EventuallyObject(t, ctx, "EC2NodeClass to have MetadataOptions propagated",
				func(ctx context.Context) (*awskarpenterv1.EC2NodeClass, error) {
					ec2NodeClass := &awskarpenterv1.EC2NodeClass{}
					err := hcClient.Get(ctx, crclient.ObjectKey{Name: nc.Name}, ec2NodeClass)
					return ec2NodeClass, err
				},
				[]e2eutil.Predicate[*awskarpenterv1.EC2NodeClass]{
					func(ec2nc *awskarpenterv1.EC2NodeClass) (bool, string, error) {
						if ec2nc.Spec.MetadataOptions == nil {
							return false, "MetadataOptions is nil", nil
						}
						if ec2nc.Spec.MetadataOptions.HTTPEndpoint == nil || *ec2nc.Spec.MetadataOptions.HTTPEndpoint != "enabled" {
							return false, fmt.Sprintf("expected HTTPEndpoint=enabled, got %v", ec2nc.Spec.MetadataOptions.HTTPEndpoint), nil
						}
						if ec2nc.Spec.MetadataOptions.HTTPProtocolIPv6 == nil || *ec2nc.Spec.MetadataOptions.HTTPProtocolIPv6 != "disabled" {
							return false, fmt.Sprintf("expected HTTPProtocolIPv6=disabled, got %v", ec2nc.Spec.MetadataOptions.HTTPProtocolIPv6), nil
						}
						if ec2nc.Spec.MetadataOptions.HTTPPutResponseHopLimit == nil || *ec2nc.Spec.MetadataOptions.HTTPPutResponseHopLimit != 2 {
							return false, fmt.Sprintf("expected HTTPPutResponseHopLimit=2, got %v", ec2nc.Spec.MetadataOptions.HTTPPutResponseHopLimit), nil
						}
						if ec2nc.Spec.MetadataOptions.HTTPTokens == nil || *ec2nc.Spec.MetadataOptions.HTTPTokens != "required" {
							return false, fmt.Sprintf("expected HTTPTokens=required, got %v", ec2nc.Spec.MetadataOptions.HTTPTokens), nil
						}
						return true, "MetadataOptions propagated correctly", nil
					},
				},
				e2eutil.WithTimeout(2*time.Minute),
			)

			// Look up expected kubelet version from the resolved release image
			pullSecret, err := os.ReadFile(pullSecretFile)
			Expect(err).NotTo(HaveOccurred())
			releaseProvider := &releaseinfo.RegistryClientProvider{}
			resolvedRelease, err := releaseProvider.Lookup(ctx, resolvedReleaseImage, pullSecret)
			Expect(err).NotTo(HaveOccurred(), "failed to look up resolved release image %s", resolvedReleaseImage)
			componentVersions, err := resolvedRelease.ComponentVersions()
			Expect(err).NotTo(HaveOccurred())
			expectedKubeletVersion := componentVersions["kubernetes"]
			Expect(expectedKubeletVersion).NotTo(BeEmpty(), "resolved release should have a kubernetes version")
			GinkgoWriter.Printf("Expected kubelet version for %s: v%s\n", nodeClassVersion, expectedKubeletVersion)

			// Create a Karpenter NodePool that references the custom EC2NodeClass
			testNodePool := v2util.BaseNodePool("version-test", nc.Name)
			testWorkLoads := v2util.TestWorkload("version-test-app", 1, map[string]string{
				karpenterv1.NodePoolLabelKey: testNodePool.Name,
			})
			// Use only the nodepool label to select nodes exclusively tied to our version-test nodeclass.
			testNodeLabels := map[string]string{
				karpenterv1.NodePoolLabelKey: testNodePool.GetName(),
			}

			v2util.CreateKarpenterNodePoolAndWorkload(Default, ctx, hcClient, hc.Spec.Platform.Type, testNodePool, testWorkLoads, testNodeLabels, false)

			// Log diagnostic info about the version-test NodeClass infrastructure.
			hcpNamespace := manifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name)
			secretList := &corev1.SecretList{}
			if err := tc.MgmtClient.List(ctx, secretList,
				crclient.InNamespace(hcpNamespace),
				crclient.MatchingLabels{"hypershift.openshift.io/managed-by-karpenter": "true"},
			); err != nil {
				GinkgoWriter.Printf("WARNING: failed to list karpenter secrets in %s: %v\n", hcpNamespace, err)
			} else {
				foundUserData := false
				for _, s := range secretList.Items {
					npAnnotation := s.Annotations["hypershift.openshift.io/nodePool"]
					if strings.Contains(npAnnotation, "version-test") {
						GinkgoWriter.Printf("Found Karpenter secret %q for NodePool %q (labels: %v)\n", s.Name, npAnnotation, s.Labels)
						foundUserData = true
					}
				}
				if !foundUserData {
					GinkgoWriter.Printf("WARNING: no user-data secret found for version-test NodeClass. Token creation may be failing - check karpenter-operator logs.\n")
				}
			}

			// Wait for node to be provisioned and verify it has the correct kubelet version
			stopProvisionDiag := startKarpenterWaitDiagnostics(ctx, hcClient, "version-test:provision-node", testNodeLabels, 90*time.Second)
			nodes := e2eutil.WaitForNReadyNodesWithOptions(t, ctx, hcClient, 1, hyperv1.AWSPlatform, "",
				e2eutil.WithClientOptions(
					crclient.MatchingLabelsSelector{Selector: labels.SelectorFromSet(labels.Set(testNodeLabels))},
				),
				e2eutil.WithPredicates(
					func(node *corev1.Node) (bool, string, error) {
						kubeletVersion := node.Status.NodeInfo.KubeletVersion
						if !strings.Contains(kubeletVersion, expectedKubeletVersion) {
							return false, fmt.Sprintf("node %s kubelet version %q does not contain expected %q", node.Name, kubeletVersion, expectedKubeletVersion), nil
						}
						return true, fmt.Sprintf("node %s has expected kubelet version %s", node.Name, kubeletVersion), nil
					},
				),
			)
			stopProvisionDiag()
			GinkgoWriter.Printf("Node provisioned with correct kubelet version (v%s) for NodeClass version %s\n", expectedKubeletVersion, nodeClassVersion)

			// Verify MetadataOptions on EC2 instance
			By("Verifying MetadataOptions on EC2 instance via DescribeInstances")
			ec2client := v2util.NewEC2Client(ctx, awsCredsFile, awsRegion)
			for _, node := range nodes {
				instance, instanceID := v2util.DescribeEC2Instance(Default, ctx, ec2client, node)
				GinkgoWriter.Printf("Checking MetadataOptions for node %s (instance %s)\n", node.Name, instanceID)
				Expect(instance.MetadataOptions).NotTo(BeNil(), "instance should have MetadataOptions")
				Expect(string(instance.MetadataOptions.HttpEndpoint)).To(Equal("enabled"), "instance %s HttpEndpoint mismatch", instanceID)
				Expect(string(instance.MetadataOptions.HttpProtocolIpv6)).To(Equal("disabled"), "instance %s HttpProtocolIpv6 mismatch", instanceID)
				Expect(*instance.MetadataOptions.HttpPutResponseHopLimit).To(Equal(int32(2)), "instance %s HttpPutResponseHopLimit mismatch", instanceID)
				Expect(string(instance.MetadataOptions.HttpTokens)).To(Equal("required"), "instance %s HttpTokens mismatch", instanceID)
				GinkgoWriter.Printf("Instance %s has correct MetadataOptions: HttpTokens=%s, HttpEndpoint=%s, HttpPutResponseHopLimit=%d\n",
					instanceID, instance.MetadataOptions.HttpTokens, instance.MetadataOptions.HttpEndpoint, *instance.MetadataOptions.HttpPutResponseHopLimit)
			}

			// Trigger cleanup and wait for nodes to fully terminate so stale
			// NodeClaims don't leak vCPUs into subsequent sequential tests.
			Expect(hcClient.Delete(ctx, testWorkLoads)).To(Succeed())
			Expect(hcClient.Delete(ctx, testNodePool)).To(Succeed())
			stopCleanupDiag := startKarpenterWaitDiagnostics(ctx, hcClient, "version-test:cleanup-nodes", testNodeLabels, 90*time.Second)
			_ = e2eutil.WaitForReadyNodesByLabels(t, ctx, hcClient, hc.Spec.Platform.Type, 0, testNodeLabels)
			stopCleanupDiag()

			// Verify n-4 version skew produces SupportedVersionSkew=False
			skewMajor, skewMinor, err := supportedversion.PreviousMinorVersion(cpVersion, 4)
			if err != nil {
				Expect(err).NotTo(HaveOccurred(), "Cannot compute n-4 skew version for n=%s", cpVersion)
			}
			if skewMajor == 4 && skewMinor <= 14 {
				Skip(fmt.Sprintf("Skipping version-skew check: computed skew version %d.%d.0 would be at or below MinSupportedVersion (4.14.0)", skewMajor, skewMinor))
			}
			skewPatch := 1 // There are cases where x.y.0 doesn't exist, so arbitrarily stick with x.y.1 for test consistency
			skewVersion := fmt.Sprintf("%d.%d.%d", skewMajor, skewMinor, skewPatch)
			skewNC := &hyperkarpenterv1.OpenshiftEC2NodeClass{
				ObjectMeta: metav1.ObjectMeta{Name: "version-skew-test"},
				Spec: hyperkarpenterv1.OpenshiftEC2NodeClassSpec{
					Version: skewVersion,
					SubnetSelectorTerms: []hyperkarpenterv1.SubnetSelectorTerm{
						{Tags: map[string]string{"test": "version-skew"}},
					},
					SecurityGroupSelectorTerms: []hyperkarpenterv1.SecurityGroupSelectorTerm{
						{Tags: map[string]string{"test": "version-skew"}},
					},
				},
			}
			By(fmt.Sprintf("Creating OpenshiftEC2NodeClass %q with out-of-skew version %s", skewNC.Name, skewVersion))
			Expect(hcClient.Create(ctx, skewNC)).To(Succeed())
			DeferCleanup(func() {
				if err := hcClient.Delete(ctx, skewNC); err != nil && !apierrors.IsNotFound(err) {
					Expect(err).NotTo(HaveOccurred(), "cleanup: failed to delete OpenshiftEC2NodeClass %s", skewNC.Name)
				}
				GinkgoWriter.Printf("Cleaned up OpenshiftEC2NodeClass %q\n", skewNC.Name)
			})

			By("Waiting for VersionResolved=True and SupportedVersionSkew=False")
			e2eutil.EventuallyObject(t, ctx, "OpenshiftEC2NodeClass version-skew-test to have SupportedVersionSkew=False",
				func(ctx context.Context) (*hyperkarpenterv1.OpenshiftEC2NodeClass, error) {
					result := &hyperkarpenterv1.OpenshiftEC2NodeClass{}
					err := hcClient.Get(ctx, crclient.ObjectKey{Name: skewNC.Name}, result)
					return result, err
				},
				[]e2eutil.Predicate[*hyperkarpenterv1.OpenshiftEC2NodeClass]{
					e2eutil.ConditionPredicate[*hyperkarpenterv1.OpenshiftEC2NodeClass](e2eutil.Condition{
						Type:   hyperkarpenterv1.ConditionTypeVersionResolved,
						Status: metav1.ConditionTrue,
						Reason: "VersionResolved",
					}),
					e2eutil.ConditionPredicate[*hyperkarpenterv1.OpenshiftEC2NodeClass](e2eutil.Condition{
						Type:   hyperkarpenterv1.ConditionTypeSupportedVersionSkew,
						Status: metav1.ConditionFalse,
						Reason: "UnsupportedSkew",
					}),
					func(nc *hyperkarpenterv1.OpenshiftEC2NodeClass) (bool, string, error) {
						for _, c := range nc.Status.Conditions {
							if c.Type == hyperkarpenterv1.ConditionTypeSupportedVersionSkew && c.Status == metav1.ConditionFalse {
								if strings.Contains(c.Message, "minor version") {
									return true, fmt.Sprintf("SupportedVersionSkew condition message describes skew issue: %s", c.Message), nil
								}
								return false, fmt.Sprintf("expected SupportedVersionSkew message to mention version skew, got %q", c.Message), nil
							}
						}
						return false, "SupportedVersionSkew=False condition not found", nil
					},
				},
				e2eutil.WithTimeout(2*time.Minute),
			)
			GinkgoWriter.Printf("OpenshiftEC2NodeClass %q has SupportedVersionSkew=False for version %s (exceeds n-3 skew from CP %s)\n", skewNC.Name, skewVersion, cpVersion)
		})
	})
}

func KarpenterCapacityReservationTest(getTestCtx internal.TestContextGetter) {
	Context("[Feature:AutoNode] Capacity reservation selector propagation", func() {
		BeforeEach(func() {
			tc := getTestCtx()
			tc.SkipIfNotPlatform(hyperv1.AWSPlatform)
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			if !karpenterutil.IsKarpenterEnabled(hc.Spec.AutoNode) {
				Skip("AutoNode not configured on hosted cluster")
			}
		})

		It("should provision a node into a capacity reservation", func() {
			tc := getTestCtx()
			ctx := tc.Context
			t := GinkgoTB()
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			hcClient, err := tc.GetHostedClusterClient(hc)
			Expect(err).NotTo(HaveOccurred())
			awsCredsFile := internal.GetEnvVarValue("AWS_GUEST_INFRA_CREDENTIALS_FILE")
			awsRegion := hc.Spec.Platform.AWS.Region

			// Determine an availability zone to use: pick the AZ from the first subnet in the cluster.
			defaultNodeClass := &hyperkarpenterv1.OpenshiftEC2NodeClass{}
			Expect(hcClient.Get(ctx, crclient.ObjectKey{Name: "default"}, defaultNodeClass)).To(Succeed())
			Expect(defaultNodeClass.Status.Subnets).NotTo(BeEmpty(), "default OpenshiftEC2NodeClass should have resolved subnets")
			targetAZ := defaultNodeClass.Status.Subnets[0].Zone
			By(fmt.Sprintf("Creating EC2 capacity reservation in availability zone %s", targetAZ))

			// Create a real EC2 capacity reservation with 1 instance of t3.xlarge in targeted mode.
			// We use t3.xlarge to match the instance type used by the other karpenter tests — OpenShift
			// platform daemonsets consume enough overhead that smaller types (t3.small, t3.medium) don't
			// have enough free memory to satisfy karpenter's scheduling check.
			// We need a real reservation because karpenter 1.8 runs with ReservedCapacity=true by default,
			// so selector terms that match nothing would cause CapacityReservationsReady=False on the
			// EC2NodeClass and block provisioning.
			crID, cleanupCR, err := e2eutil.CreateCapacityReservation(
				ctx, awsCredsFile, awsRegion, "t3.xlarge", targetAZ, 1,
				hc.Spec.InfraID, hc.Name, e2eutil.E2ETagsFromEnvironment(),
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create capacity reservation")
			DeferCleanup(func() {
				Expect(cleanupCR()).To(Succeed(), "cleanup: failed to cancel capacity reservation %s", crID)
			})
			// Create a new OpenshiftEC2NodeClass (not "default") pointing to the capacity reservation by ID.
			// Using a separate object avoids contaminating the shared "default" class used by other sub-tests.
			crNodeClass := &hyperkarpenterv1.OpenshiftEC2NodeClass{
				ObjectMeta: metav1.ObjectMeta{Name: "capacity-reservation-test"},
				Spec: hyperkarpenterv1.OpenshiftEC2NodeClassSpec{
					CapacityReservationSelectorTerms: []hyperkarpenterv1.CapacityReservationSelectorTerm{
						{ID: crID},
					},
				},
			}
			By(fmt.Sprintf("Creating OpenshiftEC2NodeClass %q with capacity reservation %s", crNodeClass.Name, crID))
			Expect(hcClient.Create(ctx, crNodeClass)).To(Succeed())
			DeferCleanup(func() {
				if err := hcClient.Delete(ctx, crNodeClass); err != nil && !apierrors.IsNotFound(err) {
					Expect(err).NotTo(HaveOccurred(), "cleanup: failed to delete OpenshiftEC2NodeClass %s", crNodeClass.Name)
				}
			})

			// Verify the downstream EC2NodeClass has the CapacityReservationSelectorTerms propagated.
			e2eutil.EventuallyObject(t, ctx, "EC2NodeClass capacity-reservation-test to have CapacityReservationSelectorTerms set",
				func(ctx context.Context) (*awskarpenterv1.EC2NodeClass, error) {
					ec2nc := &awskarpenterv1.EC2NodeClass{}
					return ec2nc, hcClient.Get(ctx, crclient.ObjectKey{Name: "capacity-reservation-test"}, ec2nc)
				},
				[]e2eutil.Predicate[*awskarpenterv1.EC2NodeClass]{
					func(ec2nc *awskarpenterv1.EC2NodeClass) (bool, string, error) {
						if len(ec2nc.Spec.CapacityReservationSelectorTerms) == 1 &&
							ec2nc.Spec.CapacityReservationSelectorTerms[0].ID == crID {
							return true, "", nil
						}
						return false, fmt.Sprintf("expected CapacityReservationSelectorTerms[0].ID=%s, got %+v",
							crID, ec2nc.Spec.CapacityReservationSelectorTerms), nil
					},
				},
				e2eutil.WithTimeout(2*time.Minute), e2eutil.WithInterval(5*time.Second),
			)

			// Verify karpenter resolves the capacity reservation and reflects it in the OpenshiftEC2NodeClass status.
			e2eutil.EventuallyObject(t, ctx, fmt.Sprintf("OpenshiftEC2NodeClass capacity-reservation-test to have capacity reservation %s in status", crID),
				func(ctx context.Context) (*hyperkarpenterv1.OpenshiftEC2NodeClass, error) {
					updated := &hyperkarpenterv1.OpenshiftEC2NodeClass{}
					return updated, hcClient.Get(ctx, crclient.ObjectKey{Name: "capacity-reservation-test"}, updated)
				},
				[]e2eutil.Predicate[*hyperkarpenterv1.OpenshiftEC2NodeClass]{
					func(updated *hyperkarpenterv1.OpenshiftEC2NodeClass) (bool, string, error) {
						if len(updated.Status.CapacityReservations) > 0 && updated.Status.CapacityReservations[0].ID == crID {
							return true, "", nil
						}
						return false, fmt.Sprintf("expected capacity reservation %s in status, got %+v", crID, updated.Status.CapacityReservations), nil
					},
				},
				e2eutil.WithTimeout(5*time.Minute), e2eutil.WithInterval(10*time.Second),
			)

			// Create a dedicated NodePool that targets the capacity-reservation-test NodeClass and requires
			// capacity-type=reserved so karpenter launches the instance into the reservation (not alongside it).
			crNodePool := v2util.BaseNodePool("capacity-reservation-test", "capacity-reservation-test")
			crNodePool.Spec.Template.Spec.Requirements = []karpenterv1.NodeSelectorRequirementWithMinValues{
				{Key: "node.kubernetes.io/instance-type", Operator: corev1.NodeSelectorOpIn, Values: []string{"t3.xlarge"}},
				{Key: karpenterv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{karpenterv1.CapacityTypeReserved}},
			}
			crNodeLabels := map[string]string{karpenterv1.NodePoolLabelKey: crNodePool.Name}
			crWorkload := v2util.TestWorkload("capacity-reservation-web-app", 1, crNodeLabels)

			v2util.CreateKarpenterNodePoolAndWorkload(Default, ctx, hcClient, hc.Spec.Platform.Type, crNodePool, crWorkload, crNodeLabels, false)

			// Wait for the node to be ready.
			nodes := e2eutil.WaitForReadyNodesByLabels(t, ctx, hcClient, hc.Spec.Platform.Type, 1, crNodeLabels)
			Expect(nodes).To(HaveLen(1))

			// Verify the EC2 instance was launched into the capacity reservation.
			ec2client := v2util.NewEC2Client(ctx, awsCredsFile, awsRegion)

			instance, instanceID := v2util.DescribeEC2Instance(Default, ctx, ec2client, nodes[0])
			By(fmt.Sprintf("Verifying EC2 instance %s was launched into capacity reservation %s", instanceID, crID))
			Expect(instance.CapacityReservationId).NotTo(BeNil(), "instance %s should have a CapacityReservationId", instanceID)
			Expect(aws.ToString(instance.CapacityReservationId)).To(Equal(crID),
				"instance %s should have been launched into capacity reservation %s", instanceID, crID)

			// Delete workload and NodePool, then wait for nodes to fully terminate
			// so stale NodeClaims don't leak vCPUs into subsequent sequential tests.
			Expect(hcClient.Delete(ctx, crWorkload)).To(Succeed())
			Expect(hcClient.Delete(ctx, crNodePool)).To(Succeed())
			_ = e2eutil.WaitForReadyNodesByLabels(t, ctx, hcClient, hc.Spec.Platform.Type, 0, crNodeLabels)
		})
	})
}

func KarpenterArbitrarySubnetTest(getTestCtx internal.TestContextGetter) {
	Context("[Feature:AutoNode] Arbitrary subnet propagation", func() {
		BeforeEach(func() {
			tc := getTestCtx()
			tc.SkipIfNotPlatform(hyperv1.AWSPlatform)
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			if !karpenterutil.IsKarpenterEnabled(hc.Spec.AutoNode) {
				Skip("AutoNode not configured on hosted cluster")
			}
		})

		It("should propagate a custom subnet through the VPC endpoint and provision a node in it", func() {
			tc := getTestCtx()
			ctx := tc.Context
			t := GinkgoTB()
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			hcClient, err := tc.GetHostedClusterClient(hc)
			Expect(err).NotTo(HaveOccurred())
			awsCredsFile := internal.GetEnvVarValue("AWS_GUEST_INFRA_CREDENTIALS_FILE")
			awsRegion := hc.Spec.Platform.AWS.Region

			// Get VPC ID and find an AZ that is:
			// (a) supported by the VPC endpoint service (to avoid InvalidParameter), and
			// (b) not already occupied by a VPC subnet (to avoid DuplicateSubnetsInSameZone).
			// This exercises the real scenario: a customer brings a subnet in a new AZ,
			// it propagates to the VPC endpoint, and nodes in that AZ can reach the cluster.
			ec2client := v2util.NewEC2Client(ctx, awsCredsFile, awsRegion)
			vpcID := hc.Spec.Platform.AWS.CloudProviderConfig.VPC
			subnetsOut, err := ec2client.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{
				Filters: []ec2types.Filter{{Name: aws.String("vpc-id"), Values: []string{vpcID}}},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(subnetsOut.Subnets).NotTo(BeEmpty())

			// Collect AZs already occupied by VPC subnets.
			usedAZs := map[string]bool{}
			for _, s := range subnetsOut.Subnets {
				usedAZs[aws.ToString(s.AvailabilityZone)] = true
			}

			// Get the AZs supported by the VPC endpoint service.
			hcpNamespace := manifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name)
			esList := &hyperv1.AWSEndpointServiceList{}
			Expect(tc.MgmtClient.List(ctx, esList, crclient.InNamespace(hcpNamespace))).To(Succeed())
			Expect(esList.Items).NotTo(BeEmpty(), "expected at least one AWSEndpointService")

			var endpointServiceName string
			for _, es := range esList.Items {
				if es.Status.EndpointServiceName != "" {
					endpointServiceName = es.Status.EndpointServiceName
					break
				}
			}
			Expect(endpointServiceName).NotTo(BeEmpty(), "no AWSEndpointService has an endpoint service name yet")

			svcOut, err := ec2client.DescribeVpcEndpointServices(ctx, &ec2.DescribeVpcEndpointServicesInput{
				ServiceNames: []string{endpointServiceName},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(svcOut.ServiceDetails).NotTo(BeEmpty())
			supportedAZs := svcOut.ServiceDetails[0].AvailabilityZones
			GinkgoWriter.Printf("VPC endpoint service %s supports AZs: %v\n", endpointServiceName, supportedAZs)

			// Pick an AZ supported by the endpoint service but not already in the VPC.
			var az string
			for _, supportedAZ := range supportedAZs {
				if !usedAZs[supportedAZ] {
					az = supportedAZ
					break
				}
			}
			Expect(az).NotTo(BeEmpty(),
				"no AZ found that is supported by VPC endpoint service %s and not already occupied in VPC %s",
				endpointServiceName, vpcID)
			GinkgoWriter.Printf("Selected AZ %s for test subnet (supported by endpoint service, not in VPC)\n", az)

			// Create a small test subnet in the VPC.
			subnetID, cleanupSubnet := e2eutil.CreateTestSubnet(ctx, t, ec2client, vpcID, az, hc.Spec.InfraID, hc.Name, e2eutil.E2ETagsFromEnvironment())
			DeferCleanup(func() {
				cleanupSubnet()
			})
			GinkgoWriter.Printf("Created test subnet %s in AZ %s\n", subnetID, az)

			// Create an OpenshiftEC2NodeClass that selects the subnet by ID.
			customNodeClass := &hyperkarpenterv1.OpenshiftEC2NodeClass{
				ObjectMeta: metav1.ObjectMeta{Name: "arbitrary-subnet-test"},
				Spec: hyperkarpenterv1.OpenshiftEC2NodeClassSpec{
					SubnetSelectorTerms: []hyperkarpenterv1.SubnetSelectorTerm{{ID: subnetID}},
					SecurityGroupSelectorTerms: []hyperkarpenterv1.SecurityGroupSelectorTerm{
						{Tags: map[string]string{"karpenter.sh/discovery": hc.Spec.InfraID}},
					},
				},
			}
			By(fmt.Sprintf("Creating OpenshiftEC2NodeClass %q selecting subnet %s", customNodeClass.Name, subnetID))
			Expect(hcClient.Create(ctx, customNodeClass)).To(Succeed())
			DeferCleanup(func() {
				// Delete the NodeClass first so controllers stop referencing the subnet.
				if err := hcClient.Delete(ctx, customNodeClass); err != nil && !apierrors.IsNotFound(err) {
					Expect(err).NotTo(HaveOccurred(), "cleanup: failed to delete OpenshiftEC2NodeClass %s", customNodeClass.Name)
				}

				// Wait for the subnet to be removed from the karpenter-subnets ConfigMap.
				// The karpenter-operator removes it during NodeClass deletion reconciliation.
				Expect(wait.PollUntilContextTimeout(ctx, 5*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
					cm := &corev1.ConfigMap{}
					if err := tc.MgmtClient.Get(ctx, crclient.ObjectKey{Namespace: hcpNamespace, Name: karpenterutil.KarpenterSubnetsConfigMapName}, cm); err != nil {
						return false, nil
					}
					var ids []string
					if err := json.Unmarshal([]byte(cm.Data["subnetIDs"]), &ids); err != nil {
						return false, nil
					}
					for _, id := range ids {
						if id == subnetID {
							return false, nil
						}
					}
					return true, nil
				})).To(Succeed(), "cleanup: subnet %s was not removed from karpenter-subnets ConfigMap", subnetID)

				// Wait for the subnet to be removed from all AWSEndpointService.Spec.SubnetIDs.
				// The hypershift-operator watches the ConfigMap and reconciles Spec.SubnetIDs.
				Expect(wait.PollUntilContextTimeout(ctx, 5*time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
					list := &hyperv1.AWSEndpointServiceList{}
					if err := tc.MgmtClient.List(ctx, list, crclient.InNamespace(hcpNamespace)); err != nil {
						return false, nil
					}
					for _, es := range list.Items {
						for _, id := range es.Spec.SubnetIDs {
							if id == subnetID {
								return false, nil
							}
						}
					}
					return true, nil
				})).To(Succeed(), "cleanup: subnet %s was not removed from AWSEndpointService specs", subnetID)

				// Wait for AWSEndpointAvailable=True to confirm the CPO has finished
				// reconciling the VPC endpoint (subnet actually removed from AWS).
				Expect(wait.PollUntilContextTimeout(ctx, 5*time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
					list := &hyperv1.AWSEndpointServiceList{}
					if err := tc.MgmtClient.List(ctx, list, crclient.InNamespace(hcpNamespace)); err != nil {
						return false, nil
					}
					for _, es := range list.Items {
						for _, cond := range es.Status.Conditions {
							if cond.Type == string(hyperv1.AWSEndpointAvailable) && cond.Status != metav1.ConditionTrue {
								return false, nil
							}
						}
					}
					return true, nil
				})).To(Succeed(), "cleanup: AWSEndpointServices did not return to AWSEndpointAvailable=True after subnet removal")
			})

			// Wait for OpenshiftEC2NodeClass.Status.Subnets to contain the subnet ID.
			By(fmt.Sprintf("Waiting for OpenshiftEC2NodeClass status to reflect subnet %s", subnetID))
			Eventually(func(g Gomega) {
				nc := &hyperkarpenterv1.OpenshiftEC2NodeClass{}
				g.Expect(hcClient.Get(ctx, crclient.ObjectKeyFromObject(customNodeClass), nc)).To(Succeed())
				subnetIDs := make([]string, 0, len(nc.Status.Subnets))
				for _, s := range nc.Status.Subnets {
					subnetIDs = append(subnetIDs, s.ID)
				}
				g.Expect(subnetIDs).To(ContainElement(subnetID), "status.subnets should contain the test subnet")
			}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())

			// Wait for the karpenter-subnets ConfigMap in the HCP namespace to contain the subnet ID.
			// hcpNamespace was already set above during AZ selection.
			By(fmt.Sprintf("Waiting for karpenter-subnets ConfigMap in %s to contain subnet %s", hcpNamespace, subnetID))
			Eventually(func(g Gomega) {
				cm := &corev1.ConfigMap{}
				g.Expect(tc.MgmtClient.Get(ctx, crclient.ObjectKey{Namespace: hcpNamespace, Name: karpenterutil.KarpenterSubnetsConfigMapName}, cm)).To(Succeed())
				g.Expect(cm.Data).To(HaveKey("subnetIDs"))
				var cmSubnetIDs []string
				g.Expect(json.Unmarshal([]byte(cm.Data["subnetIDs"]), &cmSubnetIDs)).To(Succeed())
				g.Expect(cmSubnetIDs).To(ContainElement(subnetID), "karpenter-subnets ConfigMap should contain the test subnet")
			}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())

			// Wait for any AWSEndpointService in the HCP namespace to include the subnet ID.
			// Which AWSEndpointService resources exist depends on the APIServer publishing
			// strategy: with LoadBalancer publishing, "kube-apiserver-private" is created;
			// with Route publishing (used when ExternalDNS is configured), only
			// "private-router" exists. We check all of them to be independent of the
			// publishing strategy.
			By(fmt.Sprintf("Waiting for any AWSEndpointService in %s to include subnet %s", hcpNamespace, subnetID))
			Eventually(func(g Gomega) {
				list := &hyperv1.AWSEndpointServiceList{}
				g.Expect(tc.MgmtClient.List(ctx, list, crclient.InNamespace(hcpNamespace))).To(Succeed())
				g.Expect(list.Items).NotTo(BeEmpty())
				found := false
				for _, es := range list.Items {
					for _, id := range es.Spec.SubnetIDs {
						if id == subnetID {
							found = true
							break
						}
					}
				}
				g.Expect(found).To(BeTrue(), "no AWSEndpointService in %s contains subnet %s", hcpNamespace, subnetID)
			}).WithTimeout(3 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())

			// Wait for all AWSEndpointServices to have AWSEndpointAvailable=True.
			// This confirms the CPO successfully created/modified the VPC endpoint
			// with the new subnet — the feature actually works end-to-end.
			By(fmt.Sprintf("Waiting for AWSEndpointAvailable=True on all AWSEndpointServices in %s", hcpNamespace))
			Eventually(func(g Gomega) {
				list := &hyperv1.AWSEndpointServiceList{}
				g.Expect(tc.MgmtClient.List(ctx, list, crclient.InNamespace(hcpNamespace))).To(Succeed())
				for _, es := range list.Items {
					available := false
					for _, cond := range es.Status.Conditions {
						if cond.Type == string(hyperv1.AWSEndpointAvailable) {
							g.Expect(cond.Status).To(Equal(metav1.ConditionTrue),
								"AWSEndpointService %q has AWSEndpointAvailable=%s: %s", es.Name, cond.Status, cond.Message)
							available = true
							break
						}
					}
					g.Expect(available).To(BeTrue(), "AWSEndpointService %q has no AWSEndpointAvailable condition", es.Name)
				}
			}).WithTimeout(5 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())

			// Launch a node in the custom subnet to verify it's functional.
			testNodePool := v2util.BaseNodePool("arbitrary-subnet-test", customNodeClass.Name)
			testWorkLoads := v2util.TestWorkload("arbitrary-subnet-web-app", 1, map[string]string{
				karpenterv1.NodePoolLabelKey: testNodePool.Name,
			})
			testNodeLabels := map[string]string{karpenterv1.NodePoolLabelKey: testNodePool.Name}

			v2util.CreateKarpenterNodePoolAndWorkload(Default, ctx, hcClient, hc.Spec.Platform.Type, testNodePool, testWorkLoads, testNodeLabels, false)

			nodes := e2eutil.WaitForReadyNodesByLabels(t, ctx, hcClient, hc.Spec.Platform.Type, 1, testNodeLabels)
			By(fmt.Sprintf("Verifying node launched in arbitrary subnet %s", subnetID))

			// Verify the launched node's EC2 instance is in the expected subnet.
			for _, node := range nodes {
				instance, instanceID := v2util.DescribeEC2Instance(Default, ctx, ec2client, node)
				Expect(aws.ToString(instance.SubnetId)).To(Equal(subnetID),
					"instance %s should be in subnet %s", instanceID, subnetID)
				GinkgoWriter.Printf("Instance %s confirmed in subnet %s\n", instanceID, subnetID)
			}
		})
	})
}

func KarpenterKubeletPropagationTest(getTestCtx internal.TestContextGetter) {
	Context("[Feature:AutoNode] OpenshiftEC2NodeClass Kubelet propagation", func() {
		BeforeEach(func() {
			tc := getTestCtx()
			tc.SkipIfNotPlatform(hyperv1.AWSPlatform)
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			if !karpenterutil.IsKarpenterEnabled(hc.Spec.AutoNode) {
				Skip("AutoNode not configured on hosted cluster")
			}
		})

		It("should propagate kubelet config to provisioned nodes", func() {
			tc := getTestCtx()
			ctx := tc.Context
			t := GinkgoTB()
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			hcClient, err := tc.GetHostedClusterClient(hc)
			Expect(err).NotTo(HaveOccurred())
			hcpNamespace := manifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name)

			// Create a custom OpenshiftEC2NodeClass that the controller does not manage, so that
			// reconcileOpenshiftEC2NodeClassDefault cannot overwrite spec.kubelet on every reconcile.
			// We picked weird non-round numbers specifically so we know it wasn't getting defaulted.
			//
			// Build KubeletConfiguration via JSON unmarshal so that overflow (non-typed) fields
			// like podPidsLimit and containerLogMaxSize are captured. The overflow mechanism
			// requires JSON deserialization because the overflow map is unexported.
			kubeletJSON := `{
				"maxPods": 203,
				"podsPerCore": 11,
				"systemReserved": {"cpu": "510m", "memory": "521Mi"},
				"kubeReserved": {"cpu": "520m", "memory": "531Mi"},
				"evictionHard": {"memory.available": "201Mi", "nodefs.available": "11%"},
				"evictionSoft": {"memory.available": "401Mi", "nodefs.available": "16%"},
				"evictionSoftGracePeriod": {"memory.available": "1m31s", "nodefs.available": "2m5s"},
				"evictionMaxPodGracePeriod": 31,
				"imageGCHighThresholdPercent": 81,
				"imageGCLowThresholdPercent": 71,
				"cpuCFSQuota": false,
				"podPidsLimit": 4096,
				"containerLogMaxSize": "50Mi"
			}`
			var kubeletConfig hyperkarpenterv1.KubeletConfiguration
			Expect(json.Unmarshal([]byte(kubeletJSON), &kubeletConfig)).To(Succeed())

			nc := &hyperkarpenterv1.OpenshiftEC2NodeClass{
				ObjectMeta: metav1.ObjectMeta{Name: "kubelet-config-test"},
				Spec: hyperkarpenterv1.OpenshiftEC2NodeClassSpec{
					Kubelet: kubeletConfig,
				},
			}
			By(fmt.Sprintf("Creating OpenshiftEC2NodeClass %q with kubelet config", nc.Name))
			Expect(hcClient.Create(ctx, nc)).To(Succeed())
			DeferCleanup(func() {
				if err := hcClient.Delete(ctx, nc); err != nil && !apierrors.IsNotFound(err) {
					Expect(err).NotTo(HaveOccurred(), "cleanup: failed to delete OpenshiftEC2NodeClass %s", nc.Name)
				}
			})

			// Wait for the per-nodeclass KubeletConfig ConfigMap to appear in the HCP namespace.
			kubeletCMName := karpenterutil.KarpenterNodeClassKubeletConfigName(nc.Name)
			By(fmt.Sprintf("Waiting for KubeletConfig ConfigMap %s/%s", hcpNamespace, kubeletCMName))
			e2eutil.EventuallyObject(t, ctx, fmt.Sprintf("KubeletConfig ConfigMap %s/%s to appear", hcpNamespace, kubeletCMName),
				func(ctx context.Context) (*corev1.ConfigMap, error) {
					cm := &corev1.ConfigMap{}
					err := tc.MgmtClient.Get(ctx, crclient.ObjectKey{Name: kubeletCMName, Namespace: hcpNamespace}, cm)
					return cm, err
				},
				[]e2eutil.Predicate[*corev1.ConfigMap]{
					func(cm *corev1.ConfigMap) (bool, string, error) {
						if cm.Labels[karpenterutil.KarpenterNodeClassKubeletConfigLabel] != "true" {
							return false, fmt.Sprintf("missing label %s=true", karpenterutil.KarpenterNodeClassKubeletConfigLabel), nil
						}
						return true, "label present", nil
					},
					func(cm *corev1.ConfigMap) (bool, string, error) {
						config := cm.Data["config"]
						for _, field := range []string{"maxPods", "podsPerCore", "cpuCFSQuota", "podPidsLimit", "containerLogMaxSize"} {
							if !strings.Contains(config, field) {
								return false, fmt.Sprintf("config missing field %q", field), nil
							}
						}
						return true, "all required fields present in config", nil
					},
				},
				e2eutil.WithTimeout(2*time.Minute), e2eutil.WithInterval(5*time.Second),
			)

			// Wait for the karpenterignition controller to issue the ignition token with kubelet config.
			// The annotation is set after token.Reconcile() succeeds, guaranteeing Karpenter will use
			// the token (with kubelet config) when provisioning new nodes.
			By(fmt.Sprintf("Waiting for ignition token annotation on OpenshiftEC2NodeClass %q", nc.Name))
			e2eutil.EventuallyObject(t, ctx, fmt.Sprintf("OpenshiftEC2NodeClass %q to have ignition token annotation", nc.Name),
				func(ctx context.Context) (*hyperkarpenterv1.OpenshiftEC2NodeClass, error) {
					updated := &hyperkarpenterv1.OpenshiftEC2NodeClass{}
					err := hcClient.Get(ctx, crclient.ObjectKey{Name: nc.Name}, updated)
					return updated, err
				},
				[]e2eutil.Predicate[*hyperkarpenterv1.OpenshiftEC2NodeClass]{
					func(nc *hyperkarpenterv1.OpenshiftEC2NodeClass) (bool, string, error) {
						v := nc.GetAnnotations()["hypershift.openshift.io/nodeClassCurrentConfigVersion"]
						if v == "" {
							return false, "annotation hypershift.openshift.io/nodeClassCurrentConfigVersion not yet set", nil
						}
						return true, fmt.Sprintf("annotation set to %q", v), nil
					},
				},
				e2eutil.WithTimeout(2*time.Minute), e2eutil.WithInterval(5*time.Second),
			)

			// Wait for the OpenshiftEC2NodeClass to be fully Ready before creating the NodePool.
			// Karpenter ignores NodePools whose referenced EC2NodeClass is not Ready — the ignition
			// annotation above is set before AWS resource discovery (SecurityGroups, Subnets) completes,
			// so we must wait for the Ready condition explicitly to avoid provisioning delays.
			By(fmt.Sprintf("Waiting for OpenshiftEC2NodeClass %q to be Ready", nc.Name))
			e2eutil.EventuallyObject(t, ctx, fmt.Sprintf("OpenshiftEC2NodeClass %q to be Ready", nc.Name),
				func(ctx context.Context) (*hyperkarpenterv1.OpenshiftEC2NodeClass, error) {
					updated := &hyperkarpenterv1.OpenshiftEC2NodeClass{}
					err := hcClient.Get(ctx, crclient.ObjectKey{Name: nc.Name}, updated)
					return updated, err
				},
				[]e2eutil.Predicate[*hyperkarpenterv1.OpenshiftEC2NodeClass]{
					e2eutil.ConditionPredicate[*hyperkarpenterv1.OpenshiftEC2NodeClass](e2eutil.Condition{
						Type:   "Ready",
						Status: metav1.ConditionTrue,
					}),
				},
				e2eutil.WithTimeout(5*time.Minute),
			)

			// Create Karpenter NodePool pointing at the custom nodeclass and workloads to provision nodes.
			testNodePool := v2util.BaseNodePool("kubelet-config-test", nc.Name)
			testWorkLoads := v2util.TestWorkload("kubelet-config-web-app", 1, map[string]string{
				karpenterv1.NodePoolLabelKey: testNodePool.Name,
			})
			testNodeLabels := map[string]string{karpenterv1.NodePoolLabelKey: testNodePool.Name}

			v2util.CreateKarpenterNodePoolAndWorkload(Default, ctx, hcClient, hc.Spec.Platform.Type, testNodePool, testWorkLoads, testNodeLabels, false)

			// Build a clientset for the hosted cluster before waiting for nodes so we
			// can immediately verify kubelet :10250 serving readiness once Ready.
			guestConfig := e2eutil.WaitForGuestRestConfig(t, ctx, tc.MgmtClient, hc)
			guestClientset, err := kubeclient.NewForConfig(guestConfig)
			Expect(err).NotTo(HaveOccurred())

			// Wait for nodes to be provisioned
			readyNodes := e2eutil.WaitForReadyNodesByLabels(t, ctx, hcClient, hc.Spec.Platform.Type, 1, testNodeLabels)
			Expect(readyNodes).To(HaveLen(1))
			karpenterNodeName := readyNodes[0].Name

			// Assert that the kubelet serving endpoint (:10250) on the freshly
			// provisioned Karpenter node is usable within 30s of reaching Ready
			// (verifying serving CSR approval and TLS certificate reload).
			const kubeletServingReadyTimeout = 30 * time.Second
			healthzCtx, cancelHealthz := context.WithTimeout(ctx, kubeletServingReadyTimeout)
			defer cancelHealthz()
			Eventually(func(g Gomega) {
				body, err := guestClientset.CoreV1().RESTClient().Get().
					Resource("nodes").
					Name(karpenterNodeName).
					SubResource("proxy").
					Suffix("healthz").
					DoRaw(healthzCtx)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(string(body)).To(Equal("ok"))
			}).WithContext(healthzCtx).WithTimeout(kubeletServingReadyTimeout).WithPolling(2*time.Second).Should(Succeed(),
				"kubelet serving endpoint (:10250) on Karpenter node %q should be usable within %s of Ready", karpenterNodeName, kubeletServingReadyTimeout)

			// Run a privileged pod on the karpenter node that prints kubelet.conf then
			// greps each expected field, exiting non-zero if any is missing.
			checkerPod := kubeletCheckerPodTemplate.DeepCopy()
			checkerPod.Spec.NodeSelector = testNodeLabels
			checkerPod.Spec.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists}}
			By(fmt.Sprintf("Creating kubelet-config-checker pod on NodePool %q", testNodePool.Name))
			Expect(hcClient.Create(ctx, checkerPod)).To(Succeed())
			DeferCleanup(func() {
				if err := hcClient.Delete(ctx, checkerPod); err != nil && !apierrors.IsNotFound(err) {
					Expect(err).NotTo(HaveOccurred(), "cleanup: failed to delete Pod %s", checkerPod.Name)
				}
			})

			// Wait for the pod to complete (Succeeded or Failed)
			// This is intentionally not an EventuallyObject because we need to do something on either state
			Eventually(func(g Gomega) {
				p := &corev1.Pod{}
				g.Expect(hcClient.Get(ctx, crclient.ObjectKeyFromObject(checkerPod), p)).To(Succeed())
				g.Expect(p.Status.Phase).To(BeElementOf(corev1.PodSucceeded, corev1.PodFailed))
			}).WithTimeout(5 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())

			// Fetch pod logs directly once the pod completes (kubelet serving cert is already active).
			logReq := guestClientset.CoreV1().Pods(checkerPod.Namespace).GetLogs(checkerPod.Name, &corev1.PodLogOptions{Container: "checker"})
			logStream, err := logReq.Stream(ctx)
			Expect(err).NotTo(HaveOccurred(), "failed to stream logs for pod %s/%s on Karpenter node %q", checkerPod.Namespace, checkerPod.Name, karpenterNodeName)
			defer logStream.Close()
			logBytes, err := io.ReadAll(logStream)
			Expect(err).NotTo(HaveOccurred(), "failed to read logs for pod %s/%s on Karpenter node %q", checkerPod.Namespace, checkerPod.Name, karpenterNodeName)
			GinkgoWriter.Printf("kubelet-config-checker output:\n%s\n", string(logBytes))

			// Assert the pod succeeded (grep chain exited 0 = all fields found)
			p := &corev1.Pod{}
			Expect(hcClient.Get(ctx, crclient.ObjectKeyFromObject(checkerPod), p)).To(Succeed())
			Expect(p.Status.Phase).To(Equal(corev1.PodSucceeded), "kubelet config fields not all found — see pod output above")
		})
	})
}

func KarpenterAutoNodeLifecycleTest(getTestCtx internal.TestContextGetter) {
	Context("[Feature:AutoNode] AutoNode enable/disable lifecycle", func() {
		BeforeEach(func() {
			tc := getTestCtx()
			tc.SkipIfNotPlatform(hyperv1.AWSPlatform)
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			if !karpenterutil.IsKarpenterEnabled(hc.Spec.AutoNode) {
				Skip("AutoNode not configured on hosted cluster")
			}
		})

		It("should disable and re-enable AutoNode with correct condition transitions", func() {
			tc := getTestCtx()
			ctx := tc.Context
			t := GinkgoTB()
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())

			Expect(tc.MgmtClient.Get(ctx, crclient.ObjectKeyFromObject(hc), hc)).To(Succeed())
			savedAutoNode := hc.Spec.AutoNode

			// Disable Karpenter.
			By("Disabling AutoNode on HostedCluster")
			err = e2eutil.UpdateObject(t, ctx, tc.MgmtClient, hc, func(obj *hyperv1.HostedCluster) {
				obj.Spec.AutoNode = hyperv1.AutoNode{}
			})
			Expect(err).NotTo(HaveOccurred(), "failed to disable AutoNode")

			// Note: we do NOT poll for AutoNodeProgressing during disable. The disable path completes
			// in a single reconcile loop (~<1s), which is shorter than our poll interval (3s), making
			// the transient Progressing state unreliably catchable. Go straight to the final state.

			// Expect fully disabled (components removed).
			e2eutil.EventuallyObject(t, ctx, "HostedCluster to have AutoNodeEnabled=False/AutoNodeNotConfigured",
				func(ctx context.Context) (*hyperv1.HostedCluster, error) {
					obj := &hyperv1.HostedCluster{}
					err := tc.MgmtClient.Get(ctx, crclient.ObjectKeyFromObject(hc), obj)
					return obj, err
				},
				[]e2eutil.Predicate[*hyperv1.HostedCluster]{
					e2eutil.ConditionPredicate[*hyperv1.HostedCluster](e2eutil.Condition{
						Type:   string(hyperv1.AutoNodeEnabled),
						Status: metav1.ConditionFalse,
						Reason: hyperv1.AutoNodeNotConfiguredReason,
					}),
				},
				e2eutil.WithTimeout(5*time.Minute),
			)

			// Re-enable Karpenter.
			By("Re-enabling AutoNode on HostedCluster")
			err = e2eutil.UpdateObject(t, ctx, tc.MgmtClient, hc, func(obj *hyperv1.HostedCluster) {
				obj.Spec.AutoNode = savedAutoNode
			})
			Expect(err).NotTo(HaveOccurred(), "failed to re-enable AutoNode")

			// The progressing state can be shorter than the polling interval, so accept either
			// the transient state or the final state here. The final state is checked below.
			autoNodeProgressingOrReady := func(obj *hyperv1.HostedCluster) (bool, string, error) {
				conditions, err := e2eutil.Conditions(obj)
				if err != nil {
					return false, "", err
				}
				for _, condition := range conditions {
					if condition.Type != string(hyperv1.AutoNodeEnabled) {
						continue
					}
					if condition.Status == metav1.ConditionFalse && condition.Reason == hyperv1.AutoNodeProgressingReason {
						return true, "AutoNode is progressing", nil
					}
					if condition.Status == metav1.ConditionTrue && condition.Reason == hyperv1.AsExpectedReason {
						return true, "AutoNode is ready", nil
					}
					return false, fmt.Sprintf("unexpected AutoNodeEnabled condition: %s", condition.String()), nil
				}
				return false, "AutoNodeEnabled condition is missing", nil
			}

			By("Waiting for AutoNodeEnabled to become progressing or ready")
			e2eutil.EventuallyObject(t, ctx, "HostedCluster AutoNodeEnabled to become progressing or ready",
				func(ctx context.Context) (*hyperv1.HostedCluster, error) {
					obj := &hyperv1.HostedCluster{}
					err := tc.MgmtClient.Get(ctx, crclient.ObjectKeyFromObject(hc), obj)
					return obj, err
				},
				[]e2eutil.Predicate[*hyperv1.HostedCluster]{autoNodeProgressingOrReady},
				e2eutil.WithTimeout(2*time.Minute),
			)

			// Expect fully enabled (both components rolled out).
			By("Waiting for AutoNodeEnabled=True with reason AsExpected")
			e2eutil.EventuallyObject(t, ctx, "HostedCluster to have AutoNodeEnabled=True/AsExpected",
				func(ctx context.Context) (*hyperv1.HostedCluster, error) {
					obj := &hyperv1.HostedCluster{}
					err := tc.MgmtClient.Get(ctx, crclient.ObjectKeyFromObject(hc), obj)
					return obj, err
				},
				[]e2eutil.Predicate[*hyperv1.HostedCluster]{
					e2eutil.ConditionPredicate[*hyperv1.HostedCluster](e2eutil.Condition{
						Type:   string(hyperv1.AutoNodeEnabled),
						Status: metav1.ConditionTrue,
						Reason: hyperv1.AsExpectedReason,
					}),
				},
				e2eutil.WithTimeout(5*time.Minute),
			)
		})
	})
}

func KarpenterCPUOptionsNestedVirtualization(getTestCtx internal.TestContextGetter) {
	Context("[Feature:AutoNode] AutoNode with CPUOptions enabled", func() {
		BeforeEach(func() {
			tc := getTestCtx()
			tc.SkipIfNotPlatform(hyperv1.AWSPlatform)
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			if !karpenterutil.IsKarpenterEnabled(hc.Spec.AutoNode) {
				Skip("AutoNode not configured on hosted cluster")
			}

			tc.SkipIfVersionBelow(v2util.Version51)
		})

		It("should provision EC2 instance with nested virtualization enabled", func() {
			tc := getTestCtx()
			ctx := tc.Context
			t := GinkgoTB()
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			hcClient, err := tc.GetHostedClusterClient(hc)
			Expect(err).NotTo(HaveOccurred())
			awsCredsFile := internal.GetEnvVarValue("AWS_GUEST_INFRA_CREDENTIALS_FILE")
			awsRegion := hc.Spec.Platform.AWS.Region

			nodeClass := &hyperkarpenterv1.OpenshiftEC2NodeClass{
				ObjectMeta: metav1.ObjectMeta{Name: "cpu-options-enabled-test"},
				Spec: hyperkarpenterv1.OpenshiftEC2NodeClassSpec{
					CPUOptions: hyperkarpenterv1.CPUOptions{
						NestedVirtualization: hyperkarpenterv1.NestedVirtualizationEnabled,
					},
				},
			}
			Expect(hcClient.Create(ctx, nodeClass)).To(Succeed())
			GinkgoWriter.Printf("Created OpenshiftEC2NodeClass %q with CPUOptions.NestedVirtualization=true", nodeClass.Name)
			DeferCleanup(func() {
				if err := hcClient.Delete(ctx, nodeClass); err != nil && !apierrors.IsNotFound(err) {
					Expect(err).NotTo(HaveOccurred(), "cleanup: failed to delete OpenshiftEC2NodeClass %s", nodeClass.Name)
				}
			})

			// Verify CPUOptions propagated to the downstream EC2NodeClass.
			Eventually(func(g Gomega) {
				ec2NodeClass := &awskarpenterv1.EC2NodeClass{}
				g.Expect(hcClient.Get(ctx, crclient.ObjectKey{Name: nodeClass.Name}, ec2NodeClass)).To(Succeed())
				g.Expect(ec2NodeClass.Spec.CPUOptions).NotTo(BeNil(), "CPUOptions should be set")
				g.Expect(ec2NodeClass.Spec.CPUOptions.NestedVirtualization).NotTo(BeNil(), "CPUOptions.NestedVirtualization should be set")
				g.Expect(*ec2NodeClass.Spec.CPUOptions.NestedVirtualization).To(Equal("enabled"))
			}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())

			testNodePool := v2util.BaseNodePool("cpu-options-test", nodeClass.Name)
			testNodePool.Spec.Template.Spec.Requirements = []karpenterv1.NodeSelectorRequirementWithMinValues{
				{Key: karpenterv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{karpenterv1.CapacityTypeOnDemand}},
			}
			testWorkLoads := v2util.TestWorkload("cpu-options-web-app", 1, map[string]string{
				karpenterv1.NodePoolLabelKey: testNodePool.Name,
			})
			testNodeLabels := map[string]string{karpenterv1.NodePoolLabelKey: testNodePool.Name}

			Expect(hcClient.Create(ctx, testWorkLoads)).To(Succeed())
			DeferCleanup(func() {
				if err := hcClient.Delete(ctx, testWorkLoads); err != nil && !apierrors.IsNotFound(err) {
					Expect(err).NotTo(HaveOccurred(), "cleanup: failed to delete Deployment %s", testWorkLoads.Name)
				}
			})
			Expect(hcClient.Create(ctx, testNodePool)).To(Succeed())
			DeferCleanup(func() {
				if err := hcClient.Delete(ctx, testNodePool); err != nil && !apierrors.IsNotFound(err) {
					Expect(err).NotTo(HaveOccurred(), "cleanup: failed to delete NodePool %s", testNodePool.Name)
				}
				_ = e2eutil.WaitForReadyNodesByLabels(t, ctx, hcClient, hc.Spec.Platform.Type, 0, testNodeLabels)
			})

			nodes := e2eutil.WaitForReadyNodesByLabels(t, ctx, hcClient, hc.Spec.Platform.Type, 1, testNodeLabels)

			ec2client := v2util.NewEC2Client(ctx, awsCredsFile, awsRegion)
			for _, node := range nodes {
				instance, instanceID := v2util.DescribeEC2Instance(Default, ctx, ec2client, node)
				GinkgoWriter.Printf("Checking CpuOptions for node %s (instance %s)", node.Name, instanceID)
				Expect(instance.CpuOptions).NotTo(BeNil(), "instance %s should have CpuOptions", instanceID)
				Expect(instance.CpuOptions.NestedVirtualization).To(
					Equal(ec2types.NestedVirtualizationSpecificationEnabled),
					"instance %s should have NestedVirtualization=enabled", instanceID,
				)
				GinkgoWriter.Printf("Instance %s has CpuOptions.NestedVirtualization=%s", instanceID, instance.CpuOptions.NestedVirtualization)
			}
		})
	})
}

func KarpenterInterruptionQueueTest(getTestCtx internal.TestContextGetter) {
	Context("[Feature:AutoNode] Interruption queue", Label("karpenter-2"), func() {
		BeforeEach(func() {
			tc := getTestCtx()
			tc.SkipIfNotPlatform(hyperv1.AWSPlatform)
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			if !karpenterutil.IsKarpenterEnabled(hc.Spec.AutoNode) {
				Skip("AutoNode not configured on hosted cluster")
			}
		})

		It("should replace a node on a spot interruption event from the configured queue", func() {
			tc := getTestCtx()
			ctx := tc.Context
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			hcClient, err := tc.GetHostedClusterClient(hc)
			Expect(err).NotTo(HaveOccurred())
			awsRegion := hc.Spec.Platform.AWS.Region

			awsSession := awsutil.NewSession(ctx, "e2e-karpenter-interruption", internal.GetEnvVarValue("AWS_GUEST_INFRA_CREDENTIALS_FILE"), "", "", awsRegion)
			sqsClient := sqs.NewFromConfig(*awsSession)
			queueName := hc.Spec.InfraID + "-karpenter-interruption-" + utilrand.String(5)
			queueTags := map[string]string{
				supportawsutil.HypershiftSourceTagKey:      "e2e",
				supportawsutil.HypershiftInfraIDTagKey:     hc.Spec.InfraID,
				supportawsutil.HypershiftClusterNameTagKey: hc.Name,
			}
			By(fmt.Sprintf("Creating SQS queue %q", queueName))
			queue, err := sqsClient.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String(queueName), Tags: queueTags})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() {
				_, err := sqsClient.DeleteQueue(ctx, &sqs.DeleteQueueInput{QueueUrl: queue.QueueUrl})
				if _, notFound := errors.AsType[*sqstypes.QueueDoesNotExist](err); err != nil && !notFound {
					Expect(err).NotTo(HaveOccurred(), "cleanup: failed to delete SQS queue %s", queueName)
				}
			})

			originalQueueName := hc.Spec.AutoNode.Provisioner.Karpenter.AWS.InterruptionQueueName
			DeferCleanup(func() { setKarpenterInterruptionQueue(ctx, tc.MgmtClient, hc, originalQueueName) })
			setKarpenterInterruptionQueue(ctx, tc.MgmtClient, hc, queueName)

			nodePool := v2util.BaseNodePool("interruption-test", "default")
			nodeLabels := map[string]string{karpenterv1.NodePoolLabelKey: nodePool.Name}
			workload := v2util.TestWorkload("interruption-test-app", 1, nodeLabels)
			podLabels := map[string]string{"app": workload.Name}
			stopInitialDiag := startKarpenterWaitDiagnostics(ctx, hcClient, "interruption-test:initial-provision", nodeLabels, 90*time.Second)
			v2util.CreateKarpenterNodePoolAndWorkload(Default, ctx, hcClient, hc.Spec.Platform.Type, nodePool, workload, nodeLabels, false)
			pods := v2util.WaitForReadyKarpenterPods(Default, ctx, hcClient, nil, nil, 1, podLabels)
			stopInitialDiag()
			node := corev1.Node{}
			Expect(hcClient.Get(ctx, crclient.ObjectKey{Name: pods[0].Spec.NodeName}, &node)).To(Succeed())

			nodeClaims := &karpenterv1.NodeClaimList{}
			Expect(hcClient.List(ctx, nodeClaims, crclient.MatchingLabels(nodeLabels))).To(Succeed())
			Expect(nodeClaims.Items).To(HaveLen(1))
			nodeClaim := &nodeClaims.Items[0]

			providerID := node.Spec.ProviderID
			instanceID := providerID[strings.LastIndex(providerID, "/")+1:]
			By(fmt.Sprintf("Sending a spot interruption warning for instance %s", instanceID))
			event, err := json.Marshal(map[string]any{
				"version":     "0",
				"source":      "aws.ec2",
				"detail-type": "EC2 Spot Instance Interruption Warning",
				"region":      awsRegion,
				"time":        time.Now().UTC().Format(time.RFC3339),
				"detail":      map[string]string{"instance-id": instanceID, "instance-action": "terminate"},
			})
			Expect(err).NotTo(HaveOccurred())
			_, err = sqsClient.SendMessage(ctx, &sqs.SendMessageInput{QueueUrl: queue.QueueUrl, MessageBody: aws.String(string(event))})
			Expect(err).NotTo(HaveOccurred())

			By(fmt.Sprintf("Waiting for NodeClaim %s to be deleted", nodeClaim.Name))
			stopDeleteDiag := startKarpenterWaitDiagnostics(ctx, hcClient, "interruption-test:delete-nodeclaim", nodeLabels, 90*time.Second)
			Eventually(func(g Gomega, ctx context.Context) {
				err := hcClient.Get(ctx, crclient.ObjectKeyFromObject(nodeClaim), nodeClaim)
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "NodeClaim %s still exists, err: %v", nodeClaim.Name, err)
			}).WithContext(ctx).WithTimeout(10 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
			stopDeleteDiag()

			By("Waiting for Karpenter to consume the message and disrupt the NodeClaim")
			hcpNamespace := manifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name)
			mgmtClientset, err := kubeclient.NewForConfig(tc.MgmtRESTConfig)
			Expect(err).NotTo(HaveOccurred())
			Eventually(func(g Gomega, ctx context.Context) {
				karpenterPods := &corev1.PodList{}
				g.Expect(tc.MgmtClient.List(ctx, karpenterPods, crclient.InNamespace(hcpNamespace), crclient.MatchingLabels{"app": cpconst.KarpenterComponentName})).To(Succeed())
				var podName string
				for _, pod := range karpenterPods.Items {
					if pod.Status.Phase == corev1.PodRunning && pod.DeletionTimestamp == nil {
						podName = pod.Name
					}
				}
				g.Expect(podName).NotTo(BeEmpty(), "no running karpenter pod")
				metrics, err := v2util.GetMetricsFromPod(ctx, mgmtClientset, tc.MgmtRESTConfig, hcpNamespace, podName, cpconst.KarpenterComponentName, 8080)
				g.Expect(err).NotTo(HaveOccurred())
				deleted, ok := metrics["karpenter_interruption_deleted_messages_total"]
				g.Expect(ok).To(BeTrue(), "deleted messages metric not exposed yet")
				g.Expect(deleted.GetMetric()).NotTo(BeEmpty(), "deleted messages counter not incremented yet")
				g.Expect(deleted.GetMetric()[0].GetCounter().GetValue()).To(BeNumerically(">=", 1))

				disrupted, ok := metrics["karpenter_nodeclaims_disrupted_total"]
				g.Expect(ok).To(BeTrue(), "nodeclaims disrupted metric not exposed yet")
				disruptedCount, found := getNodeClaimsDisruptedCounter(disrupted, nodePool.Name, "spot_interrupted")
				g.Expect(found).To(BeTrue(), "no disrupted nodeclaims reported for NodePool %s yet", nodePool.Name)
				g.Expect(disruptedCount).To(BeNumerically(">=", 1))
			}).WithContext(ctx).WithTimeout(5 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())
			By("Waiting for the workload to run on a replacement node")
			stopReplaceDiag := startKarpenterWaitDiagnostics(ctx, hcClient, "interruption-test:replacement-pod", nodeLabels, 90*time.Second)
			v2util.WaitForReadyKarpenterPods(Default, ctx, hcClient, nil, []corev1.Node{node}, 1, podLabels)
			stopReplaceDiag()

			By("Unsetting interruptionQueueName should remove INTERRUPTION_QUEUE and roll out the karpenter Deployment")
			setKarpenterInterruptionQueue(ctx, tc.MgmtClient, hc, "")
		})
	})
}

// setKarpenterInterruptionQueue sets interruptionQueueName on the HostedCluster and
// waits for the karpenter Deployment to roll out with a matching INTERRUPTION_QUEUE.
func setKarpenterInterruptionQueue(ctx context.Context, mgmtClient crclient.Client, hc *hyperv1.HostedCluster, queueName string) {
	GinkgoHelper()
	By(fmt.Sprintf("Setting interruptionQueueName to %q", queueName))
	current := &hyperv1.HostedCluster{}
	Expect(mgmtClient.Get(ctx, crclient.ObjectKeyFromObject(hc), current)).To(Succeed())
	original := current.DeepCopy()
	current.Spec.AutoNode.Provisioner.Karpenter.AWS.InterruptionQueueName = queueName
	Expect(mgmtClient.Patch(ctx, current, crclient.MergeFrom(original))).To(Succeed())

	key := crclient.ObjectKey{Namespace: manifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name), Name: "karpenter"}
	Eventually(func(g Gomega, ctx context.Context) {
		deployment := &appsv1.Deployment{}
		g.Expect(mgmtClient.Get(ctx, key, deployment)).To(Succeed())
		env := deployment.Spec.Template.Spec.Containers[0].Env
		if queueName == "" {
			g.Expect(env).NotTo(ContainElement(HaveField("Name", "INTERRUPTION_QUEUE")))
		} else {
			g.Expect(env).To(ContainElement(corev1.EnvVar{Name: "INTERRUPTION_QUEUE", Value: queueName}))
		}
		replicas := ptr.Deref(deployment.Spec.Replicas, 1)
		g.Expect(deployment.Status.ObservedGeneration).To(Equal(deployment.Generation), "observedGeneration")
		g.Expect(deployment.Status.Replicas).To(Equal(replicas), "replicas")
		g.Expect(deployment.Status.UpdatedReplicas).To(Equal(replicas), "updatedReplicas")
		g.Expect(deployment.Status.AvailableReplicas).To(Equal(replicas), "availableReplicas")
	}).WithContext(ctx).WithTimeout(10 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
}

// getNodeClaimsDisruptedCounter sums karpenter_nodeclaims_disrupted_total for the given
// NodePool and interruption reason, e.g. "spot_interrupted".
func getNodeClaimsDisruptedCounter(family *dto.MetricFamily, nodePoolName, reason string) (float64, bool) {
	var total float64
	var found bool
	for _, m := range family.GetMetric() {
		var matchedNodePool, matchedReason bool
		for _, l := range m.GetLabel() {
			if l.GetName() == "nodepool" && l.GetValue() == nodePoolName {
				matchedNodePool = true
			}
			if l.GetName() == "reason" && l.GetValue() == reason {
				matchedReason = true
			}
		}
		if matchedNodePool && matchedReason {
			total += m.GetCounter().GetValue()
			found = true
		}
	}
	return total, found
}

// startKarpenterWaitDiagnostics logs periodic NodeClaim, Node, pod-drain, and
// scheduling event snapshots while a Karpenter wait is running, and returns a
// stop function that logs total elapsed duration for the phase.
func startKarpenterWaitDiagnostics(ctx context.Context, hcClient crclient.Client, phase string, nodeLabels map[string]string, interval time.Duration) func() {
	start := time.Now()
	diagCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})

	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-diagCtx.Done():
				return
			case <-ticker.C:
				logKarpenterWaitDiagnostics(diagCtx, hcClient, phase, nodeLabels, start)
			}
		}
	}()

	return func() {
		cancel()
		<-done
		elapsed := time.Since(start).Round(time.Second)
		GinkgoWriter.Printf("[karpenter-timing] phase=%s elapsed=%s\n", phase, elapsed)
		if elapsed >= interval {
			// Emit one final snapshot so post-wait drain/event details are captured on slow passes.
			logKarpenterWaitDiagnostics(ctx, hcClient, phase+"(done)", nodeLabels, start)
		}
	}
}

func logKarpenterWaitDiagnostics(ctx context.Context, hcClient crclient.Client, phase string, nodeLabels map[string]string, since time.Time) {
	queryCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	var sb strings.Builder
	fmt.Fprintf(&sb, "[karpenter-diag] phase=%s elapsed=%s\n", phase, time.Since(since).Round(time.Second))

	trackedNames := make(map[string]struct{})

	ncList := &karpenterv1.NodeClaimList{}
	if err := hcClient.List(queryCtx, ncList, crclient.MatchingLabels(nodeLabels)); err == nil {
		fmt.Fprintf(&sb, "  NodeClaims (%d):\n", len(ncList.Items))
		for _, nc := range ncList.Items {
			trackedNames[nc.Name] = struct{}{}
			if nc.Status.NodeName != "" {
				trackedNames[nc.Status.NodeName] = struct{}{}
			}
			var conds []string
			for _, c := range nc.Status.Conditions {
				conds = append(conds, fmt.Sprintf("%s=%s(%s)", c.Type, c.Status, c.Reason))
			}
			del := ""
			if nc.DeletionTimestamp != nil {
				del = nc.DeletionTimestamp.Format(time.RFC3339)
			}
			fmt.Fprintf(&sb, "    %s node=%s deleted=%s finalizers=%v conds=[%s]\n",
				nc.Name, nc.Status.NodeName, del, nc.Finalizers, strings.Join(conds, ","))
		}
	}

	nodeList := &corev1.NodeList{}
	if err := hcClient.List(queryCtx, nodeList, crclient.MatchingLabels(nodeLabels)); err == nil {
		fmt.Fprintf(&sb, "  Nodes (%d):\n", len(nodeList.Items))
		for _, n := range nodeList.Items {
			trackedNames[n.Name] = struct{}{}
			ready := "Unknown"
			for _, c := range n.Status.Conditions {
				if c.Type == corev1.NodeReady {
					ready = string(c.Status)
					break
				}
			}
			del := ""
			if n.DeletionTimestamp != nil {
				del = n.DeletionTimestamp.Format(time.RFC3339)
			}
			fmt.Fprintf(&sb, "    %s ready=%s unschedulable=%t deleted=%s\n", n.Name, ready, n.Spec.Unschedulable, del)

			podList := &corev1.PodList{}
			if err := hcClient.List(queryCtx, podList, crclient.MatchingFields{"spec.nodeName": n.Name}); err != nil {
				// Fall back to full pod list if field index is unavailable.
				_ = hcClient.List(queryCtx, podList)
			}
			var blockingPods []string
			for _, p := range podList.Items {
				if p.Spec.NodeName != n.Name {
					continue
				}
				isDaemonSet := false
				ownerKind := ""
				for _, ref := range p.OwnerReferences {
					ownerKind = ref.Kind
					if ref.Kind == "DaemonSet" {
						isDaemonSet = true
					}
				}
				if isDaemonSet && p.DeletionTimestamp == nil {
					continue
				}
				pDel := ""
				if p.DeletionTimestamp != nil {
					pDel = "terminating"
				}
				blockingPods = append(blockingPods, fmt.Sprintf("%s/%s(%s,%s,%s)", p.Namespace, p.Name, p.Status.Phase, ownerKind, pDel))
			}
			if len(blockingPods) > 0 {
				fmt.Fprintf(&sb, "      pods: %s\n", strings.Join(blockingPods, ", "))
			}
		}
	}

	evList := &corev1.EventList{}
	if err := hcClient.List(queryCtx, evList); err == nil {
		var relevant []corev1.Event
		for _, ev := range evList.Items {
			if ev.InvolvedObject.Kind == "Secret" {
				continue
			}
			evTime := ev.LastTimestamp.Time
			if evTime.IsZero() && !ev.EventTime.IsZero() {
				evTime = ev.EventTime.Time
			}
			if evTime.IsZero() {
				evTime = ev.CreationTimestamp.Time
			}
			if evTime.Before(since.Add(-15 * time.Second)) {
				continue
			}
			_, tracked := trackedNames[ev.InvolvedObject.Name]
			if tracked || ev.InvolvedObject.Kind == "NodeClaim" ||
				ev.Reason == "Evicted" || ev.Reason == "FailedScheduling" ||
				ev.Reason == "Disrupted" || ev.Reason == "TerminatingOnInterruption" ||
				ev.Reason == "Unconsolidatable" || ev.Reason == "DisruptionBlocked" {
				relevant = append(relevant, ev)
			}
		}
		sort.Slice(relevant, func(i, j int) bool {
			return relevant[i].LastTimestamp.Before(&relevant[j].LastTimestamp)
		})
		if len(relevant) > 25 {
			relevant = relevant[len(relevant)-25:]
		}
		if len(relevant) > 0 {
			fmt.Fprintf(&sb, "  Recent Events (%d):\n", len(relevant))
			for _, ev := range relevant {
				fmt.Fprintf(&sb, "    %s %s/%s %s (%s): %s\n",
					ev.LastTimestamp.Format(time.RFC3339), ev.InvolvedObject.Kind, ev.InvolvedObject.Name, ev.Type, ev.Reason, ev.Message)
			}
		}
	}

	GinkgoWriter.Print(sb.String())
}

func KarpenterBillingConsolidationTest(getTestCtx internal.TestContextGetter) {
	Context("[Feature:AutoNode] Billing vCPUs and consolidation", func() {
		BeforeEach(func() {
			tc := getTestCtx()
			tc.SkipIfNotPlatform(hyperv1.AWSPlatform)
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			if !karpenterutil.IsKarpenterEnabled(hc.Spec.AutoNode) {
				Skip("AutoNode not configured on hosted cluster")
			}
		})

		It("should track vCPU billing metrics and consolidate nodes when workload scales down", func() {
			tc := getTestCtx()
			ctx := tc.Context
			t := GinkgoTB()
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			hcClient, err := tc.GetHostedClusterClient(hc)
			Expect(err).NotTo(HaveOccurred())

			// Before any Karpenter nodes are provisioned, Karpenter vCPUs should be 0.
			v2util.WaitForAutoNodeStatusVCPUs(Default, ctx, tc.MgmtClient, hc, 0)
			v2util.WaitForAutoNodeStatusVCPUsStable(Default, ctx, tc.MgmtClient, hc, 0, 30*time.Second)

			baseline, found := getVCPUsMetric(ctx, tc.MgmtClient, hc)
			Expect(found).To(BeTrue(), "billing metric should exist before Karpenter nodes are provisioned")
			GinkgoWriter.Printf("Baseline billing metric vCPUs from native NodePools: %d\n", baseline)

			karpenterNodePool := v2util.BaseNodePool("on-demand", "default")
			workLoads := v2util.TestWorkload("web-app", 2, map[string]string{
				karpenterv1.NodePoolLabelKey: karpenterNodePool.Name,
			})
			nodeLabels := map[string]string{karpenterv1.NodePoolLabelKey: karpenterNodePool.Name}

			v2util.CreateKarpenterNodePoolAndWorkload(Default, ctx, hcClient, hc.Spec.Platform.Type, karpenterNodePool, workLoads, nodeLabels, true)

			_ = e2eutil.WaitForReadyNodesByLabels(t, ctx, hcClient, hc.Spec.Platform.Type, 2, nodeLabels)
			By("Validating billing vCPUs after provisioning two nodes")

			// t3.xlarge = 4 vCPUs; 2 nodes = 8 Karpenter vCPUs on top of baseline
			v2util.WaitForAutoNodeStatusVCPUs(Default, ctx, tc.MgmtClient, hc, 8)
			v2util.WaitForAutoNodeStatusVCPUsStable(Default, ctx, tc.MgmtClient, hc, 8, 30*time.Second)
			waitForBillingMetricVCPUs(ctx, tc.MgmtClient, hc, baseline+8)

			By("Scaling workload to 1 replica to verify deprovisioning and consolidation")
			err = e2eutil.UpdateObject(t, ctx, hcClient, workLoads, func(obj *appsv1.Deployment) {
				obj.Spec.Replicas = ptr.To(int32(1))
			})
			Expect(err).NotTo(HaveOccurred())

			_ = e2eutil.WaitForReadyNodesByLabels(t, ctx, hcClient, hc.Spec.Platform.Type, 1, nodeLabels)
			By("Validating billing vCPUs after consolidation")

			// t3.xlarge = 4 vCPUs; 1 node = 4 Karpenter vCPUs on top of baseline
			v2util.WaitForAutoNodeStatusVCPUs(Default, ctx, tc.MgmtClient, hc, 4)
			v2util.WaitForAutoNodeStatusVCPUsStable(Default, ctx, tc.MgmtClient, hc, 4, 30*time.Second)
			waitForBillingMetricVCPUs(ctx, tc.MgmtClient, hc, baseline+4)

			// Create a blocking PDB and leave everything dangling so cluster teardown
			// must force-terminate nodes despite a blocking PDB.
			pdb := &policyv1.PodDisruptionBudget{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "blocking-pdb",
					Namespace: "default",
				},
				Spec: policyv1.PodDisruptionBudgetSpec{
					Selector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"app": "web-app",
						},
					},
					MinAvailable: &intstr.IntOrString{
						Type:   intstr.String,
						StrVal: "100%",
					},
				},
			}
			Expect(hcClient.Create(ctx, pdb)).To(Succeed())
			t.Logf("Created cluster-deletion-blocking PodDisruptionBudget")
		})
	})
}

func waitForBillingMetricVCPUs(ctx context.Context, mgtClient crclient.Client, hostedCluster *hyperv1.HostedCluster, expectedTotal int32) {
	err := wait.PollUntilContextTimeout(ctx, 5*time.Second, 1*time.Minute, true, func(ctx context.Context) (bool, error) {
		actual, found := getVCPUsMetric(ctx, mgtClient, hostedCluster)
		if !found {
			return false, nil
		}
		return actual == expectedTotal, nil
	})
	Expect(err).NotTo(HaveOccurred(), "failed to validate %s metric", npmetrics.VCpusCountByHClusterMetricName)
}

func getVCPUsMetric(ctx context.Context, mgtClient crclient.Client, hostedCluster *hyperv1.HostedCluster) (int32, bool) {
	mf, err := e2eutil.GetMetricsFromPod(ctx, mgtClient, "operator", "operator", "hypershift", "9000")
	if err != nil {
		return 0, false
	}
	family, ok := mf[npmetrics.VCpusCountByHClusterMetricName]
	if !ok {
		return 0, false
	}
	for _, m := range family.Metric {
		var matchedName, matchedNamespace bool
		for _, l := range m.GetLabel() {
			if l.GetName() == "name" && l.GetValue() == hostedCluster.Name {
				matchedName = true
			}
			if l.GetName() == "namespace" && l.GetValue() == hostedCluster.Namespace {
				matchedNamespace = true
			}
		}
		if matchedName && matchedNamespace {
			return int32(m.GetGauge().GetValue()), true
		}
	}
	return 0, false
}
