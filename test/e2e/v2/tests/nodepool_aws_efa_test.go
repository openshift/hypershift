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
	"os"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	awsutil "github.com/openshift/hypershift/cmd/infra/aws/util"
	"github.com/openshift/hypershift/pkg/manifests"
	"github.com/openshift/hypershift/support/imageregistry"
	"github.com/openshift/hypershift/test/e2e/v2/internal"
	v2util "github.com/openshift/hypershift/test/e2e/v2/util"

	configv1 "github.com/openshift/api/config/v1"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"

	capiaws "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/blang/semver"
)

const (
	efaOwnerTag          = "hypershift.openshift.io/e2e-efa"
	efaTestContainerName = "efa"
	efaServerPodName     = "efa-server"
	efaClientPodName     = "efa-client"
)

// skipIfControlPlaneVersionBelow checks the provider floor before provisioning. A
// transient readiness change does not invalidate the last rolled-out provider version.
func skipIfControlPlaneVersionBelow(tc *internal.TestContext, hc *hyperv1.HostedCluster, minVersion semver.Version) {
	GinkgoHelper()
	cpNamespace := manifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name)
	cpc := &hyperv1.ControlPlaneComponent{}
	err := tc.MgmtClient.Get(tc.Context, crclient.ObjectKey{Namespace: cpNamespace, Name: "capi-provider"}, cpc)
	Expect(crclient.IgnoreNotFound(err)).To(Succeed(), "failed to get capi-provider in %s", cpNamespace)
	hcp := &hyperv1.HostedControlPlane{}
	Expect(tc.MgmtClient.Get(tc.Context, crclient.ObjectKey{Namespace: cpNamespace, Name: hc.Name}, hcp)).To(Succeed(), "failed to read HostedControlPlane %s/%s", cpNamespace, hc.Name)
	target := imageregistry.HCControlPlaneReleaseImage(hc)
	version := efaDesiredProviderVersion(target, hcp, cpc)
	if version == "" {
		Skip(fmt.Sprintf("desired control plane release %s does not yet have an observed provider target version", target))
	}
	desired, err := semver.Parse(version)
	Expect(err).NotTo(HaveOccurred(), "failed to parse desired control plane version %q", version)
	reason, err := efaProviderSkipReason(cpc.Status.Version, hc.Status.ControlPlaneVersion.History, desired, minVersion)
	Expect(err).NotTo(HaveOccurred(), "failed to determine provider version floor")
	if reason != "" {
		Skip(reason)
	}
}

// efaDesiredProviderVersion uses control plane observations only, without reading pull
// secrets or requiring registry access from the runner. The status image may be the
// digest of a tag in spec: tie the resolved version to the generation that produced it.
func efaDesiredProviderVersion(target string, hcp *hyperv1.HostedControlPlane, cpc *hyperv1.ControlPlaneComponent) string {
	if target == "" || imageregistry.HCPControlPlaneReleaseImage(hcp) != target {
		return ""
	}
	status := hcp.Status.ControlPlaneVersion
	if status.Desired.Version != "" && (status.Desired.Image == target || (hcp.Generation > 0 && status.ObservedGeneration == hcp.Generation)) {
		return status.Desired.Version
	}
	// Older CPOs lack controlPlaneVersion. The provider itself still reports the
	// desired version once it completes a rollout for this HCP generation.
	if hcp.Generation > 0 && cpc.Status.ObservedGeneration == hcp.Generation && meta.IsStatusConditionTrue(cpc.Status.Conditions, string(hyperv1.ControlPlaneComponentRolloutComplete)) {
		return cpc.Status.Version
	}
	return ""
}

// efaProviderSkipReason checks the desired and last rolled-out releases for test eligibility.
// A partial control plane update does not prove that its provider is still running;
// the NodePool controller checks actual workload revisions before applying an edit.
func efaProviderSkipReason(provider string, history []hyperv1.ControlPlaneUpdateHistory, desired, minVersion semver.Version) (string, error) {
	belowMin := func(v semver.Version) bool {
		return v.Major < minVersion.Major || v.Major == minVersion.Major && v.Minor < minVersion.Minor
	}
	check := func(version, source string) (string, error) {
		v, err := semver.Parse(version)
		if err != nil {
			return "", fmt.Errorf("invalid %s version %q: %w", source, version, err)
		}
		if belowMin(v) {
			return fmt.Sprintf("%s %s is below required provider version %d.%d", source, v, minVersion.Major, minVersion.Minor), nil
		}
		return "", nil
	}
	if belowMin(desired) {
		return fmt.Sprintf("desired control plane %s is below required provider version %d.%d", desired, minVersion.Major, minVersion.Minor), nil
	}
	for _, entry := range history {
		if entry.State == configv1.CompletedUpdate {
			if provider == "" {
				return check(entry.Version, "completed control plane")
			}
			break
		}

	}
	if provider == "" {
		return "no rolled-out capi-provider version or completed control plane history", nil
	}
	return check(provider, "last rolled-out provider")
}

// resolveAWSInstanceTypeArch returns the HyperShift NodePool CPU architecture for an AWS EC2
// instance type via DescribeInstanceTypes.
func resolveAWSInstanceTypeArch(ctx context.Context, ec2Client *ec2.Client, instanceType string) (string, error) {
	out, err := ec2Client.DescribeInstanceTypes(ctx, &ec2.DescribeInstanceTypesInput{
		InstanceTypes: []ec2types.InstanceType{ec2types.InstanceType(instanceType)},
	})
	if err != nil {
		return "", fmt.Errorf("failed to describe EC2 instance type %s: %w", instanceType, err)
	}
	if len(out.InstanceTypes) == 0 || out.InstanceTypes[0].ProcessorInfo == nil {
		return "", fmt.Errorf("EC2 instance type %s has no processor architecture info", instanceType)
	}
	for _, arch := range out.InstanceTypes[0].ProcessorInfo.SupportedArchitectures {
		switch arch {
		case ec2types.ArchitectureTypeX8664:
			return hyperv1.ArchitectureAMD64, nil
		case ec2types.ArchitectureTypeArm64:
			return hyperv1.ArchitectureARM64, nil
		}
	}
	return "", fmt.Errorf("EC2 instance type %s supports no HyperShift architecture: %v", instanceType, out.InstanceTypes[0].ProcessorInfo.SupportedArchitectures)
}

// deleteEFAWorkloadObject waits for each privileged pod, then its namespace, to
// disappear. NotFound also covers partial setup and repeated cleanup.
func deleteEFAWorkloadObject(g Gomega, ctx context.Context, client crclient.Client, obj crclient.Object) {
	GinkgoHelper()
	pollCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	key := crclient.ObjectKeyFromObject(obj)
	g.Eventually(func(g Gomega, ctx context.Context) {
		err := client.Delete(ctx, obj)
		if apierrors.IsNotFound(err) {
			return
		}
		g.Expect(err).NotTo(HaveOccurred(), "cleanup: failed to delete %T %s", obj, key)
		err = client.Get(ctx, key, obj)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "cleanup: %T %s still exists (get error: %v)", obj, key, err)
	}).WithContext(pollCtx).WithTimeout(5*time.Minute).WithPolling(5*time.Second).Should(Succeed(), "cleanup: %T %s should be deleted", obj, key)
}

// deleteEFANodePool deletes the EFA NodePool and waits for it to disappear so its EC2
// instances (and their EFA ENIs) are gone before the EFA security group is deleted.
// Pin the created UID, or recover it by the per-run owner label after a lost response.
func deleteEFANodePool(g Gomega, ctx context.Context, client crclient.Client, np *hyperv1.NodePool, runID string, createErr error) {
	GinkgoHelper()
	if apierrors.IsAlreadyExists(createErr) {
		return // This create was rejected; the existing pool is not ours.
	}

	pollBudgetCtx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()

	key, uid := crclient.ObjectKeyFromObject(np), np.UID
	if createErr != nil {
		uid = "" // No authoritative create response.
	}
	g.Eventually(func(pollCtx context.Context) (bool, error) {
		current := &hyperv1.NodePool{}
		if err := client.Get(pollCtx, key, current); err != nil {
			return apierrors.IsNotFound(err), crclient.IgnoreNotFound(err)
		}
		if uid == "" {
			if runID == "" || current.Labels[efaOwnerTag] != runID {
				return true, nil // The ambiguous create did not leave our pool at this name.
			}
			if current.UID == "" {
				return false, fmt.Errorf("owned EFA NodePool %s has no UID", key)
			}
			uid = current.UID
		}
		if current.UID != uid {
			return true, nil // The owned pool is gone; never delete its replacement.
		}
		if current.DeletionTimestamp.IsZero() {
			if err := client.Delete(pollCtx, current, crclient.Preconditions{UID: &uid}); err != nil {
				return apierrors.IsNotFound(err), crclient.IgnoreNotFound(err)
			}
		}
		return false, nil // Wait for finalization before tearing down the security group.
	}).WithContext(pollBudgetCtx).
		WithTimeout(20*time.Minute).
		WithPolling(15*time.Second).
		Should(BeTrue(), "cleanup: EFA NodePool %s should be deleted", key)
}

// cleanupEFASecurityGroup deletes the EFA security group created by setupEFANodePool.
// When the CreateSecurityGroup response was lost before the ID was recorded, it resolves
// the group by its unique name, VPC and ownership tag before deleting it.
func cleanupEFASecurityGroup(g Gomega, ctx context.Context, ec2Client *ec2.Client, sgID, sgName, vpcID, owner string) {
	GinkgoHelper()

	if sgID == "" {
		var err error
		sgID, err = v2util.WaitForOwnedSecurityGroup(ctx, ec2Client, sgName, vpcID, efaOwnerTag, owner)
		g.Expect(err).NotTo(HaveOccurred(), "cleanup: could not resolve owned EFA security group %s in VPC %s", sgName, vpcID)
	}

	cleanupCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	v2util.DeleteSelfReferencingSecurityGroup(g, cleanupCtx, ec2Client, sgID)
}

// buildEFATestPod returns a pod that drives libfabric traffic over the node's EFA device.
//
// Security context rationale (test-only; production workloads should follow the
// non-privileged pattern in docs/content/how-to/aws/efa-nodepools.md):
//   - Privileged: HyperShift does not ship the EFA device plugin, which is what normally
//     grants a container access to /dev/infiniband/uverbs*. Without it, the device
//     cgroup only admits the hostPath device to a privileged container. Installing the
//     plugin here would add a privileged DaemonSet and an external image instead.
//   - HostNetwork: the EFA hw_counters under /sys/class/infiniband/<dev>/ports/1/ are
//     only visible from the host network namespace; they prove the traffic crossed the
//     EFA hardware rather than falling back to TCP.
//   - RunAsUser 0 + IPC_LOCK: EFA registers (pins) DMA memory, and the default CRI-O
//     RLIMIT_MEMLOCK (8 MiB) makes that fail for non-root UIDs.
//
// Exposure is bounded: the pods are pinned to the two disposable EFA nodes this test
// creates, run in a throwaway namespace deleted on cleanup, mount only /dev/infiniband,
// do not use hostPID/hostIPC, never restart, and exit on their own after 20 minutes.
func buildEFATestPod(namespace, name, nodeName, image string) *corev1.Pod {
	hostPathDir := corev1.HostPathDirectory
	startupScript := `
set -euo pipefail
if ! command -v fi_pingpong >/dev/null 2>&1 || ! command -v fi_info >/dev/null 2>&1; then
  dnf install -y --setopt=install_weak_deps=False libfabric fabtests
fi
touch /tmp/efa-ready
exec sleep 1200
`
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    map[string]string{"app": "efa-e2e"},
		},
		Spec: corev1.PodSpec{
			NodeName:                      nodeName,
			HostNetwork:                   true,
			RestartPolicy:                 corev1.RestartPolicyNever,
			ActiveDeadlineSeconds:         ptr.To[int64](1800),
			TerminationGracePeriodSeconds: ptr.To[int64](5),
			Containers: []corev1.Container{{
				Name:    efaTestContainerName,
				Image:   image,
				Command: []string{"/bin/sh", "-c", startupScript},
				SecurityContext: &corev1.SecurityContext{
					Privileged: ptr.To(true),
					RunAsUser:  ptr.To[int64](0),
					Capabilities: &corev1.Capabilities{
						Add: []corev1.Capability{"IPC_LOCK"},
					},
				},
				ReadinessProbe: &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						Exec: &corev1.ExecAction{
							Command: []string{"test", "-f", "/tmp/efa-ready"},
						},
					},
					InitialDelaySeconds: 2,
					PeriodSeconds:       5,
				},
				VolumeMounts: []corev1.VolumeMount{
					{
						Name:      "infiniband-dev",
						MountPath: "/dev/infiniband",
					},
				},
			}},
			Volumes: []corev1.Volume{
				{
					Name: "infiniband-dev",
					VolumeSource: corev1.VolumeSource{
						HostPath: &corev1.HostPathVolumeSource{
							Path: "/dev/infiniband",
							Type: &hostPathDir,
						},
					},
				},
			},
		},
	}
}

// readEFACounter reads an EFA hardware counter (for example "tx_bytes" or "rx_bytes")
// from /sys/class/infiniband/<dev>/ports/1/hw_counters/<counter>, tolerating both
// default kernel naming (efa_0) and udev persistent RDMA naming (rdmap0s*).
func readEFACounter(ctx context.Context, clientset kubernetes.Interface, restConfig *rest.Config, namespace, podName, counterName string) (int64, error) {
	execCtx, cancel := context.WithTimeout(ctx, 1*time.Minute)
	defer cancel()
	script := fmt.Sprintf(`set -euo pipefail
for p in /sys/class/infiniband/*/ports/1/hw_counters/%s; do
  if [ -r "$p" ]; then
    cat "$p"
    exit 0
  fi
done
echo "no readable EFA hw_counter %s under /sys/class/infiniband: $(ls -la /sys/class/infiniband/ /sys/class/infiniband/*/ports/1/hw_counters/ 2>&1 || true)" >&2
exit 1`, counterName, counterName)
	out, err := v2util.RunCommandInPod(execCtx, clientset, restConfig, namespace, podName, efaTestContainerName, "/bin/sh", "-c", script)
	if err != nil {
		return 0, err
	}
	val, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("failed to parse EFA counter %s value %q: %w", counterName, out, err)
	}
	return val, nil
}

// efaTestState carries the resources provisioned once in BeforeAll and shared by the
// ordered EFA specs.
type efaTestState struct {
	tc           *internal.TestContext
	ctx          context.Context
	hc           *hyperv1.HostedCluster
	hcClient     crclient.Client
	hcClientset  kubernetes.Interface
	hcRestConfig *rest.Config
	ec2Client    *ec2.Client
	efaSGID      string
	np           *hyperv1.NodePool
	testImage    string

	// Populated by earlier ordered specs. The container is informing, so a failed spec is
	// reported as skipped and the later specs still run: each spec checks the state its
	// prerequisite stage leaves behind and skips when that stage did not complete.
	nodes               []corev1.Node
	testNS              string
	serverPodIP         string
	providersDiscovered bool
	txBefore            int64
	rxBefore            int64
	pingPongOK          bool
}

// skipUnlessEFANodesReady skips the current spec when the readiness spec did not find two
// Ready EFA nodes.
func skipUnlessEFANodesReady(s *efaTestState) {
	GinkgoHelper()
	if len(s.nodes) < 2 {
		Skip(fmt.Sprintf("requires 2 Ready EFA nodes, found %d: the readiness spec did not complete", len(s.nodes)))
	}
}

// skipUnlessEFAProvidersDiscovered skips the current spec unless both pods have verified the EFA provider.
func skipUnlessEFAProvidersDiscovered(s *efaTestState) {
	GinkgoHelper()
	skipUnlessEFANodesReady(s)
	if !s.providersDiscovered {
		Skip("requires EFA provider discovery on both traffic pods: the discovery spec did not complete")
	}
}

// buildEFANodePool keeps the source pool's network but requests ordinary on-demand
// capacity: neither Spot nor a targeted reservation transfers to the new instance type.
func buildEFANodePool(defaultNP *hyperv1.NodePool, releaseImage, instanceType, nodePoolArch, sgID string) *hyperv1.NodePool {
	var twoReplicas int32 = 2
	return buildTestNodePool(defaultNP, "efa", func(pool *hyperv1.NodePool) {
		// The default NodePool may be autoscaled; replicas and autoScaling are mutually
		// exclusive, so clear the inherited autoscaling before pinning two replicas.
		pool.Spec.AutoScaling = nil
		pool.Spec.Replicas = &twoReplicas
		pool.Spec.Arch = nodePoolArch
		if nodePoolArch != defaultNP.Spec.Arch {
			pool.Spec.Platform.AWS.AMI = ""
		}
		pool.Spec.Release.Image = releaseImage
		if placement := pool.Spec.Platform.AWS.Placement; placement != nil {
			placement.MarketType = "" // defaults to OnDemand
			placement.Spot = hyperv1.SpotOptions{}
			placement.CapacityReservation = nil
		}
		pool.Spec.Platform.AWS.InstanceType = instanceType
		pool.Spec.Platform.AWS.NetworkInterfaceType = hyperv1.AWSNetworkInterfaceTypeEFA
		pool.Spec.Platform.AWS.SecurityGroups = append(
			append([]hyperv1.AWSResourceReference(nil), pool.Spec.Platform.AWS.SecurityGroups...),
			hyperv1.AWSResourceReference{ID: &sgID},
		)
	})
}

// setupEFANodePool skips unsupported environments, then creates the self-referencing EFA
// security group and the 2-replica EFA NodePool shared by every spec. Cleanup is
// registered LIFO so the NodePool (and its EC2 instances / EFA ENIs) is fully deleted
// before the security group is removed.
func setupEFANodePool(s *efaTestState, tc *internal.TestContext) {
	GinkgoHelper()

	s.tc = tc
	s.ctx = tc.Context
	tc.SkipIfNotPlatform(hyperv1.AWSPlatform)

	hc, err := tc.GetHostedCluster()
	Expect(err).NotTo(HaveOccurred(), "failed to get HostedCluster under test")

	hasField, err := v2util.NodePoolCRDHasField(tc.Context, tc.MgmtClient, "spec", "platform", "aws", "networkInterfaceType")
	Expect(err).NotTo(HaveOccurred(), "failed to inspect NodePool CRD schema")
	if !hasField {
		Skip("NodePool CRD does not expose spec.platform.aws.networkInterfaceType (requires AWSEFA feature gate)")
	}
	skipIfControlPlaneVersionBelow(tc, hc, semver.MustParse("4.19.0"))
	Expect(hc.Spec.Platform.AWS).NotTo(BeNil(), "HostedCluster AWS platform spec should be set")
	Expect(hc.Spec.Platform.AWS.CloudProviderConfig).NotTo(BeNil(), "HostedCluster AWS cloudProviderConfig should be set")
	s.hc = hc

	vpcID := hc.Spec.Platform.AWS.CloudProviderConfig.VPC
	Expect(vpcID).NotTo(BeEmpty(), "HostedCluster AWS VPC ID should be set")
	region := hc.Spec.Platform.AWS.Region
	Expect(region).NotTo(BeEmpty(), "HostedCluster AWS region should be set")

	// Do not substitute the registry's ~/.aws/credentials default here: when no
	// file is explicitly selected, the SDK must be free to use web identity or a profile.
	awsCredsFile := os.Getenv("AWS_GUEST_INFRA_CREDENTIALS_FILE")
	instanceType := internal.GetEnvVarValue("E2E_AWS_EFA_INSTANCE_TYPE")
	s.testImage = internal.GetEnvVarValue("E2E_AWS_EFA_TEST_IMAGE")

	cfg, err := v2util.LoadAWSInfraConfig(s.ctx, awsCredsFile, region)
	Expect(err).NotTo(HaveOccurred(), "failed to load EFA AWS configuration for region %s (infra file %q)", region, awsCredsFile)
	cfg.AppID = "hypershift-e2e-aws-efa"
	cfg.Retryer = awsutil.NewConfig()
	s.ec2Client = ec2.NewFromConfig(cfg)

	nodePoolArch, err := resolveAWSInstanceTypeArch(s.ctx, s.ec2Client, instanceType)
	Expect(err).NotTo(HaveOccurred(), "failed to resolve architecture for EFA instance type %s", instanceType)
	if hc.Status.PayloadArch != "" && hc.Status.PayloadArch != hyperv1.Multi && hc.Status.PayloadArch != hyperv1.ToPayloadArch(nodePoolArch) {
		Skip(fmt.Sprintf("Skipping test: EFA instance type %s requires arch %s, which is not supported by HostedCluster payload arch %s", instanceType, nodePoolArch, hc.Status.PayloadArch))
	}

	s.hcClient, err = tc.GetHostedClusterClient(hc)
	Expect(err).NotTo(HaveOccurred(), "failed to get hosted cluster client")
	s.hcRestConfig, err = tc.GetHostedClusterRESTConfig(hc)
	Expect(err).NotTo(HaveOccurred(), "failed to get hosted cluster REST config")
	s.hcClientset, err = kubernetes.NewForConfig(s.hcRestConfig)
	Expect(err).NotTo(HaveOccurred(), "failed to build hosted cluster clientset")

	// Self-referencing all-traffic security group required for EFA SRD traffic.
	// Register cleanup before CreateSecurityGroup so a lost response after EC2 creates
	// the group can be recovered, but never adopt a group on a duplicate-name rejection.
	sgName := "hypershift-efa-" + string(uuid.NewUUID())
	var createRejected bool
	ec2Client, ctx := s.ec2Client, s.ctx
	DeferCleanup(func() {
		if !createRejected {
			cleanupEFASecurityGroup(Default, ctx, ec2Client, s.efaSGID, sgName, vpcID, hc.Name)
		}
	})
	createSGOut, err := s.ec2Client.CreateSecurityGroup(s.ctx, &ec2.CreateSecurityGroupInput{
		GroupName:   aws.String(sgName),
		Description: aws.String("Short-lived self-referencing SG for HyperShift AWS EFA e2e"),
		VpcId:       aws.String(vpcID),
		TagSpecifications: []ec2types.TagSpecification{{
			ResourceType: ec2types.ResourceTypeSecurityGroup,
			Tags: []ec2types.Tag{
				{Key: aws.String("Name"), Value: aws.String(sgName)},
				{Key: aws.String(efaOwnerTag), Value: aws.String(hc.Name)},
			},
		}},
	}, func(o *ec2.Options) {
		// This API has no idempotency token. Retrying a lost success can turn it into
		// InvalidGroup.Duplicate and misclassify our own group as a definite rejection.
		o.RetryMaxAttempts = 1
	})
	createRejected = v2util.IsSecurityGroupCreateRejected(err)
	Expect(err).NotTo(HaveOccurred(), "failed to create EFA security group %s in VPC %s", sgName, vpcID)
	s.efaSGID = aws.ToString(createSGOut.GroupId)
	Expect(s.efaSGID).NotTo(BeEmpty(), "created EFA security group ID should not be empty")
	GinkgoWriter.Printf("Created EFA security group %s (%s) in VPC %s\n", sgName, s.efaSGID, vpcID)

	err = ec2.NewSecurityGroupExistsWaiter(s.ec2Client).Wait(s.ctx, &ec2.DescribeSecurityGroupsInput{
		GroupIds: []string{s.efaSGID},
	}, 30*time.Second)
	Expect(err).NotTo(HaveOccurred(), "timed out waiting for EFA security group %s to become visible", s.efaSGID)

	selfRule := []ec2types.IpPermission{{
		IpProtocol:       aws.String("-1"),
		UserIdGroupPairs: []ec2types.UserIdGroupPair{{GroupId: aws.String(s.efaSGID)}},
	}}
	_, err = s.ec2Client.AuthorizeSecurityGroupIngress(s.ctx, &ec2.AuthorizeSecurityGroupIngressInput{
		GroupId:       aws.String(s.efaSGID),
		IpPermissions: selfRule,
	})
	Expect(err).NotTo(HaveOccurred(), "failed to authorize self-referencing ingress on EFA SG %s", s.efaSGID)
	_, err = s.ec2Client.AuthorizeSecurityGroupEgress(s.ctx, &ec2.AuthorizeSecurityGroupEgressInput{
		GroupId:       aws.String(s.efaSGID),
		IpPermissions: selfRule,
	})
	Expect(err).NotTo(HaveOccurred(), "failed to authorize self-referencing egress on EFA SG %s", s.efaSGID)
	// Remove every allow-all default egress rule (0.0.0.0/0 and, on IPv6-enabled VPCs, ::/0)
	// that EC2 adds to a new security group. AWS combines the rules of all attached groups, so
	// leaving any default allow-all rule in place would widen worker egress.
	descSGOut, err := s.ec2Client.DescribeSecurityGroups(s.ctx, &ec2.DescribeSecurityGroupsInput{
		GroupIds: []string{s.efaSGID},
	})
	Expect(err).NotTo(HaveOccurred(), "failed to describe EFA SG %s before revoking default egress", s.efaSGID)
	var defaultEgressToRevoke []ec2types.IpPermission
	Expect(descSGOut.SecurityGroups).To(HaveLen(1), "must inspect default egress on EFA security group %s before attaching it", s.efaSGID)
	for _, perm := range descSGOut.SecurityGroups[0].IpPermissionsEgress {
		if aws.ToString(perm.IpProtocol) != "-1" {
			continue
		}
		var ipv4Defaults []ec2types.IpRange
		for _, r := range perm.IpRanges {
			if aws.ToString(r.CidrIp) == "0.0.0.0/0" {
				ipv4Defaults = append(ipv4Defaults, ec2types.IpRange{CidrIp: r.CidrIp})
			}
		}
		var ipv6Defaults []ec2types.Ipv6Range
		for _, r := range perm.Ipv6Ranges {
			if aws.ToString(r.CidrIpv6) == "::/0" {
				ipv6Defaults = append(ipv6Defaults, ec2types.Ipv6Range{CidrIpv6: r.CidrIpv6})
			}
		}
		if len(ipv4Defaults) > 0 || len(ipv6Defaults) > 0 {
			defaultEgressToRevoke = append(defaultEgressToRevoke, ec2types.IpPermission{
				IpProtocol: aws.String("-1"),
				IpRanges:   ipv4Defaults,
				Ipv6Ranges: ipv6Defaults,
			})
		}
	}
	if len(defaultEgressToRevoke) > 0 {
		_, err = s.ec2Client.RevokeSecurityGroupEgress(s.ctx, &ec2.RevokeSecurityGroupEgressInput{
			GroupId:       aws.String(s.efaSGID),
			IpPermissions: defaultEgressToRevoke,
		})
		Expect(err).NotTo(HaveOccurred(), "failed to revoke default allow-all egress on EFA SG %s", s.efaSGID)
	}

	defaultNP := getDefaultNodePool(s.ctx, tc.MgmtClient, hc)
	Expect(defaultNP).NotTo(BeNil(), "default NodePool should exist")

	s.np = buildEFANodePool(defaultNP, hc.Spec.Release.Image, instanceType, nodePoolArch, s.efaSGID)
	// Register cleanup before Create so a lost create response after server persistence cannot
	// leak the NodePool (or block security group deletion). deleteEFANodePool tolerates NotFound.
	// Register workload namespace cleanup immediately after (LIFO) so the privileged namespace
	// is deleted and confirmed gone before NodePool and security-group teardown starts.
	mgmtClient, np := tc.MgmtClient, s.np
	runID := string(uuid.NewUUID())
	np.Labels = map[string]string{efaOwnerTag: runID}
	var npCreateErr error
	DeferCleanup(func() {
		deleteEFANodePool(Default, ctx, mgmtClient, np, runID, npCreateErr)
	})
	DeferCleanup(func() {
		if s.testNS == "" {
			return
		}
		deleteEFAWorkloadObject(Default, ctx, s.hcClient, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: s.testNS}})
	})
	// Register in BeforeAll, not the discovery It: traffic and counter specs still need these pods.
	for _, name := range []string{efaServerPodName, efaClientPodName} {
		DeferCleanup(func() {
			if s.testNS != "" {
				deleteEFAWorkloadObject(Default, ctx, s.hcClient, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: s.testNS}})
			}
		})
	}
	npCreateErr = mgmtClient.Create(ctx, np)
	Expect(npCreateErr).NotTo(HaveOccurred(), "failed to create EFA NodePool %s", np.Name)
	GinkgoWriter.Printf("Created EFA NodePool %s (%s x2)\n", s.np.Name, instanceType)
}

// createEFATestPods creates the throwaway privileged namespace and the server/client
// traffic pods (one per EFA node), and waits for both to be Ready.
func createEFATestPods(s *efaTestState) {
	GinkgoHelper()

	// The namespace must admit the privileged, host-network EFA traffic pods (see
	// buildEFATestPod): PSA "baseline" and "restricted" reject both settings. The
	// namespace exists only for this test and is deleted in cleanup.
	testNS := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "e2e-aws-efa-" + string(uuid.NewUUID()),
			Labels: map[string]string{
				"pod-security.kubernetes.io/enforce": "privileged",
				"pod-security.kubernetes.io/audit":   "privileged",
				"pod-security.kubernetes.io/warn":    "privileged",
			},
		},
	}
	// Record the name before Create so cleanup still removes it if the server persists the
	// namespace and the client response is lost. Never clean up another run on a name collision.
	s.testNS = testNS.Name
	err := s.hcClient.Create(s.ctx, testNS)
	if apierrors.IsAlreadyExists(err) {
		s.testNS = ""
	}
	Expect(err).NotTo(HaveOccurred(), "failed to create EFA test namespace %s", testNS.Name)

	// Wait for OpenShift's namespace security-allocation controller to populate
	// openshift.io/sa.scc.uid-range; SCC pod admission rejects pods created before it lands.
	nsReadyBudgetCtx, cancelNSReady := context.WithTimeout(s.ctx, 1*time.Minute)
	defer cancelNSReady()
	Eventually(func(g Gomega, pollCtx context.Context) {
		ns := &corev1.Namespace{}
		g.Expect(s.hcClient.Get(pollCtx, crclient.ObjectKey{Name: s.testNS}, ns)).To(Succeed(),
			"failed to get EFA test namespace %s", s.testNS)
		g.Expect(ns.Annotations).To(HaveKeyWithValue("openshift.io/sa.scc.uid-range", Not(BeEmpty())),
			"namespace %s should have SCC uid-range annotation before creating pods", s.testNS)
	}).WithContext(nsReadyBudgetCtx).
		WithTimeout(1*time.Minute).
		WithPolling(1*time.Second).
		Should(Succeed(), "EFA test namespace %s should receive SCC annotations", s.testNS)

	serverPod := buildEFATestPod(s.testNS, efaServerPodName, s.nodes[0].Name, s.testImage)
	clientPod := buildEFATestPod(s.testNS, efaClientPodName, s.nodes[1].Name, s.testImage)
	Expect(s.hcClient.Create(s.ctx, serverPod)).To(Succeed(), "failed to create EFA server pod")
	Expect(s.hcClient.Create(s.ctx, clientPod)).To(Succeed(), "failed to create EFA client pod")

	podReadyBudgetCtx, cancelPodReady := context.WithTimeout(s.ctx, 5*time.Minute)
	defer cancelPodReady()
	Eventually(func(g Gomega, pollCtx context.Context) {
		for _, podName := range []string{efaServerPodName, efaClientPodName} {
			p := &corev1.Pod{}
			g.Expect(s.hcClient.Get(pollCtx, crclient.ObjectKey{Namespace: s.testNS, Name: podName}, p)).To(Succeed(),
				"failed to get EFA test pod %s/%s", s.testNS, podName)
			g.Expect(p.Status.Phase).To(Equal(corev1.PodRunning), "pod %s should be Running", podName)
			ready := false
			for _, cond := range p.Status.Conditions {
				if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
					ready = true
					break
				}
			}
			g.Expect(ready).To(BeTrue(), "pod %s should be Ready with libfabric/fabtests installed", podName)
			if podName == efaServerPodName {
				g.Expect(p.Status.PodIP).NotTo(BeEmpty(), "server pod should have a PodIP")
				s.serverPodIP = p.Status.PodIP
			}
		}
	}).WithContext(podReadyBudgetCtx).
		WithTimeout(5*time.Minute).
		WithPolling(10*time.Second).
		Should(Succeed(), "EFA test pods should become Ready")
}

// RegisterNodePoolAWSEFATests registers the ordered AWS EFA NodePool specs. A single
// 2-node EFA NodePool is provisioned in BeforeAll and shared; each spec verifies one
// stage. Each spec skips when the stage it depends on did not complete, so an informing
// failure stays non-blocking instead of panicking on missing state in a later spec.
func RegisterNodePoolAWSEFATests(getTestCtx internal.TestContextGetter) {
	var s *efaTestState
	BeforeAll(func() {
		// Ginkgo can retry the entire Ordered container. Never reuse IDs or successful
		// prerequisites from an earlier attempt during setup or cleanup.
		s = &efaTestState{}
		setupEFANodePool(s, getTestCtx())
	})

	It("When an EFA NodePool is created, it should reach two Ready nodes", func() {
		nodeReadyBudgetCtx, cancelNodeReady := context.WithTimeout(s.ctx, 20*time.Minute)
		defer cancelNodeReady()
		Eventually(func(g Gomega, pollCtx context.Context) {
			nodeList := &corev1.NodeList{}
			g.Expect(s.hcClient.List(pollCtx, nodeList, crclient.MatchingLabels{hyperv1.NodePoolLabel: s.np.Name})).To(Succeed(),
				"failed to list nodes for EFA NodePool %s", s.np.Name)
			readyNodes := make([]corev1.Node, 0, len(nodeList.Items))
			for _, node := range nodeList.Items {
				for _, cond := range node.Status.Conditions {
					if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
						readyNodes = append(readyNodes, node)
						break
					}
				}
			}
			g.Expect(readyNodes).To(HaveLen(2), "expected 2 Ready nodes for EFA NodePool %s", s.np.Name)
			s.nodes = readyNodes
		}).WithContext(nodeReadyBudgetCtx).
			WithTimeout(20*time.Minute).
			WithPolling(15*time.Second).
			Should(Succeed(), "EFA NodePool %s should reach 2 Ready nodes", s.np.Name)
	})

	It("When EFA nodes are Ready, it should launch EC2 instances with an EFA primary interface and the EFA security group", func() {
		skipUnlessEFANodesReady(s)
		awsMachines, err := v2util.ListNodePoolAWSMachines(s.ctx, s.tc.MgmtClient, s.tc.ControlPlaneNamespace, s.np)
		Expect(err).NotTo(HaveOccurred(), "failed to list AWSMachines for NodePool %s", s.np.Name)
		Expect(awsMachines).To(HaveLen(2), "expected 2 AWSMachines for EFA NodePool %s", s.np.Name)

		instanceIDs := make([]string, 0, len(awsMachines))
		for i := range awsMachines {
			Expect(awsMachines[i].Spec.NetworkInterfaceType).To(Equal(capiaws.NetworkInterfaceTypeEFAWithENAInterface),
				"AWSMachine %s should request networkInterfaceType=efa", awsMachines[i].Name)
			Expect(awsMachines[i].Spec.InstanceID).NotTo(BeNil(),
				"AWSMachine %s should have an EC2 instance ID", awsMachines[i].Name)
			instanceIDs = append(instanceIDs, *awsMachines[i].Spec.InstanceID)
		}

		descOut, err := s.ec2Client.DescribeInstances(s.ctx, &ec2.DescribeInstancesInput{InstanceIds: instanceIDs})
		Expect(err).NotTo(HaveOccurred(), "failed to describe EFA EC2 instances %v", instanceIDs)

		verifiedInstances := 0
		for _, res := range descOut.Reservations {
			for _, inst := range res.Instances {
				verifiedInstances++
				var primaryENI *ec2types.InstanceNetworkInterface
				for j := range inst.NetworkInterfaces {
					if inst.NetworkInterfaces[j].Attachment != nil && aws.ToInt32(inst.NetworkInterfaces[j].Attachment.DeviceIndex) == 0 {
						primaryENI = &inst.NetworkInterfaces[j]
						break
					}
				}
				Expect(primaryENI).NotTo(BeNil(), "instance %s should have a primary ENI", aws.ToString(inst.InstanceId))
				Expect(aws.ToString(primaryENI.InterfaceType)).To(Equal("efa"),
					"instance %s primary ENI %s should have InterfaceType=efa",
					aws.ToString(inst.InstanceId), aws.ToString(primaryENI.NetworkInterfaceId))

				sgIDs := make([]string, 0, len(primaryENI.Groups))
				for _, grp := range primaryENI.Groups {
					sgIDs = append(sgIDs, aws.ToString(grp.GroupId))
				}
				Expect(sgIDs).To(ContainElement(s.efaSGID),
					"instance %s primary ENI should attach EFA security group %s", aws.ToString(inst.InstanceId), s.efaSGID)
			}
		}
		Expect(verifiedInstances).To(Equal(2), "expected to verify EFA primary ENIs on both EC2 instances")
	})

	It("When traffic pods run on both EFA nodes, it should discover the libfabric efa provider", func() {
		skipUnlessEFANodesReady(s)
		createEFATestPods(s)

		for _, podName := range []string{efaServerPodName, efaClientPodName} {
			var fiInfoOut string
			fiInfoBudgetCtx, cancelFiInfo := context.WithTimeout(s.ctx, 2*time.Minute)
			Eventually(func(g Gomega, pollCtx context.Context) {
				attemptCtx, cancelAttempt := context.WithTimeout(pollCtx, 20*time.Second)
				defer cancelAttempt()
				out, err := v2util.RunCommandInPod(attemptCtx, s.hcClientset, s.hcRestConfig, s.testNS, podName, efaTestContainerName, "fi_info", "-p", "efa")
				g.Expect(err).NotTo(HaveOccurred(), "fi_info -p efa failed in pod %s", podName)
				fiInfoOut = out
			}).WithContext(fiInfoBudgetCtx).
				WithTimeout(2*time.Minute).
				WithPolling(5*time.Second).
				Should(Succeed(), "fi_info -p efa should succeed in pod %s", podName)
			cancelFiInfo()
			Expect(fiInfoOut).To(ContainSubstring("provider: efa"), "pod %s should discover EFA provider", podName)
			Expect(fiInfoOut).To(ContainSubstring("FI_EP_RDM"), "pod %s should expose EFA RDM (SRD) endpoint", podName)
			Expect(fiInfoOut).To(ContainSubstring("FI_PROTO_EFA"), "pod %s should report FI_PROTO_EFA protocol", podName)
		}
		s.providersDiscovered = true
	})

	It("When fi_pingpong runs across the two EFA nodes, it should complete over the efa RDM endpoint", func() {
		skipUnlessEFAProvidersDiscovered(s)
		var err error
		s.txBefore, err = readEFACounter(s.ctx, s.hcClientset, s.hcRestConfig, s.testNS, efaClientPodName, "tx_bytes")
		Expect(err).NotTo(HaveOccurred(), "failed to read initial EFA tx_bytes counter")
		s.rxBefore, err = readEFACounter(s.ctx, s.hcClientset, s.hcRestConfig, s.testNS, efaClientPodName, "rx_bytes")
		Expect(err).NotTo(HaveOccurred(), "failed to read initial EFA rx_bytes counter")

		// The server blocks until the client finishes, so it runs in a goroutine with its own
		// deadline instead of being backgrounded inside the exec stream.
		serverCtx, cancelServer := context.WithTimeout(s.ctx, 3*time.Minute)
		defer cancelServer()
		serverErrCh := make(chan error, 1)
		go func() {
			_, runErr := v2util.RunCommandInPod(serverCtx, s.hcClientset, s.hcRestConfig, s.testNS, efaServerPodName, efaTestContainerName,
				"/bin/sh", "-c", "ulimit -l unlimited && fi_pingpong -p efa -e rdm -I 100")
			serverErrCh <- runErr
		}()

		var (
			clientOut    string
			serverDone   bool
			serverResult error
		)
		pingPongBudgetCtx, cancelPingPong := context.WithTimeout(s.ctx, 2*time.Minute)
		defer cancelPingPong()
		Eventually(func(g Gomega, pollCtx context.Context) {
			select {
			case serverResult = <-serverErrCh:
				serverDone = true
				if serverResult != nil {
					StopTrying(fmt.Sprintf("fi_pingpong server on %s exited with error", efaServerPodName)).Wrap(serverResult).Now()
				}
			default:
			}
			// Bound each attempt to 45s (capped by the remaining 2m poll budget) so a stalled
			// exec stream cannot outlive the polling window.
			attemptCtx, cancelAttempt := context.WithTimeout(pollCtx, 45*time.Second)
			defer cancelAttempt()
			out, runErr := v2util.RunCommandInPod(attemptCtx, s.hcClientset, s.hcRestConfig, s.testNS, efaClientPodName, efaTestContainerName,
				"/bin/sh", "-c", fmt.Sprintf("ulimit -l unlimited && fi_pingpong -p efa -e rdm -I 100 %s", s.serverPodIP))
			if runErr != nil {
				// fi_pingpong serves a single client and exits; if the server already exited,
				// retrying the client against a gone server cannot succeed.
				select {
				case serverResult = <-serverErrCh:
					serverDone = true
				default:
				}
				if serverDone {
					if serverResult != nil {
						StopTrying(fmt.Sprintf("fi_pingpong server on %s exited with error", efaServerPodName)).Wrap(serverResult).Now()
					}
					StopTrying(fmt.Sprintf("fi_pingpong server on %s already exited; client attempt failed against %s", efaServerPodName, s.serverPodIP)).Wrap(runErr).Now()
				}
			}
			g.Expect(runErr).NotTo(HaveOccurred(), "fi_pingpong client failed against %s", s.serverPodIP)
			clientOut = out
		}).WithContext(pingPongBudgetCtx).
			WithTimeout(2*time.Minute).
			WithPolling(5*time.Second).
			Should(Succeed(), "cross-node fi_pingpong -p efa -e rdm should succeed")

		if serverDone {
			Expect(serverResult).NotTo(HaveOccurred(), "fi_pingpong server on %s should exit cleanly", efaServerPodName)
		} else {
			Eventually(serverErrCh).WithContext(s.ctx).WithTimeout(30*time.Second).Should(Receive(BeNil()),
				"fi_pingpong server on %s should exit cleanly", efaServerPodName)
		}

		GinkgoWriter.Printf("Cross-node EFA SRD fi_pingpong output:\n%s\n", clientOut)
		Expect(clientOut).To(ContainSubstring("MB/sec"), "fi_pingpong output should report throughput table")
		Expect(clientOut).To(ContainSubstring("=100"), "fi_pingpong should acknowledge all 100 iterations")
		s.pingPongOK = true
	})

	It("When fi_pingpong has completed, it should increase the EFA hardware tx_bytes and rx_bytes counters", func() {
		skipUnlessEFAProvidersDiscovered(s)
		if !s.pingPongOK {
			Skip("requires a completed fi_pingpong run: the fi_pingpong spec did not complete")
		}
		txAfter, err := readEFACounter(s.ctx, s.hcClientset, s.hcRestConfig, s.testNS, efaClientPodName, "tx_bytes")
		Expect(err).NotTo(HaveOccurred(), "failed to read post-test EFA tx_bytes counter")
		rxAfter, err := readEFACounter(s.ctx, s.hcClientset, s.hcRestConfig, s.testNS, efaClientPodName, "rx_bytes")
		Expect(err).NotTo(HaveOccurred(), "failed to read post-test EFA rx_bytes counter")
		GinkgoWriter.Printf("EFA hardware counters on %s: tx_bytes %d -> %d, rx_bytes %d -> %d\n",
			efaClientPodName, s.txBefore, txAfter, s.rxBefore, rxAfter)
		Expect(txAfter).To(BeNumerically(">", s.txBefore), "EFA hardware tx_bytes counter must increase")
		Expect(rxAfter).To(BeNumerically(">", s.rxBefore), "EFA hardware rx_bytes counter must increase")
	})
}

// The test installs libfabric/fabtests from public Fedora repositories at pod start (unless
// E2E_AWS_EFA_TEST_IMAGE already provides them), so it is skipped on disconnected clusters.
var _ = Describe("[sig-hypershift][Jira:Hypershift][Feature:AWSEFA][Skipped:Disconnected] NodePool AWS EFA",
	Label("lifecycle", "nodepool-aws-efa", internal.InformingLabel), Ordered, func() {
		RegisterNodePoolAWSEFATests(func() *internal.TestContext {
			testCtx := internal.GetTestContext()
			Expect(testCtx).NotTo(BeNil(), "test context should be set up in BeforeSuite")
			return testCtx
		})
	})
