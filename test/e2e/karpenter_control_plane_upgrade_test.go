//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/blang/semver"
	. "github.com/onsi/gomega"
	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/azureutil"
	"github.com/openshift/hypershift/support/supportedversion"
	e2eutil "github.com/openshift/hypershift/test/e2e/util"
	v2util "github.com/openshift/hypershift/test/e2e/v2/util"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	karpenterv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
)

func TestKarpenterUpgradeControlPlane(t *testing.T) {
	e2eutil.ShouldRunKarpenterTests(t)
	if globalOpts.Platform != hyperv1.AWSPlatform && globalOpts.Platform != hyperv1.AzurePlatform {
		t.Skip("test only supported on platforms AWS and Azure")
	}
	if globalOpts.Platform == hyperv1.AzurePlatform && !azureutil.IsAroHCP() {
		t.Skip("test only supported on Azure with ARO HCP")
	}
	if globalOpts.Platform == hyperv1.AzurePlatform && globalOpts.ConfigurableClusterOptions.AzureKarpenterClientID == "" {
		t.Skip("Azure Karpenter tests require --e2e.azure-karpenter-client-id")
	}
	t.Parallel()

	ctx, cancel := context.WithCancel(testContext)
	defer cancel()

	clusterOpts := globalOpts.DefaultClusterOptions(t)
	switch globalOpts.Platform {
	case hyperv1.AWSPlatform:
		clusterOpts.AWSPlatform.AutoNode = true
		clusterOpts.AWSPlatform.PublicOnly = false
		clusterOpts.AWSPlatform.EndpointAccess = string(hyperv1.PublicAndPrivate)
	case hyperv1.AzurePlatform:
		clusterOpts.AzurePlatform.AutoNode = true
	}
	clusterOpts.ControlPlaneAvailabilityPolicy = string(hyperv1.HighlyAvailable)
	clusterOpts.ReleaseImage = globalOpts.PreviousReleaseImage

	e2eutil.NewHypershiftTest(t, ctx, func(t *testing.T, g Gomega, mgtClient crclient.Client, hostedCluster *hyperv1.HostedCluster) {
		guestClient := e2eutil.WaitForGuestClient(t, ctx, mgtClient, hostedCluster)

		replicas := 1
		newNodePoolAndWorkload := func(nodePoolName, nodeClassName, workloadName string) (*karpenterv1.NodePool, *appsv1.Deployment) {
			nodePool := baseNodePool(nodePoolName, nodeClassName, hostedCluster.Spec.Platform.Type)
			// The taint keeps pods without a matching toleration off the test workers.
			// The workload tolerates it and selects this pool so the test can track
			// whether its worker is replaced after the control plane upgrade.
			testTaint := corev1.Taint{Key: "hypershift.io/test", Value: "karpenter-test", Effect: corev1.TaintEffectNoSchedule}
			nodePool.Spec.Template.Spec.Taints = []corev1.Taint{testTaint}
			nodePool.Spec.Disruption.ConsolidateAfter = karpenterv1.MustParseNillableDuration("Never")
			nodeLabels := map[string]string{karpenterv1.NodePoolLabelKey: nodePool.Name}
			workload := testWorkload(workloadName, int32(replicas), nodeLabels)
			workload.Spec.Template.Spec.Tolerations = []corev1.Toleration{{
				Key:      testTaint.Key,
				Operator: corev1.TolerationOpEqual,
				Value:    testTaint.Value,
				Effect:   testTaint.Effect,
			}}
			return nodePool, workload
		}

		// Control plane upgrades should replace unpinned workers, but must not drift
		// or replace workers pinned to an explicit version. Use a separate
		// NodeClass to check both behaviors in the same upgrade.
		g.Expect(mgtClient.Get(ctx, crclient.ObjectKeyFromObject(hostedCluster), hostedCluster)).To(Succeed(), "refresh HostedCluster %s before choosing a pinned version", hostedCluster.Name)
		cpVersion, err := semver.Parse(hostedCluster.Status.ControlPlaneVersion.Desired.Version)
		g.Expect(err).NotTo(HaveOccurred(), "failed to parse control plane version")

		// Use n-2 because n-1 may not be published in Cincinnati during branching.
		prevMajor, prevMinor, err := supportedversion.PreviousMinorVersion(cpVersion, 2)
		g.Expect(err).NotTo(HaveOccurred(), "failed to select a released NodeClass version")
		pinnedVersion := fmt.Sprintf("%d.%d.0", prevMajor, prevMinor)

		t.Logf("Creating a separate NodeClass pinned to released version %s", pinnedVersion)
		pinnedNodeClass, err := v2util.CreateKarpenterNodeClass(ctx, guestClient, hostedCluster.Spec.Platform.Type, "pinned-upgrade", pinnedVersion)
		g.Expect(err).NotTo(HaveOccurred(), "create NodeClass pinned to %s", pinnedVersion)
		t.Cleanup(func() {
			g.Expect(crclient.IgnoreNotFound(guestClient.Delete(ctx, pinnedNodeClass))).To(Succeed(), "delete pinned NodeClass %s", pinnedNodeClass.GetName())
		})

		karpenterNodePool, workload := newNodePoolAndWorkload("on-demand", "default", "web-app")
		nodeLabels := workload.Spec.Template.Spec.NodeSelector
		podLabels := workload.Spec.Selector.MatchLabels

		pinnedNodePool, pinnedWorkload := newNodePoolAndWorkload("pinned-upgrade", pinnedNodeClass.GetName(), "pinned-web-app")
		pinnedNodeLabels := pinnedWorkload.Spec.Template.Spec.NodeSelector
		pinnedPodLabels := pinnedWorkload.Spec.Selector.MatchLabels

		// Cleanup runs in reverse order: workloads, pools, worker removal, then the custom NodeClass.
		t.Cleanup(func() {
			t.Log("Waiting for Karpenter workers from both pools to disappear")
			e2eutil.WaitForReadyNodesByLabels(t, ctx, guestClient, hostedCluster.Spec.Platform.Type, 0, nodeLabels)
			e2eutil.WaitForReadyNodesByLabels(t, ctx, guestClient, hostedCluster.Spec.Platform.Type, 0, pinnedNodeLabels)
		})

		for _, nodePool := range []*karpenterv1.NodePool{karpenterNodePool, pinnedNodePool} {
			g.Expect(guestClient.Create(ctx, nodePool)).To(Succeed(), "create Karpenter NodePool %s", nodePool.Name)
			t.Cleanup(func() {
				g.Expect(crclient.IgnoreNotFound(guestClient.Delete(ctx, nodePool))).To(Succeed(), "delete Karpenter NodePool %s", nodePool.Name)
			})
		}

		for _, deployment := range []*appsv1.Deployment{workload, pinnedWorkload} {
			g.Expect(guestClient.Create(ctx, deployment)).To(Succeed(), "create workload %s", deployment.Name)
			t.Cleanup(func() {
				g.Expect(crclient.IgnoreNotFound(guestClient.Delete(ctx, deployment))).To(Succeed(), "delete workload %s", deployment.Name)
			})
		}

		nodes := e2eutil.WaitForReadyNodesByLabels(t, ctx, guestClient, hostedCluster.Spec.Platform.Type, int32(replicas), nodeLabels)
		nodeClaims := waitForReadyNodeClaims(t, ctx, guestClient, len(nodes), crclient.MatchingLabels(nodeLabels))
		waitForReadyKarpenterPods(t, ctx, guestClient, nodes, replicas, podLabels, "")

		preUpgradeNodeName := nodes[0].Name
		t.Logf("Pre-upgrade node: %s", preUpgradeNodeName)

		pinnedNodes := e2eutil.WaitForReadyNodesByLabels(t, ctx, guestClient, hostedCluster.Spec.Platform.Type, int32(replicas), pinnedNodeLabels)
		pinnedNodeClaims := waitForReadyNodeClaims(t, ctx, guestClient, len(pinnedNodes), crclient.MatchingLabels(pinnedNodeLabels))
		waitForReadyKarpenterPods(t, ctx, guestClient, pinnedNodes, replicas, pinnedPodLabels, "")
		g.Expect(pinnedNodeClaims.Items[0].Status.NodeName).To(Equal(pinnedNodes[0].Name), "pinned NodeClaim %s must refer to the pinned workload node", pinnedNodeClaims.Items[0].Name)

		t.Logf("Starting Karpenter control plane upgrade. FromImage: %s, toImage: %s", globalOpts.PreviousReleaseImage, globalOpts.LatestReleaseImage)
		err = e2eutil.UpdateObject(t, ctx, mgtClient, hostedCluster, func(obj *hyperv1.HostedCluster) {
			obj.Spec.Release.Image = globalOpts.LatestReleaseImage
			if obj.Annotations == nil {
				obj.Annotations = make(map[string]string)
			}
			obj.Annotations[hyperv1.ForceUpgradeToAnnotation] = globalOpts.LatestReleaseImage
			if globalOpts.DisablePKIReconciliation {
				obj.Annotations[hyperv1.DisablePKIReconciliationAnnotation] = "true"
			}
		})
		g.Expect(err).NotTo(HaveOccurred(), "failed update hostedcluster image")

		// Assert NO drift during CP upgrade. Unpinned NodeClaims should not detect
		// drift until the control plane upgrade completes, because the ignition config
		// hash is derived from the completed release image, not the desired one.
		allNodeClaims := nodeClaims.DeepCopy()
		allNodeClaims.Items = append(allNodeClaims.Items, pinnedNodeClaims.Items...)
		expectControlPlaneRolloutWithoutDrift(t, ctx, mgtClient, guestClient, hostedCluster, globalOpts.LatestReleaseImage, allNodeClaims)
		finishPinnedCheck, stopPinnedCheck := v2util.MonitorPinnedKarpenterNode(ctx, guestClient, &pinnedNodes[0], &pinnedNodeClaims.Items[0], 3*time.Second, 5*time.Minute)
		defer stopPinnedCheck()

		err = mgtClient.Get(ctx, crclient.ObjectKeyFromObject(hostedCluster), hostedCluster)
		g.Expect(err).NotTo(HaveOccurred(), "failed to get hostedcluster")

		// After CP upgrade completes, drift should now be detected.
		t.Logf("Control plane upgrade complete, waiting for NodeClaim drift detection")
		for i := range nodeClaims.Items {
			waitForNodeClaimDrifted(t, ctx, guestClient, &nodeClaims.Items[i])
		}
		t.Logf("Karpenter Nodes drifted")

		t.Logf("Waiting for workloads to reschedule off pre-upgrade node %s", preUpgradeNodeName)
		newReadyPods := waitForReadyKarpenterPods(t, ctx, guestClient, nil, replicas, podLabels, preUpgradeNodeName)

		g.Expect(len(newReadyPods)).To(Equal(replicas), "expected %d new ready pods, got %d", replicas, len(newReadyPods))
		postUpgradeNodeName := newReadyPods[0].Spec.NodeName
		t.Logf("Workload successfully rescheduled from node: %s to node: %s", preUpgradeNodeName, postUpgradeNodeName)

		t.Log("Waiting for the pinned worker to remain stable through replacement")
		g.Expect(finishPinnedCheck()).To(Succeed(), "verify pinned worker %s stayed unchanged", pinnedNodes[0].Name)

		waitForReadyKarpenterPods(t, ctx, guestClient, pinnedNodes, replicas, pinnedPodLabels, "")

		t.Log("Validating AutoNode status counts are populated after upgrade")
		e2eutil.EventuallyObject(t, ctx, fmt.Sprintf("HostedCluster %s/%s to have AutoNode status counts", hostedCluster.Namespace, hostedCluster.Name),
			func(ctx context.Context) (*hyperv1.HostedCluster, error) {
				hc := &hyperv1.HostedCluster{}
				err := mgtClient.Get(ctx, crclient.ObjectKeyFromObject(hostedCluster), hc)
				return hc, err
			},
			[]e2eutil.Predicate[*hyperv1.HostedCluster]{
				func(hc *hyperv1.HostedCluster) (done bool, reasons string, err error) {
					if hc.Status.AutoNode.NodeCount == nil {
						return false, "Status.AutoNode.NodeCount is nil", nil
					}
					if *hc.Status.AutoNode.NodeCount < int32(replicas) {
						return false, fmt.Sprintf("expected NodeCount >= %d, got %v", replicas, hc.Status.AutoNode.NodeCount), nil
					}
					if hc.Status.AutoNode.NodeClaimCount == nil || *hc.Status.AutoNode.NodeClaimCount < int32(replicas) {
						return false, fmt.Sprintf("expected NodeClaimCount >= %d, got %v", replicas, hc.Status.AutoNode.NodeClaimCount), nil
					}
					return true, fmt.Sprintf("AutoNode status: NodeCount=%d, NodeClaimCount=%d",
						*hc.Status.AutoNode.NodeCount, *hc.Status.AutoNode.NodeClaimCount), nil
				},
			},
			e2eutil.WithTimeout(5*time.Minute),
		)
	}).WithUpgradeTarget(globalOpts.LatestReleaseImage).Execute(&clusterOpts, globalOpts.Platform, globalOpts.ArtifactDir, "karpenter-cp-upgrade", globalOpts.ServiceAccountSigningKey)
}
