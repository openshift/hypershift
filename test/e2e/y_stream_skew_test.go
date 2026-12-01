//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	e2eutil "github.com/openshift/hypershift/test/e2e/util"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// TestYStreamSkew tests Y-stream version skew scenario where the hosted control
// plane is N-1 and some worker nodes remain at N-2 (1 minor version behind).
//
// Three-Version Architecture:
// - Management Cluster: release:latest (N, e.g., 5.2)
// - Hosted Control Plane: Starts at N-2, upgrades to N-1
// - Worker Nodes: Start at N-2, some upgrade to N-1
//
// Test flow:
// 1. Create a HostedCluster with N-2 release image (PreviousReleaseImage)
// 2. Create multiple NodePools with N-2 release image across different zones
// 3. Upgrade the hosted control plane (HostedCluster) to N-1 (N1MinorReleaseImage)
// 4. Upgrade one NodePool to N-1, leaving others at N-2
// 5. Verify Y-stream version skew is working correctly:
//   - Pod-to-pod HTTP traffic between a worker on the upgraded N-1 NodePool
//     and a worker on an untouched N-2 NodePool, in different availability zones
//   - OVN component health
//   - Node status and version verification
//
// Release images (CI configuration):
// - release:latest → OCP_IMAGE_LATEST → Management cluster (N, e.g., 5.2)
// - release:latest-51 → OCP_IMAGE_N1 → N1MinorReleaseImage (N-1, e.g., 5.1) - Control plane upgrade target
// - release:latest-50 → OCP_IMAGE_PREVIOUS → PreviousReleaseImage (N-2, e.g., 5.0) - Initial cluster version
func TestYStreamSkew(t *testing.T) {
	t.Parallel()

	// Ensure required release images are available
	if globalOpts.N1MinorReleaseImage == "" {
		t.Skip("N-1 minor release image not set, skipping Y-stream skew test")
	}
	if globalOpts.PreviousReleaseImage == "" {
		t.Skip("Previous release image not set, skipping Y-stream skew test")
	}

	t.Logf("N-1 release image (N1MinorReleaseImage): %s", globalOpts.N1MinorReleaseImage)
	t.Logf("N-2 release image (PreviousReleaseImage): %s", globalOpts.PreviousReleaseImage)

	ctx, cancel := context.WithCancel(testContext)
	defer cancel()

	// Create cluster at N-2 version
	clusterOpts := globalOpts.DefaultClusterOptions(t)
	clusterOpts.ReleaseImage = globalOpts.PreviousReleaseImage
	clusterOpts.ControlPlaneAvailabilityPolicy = string(hyperv1.SingleReplica)
	clusterOpts.NodePoolReplicas = 0 // We'll create NodePools manually

	// Y-stream skew must exercise traffic across availability zones, so the
	// guest infrastructure has to span all three. DefaultClusterOptions
	// collapses AWS to a single zone (test/e2e/util/options.go:355-368), which
	// would leave every NodePool sharing the control plane subnet. Widen it
	// here only, using the same multi-zone setup as TestCreateCluster
	// (create_cluster_test.go:45-52), and fail rather than quietly testing a
	// narrower topology than the job advertises.
	zones := distinctNonEmptyZones(globalOpts.ConfigurableClusterOptions.Zone.String())
	if len(zones) != requiredZoneCount {
		t.Fatalf("Y-stream skew requires exactly %d distinct non-empty availability zones, got %d from %q",
			requiredZoneCount, len(zones), globalOpts.ConfigurableClusterOptions.Zone.String())
	}
	clusterOpts.AWSPlatform.Zones = zones
	clusterOpts.InfrastructureAvailabilityPolicy = string(hyperv1.HighlyAvailable)
	t.Logf("Provisioning guest infrastructure across zones %v (InfrastructureAvailabilityPolicy=HighlyAvailable)", zones)

	t.Logf("Creating HostedCluster with release image: %s", globalOpts.PreviousReleaseImage)

	// Use the HyperShift test framework
	e2eutil.NewHypershiftTest(t, ctx, func(t *testing.T, g Gomega, mgtClient crclient.Client, hostedCluster *hyperv1.HostedCluster) {
		// Wait for the guest cluster client
		guestClient := e2eutil.WaitForGuestClient(t, ctx, mgtClient, hostedCluster)
		guestRestConfig := e2eutil.WaitForGuestRestConfig(t, ctx, mgtClient, hostedCluster)

		// Get the default NodePool created by the framework
		// This NodePool has all required AWS fields (IAM InstanceProfile, SecurityGroups, Subnet, AMI, Tags)
		var nodePoolList hyperv1.NodePoolList
		err := mgtClient.List(ctx, &nodePoolList, crclient.InNamespace(hostedCluster.Namespace))
		g.Expect(err).NotTo(HaveOccurred(), "failed to list existing NodePools")
		g.Expect(len(nodePoolList.Items)).To(BeNumerically(">", 0), "expected at least one NodePool to exist")

		// Infra creation builds one default NodePool per zone, each already
		// carrying that zone's subnet (cmd/cluster/aws/create.go:420-440).
		// Sort by name for a deterministic order, then verify there really is
		// one template per zone with a distinct subnet before cloning: cloning
		// a single template repeatedly would silently put every pool in one
		// zone, which is what this test must not do.
		sort.Slice(nodePoolList.Items, func(i, j int) bool {
			return nodePoolList.Items[i].Name < nodePoolList.Items[j].Name
		})
		templates := nodePoolList.Items
		g.Expect(templates).To(HaveLen(requiredZoneCount),
			"expected one default NodePool per configured zone (%d), found %d", requiredZoneCount, len(templates))

		seenSubnets := map[string]string{}
		for i := range templates {
			np := &templates[i]
			g.Expect(np.Spec.Platform.AWS).NotTo(BeNil(), "NodePool %s has no AWS platform spec", np.Name)
			g.Expect(np.Spec.Platform.AWS.Subnet.ID).NotTo(BeNil(), "NodePool %s has no subnet ID", np.Name)
			subnet := *np.Spec.Platform.AWS.Subnet.ID
			g.Expect(subnet).NotTo(BeEmpty(), "NodePool %s has an empty subnet ID", np.Name)
			g.Expect(seenSubnets).NotTo(HaveKey(subnet),
				"NodePool %s reuses subnet %s already used by %s; templates must span distinct zones", np.Name, subnet, seenSubnets[subnet])
			seenSubnets[subnet] = np.Name
			t.Logf("NodePool template %d: %s (subnet %s)", i, np.Name, subnet)
		}

		nodePools := createNodePoolsFromTemplates(t, ctx, g, mgtClient, hostedCluster, templates, globalOpts.PreviousReleaseImage)

		// Wait for all NodePools to be ready
		for i, np := range nodePools {
			t.Logf("Waiting for NodePool %s to be ready with N-2 release", np.Name)
			e2eutil.WaitForReadyNodesByNodePool(t, ctx, guestClient, &nodePools[i], hostedCluster.Spec.Platform.Type)
		}

		t.Log("=== Step 1: Initial cluster at N-2 ===")
		printClusterState(t, ctx, guestClient, globalOpts.PreviousReleaseImage, "N-2")
		verifyClusterState(t, ctx, guestClient)

		// Capture the N-2 kubelet minor while every worker is still on it, so
		// later phases match concrete expected versions rather than merely "two
		// different strings". N-1 is exactly one minor above, which is the
		// Y-stream premise this test exists to exercise.
		n2Minor := requireUniformWorkerMinor(t, ctx, guestClient)
		n1Minor := n2Minor.next()
		t.Logf("Baseline worker kubelet minor (N-2): %s; expected post-upgrade minor (N-1): %s", n2Minor, n1Minor)

		// Bind each expected minor to the pools that should carry it. nodePools[0]
		// is the pool upgraded in Step 2.2; the rest stay at N-2. Checking the
		// pool as well as the version is what makes a missed or misdirected
		// rollout fail instead of being satisfied by any two unequal versions.
		upgradedPool := poolNameSet(nodePools[:1])
		untouchedPools := poolNameSet(nodePools[1:])
		allPools := poolNameSet(nodePools)

		t.Log("=== Step 2.1: Upgrade Control Plane to N-1 ===")
		upgradeControlPlane(t, ctx, g, mgtClient, hostedCluster, globalOpts.N1MinorReleaseImage)

		// Wait for control plane upgrade
		t.Log("Waiting for control plane upgrade to complete...")
		e2eutil.WaitForImageRollout(t, ctx, mgtClient, hostedCluster)

		// WaitForImageRollout does not check ControlPlaneVersion, which can
		// still be Partial at that point: the post-failure summary in CI
		// reported "controlPlaneVersion state is Partial, expected
		// Completed". Gated and scoped in a subtest to match
		// control_plane_upgrade_test.go:71-74.
		t.Run("Wait for control plane version to complete rollout", func(t *testing.T) {
			e2eutil.AtLeast(t, e2eutil.Version422)
			e2eutil.WaitForControlPlaneRollout(t, ctx, mgtClient, hostedCluster)
		})

		t.Log("✅ Control plane upgraded successfully")

		printClusterState(t, ctx, guestClient, globalOpts.N1MinorReleaseImage, "N-1")
		t.Log("Version Skew:")
		t.Log("  - Control Plane ↔ Data Plane: N-1 ↔ N-2 ✅ Y-stream skew active")

		// Verify cluster health with Y-stream skew. Every worker is still on
		// N-2 here, so the probe requires only a cross-zone pair.
		t.Log("Verifying cluster health after control plane upgrade (Y-stream skew active: CP=N-1, Workers=N-2)")
		verifyYStreamSkew(t, ctx, guestClient, guestRestConfig,
			[]versionedPool{{minor: n2Minor, pools: allPools}})

		t.Log("=== Step 2.2: Upgrade first NodePool to N-1 ===")
		t.Logf("Upgrading NodePool %s to N-1 release: %s", nodePools[0].Name, globalOpts.N1MinorReleaseImage)
		upgradeNodePool(t, ctx, g, mgtClient, &nodePools[0], globalOpts.N1MinorReleaseImage)

		// Wait for the NodePool upgrade to actually converge before logging
		// success or letting Step 2.3 observe the cluster.
		// e2eutil.WaitForReadyNodesByNodePool asserts only "count == replicas
		// && Ready" (test/e2e/util/util.go:591-634) and never reads the kubelet
		// version, so the still-Ready N-2 nodes satisfy it the instant the
		// upgrade is requested: in CI it returned in 25ms and Step 2.3 then saw
		// five v1.36.7 workers, before the surge node that later broke the
		// exact node count had appeared.
		t.Logf("Waiting for NodePool %s to complete upgrade...", nodePools[0].Name)
		waitForNodePoolMinorConvergence(t, ctx, g, guestClient, &nodePools[0], n1Minor)
		t.Logf("✅ NodePool %s upgraded successfully", nodePools[0].Name)

		// The mixed-version probe needs only one Ready N-2 worker across the
		// untouched pools. Check each pool's expected replica count, readiness,
		// and kubelet minor before starting the mixed-version checks.
		for i := 1; i < len(nodePools); i++ {
			t.Logf("Waiting for untouched NodePool %s to be steady at N-2...", nodePools[i].Name)
			waitForNodePoolMinorConvergence(t, ctx, g, guestClient, &nodePools[i], n2Minor)
		}

		printClusterState(t, ctx, guestClient, globalOpts.N1MinorReleaseImage, "N-1")

		// Log version skew status
		t.Log("Version Skew:")
		t.Log("  - Control Plane ↔ Data Plane: N-1 ↔ N-2 ✅ Y-stream skew active")
		t.Logf("  - %s upgraded: N-1 - Same as control plane", nodePools[0].Name)
		otherPools := make([]string, 0, len(nodePools)-1)
		for i := 1; i < len(nodePools); i++ {
			otherPools = append(otherPools, nodePools[i].Name)
		}
		t.Logf("  - %s: N-2 - 1 minor version behind", strings.Join(otherPools, " & "))

		// Log the observed node versions.
		t.Log("=== Step 2.3: Comprehensive Y-Stream Skew Validation ===")
		logNodeVersions(t, ctx, guestClient)
		// Mixed phase: require a Ready N-1 worker from the pool just upgraded
		// and a Ready N-2 worker from an untouched pool, in distinct zones.
		runYStreamSkewTests(t, ctx, guestClient, guestRestConfig, nodePools,
			[]versionedPool{
				{minor: n1Minor, pools: upgradedPool},
				{minor: n2Minor, pools: untouchedPools},
			})

		t.Log("✅ Y-stream version skew test completed successfully")

		// Step 3: Cleanup - Upgrade remaining NodePools to N-1 for framework validation
		// The framework's EnsureHostedCluster expects a fully reconciled cluster with all
		// operators in a steady state. Upgrade the remaining NodePools to N-1 so the
		// network operator can finish reconciling and the cluster reaches Completed state.
		t.Log("=== Step 3: Cleanup - Upgrade Remaining NodePools to N-1 ===")
		t.Log("Upgrading remaining NodePools to N-1 to satisfy framework validation expectations")

		for i := 1; i < len(nodePools); i++ {
			t.Logf("Upgrading NodePool %s to N-1 release: %s", nodePools[i].Name, globalOpts.N1MinorReleaseImage)
			upgradeNodePool(t, ctx, g, mgtClient, &nodePools[i], globalOpts.N1MinorReleaseImage)
		}

		// Phase 1: Wait for all nodes in each NodePool to roll over to N-1 kubelet
		for i := 1; i < len(nodePools); i++ {
			np := &nodePools[i]
			t.Logf("Waiting for NodePool %s nodes to roll out to N-1...", np.Name)

			// Poll until all replicas have updated to N-1 and are Ready
			err := wait.PollUntilContextTimeout(ctx, 10*time.Second, 15*time.Minute, true, func(ctx context.Context) (bool, error) {
				nodeList := &corev1.NodeList{}
				listOpts := &crclient.ListOptions{
					LabelSelector: labels.SelectorFromSet(labels.Set{
						hyperv1.NodePoolLabel: np.Name,
					}),
				}
				if err := guestClient.List(ctx, nodeList, listOpts); err != nil {
					t.Logf("Warning: failed to list nodes for NodePool %s: %v", np.Name, err)
					return false, nil
				}

				readyN1Nodes := 0
				for _, node := range nodeList.Items {
					// Check if node is Ready
					isReady := false
					for _, cond := range node.Status.Conditions {
						if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
							isReady = true
							break
						}
					}

					// Node must be Ready and on the expected N-1 kubelet minor,
					// derived from the N-2 baseline rather than pinned to a
					// release, so the check follows the release train.
					if !isReady {
						continue
					}
					m, parseErr := parseKubeletMinor(node.Status.NodeInfo.KubeletVersion)
					if parseErr != nil {
						t.Logf("Warning: node %s: %v", node.Name, parseErr)
						continue
					}
					if m == n1Minor {
						readyN1Nodes++
					}
				}

				// Wait until all desired replicas are on N-1
				expectedReplicas := int(*np.Spec.Replicas)
				if readyN1Nodes < expectedReplicas {
					t.Logf("NodePool %s: %d/%d nodes on N-1 and Ready", np.Name, readyN1Nodes, expectedReplicas)
					return false, nil
				}

				return true, nil
			})
			g.Expect(err).NotTo(HaveOccurred(), "timed out waiting for NodePool %s to roll out N-1 nodes", np.Name)
			t.Logf("✅ NodePool %s upgraded and all %d nodes on N-1", np.Name, *np.Spec.Replicas)
		}

		// Phase 2: Wait for HostedCluster conditions to stabilize
		// Wait for cluster upgrade to complete (Available=True, Progressing=False, version history updated)
		// This ensures network operator and all other cluster operators have finished reconciling
		t.Log("Waiting for cluster operators to complete updating...")
		e2eutil.WaitForImageRollout(t, ctx, mgtClient, hostedCluster)
		t.Log("✅ All cluster operators stable and ready for framework validation")
	}).Execute(&clusterOpts, globalOpts.Platform, globalOpts.ArtifactDir, "y-stream-skew", globalOpts.ServiceAccountSigningKey)
}

// createNodePoolsFromTemplates creates one NodePool per default NodePool
// template. Cloning template i (rather than template 0 repeatedly) is what
// places the pools in distinct availability zones: each template already
// carries its own zone's subnet, along with every other required AWS field
// (IAM InstanceProfile, SecurityGroups, AMI, Tags, etc.).
func createNodePoolsFromTemplates(t *testing.T, ctx context.Context, g Gomega, client crclient.Client, hc *hyperv1.HostedCluster, templates []hyperv1.NodePool, releaseImage string) []hyperv1.NodePool {
	t.Helper()

	var nodePools []hyperv1.NodePool
	replicasPerZone := []int32{2, 2, 1} // Distribution: 2+2+1

	// Refuse to shrink the topology: one pool per template, no truncation.
	g.Expect(templates).To(HaveLen(len(replicasPerZone)),
		"expected %d NodePool templates for the %v replica layout, got %d", len(replicasPerZone), replicasPerZone, len(templates))

	for i := range templates {
		replicas := replicasPerZone[i]
		np := &hyperv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("%s-np-%d", hc.Name, i),
				Namespace: hc.Namespace,
			},
		}

		// Clone ALL fields from this zone's template (SecurityGroups, IAM
		// InstanceProfile, Subnet, AMI, Tags, etc.) so the NodePool has the
		// correct AWS configuration for the CI environment and lands in the
		// template's availability zone.
		templates[i].Spec.DeepCopyInto(&np.Spec)

		// Customize for this specific NodePool
		np.Spec.ClusterName = hc.Name
		np.Spec.Replicas = &replicas
		np.Spec.Release.Image = releaseImage
		np.Spec.Management.UpgradeType = hyperv1.UpgradeTypeReplace

		// Log the inherited AWS configuration
		if hc.Spec.Platform.Type == hyperv1.AWSPlatform && np.Spec.Platform.AWS != nil {
			t.Logf("NodePool %s inherited AWS config from default NodePool:", np.Name)
			if np.Spec.Platform.AWS.InstanceProfile != "" {
				t.Logf("  InstanceProfile: %s", np.Spec.Platform.AWS.InstanceProfile)
			}
			if np.Spec.Platform.AWS.Subnet.ID != nil {
				t.Logf("  Subnet ID: %s", *np.Spec.Platform.AWS.Subnet.ID)
			}
			if len(np.Spec.Platform.AWS.SecurityGroups) > 0 {
				t.Logf("  SecurityGroups: %d groups inherited", len(np.Spec.Platform.AWS.SecurityGroups))
			}
			t.Logf("  InstanceType: %s", np.Spec.Platform.AWS.InstanceType)
		}

		g.Expect(client.Create(ctx, np)).To(Succeed())
		t.Logf("Created NodePool %s with %d replicas from template %s", np.Name, replicas, templates[i].Name)

		// Wait briefly for controller to reconcile and inspect status
		time.Sleep(10 * time.Second)
		created := &hyperv1.NodePool{}
		if err := client.Get(ctx, crclient.ObjectKeyFromObject(np), created); err == nil {
			t.Logf("NodePool %s status after creation:", np.Name)
			if len(created.Status.Conditions) > 0 {
				for _, cond := range created.Status.Conditions {
					t.Logf("  Condition %s: %s (reason: %s, message: %s)",
						cond.Type, cond.Status, cond.Reason, cond.Message)
				}
			} else {
				t.Log("  No status conditions yet")
			}
			if created.Status.Replicas > 0 {
				t.Logf("  Replicas: %d", created.Status.Replicas)
			}
		} else {
			t.Logf("Failed to get NodePool status: %v", err)
		}

		nodePools = append(nodePools, *np)
	}

	return nodePools
}

// upgradeControlPlane upgrades the hosted cluster control plane
func upgradeControlPlane(t *testing.T, ctx context.Context, g Gomega, client crclient.Client, hc *hyperv1.HostedCluster, releaseImage string) {
	t.Helper()

	err := wait.PollUntilContextTimeout(ctx, 5*time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		latest := &hyperv1.HostedCluster{}
		if err := client.Get(ctx, crclient.ObjectKeyFromObject(hc), latest); err != nil {
			t.Logf("Failed to get hosted cluster: %v", err)
			return false, nil
		}

		latest.Spec.Release.Image = releaseImage
		if latest.Annotations == nil {
			latest.Annotations = make(map[string]string)
		}
		latest.Annotations[hyperv1.ForceUpgradeToAnnotation] = releaseImage

		if err := client.Update(ctx, latest); err != nil {
			t.Logf("Failed to update hosted cluster, retrying: %v", err)
			return false, nil
		}
		return true, nil
	})
	g.Expect(err).NotTo(HaveOccurred(), "failed to update hosted cluster release image")
	t.Logf("Successfully requested control plane upgrade to %s", releaseImage)
}

// upgradeNodePool upgrades a NodePool to the specified release image
func upgradeNodePool(t *testing.T, ctx context.Context, g Gomega, client crclient.Client, np *hyperv1.NodePool, releaseImage string) {
	t.Helper()

	err := wait.PollUntilContextTimeout(ctx, 5*time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		latest := &hyperv1.NodePool{}
		if err := client.Get(ctx, crclient.ObjectKeyFromObject(np), latest); err != nil {
			t.Logf("Failed to get NodePool: %v", err)
			return false, nil
		}

		latest.Spec.Release.Image = releaseImage

		if err := client.Update(ctx, latest); err != nil {
			t.Logf("Failed to update NodePool, retrying: %v", err)
			return false, nil
		}
		return true, nil
	})
	g.Expect(err).NotTo(HaveOccurred(), "failed to update NodePool release image")
	t.Logf("Successfully requested NodePool %s upgrade to %s", np.Name, releaseImage)
}

// verifyClusterState verifies basic cluster state
func verifyClusterState(t *testing.T, ctx context.Context, client crclient.Client) {
	t.Helper()
	g := NewWithT(t)

	// Verify nodes are ready
	nodeList := &corev1.NodeList{}
	g.Expect(client.List(ctx, nodeList)).To(Succeed())
	g.Expect(len(nodeList.Items)).To(BeNumerically(">", 0), "expected at least one node")

	for _, node := range nodeList.Items {
		ready := false
		for _, condition := range node.Status.Conditions {
			if condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue {
				ready = true
				break
			}
		}
		g.Expect(ready).To(BeTrue(), "node %s should be Ready", node.Name)
		t.Logf("Node %s is Ready, version: %s", node.Name, node.Status.NodeInfo.KubeletVersion)
	}
}

// verifyYStreamSkew verifies cluster health with Y-stream version skew
func verifyYStreamSkew(t *testing.T, ctx context.Context, client crclient.Client, restCfg *rest.Config, want []versionedPool) {
	t.Helper()

	// Verify OVN component health
	t.Log("Test: OVN Component Health")
	verifyOVNHealth(t, ctx, client)

	// Verify pod-to-pod connectivity
	t.Log("Test: Pod-to-Pod Networking")
	verifyPodToPodConnectivity(t, ctx, client, restCfg, want)
}

// logNodeVersions lists guest nodes and logs their kubelet versions. It
// asserts only that the List succeeds; the skew assertions live in the
// per-pool convergence waits before this call and the cross-zone probe
// after it.
func logNodeVersions(t *testing.T, ctx context.Context, client crclient.Client) {
	t.Helper()
	g := NewWithT(t)

	nodeList := &corev1.NodeList{}
	g.Expect(client.List(ctx, nodeList)).To(Succeed())

	t.Logf("Found %d nodes total", len(nodeList.Items))
	for _, node := range nodeList.Items {
		t.Logf("Node %s: version %s", node.Name, node.Status.NodeInfo.KubeletVersion)
	}
}

// runYStreamSkewTests runs comprehensive validation tests
func runYStreamSkewTests(t *testing.T, ctx context.Context, client crclient.Client, restCfg *rest.Config, nodePools []hyperv1.NodePool, want []versionedPool) {
	t.Helper()

	t.Run("Pod-to-Pod Networking", func(t *testing.T) {
		verifyPodToPodConnectivity(t, ctx, client, restCfg, want)
	})

	t.Run("OVN Component Health", func(t *testing.T) {
		verifyOVNHealth(t, ctx, client)
	})

	t.Run("Node Status & Versions", func(t *testing.T) {
		verifyNodeVersions(t, ctx, client, nodePools)
	})
}

// verifyOVNHealth waits for the OVN data plane to reach a steady state: every
// core pod in ovnNamespace Running and Ready, and every core DaemonSet fully
// rolled out. It is a health check, not evidence that OVN rolled to a new
// image: had CNO not yet updated the DaemonSet, the old pods would satisfy it.
//
// This has to be eventual rather than a snapshot. Both callers run straight
// after an upgrade step, which is exactly when CNO is replacing ovnkube-node
// pods. A one-shot read failed in CI against a pod that had existed for only
// a few seconds, observing a Pending phase in the window between the old pod
// being deleted and its replacement becoming Ready.
//
// Phase alone is not sufficient either: that same pod reported Running while
// its readiness probe was still failing, so Running can precede serving
// traffic. DaemonSet status is checked alongside the pods because a pod-only
// poll can pass between nodes of a rolling update, when every pod that
// currently exists is Ready but the next node's pod has not been replaced yet.
func verifyOVNHealth(t *testing.T, ctx context.Context, client crclient.Client) {
	t.Helper()
	g := NewWithT(t)

	type podState struct {
		name, node, phase string
		ready             bool
		waiting           []string
	}
	type dsState struct {
		name, reason string
	}

	var (
		observedPods []podState
		observedDS   []dsState
		coreSeen     int
	)
	// Progress is logged only when the summary changes, so a slow roll does
	// not emit an identical line every 5s.
	lastSummary := ""

	err := wait.PollUntilContextTimeout(ctx, 5*time.Second, ovnRolloutTimeout, true, func(ctx context.Context) (bool, error) {
		podList := &corev1.PodList{}
		if err := client.List(ctx, podList, crclient.InNamespace(ovnNamespace)); err != nil {
			t.Logf("Warning: failed to list pods in %s: %v", ovnNamespace, err)
			return false, nil
		}

		pods := make([]podState, 0, len(podList.Items))
		var badPods []string
		core := 0
		for i := range podList.Items {
			pod := &podList.Items[i]
			// Ephemeral upgrade prepuller pods pre-pull images and
			// legitimately sit in Pending; they are not part of the steady
			// state being waited for.
			if strings.HasPrefix(pod.Name, ovnPrepullerPrefix) {
				continue
			}
			// Completed one-shot pods are terminal, not unhealthy.
			if pod.Status.Phase == corev1.PodSucceeded {
				continue
			}
			core++

			state := podState{name: pod.Name, node: pod.Spec.NodeName, phase: string(pod.Status.Phase)}
			for _, cond := range pod.Status.Conditions {
				if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
					state.ready = true
					break
				}
			}
			for _, cs := range pod.Status.ContainerStatuses {
				if cs.State.Waiting != nil {
					state.waiting = append(state.waiting, fmt.Sprintf("%s=%s", cs.Name, cs.State.Waiting.Reason))
				}
			}
			pods = append(pods, state)

			// Every offending pod is collected rather than stopping at the
			// first, so one bad pod does not hide the state of the rest.
			switch {
			case pod.Status.Phase != corev1.PodRunning:
				badPods = append(badPods, fmt.Sprintf("%s(%s)", state.name, state.phase))
			case !state.ready:
				badPods = append(badPods, fmt.Sprintf("%s(NotReady)", state.name))
			}
		}
		observedPods, coreSeen = pods, core

		dsList := &appsv1.DaemonSetList{}
		if err := client.List(ctx, dsList, crclient.InNamespace(ovnNamespace)); err != nil {
			t.Logf("Warning: failed to list daemonsets in %s: %v", ovnNamespace, err)
			return false, nil
		}

		daemonSets := make([]dsState, 0, len(dsList.Items))
		var badDS []string
		for i := range dsList.Items {
			ds := &dsList.Items[i]
			if strings.HasPrefix(ds.Name, ovnPrepullerPrefix) {
				continue
			}
			var reason string
			switch {
			case ds.Status.ObservedGeneration != ds.Generation:
				reason = fmt.Sprintf("observedGeneration %d != generation %d", ds.Status.ObservedGeneration, ds.Generation)
			case ds.Status.UpdatedNumberScheduled != ds.Status.DesiredNumberScheduled:
				reason = fmt.Sprintf("updated %d/%d", ds.Status.UpdatedNumberScheduled, ds.Status.DesiredNumberScheduled)
			case ds.Status.NumberAvailable != ds.Status.DesiredNumberScheduled:
				reason = fmt.Sprintf("available %d/%d", ds.Status.NumberAvailable, ds.Status.DesiredNumberScheduled)
			case ds.Status.NumberUnavailable != 0:
				reason = fmt.Sprintf("unavailable %d", ds.Status.NumberUnavailable)
			}
			daemonSets = append(daemonSets, dsState{name: ds.Name, reason: reason})
			if reason != "" {
				badDS = append(badDS, fmt.Sprintf("%s(%s)", ds.Name, reason))
			}
		}
		observedDS = daemonSets

		// core == 0 keeps the wait open rather than passing vacuously: it
		// means the listing raced namespace population.
		if core == 0 || len(badPods) > 0 || len(badDS) > 0 {
			summary := fmt.Sprintf("%d/%d core OVN pods Running+Ready; pods pending [%s]; daemonsets rolling [%s]",
				core-len(badPods), core, strings.Join(badPods, ","), strings.Join(badDS, ","))
			if summary != lastSummary {
				t.Log(summary)
				lastSummary = summary
			}
			return false, nil
		}
		return true, nil
	})

	if err != nil {
		t.Logf("OVN data plane did not reach a steady state within %s; last observed state:", ovnRolloutTimeout)
		if len(observedPods) == 0 {
			t.Log("  (no core OVN pods observed)")
		}
		for _, p := range observedPods {
			t.Logf("  pod %s: node=%s phase=%s ready=%t waiting=[%s]",
				p.name, p.node, p.phase, p.ready, strings.Join(p.waiting, ","))
		}
		for _, d := range observedDS {
			status := "rolled out"
			if d.reason != "" {
				status = d.reason
			}
			t.Logf("  daemonset %s: %s", d.name, status)
		}
	}
	g.Expect(err).NotTo(HaveOccurred(), "timed out waiting for OVN data plane to reach a steady state")

	t.Logf("✅ Verified %d core OVN pods Running+Ready and %d daemonsets rolled out", coreSeen, len(observedDS))
}

// verifyPodToPodConnectivity sends one HTTP request between pods pinned to two
// workers chosen by want, and asserts the server's own identity in the
// response body. Both the pair selection and the request are real: nothing
// here passes on a node count alone.
func verifyPodToPodConnectivity(t *testing.T, ctx context.Context, c crclient.Client, restCfg *rest.Config, want []versionedPool) {
	t.Helper()
	g := NewWithT(t)

	srvNode, cliNode := waitForProbePair(t, ctx, c, want)
	t.Logf("Probe pair: client=%s (zone=%s, kubelet=%s, pool=%s) -> server=%s (zone=%s, kubelet=%s, pool=%s)",
		cliNode.name, cliNode.zone, cliNode.minor, cliNode.pool,
		srvNode.name, srvNode.zone, srvNode.minor, srvNode.pool)

	ns := createProbeNamespace(t, ctx, g, c)
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := c.Delete(cleanupCtx, ns); err != nil {
			t.Logf("failed to delete probe namespace %s: %v", ns.Name, err)
		}
	}()

	// POD_NAME and the readiness probe are set on the object before Create;
	// nothing is mutated after admission.
	srvPod := newProbePod("skew-server", ns.Name, srvNode.name, probeServerCommand())
	srvPod.Spec.Containers[0].Env = []corev1.EnvVar{{
		Name:      "POD_NAME",
		ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}},
	}}
	srvPod.Spec.Containers[0].Ports = []corev1.ContainerPort{{ContainerPort: probePort}}
	srvPod.Spec.Containers[0].ReadinessProbe = &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
			Path: "/hostname",
			Port: intstr.FromInt32(probePort),
		}},
		PeriodSeconds:    2,
		FailureThreshold: 60,
	}
	cliPod := newProbePod("skew-client", ns.Name, cliNode.name, []string{"/bin/sh", "-c", "sleep infinity"})

	// Report creation failures separately from readiness failures: a rejected
	// create never produces container status to poll, so conflating the two
	// would hide an admission or SCC problem behind a timeout.
	g.Expect(c.Create(ctx, srvPod)).To(Succeed(), "failed to create probe server pod on %s", srvNode.name)
	g.Expect(c.Create(ctx, cliPod)).To(Succeed(), "failed to create probe client pod on %s", cliNode.name)

	// Both pods must be Ready, not merely scheduled with an IP, so the
	// one-shot request cannot race either container's startup. For the server
	// this is the kubelet's node-local HTTP probe, which confirms the listener
	// is serving before any cross-zone traffic is attempted.
	srvIP := waitForProbePodReady(t, ctx, c, srvPod)
	waitForProbePodReady(t, ctx, c, cliPod)

	url := fmt.Sprintf("http://%s/hostname", net.JoinHostPort(srvIP, strconv.Itoa(probePort)))
	out, err := execInProbePod(ctx, restCfg, cliPod, []string{"curl", "-fsS", "--max-time", "10", url})
	// execInProbePod folds stderr into err, so an exec transport failure stays
	// distinguishable from a network failure in the message.
	g.Expect(err).NotTo(HaveOccurred(),
		"request %s(zone=%s, kubelet=%s) -> %s(zone=%s, kubelet=%s) at %s failed",
		cliNode.name, cliNode.zone, cliNode.minor, srvNode.name, srvNode.zone, srvNode.minor, url)
	g.Expect(strings.TrimSpace(out)).To(Equal(srvPod.Name), "unexpected response body from %s", url)

	t.Logf("✅ HTTP %s(%s/%s) -> %s(%s/%s) returned %s",
		cliNode.name, cliNode.zone, cliNode.minor, srvNode.name, srvNode.zone, srvNode.minor, srvPod.Name)
}

// probeServerCommand serves only the fixture file, from a dedicated directory,
// so the probe does not expose the whole of /tmp over HTTP.
func probeServerCommand() []string {
	return []string{"/bin/sh", "-c", fmt.Sprintf(
		`set -e; d=$(mktemp -d); printf '%%s' "$POD_NAME" > "$d/hostname"; `+
			`exec /usr/bin/python3 -m http.server %d --bind 0.0.0.0 --directory "$d"`, probePort)}
}

// verifyNodeVersions verifies node version distribution
func verifyNodeVersions(t *testing.T, ctx context.Context, client crclient.Client, nodePools []hyperv1.NodePool) {
	t.Helper()
	g := NewWithT(t)

	nodeList := &corev1.NodeList{}
	g.Expect(client.List(ctx, nodeList)).To(Succeed())

	expectedTotal := int32(0)
	for _, np := range nodePools {
		if np.Spec.Replicas != nil {
			expectedTotal += *np.Spec.Replicas
		}
	}

	g.Expect(int32(len(nodeList.Items))).To(Equal(expectedTotal), "expected %d nodes total", expectedTotal)

	t.Logf("✅ Verified %d nodes match expected count", len(nodeList.Items))
}

// waitForNodePoolMinorConvergence blocks until NodePool np has reached an
// exact steady state: precisely *np.Spec.Replicas nodes registered in the
// guest, every one of them Ready, not terminating, and reporting kubelet
// minor want.
//
// The exact total is the point. A floor ("at least replicas nodes on want",
// as Step 3 uses) is satisfiable while a superseded node is still registered,
// which is exactly the state that made the cluster-wide count assertion in
// verifyNodeVersions observe 6 nodes against an expected 5. Requiring the
// total to match keeps the wait open through both halves of a Replace
// rollout: the surge node joining and the old node leaving.
func waitForNodePoolMinorConvergence(t *testing.T, ctx context.Context, g Gomega, guestClient crclient.Client, np *hyperv1.NodePool, want minorVersion) {
	t.Helper()

	g.Expect(np.Spec.Replicas).NotTo(BeNil(), "NodePool %s has no replica count", np.Name)
	expected := int(*np.Spec.Replicas)

	// Retained across polls so a timeout can report the last state actually
	// seen, rather than only that the deadline passed.
	type nodeState struct {
		name, kubelet   string
		ready, deleting bool
	}
	var observed []nodeState

	// Progress is logged only when the (converged, registered) pair changes:
	// at a 10s interval an unchanged rollout would otherwise emit ~180
	// identical lines before the deadline.
	lastConverged, lastRegistered := -1, -1

	err := wait.PollUntilContextTimeout(ctx, 10*time.Second, nodePoolConvergenceTimeout, true, func(ctx context.Context) (bool, error) {
		nodeList := &corev1.NodeList{}
		listOpts := &crclient.ListOptions{
			LabelSelector: labels.SelectorFromSet(labels.Set{
				hyperv1.NodePoolLabel: np.Name,
			}),
		}
		if err := guestClient.List(ctx, nodeList, listOpts); err != nil {
			t.Logf("Warning: failed to list nodes for NodePool %s: %v", np.Name, err)
			return false, nil
		}

		states := make([]nodeState, 0, len(nodeList.Items))
		converged := 0
		for i := range nodeList.Items {
			node := &nodeList.Items[i]
			state := nodeState{
				name:     node.Name,
				kubelet:  node.Status.NodeInfo.KubeletVersion,
				deleting: node.DeletionTimestamp != nil,
			}
			for _, cond := range node.Status.Conditions {
				if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
					state.ready = true
					break
				}
			}
			states = append(states, state)

			// A node draining for replacement can still report Ready, so the
			// deletion timestamp has to be checked separately.
			if !state.ready || state.deleting {
				continue
			}
			minor, parseErr := parseKubeletMinor(state.kubelet)
			if parseErr != nil {
				t.Logf("Warning: node %s: %v", state.name, parseErr)
				continue
			}
			if minor == want {
				converged++
			}
		}
		observed = states

		if len(states) != expected || converged != expected {
			if converged != lastConverged || len(states) != lastRegistered {
				t.Logf("NodePool %s: %d/%d nodes Ready on kubelet minor %s (%d nodes registered)",
					np.Name, converged, expected, want, len(states))
				lastConverged, lastRegistered = converged, len(states)
			}
			return false, nil
		}
		return true, nil
	})

	if err != nil {
		t.Logf("NodePool %s did not converge on kubelet minor %s within %s; last observed nodes:",
			np.Name, want, nodePoolConvergenceTimeout)
		if len(observed) == 0 {
			t.Log("  (no nodes observed)")
		}
		for _, state := range observed {
			t.Logf("  %s: kubelet=%q ready=%t deleting=%t", state.name, state.kubelet, state.ready, state.deleting)
		}
	}
	g.Expect(err).NotTo(HaveOccurred(), "timed out waiting for NodePool %s to converge on kubelet minor %s", np.Name, want)

	t.Logf("✅ NodePool %s converged: %d/%d nodes Ready on kubelet minor %s", np.Name, expected, expected, want)
}

const (
	// requiredZoneCount is the number of distinct availability zones the skew
	// topology needs: one pool is upgraded to N-1 and the others stay at N-2,
	// and the probe must cross both a version and a zone boundary.
	requiredZoneCount = 3

	// probeImage follows the in-tree precedent at
	// test/e2e/v2/tests/hosted_cluster_node_communication_test.go:94, which
	// serves HTTP from this image inside a guest cluster. That is a precedent,
	// not proof it pulls and runs with an SCC-assigned UID in the AWS guest;
	// waitForProbePodReady surfaces container state when it does not.
	probeImage = "registry.access.redhat.com/ubi9/ubi:latest"
	probePort  = 8080

	// probePairTimeout bounds the wait for the expected worker pair.
	probePairTimeout = 15 * time.Minute
	// probePodTimeout bounds image pull plus container start.
	probePodTimeout = 5 * time.Minute

	// nodePoolConvergenceTimeout bounds a Replace rollout reaching an exact
	// steady state. It is longer than the 15 minutes Step 3 allows because
	// this wait is strictly harder to satisfy: Step 3 stops at a floor of
	// Ready N-1 nodes, while this one additionally requires every superseded
	// node to be gone from the API. With MaxSurge=1 the machines roll one at
	// a time, and in CI the first replacement alone took ~4m42s to become
	// Ready. The CI step allows 2h (hypershift-aws-run-e2e-nested-ref.yaml)
	// against an observed ~46m runtime, so this bound has headroom.
	nodePoolConvergenceTimeout = 30 * time.Minute

	// ovnNamespace holds the OVN-Kubernetes data plane components in the guest.
	ovnNamespace = "openshift-ovn-kubernetes"

	// ovnPrepullerPrefix marks the ephemeral DaemonSet and pods CNO creates to
	// pre-pull images during an upgrade. They legitimately sit in Pending and
	// are excluded from the steady state.
	ovnPrepullerPrefix = "ovnkube-upgrades-prepuller"

	// ovnRolloutTimeout bounds one ovnkube DaemonSet roll across the guest's
	// workers.
	ovnRolloutTimeout = 15 * time.Minute
)

// minorVersion is a parsed kubelet minor, e.g. 1.37.
type minorVersion struct {
	major, minor uint
}

func (m minorVersion) String() string     { return fmt.Sprintf("%d.%d", m.major, m.minor) }
func (m minorVersion) next() minorVersion { return minorVersion{major: m.major, minor: m.minor + 1} }

// versionedPool binds an expected kubelet minor to the NodePools that should
// be carrying it. Matching on the pool as well as the version is what makes a
// rollout that never produced the split fail, instead of being satisfied by
// any two unequal version strings.
type versionedPool struct {
	minor minorVersion
	pools map[string]struct{}
}

// workerNode is a Ready worker that passed selection.
type workerNode struct {
	name, zone, pool string
	minor            minorVersion
}

// parseKubeletMinor rejects empty or malformed versions outright: an
// unparsable version must never compare "different" from a real one and
// thereby satisfy a skew check. ParseSemantic rather than ParseGeneric,
// because ParseGeneric's regex (vendor/k8s.io/apimachinery/pkg/util/version/
// version.go:39) accepts a numeric prefix followed by arbitrary text, so
// "v1.37garbage" would parse as 1.37. Kubelet reports SemVer, for example
// "v1.31.7+3e8e6e9".
func parseKubeletMinor(v string) (minorVersion, error) {
	parsed, err := version.ParseSemantic(strings.TrimSpace(v))
	if err != nil {
		return minorVersion{}, fmt.Errorf("unparsable kubelet version %q: %w", v, err)
	}
	if parsed.Major() == 0 {
		return minorVersion{}, fmt.Errorf("implausible kubelet version %q", v)
	}
	return minorVersion{major: parsed.Major(), minor: parsed.Minor()}, nil
}

// distinctNonEmptyZones splits a comma-separated zone list, dropping empty
// entries and duplicates while preserving order.
func distinctNonEmptyZones(raw string) []string {
	var out []string
	seen := map[string]struct{}{}
	for _, z := range strings.Split(raw, ",") {
		z = strings.TrimSpace(z)
		if z == "" {
			continue
		}
		if _, dup := seen[z]; dup {
			continue
		}
		seen[z] = struct{}{}
		out = append(out, z)
	}
	return out
}

// poolNameSet collects NodePool names for membership checks.
func poolNameSet(nodePools []hyperv1.NodePool) map[string]struct{} {
	out := map[string]struct{}{}
	for i := range nodePools {
		out[nodePools[i].Name] = struct{}{}
	}
	return out
}

func poolNames(pools map[string]struct{}) string {
	out := make([]string, 0, len(pools))
	for name := range pools {
		out = append(out, name)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

func describeWant(want []versionedPool) string {
	parts := make([]string, 0, len(want))
	for _, w := range want {
		parts = append(parts, fmt.Sprintf("kubelet %s on pool(s) %s", w.minor, poolNames(w.pools)))
	}
	return strings.Join(parts, " and ")
}

func isNodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// matches reports whether a worker belongs to the expected pool and runs the
// expected kubelet minor.
func (w workerNode) matches(v versionedPool) bool {
	if w.minor != v.minor {
		return false
	}
	_, ok := v.pools[w.pool]
	return ok
}

// requireUniformWorkerMinor asserts every Ready worker reports one parseable
// kubelet minor and returns it. Called while the cluster is still entirely at
// N-2, so later phases can match concrete expected versions.
func requireUniformWorkerMinor(t *testing.T, ctx context.Context, c crclient.Client) minorVersion {
	t.Helper()
	g := NewWithT(t)

	nodeList := &corev1.NodeList{}
	g.Expect(c.List(ctx, nodeList)).To(Succeed())
	g.Expect(nodeList.Items).NotTo(BeEmpty(), "no nodes found to establish a baseline kubelet minor")

	var baseline *minorVersion
	for i := range nodeList.Items {
		n := &nodeList.Items[i]
		g.Expect(isNodeReady(n)).To(BeTrue(), "node %s is not Ready at baseline", n.Name)
		m, err := parseKubeletMinor(n.Status.NodeInfo.KubeletVersion)
		g.Expect(err).NotTo(HaveOccurred(), "node %s", n.Name)
		if baseline == nil {
			baseline = &m
			continue
		}
		g.Expect(m).To(Equal(*baseline), "node %s is on kubelet %s, expected uniform baseline %s", n.Name, m, *baseline)
	}
	return *baseline
}

// findProbePair returns two Ready workers in distinct availability zones that
// satisfy want: with one entry both workers must match it, with two entries
// the first match becomes the server and the second the client. Nodes that are
// NotReady, unparsable, unlabelled, or outside the expected pools are skipped
// and reported in diag. There is no fallback to a weaker pairing.
func findProbePair(nodes []*corev1.Node, want []versionedPool) (server, client workerNode, diag string, ok bool) {
	var ready []workerNode
	var observed []string

	for _, n := range nodes {
		if !isNodeReady(n) {
			observed = append(observed, fmt.Sprintf("%s(NotReady)", n.Name))
			continue
		}
		m, err := parseKubeletMinor(n.Status.NodeInfo.KubeletVersion)
		if err != nil {
			observed = append(observed, fmt.Sprintf("%s(badVersion=%q)", n.Name, n.Status.NodeInfo.KubeletVersion))
			continue
		}
		zone := n.Labels[corev1.LabelTopologyZone]
		if zone == "" {
			observed = append(observed, fmt.Sprintf("%s(noZoneLabel,kubelet=%s)", n.Name, m))
			continue
		}
		w := workerNode{name: n.Name, zone: zone, pool: n.Labels[hyperv1.NodePoolLabel], minor: m}
		ready = append(ready, w)
		observed = append(observed, fmt.Sprintf("%s(zone=%s,kubelet=%s,pool=%s)", w.name, w.zone, w.minor, w.pool))
	}

	for i := range ready {
		for j := range ready {
			if i == j || ready[i].zone == ready[j].zone {
				continue
			}
			switch len(want) {
			case 1:
				if !ready[i].matches(want[0]) || !ready[j].matches(want[0]) {
					continue
				}
			case 2:
				if !ready[i].matches(want[0]) || !ready[j].matches(want[1]) {
					continue
				}
			default:
				continue
			}
			return ready[i], ready[j], "", true
		}
	}
	return workerNode{}, workerNode{}, strings.Join(observed, " "), false
}

// waitForProbePair polls for the expected worker pair. The wait is required
// because WaitForReadyNodesByNodePool (test/e2e/util/util.go:505-507) counts
// Ready nodes by NodePool label and is version-blind, so under
// UpgradeTypeReplace it can return while the outgoing N-2 nodes still satisfy
// the count. EventuallyObjects calls t.FailNow() on timeout
// (test/e2e/util/eventually.go:336), so a missing split fails the test rather
// than degrading to a weaker check.
func waitForProbePair(t *testing.T, ctx context.Context, c crclient.Client, want []versionedPool) (workerNode, workerNode) {
	t.Helper()

	var server, client workerNode
	e2eutil.EventuallyObjects(t, ctx,
		fmt.Sprintf("Ready workers in distinct zones with %s", describeWant(want)),
		func(ctx context.Context) ([]*corev1.Node, error) {
			nodeList := &corev1.NodeList{}
			if err := c.List(ctx, nodeList); err != nil {
				return nil, err
			}
			out := make([]*corev1.Node, 0, len(nodeList.Items))
			for i := range nodeList.Items {
				out = append(out, &nodeList.Items[i])
			}
			return out, nil
		},
		[]e2eutil.Predicate[[]*corev1.Node]{
			func(nodes []*corev1.Node) (bool, string, error) {
				s, cl, diag, ok := findProbePair(nodes, want)
				if !ok {
					return false, fmt.Sprintf("no qualifying pair; observed: %s", diag), nil
				}
				server, client = s, cl
				return true, fmt.Sprintf("server=%s(zone=%s,kubelet=%s,pool=%s) client=%s(zone=%s,kubelet=%s,pool=%s)",
					s.name, s.zone, s.minor, s.pool, cl.name, cl.zone, cl.minor, cl.pool), nil
			},
		},
		nil,
		e2eutil.WithTimeout(probePairTimeout),
	)
	return server, client
}

// createProbeNamespace creates a namespace that explicitly enforces restricted
// pod security, so the probe is held to the same policy the platform applies.
func createProbeNamespace(t *testing.T, ctx context.Context, g Gomega, c crclient.Client) *corev1.Namespace {
	t.Helper()

	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("y-stream-skew-probe-%d", time.Now().UnixNano()),
			Labels: map[string]string{
				"pod-security.kubernetes.io/enforce":         "restricted",
				"pod-security.kubernetes.io/enforce-version": "latest",
			},
		},
	}
	g.Expect(c.Create(ctx, ns)).To(Succeed(), "failed to create probe namespace")
	t.Logf("Created probe namespace %s (pod-security enforce=restricted)", ns.Name)
	return ns
}

// newProbePod pins a pod to an exact node. Placement is explicit rather than
// hostname anti-affinity because the skew test needs one specific N-1 worker
// and one specific N-2 worker in different zones, not merely two hosts.
//
// The security context follows test/e2e/util/gcp.go:53-70: no RunAsUser, so
// the OpenShift SCC assigns a UID from the namespace range while RunAsNonRoot
// still satisfies PSA restricted. Pinning a UID would be rejected before the
// pod started.
func newProbePod(name, namespace, nodeName string, command []string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: corev1.PodSpec{
			NodeName:      nodeName,
			RestartPolicy: corev1.RestartPolicyNever,
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: ptr.To(true),
				SeccompProfile: &corev1.SeccompProfile{
					Type: corev1.SeccompProfileTypeRuntimeDefault,
				},
			},
			Containers: []corev1.Container{{
				Name:    "probe",
				Image:   probeImage,
				Command: command,
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("50m"),
						corev1.ResourceMemory: resource.MustParse("64Mi"),
					},
				},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: ptr.To(false),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
			}},
			TerminationGracePeriodSeconds: ptr.To[int64](5),
		},
	}
}

// waitForProbePodReady waits for PodReady=True and a non-empty pod IP, and
// returns the IP. Failure reasons carry container waiting reasons so an
// ImagePullBackOff or an SCC/PSA rejection reads as such rather than as an
// unexplained timeout.
func waitForProbePodReady(t *testing.T, ctx context.Context, c crclient.Client, pod *corev1.Pod) string {
	t.Helper()

	var podIP string
	e2eutil.EventuallyObject(t, ctx,
		fmt.Sprintf("probe pod %s/%s to be Ready with an IP", pod.Namespace, pod.Name),
		func(ctx context.Context) (*corev1.Pod, error) {
			got := &corev1.Pod{}
			err := c.Get(ctx, crclient.ObjectKeyFromObject(pod), got)
			return got, err
		},
		[]e2eutil.Predicate[*corev1.Pod]{
			func(got *corev1.Pod) (bool, string, error) {
				ready := false
				for _, cond := range got.Status.Conditions {
					if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
						ready = true
						break
					}
				}
				if !ready || got.Status.PodIP == "" {
					return false, fmt.Sprintf("phase=%s ready=%t podIP=%q%s",
						got.Status.Phase, ready, got.Status.PodIP, containerStateSummary(got)), nil
				}
				podIP = got.Status.PodIP
				return true, fmt.Sprintf("Ready with IP %s on node %s", podIP, got.Spec.NodeName), nil
			},
		},
		e2eutil.WithTimeout(probePodTimeout),
	)
	return podIP
}

// containerStateSummary renders waiting and terminated reasons so image pull
// and admission failures are visible in the polling output.
func containerStateSummary(pod *corev1.Pod) string {
	var parts []string
	for _, cs := range pod.Status.ContainerStatuses {
		switch {
		case cs.State.Waiting != nil:
			parts = append(parts, fmt.Sprintf("%s waiting: %s (%s)", cs.Name, cs.State.Waiting.Reason, cs.State.Waiting.Message))
		case cs.State.Terminated != nil:
			parts = append(parts, fmt.Sprintf("%s terminated: %s exit=%d", cs.Name, cs.State.Terminated.Reason, cs.State.Terminated.ExitCode))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return " [" + strings.Join(parts, "; ") + "]"
}

// execInProbePod runs a command in a guest-cluster pod and returns stdout,
// folding stderr into the error. This mirrors the unexported execInGuestPod in
// test/e2e/util/util_metrics_proxy.go:299; it is duplicated rather than
// exported to keep this change confined to the Y-stream skew test. The
// exported RunCommandInPod is not a substitute because it uses the management
// cluster REST config (test/e2e/util/util.go:1563).
func execInProbePod(ctx context.Context, restCfg *rest.Config, pod *corev1.Pod, command []string) (string, error) {
	stdOut := new(bytes.Buffer)
	stdErr := new(bytes.Buffer)
	execOpts := e2eutil.PodExecOptions{
		StreamOptions: e2eutil.StreamOptions{
			IOStreams: genericclioptions.IOStreams{
				Out:    stdOut,
				ErrOut: stdErr,
			},
		},
		Command:       command,
		Namespace:     pod.Namespace,
		PodName:       pod.Name,
		ContainerName: "probe",
		Config:        restCfg,
		Timeout:       30 * time.Second,
	}
	if err := execOpts.Run(ctx); err != nil {
		return "", fmt.Errorf("exec in %s/%s failed: %w (stderr: %s)", pod.Namespace, pod.Name, err, stdErr.String())
	}
	return stdOut.String(), nil
}

// printClusterState prints current cluster state
func printClusterState(t *testing.T, ctx context.Context, client crclient.Client, expectedImage, versionLabel string) {
	t.Helper()

	t.Log("Cluster State:")
	t.Logf("  Control Plane: %s (%s)", expectedImage, versionLabel)

	nodeList := &corev1.NodeList{}
	if err := client.List(ctx, nodeList); err == nil {
		t.Logf("  Worker Nodes: %d total", len(nodeList.Items))
		for _, node := range nodeList.Items {
			t.Logf("    - %s: %s", node.Name, node.Status.NodeInfo.KubeletVersion)
		}
	}
}
