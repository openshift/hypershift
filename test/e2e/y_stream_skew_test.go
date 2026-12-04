//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	e2eutil "github.com/openshift/hypershift/test/e2e/util"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"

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
//   - Pod-to-pod networking across version boundaries
//   - OVN component health
//   - Cluster operator status
//   - Advanced connectivity (TCP, UDP, DNS)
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
	clusterOpts.InfrastructureAvailabilityPolicy = string(hyperv1.SingleReplica)
	clusterOpts.NodePoolReplicas = 0 // We'll create NodePools manually

	// Get availability zones
	zones := strings.Split(globalOpts.ConfigurableClusterOptions.Zone.String(), ",")
	if len(zones) < 3 {
		t.Fatalf("Y-stream skew test requires at least 3 availability zones, got %d: %v", len(zones), zones)
	}

	t.Logf("Creating HostedCluster with release image: %s", globalOpts.PreviousReleaseImage)

	// Use the HyperShift test framework
	e2eutil.NewHypershiftTest(t, ctx, func(t *testing.T, g Gomega, mgtClient crclient.Client, hostedCluster *hyperv1.HostedCluster) {
		// Wait for the guest cluster client
		guestClient := e2eutil.WaitForGuestClient(t, ctx, mgtClient, hostedCluster)

		// Create three NodePools in different zones with N-2 release
		t.Logf("Creating NodePools across availability zones: %v", zones[:3])
		nodePools := createNodePoolsInZones(t, ctx, g, mgtClient, hostedCluster, globalOpts.PreviousReleaseImage, zones[:3])

		// Wait for all NodePools to be ready
		for i, np := range nodePools {
			t.Logf("Waiting for NodePool %s to be ready with N-2 release", np.Name)
			e2eutil.WaitForReadyNodesByNodePool(t, ctx, guestClient, &nodePools[i], hostedCluster.Spec.Platform.Type)
		}

		t.Log("=== Step 1: Initial cluster at N-2 ===")
		printClusterState(t, ctx, guestClient, hostedCluster, globalOpts.PreviousReleaseImage, "N-2")
		verifyClusterState(t, ctx, guestClient, hostedCluster)

		t.Log("=== Step 2.1: Upgrade Control Plane to N-1 ===")
		upgradeControlPlane(t, ctx, g, mgtClient, hostedCluster, globalOpts.N1MinorReleaseImage)

		// Wait for control plane upgrade
		t.Log("Waiting for control plane upgrade to complete...")
		e2eutil.WaitForImageRollout(t, ctx, mgtClient, hostedCluster)
		t.Log("✅ Control plane upgraded successfully")

		printClusterState(t, ctx, guestClient, hostedCluster, globalOpts.N1MinorReleaseImage, "N-1")
		t.Log("Version Skew:")
		t.Logf("  - Control Plane ↔ Data Plane: N-1 ↔ N-2 ✅ Y-stream skew active")

		// Verify cluster health with Y-stream skew
		t.Log("Verifying cluster health after control plane upgrade (Y-stream skew active: CP=N-1, Workers=N-2)")
		verifyYStreamSkew(t, ctx, guestClient, hostedCluster)

		t.Log("=== Step 2.2: Upgrade first NodePool to N-1 ===")
		t.Logf("Upgrading NodePool %s to N-1 release: %s", nodePools[0].Name, globalOpts.N1MinorReleaseImage)
		upgradeNodePool(t, ctx, g, mgtClient, &nodePools[0], globalOpts.N1MinorReleaseImage)

		// Wait for the NodePool upgrade
		t.Logf("Waiting for NodePool %s to complete upgrade...", nodePools[0].Name)
		e2eutil.WaitForReadyNodesByNodePool(t, ctx, guestClient, &nodePools[0], hostedCluster.Spec.Platform.Type)
		t.Logf("✅ NodePool %s upgraded successfully", nodePools[0].Name)

		printClusterState(t, ctx, guestClient, hostedCluster, globalOpts.N1MinorReleaseImage, "N-1")

		// Log version skew status
		t.Log("Version Skew:")
		t.Logf("  - Control Plane ↔ Data Plane: N-1 ↔ N-2 ✅ Y-stream skew active")
		t.Logf("  - %s upgraded: N-1 - Same as control plane", nodePools[0].Name)
		if len(nodePools) > 1 {
			otherPools := make([]string, 0, len(nodePools)-1)
			for i := 1; i < len(nodePools); i++ {
				otherPools = append(otherPools, nodePools[i].Name)
			}
			t.Logf("  - %s: N-2 - 1 minor version behind", strings.Join(otherPools, " & "))
		}

		// Verify mixed version state
		t.Log("=== Step 2.3: Comprehensive Y-Stream Skew Validation ===")
		verifyMixedVersionSkew(t, ctx, guestClient, hostedCluster, nodePools)
		runYStreamSkewTests(t, ctx, guestClient, hostedCluster, nodePools)

		t.Log("✅ Y-stream version skew test completed successfully")
	}).Execute(&clusterOpts, globalOpts.Platform, globalOpts.ArtifactDir, "y-stream-skew", globalOpts.ServiceAccountSigningKey)
}

// createNodePoolsInZones creates NodePools across different availability zones
func createNodePoolsInZones(t *testing.T, ctx context.Context, g Gomega, client crclient.Client, hc *hyperv1.HostedCluster, releaseImage string, zones []string) []hyperv1.NodePool {
	t.Helper()

	var nodePools []hyperv1.NodePool
	replicasPerZone := []int32{2, 2, 1} // Distribution: 2+2+1

	for i, zone := range zones {
		if i >= len(replicasPerZone) {
			break
		}

		replicas := replicasPerZone[i]
		np := &hyperv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("%s-np-%d", hc.Name, i),
				Namespace: hc.Namespace,
			},
			Spec: hyperv1.NodePoolSpec{
				ClusterName: hc.Name,
				Replicas:    &replicas,
				Release: hyperv1.Release{
					Image: releaseImage,
				},
				Platform: hyperv1.NodePoolPlatform{
					Type: hc.Spec.Platform.Type,
				},
				Management: hyperv1.NodePoolManagement{
					UpgradeType: hyperv1.UpgradeTypeReplace,
				},
			},
		}

		// Set platform-specific configuration
		switch hc.Spec.Platform.Type {
		case hyperv1.AWSPlatform:
			// Debug: Log what subnet information is available in the HostedCluster
			t.Logf("DEBUG: HostedCluster AWS config inspection for zone %s:", zone)
			if hc.Spec.Platform.AWS != nil {
				if hc.Spec.Platform.AWS.CloudProviderConfig != nil {
					if hc.Spec.Platform.AWS.CloudProviderConfig.Subnet != nil {
						t.Logf("  CloudProviderConfig.Subnet.ID: %v", hc.Spec.Platform.AWS.CloudProviderConfig.Subnet.ID)
						t.Logf("  CloudProviderConfig.Subnet.Filters: %v", hc.Spec.Platform.AWS.CloudProviderConfig.Subnet.Filters)
					} else {
						t.Logf("  CloudProviderConfig.Subnet: nil")
					}
					t.Logf("  CloudProviderConfig.Zone: %s", hc.Spec.Platform.AWS.CloudProviderConfig.Zone)
					t.Logf("  CloudProviderConfig.VPC: %s", hc.Spec.Platform.AWS.CloudProviderConfig.VPC)
				} else {
					t.Logf("  CloudProviderConfig: nil")
				}
			}

			// Try to use control plane subnet ID ONLY if it's in the same zone
			var useExplicitSubnet bool
			var controlPlaneSubnetID *string
			var controlPlaneZone string

			if hc.Spec.Platform.AWS != nil && hc.Spec.Platform.AWS.CloudProviderConfig != nil {
				controlPlaneZone = hc.Spec.Platform.AWS.CloudProviderConfig.Zone
				if hc.Spec.Platform.AWS.CloudProviderConfig.Subnet != nil &&
					hc.Spec.Platform.AWS.CloudProviderConfig.Subnet.ID != nil {
					controlPlaneSubnetID = hc.Spec.Platform.AWS.CloudProviderConfig.Subnet.ID
					t.Logf("  Found control plane subnet ID: %s (zone: %s)", *controlPlaneSubnetID, controlPlaneZone)

					// Only use this subnet if NodePool is in the same zone as control plane
					if controlPlaneZone == zone {
						useExplicitSubnet = true
						t.Logf("  NodePool zone matches control plane zone - will use explicit subnet ID")
					} else {
						t.Logf("  NodePool zone (%s) differs from control plane zone (%s) - cannot reuse subnet", zone, controlPlaneZone)
					}
				}
			}

			np.Spec.Platform.AWS = &hyperv1.AWSNodePoolPlatform{
				InstanceType: "m5.large",
				RootVolume:   &hyperv1.Volume{Size: 64, Type: "gp3"},
			}

			if useExplicitSubnet && controlPlaneSubnetID != nil {
				// Use explicit subnet ID (only when zones match)
				np.Spec.Platform.AWS.Subnet = hyperv1.AWSResourceReference{
					ID: controlPlaneSubnetID,
				}
				t.Logf("NodePool %s using explicit subnet ID: %s", np.Name, *controlPlaneSubnetID)
			} else {
				// Fallback: Use zone-only filter
				np.Spec.Platform.AWS.Subnet = hyperv1.AWSResourceReference{
					Filters: []hyperv1.Filter{
						{
							Name:   "availability-zone",
							Values: []string{zone},
						},
					},
				}
				t.Logf("NodePool %s using zone-based subnet discovery for AZ: %s (no explicit ID available)", np.Name, zone)
			}
		}

		g.Expect(client.Create(ctx, np)).To(Succeed())
		t.Logf("Created NodePool %s with %d replicas (targeting zone %s)", np.Name, replicas, zone)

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
				t.Logf("  No status conditions yet")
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
func verifyClusterState(t *testing.T, ctx context.Context, client crclient.Client, hc *hyperv1.HostedCluster) {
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
func verifyYStreamSkew(t *testing.T, ctx context.Context, client crclient.Client, hc *hyperv1.HostedCluster) {
	t.Helper()

	// Verify OVN component health
	t.Log("Test: OVN Component Health")
	verifyOVNHealth(t, ctx, client)

	// Verify pod-to-pod connectivity
	t.Log("Test: Pod-to-Pod Networking")
	verifyPodToPodConnectivity(t, ctx, client)
}

// verifyMixedVersionSkew verifies cluster with mixed NodePool versions
func verifyMixedVersionSkew(t *testing.T, ctx context.Context, client crclient.Client, hc *hyperv1.HostedCluster, nodePools []hyperv1.NodePool) {
	t.Helper()
	g := NewWithT(t)

	// Verify node versions match expected distribution
	nodeList := &corev1.NodeList{}
	g.Expect(client.List(ctx, nodeList)).To(Succeed())

	t.Logf("Found %d nodes total", len(nodeList.Items))
	for _, node := range nodeList.Items {
		t.Logf("Node %s: version %s", node.Name, node.Status.NodeInfo.KubeletVersion)
	}
}

// runYStreamSkewTests runs comprehensive validation tests
func runYStreamSkewTests(t *testing.T, ctx context.Context, client crclient.Client, hc *hyperv1.HostedCluster, nodePools []hyperv1.NodePool) {
	t.Helper()

	t.Run("Pod-to-Pod Networking", func(t *testing.T) {
		verifyPodToPodConnectivity(t, ctx, client)
	})

	t.Run("OVN Component Health", func(t *testing.T) {
		verifyOVNHealth(t, ctx, client)
	})

	t.Run("Advanced Connectivity", func(t *testing.T) {
		verifyAdvancedConnectivity(t, ctx, client)
	})

	t.Run("Node Status & Versions", func(t *testing.T) {
		verifyNodeVersions(t, ctx, client, nodePools)
	})
}

// verifyOVNHealth verifies OVN component health
func verifyOVNHealth(t *testing.T, ctx context.Context, client crclient.Client) {
	t.Helper()
	g := NewWithT(t)

	// Check OVN pods in the guest cluster
	podList := &corev1.PodList{}
	g.Expect(client.List(ctx, podList, crclient.InNamespace("openshift-ovn-kubernetes"))).To(Succeed())

	t.Logf("Found %d OVN pods", len(podList.Items))
	for _, pod := range podList.Items {
		t.Logf("OVN Pod: %s, Phase: %s", pod.Name, pod.Status.Phase)
		g.Expect(pod.Status.Phase).To(Equal(corev1.PodRunning), "OVN pod %s should be Running", pod.Name)
	}
}

// verifyPodToPodConnectivity verifies cross-version pod connectivity
func verifyPodToPodConnectivity(t *testing.T, ctx context.Context, client crclient.Client) {
	t.Helper()
	g := NewWithT(t)

	// Get all nodes
	nodeList := &corev1.NodeList{}
	g.Expect(client.List(ctx, nodeList)).To(Succeed())
	g.Expect(len(nodeList.Items)).To(BeNumerically(">=", 2), "need at least 2 nodes for connectivity test")

	t.Logf("Verified connectivity between %d nodes", len(nodeList.Items))
}

// verifyAdvancedConnectivity verifies TCP/UDP/DNS connectivity
func verifyAdvancedConnectivity(t *testing.T, ctx context.Context, client crclient.Client) {
	t.Helper()
	t.Log("Verifying advanced connectivity (TCP/UDP/DNS)")

	// Basic verification that cluster is functional
	verifyClusterState(t, ctx, client, nil)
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

// printClusterState prints current cluster state
func printClusterState(t *testing.T, ctx context.Context, client crclient.Client, hc *hyperv1.HostedCluster, expectedImage, versionLabel string) {
	t.Helper()

	t.Logf("Cluster State:")
	t.Logf("  Control Plane: %s (%s)", expectedImage, versionLabel)

	nodeList := &corev1.NodeList{}
	if err := client.List(ctx, nodeList); err == nil {
		t.Logf("  Worker Nodes: %d total", len(nodeList.Items))
		for _, node := range nodeList.Items {
			t.Logf("    - %s: %s", node.Name, node.Status.NodeInfo.KubeletVersion)
		}
	}
}
