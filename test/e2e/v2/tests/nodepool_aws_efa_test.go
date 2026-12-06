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
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	awsutil "github.com/openshift/hypershift/cmd/infra/aws/util"
	"github.com/openshift/hypershift/test/e2e/v2/internal"
	v2util "github.com/openshift/hypershift/test/e2e/v2/util"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/storage/names"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"

	capiaws "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/blang/semver"
)

const (
	nodePoolCRDName           = "nodepools.hypershift.openshift.io"
	defaultAWSEFAInstanceType = "c5n.9xlarge"
	defaultAWSEFATestImage    = "quay.io/fedora/fedora:41"
	efaTestContainerName      = "efa"
	efaServerPodName          = "efa-server"
	efaClientPodName          = "efa-client"
	// nodePoolMachineAnnotation is set by the NodePool controller on Machines for both
	// MachineDeployment- and MachineSet-backed NodePools (value: "<namespace>/<name>").
	nodePoolMachineAnnotation = "hypershift.openshift.io/nodePool"
)

func init() {
	internal.RegisterEnvVarWithDefault(
		"E2E_AWS_EFA_INSTANCE_TYPE",
		"EFA-capable AWS EC2 instance type for the AWS EFA NodePool e2e test",
		false,
		defaultAWSEFAInstanceType,
	)
	internal.RegisterEnvVarWithDefault(
		"E2E_AWS_EFA_TEST_IMAGE",
		"Container image with libfabric/fabtests (or dnf) for cross-node EFA SRD verification",
		false,
		defaultAWSEFATestImage,
	)
}

// nodePoolNetworkInterfaceTypeInCRDSchema reports whether the installed NodePool CRD
// exposes spec.platform.aws.networkInterfaceType. That field is gated on AWSEFA, so
// only management clusters installed with --tech-preview-no-upgrade serve it.
func nodePoolNetworkInterfaceTypeInCRDSchema(tc *internal.TestContext) (bool, error) {
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := tc.MgmtClient.Get(tc.Context, crclient.ObjectKey{Name: nodePoolCRDName}, crd); err != nil {
		return false, fmt.Errorf("failed to get %s CRD: %w", nodePoolCRDName, err)
	}

	for _, version := range crd.Spec.Versions {
		if version.Name != hyperv1.GroupVersion.Version || version.Schema == nil || version.Schema.OpenAPIV3Schema == nil {
			continue
		}

		schema := version.Schema.OpenAPIV3Schema
		for _, field := range []string{"spec", "platform", "aws", "networkInterfaceType"} {
			next, ok := schema.Properties[field]
			if !ok {
				return false, nil
			}
			schema = &next
		}
		return true, nil
	}

	return false, fmt.Errorf("%s CRD does not serve version %s", nodePoolCRDName, hyperv1.GroupVersion.Version)
}

func isAWSNotFoundError(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		code := apiErr.ErrorCode()
		return code == "InvalidGroup.NotFound" || code == "InvalidPermission.NotFound"
	}
	return false
}

// deleteEFASecurityGroup revokes the self-referencing EFA rules and deletes the security group.
// It tolerates the security group already being absent while retrying transient DependencyViolation
// errors while terminated EC2 ENIs finish detaching.
func deleteEFASecurityGroup(g Gomega, ctx context.Context, ec2Client *ec2.Client, sgID string) {
	GinkgoHelper()

	selfRule := []ec2types.IpPermission{{
		IpProtocol:       aws.String("-1"),
		UserIdGroupPairs: []ec2types.UserIdGroupPair{{GroupId: aws.String(sgID)}},
	}}

	g.Eventually(func(pollG Gomega, pollCtx context.Context) {
		_, err := ec2Client.RevokeSecurityGroupIngress(pollCtx, &ec2.RevokeSecurityGroupIngressInput{
			GroupId:       aws.String(sgID),
			IpPermissions: selfRule,
		})
		if err != nil && !isAWSNotFoundError(err) {
			pollG.Expect(err).NotTo(HaveOccurred(), "failed to revoke ingress on EFA security group %s", sgID)
		}

		_, err = ec2Client.RevokeSecurityGroupEgress(pollCtx, &ec2.RevokeSecurityGroupEgressInput{
			GroupId:       aws.String(sgID),
			IpPermissions: selfRule,
		})
		if err != nil && !isAWSNotFoundError(err) {
			pollG.Expect(err).NotTo(HaveOccurred(), "failed to revoke egress on EFA security group %s", sgID)
		}

		_, err = ec2Client.DeleteSecurityGroup(pollCtx, &ec2.DeleteSecurityGroupInput{
			GroupId: aws.String(sgID),
		})
		if err != nil && !isAWSNotFoundError(err) {
			pollG.Expect(err).NotTo(HaveOccurred(), "failed to delete EFA security group %s", sgID)
		}
	}).WithContext(ctx).
		WithTimeout(5*time.Minute).
		WithPolling(10*time.Second).
		Should(Succeed(), "cleanup: failed to delete EFA security group %s", sgID)
}

// deleteEFANodePool deletes the EFA NodePool and waits for it to disappear so its EC2
// instances (and their EFA ENIs) are gone before the EFA security group is deleted.
// Delete is retried on transient errors; NotFound is treated as success.
func deleteEFANodePool(g Gomega, ctx context.Context, client crclient.Client, np *hyperv1.NodePool) {
	GinkgoHelper()

	g.Eventually(func(pollG Gomega, pollCtx context.Context) {
		err := client.Delete(pollCtx, np)
		if apierrors.IsNotFound(err) {
			return
		}
		pollG.Expect(err).NotTo(HaveOccurred(), "failed to delete EFA NodePool %s", np.Name)

		err = client.Get(pollCtx, crclient.ObjectKeyFromObject(np), &hyperv1.NodePool{})
		pollG.Expect(apierrors.IsNotFound(err)).To(BeTrue(),
			"EFA NodePool %s still exists (get error: %v)", np.Name, err)
	}).WithContext(ctx).
		WithTimeout(20*time.Minute).
		WithPolling(15*time.Second).
		Should(Succeed(), "cleanup: EFA NodePool %s should be deleted", np.Name)
}

// listNodePoolAWSMachines returns the AWSMachines backing a NodePool. It resolves them through
// the owning CAPI Machines' nodePool annotation, which is set for both Replace
// (MachineDeployment) and InPlace (standalone MachineSet) NodePools, unlike the
// cluster.x-k8s.io/deployment-name label which only exists for MachineDeployment-owned Machines.
func listNodePoolAWSMachines(ctx context.Context, client crclient.Client, namespace string, np *hyperv1.NodePool) ([]capiaws.AWSMachine, error) {
	machines := &capiv1.MachineList{}
	if err := client.List(ctx, machines, crclient.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("failed to list Machines in %s: %w", namespace, err)
	}

	want := crclient.ObjectKeyFromObject(np).String()
	var awsMachines []capiaws.AWSMachine
	for i := range machines.Items {
		m := &machines.Items[i]
		if m.Annotations[nodePoolMachineAnnotation] != want || m.Spec.InfrastructureRef.Kind != "AWSMachine" {
			continue
		}
		awsMachine := &capiaws.AWSMachine{}
		if err := client.Get(ctx, crclient.ObjectKey{Namespace: namespace, Name: m.Spec.InfrastructureRef.Name}, awsMachine); err != nil {
			return nil, fmt.Errorf("failed to get AWSMachine %s for Machine %s: %w", m.Spec.InfrastructureRef.Name, m.Name, err)
		}
		awsMachines = append(awsMachines, *awsMachine)
	}
	return awsMachines, nil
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
	script := fmt.Sprintf(`set -euo pipefail
for p in /sys/class/infiniband/*/ports/1/hw_counters/%s; do
  if [ -r "$p" ]; then
    cat "$p"
    exit 0
  fi
done
echo "no readable EFA hw_counter %s under /sys/class/infiniband: $(ls -la /sys/class/infiniband/ /sys/class/infiniband/*/ports/1/hw_counters/ 2>&1 || true)" >&2
exit 1`, counterName, counterName)
	out, err := v2util.RunCommandInPod(ctx, clientset, restConfig, namespace, podName, efaTestContainerName, "/bin/sh", "-c", script)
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

	// Populated by earlier ordered specs.
	nodes       []corev1.Node
	testNS      string
	serverPodIP string
	txBefore    int64
	rxBefore    int64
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
	tc.SkipIfVersionBelow(semver.MustParse("4.19.0"))

	hasField, err := nodePoolNetworkInterfaceTypeInCRDSchema(tc)
	Expect(err).NotTo(HaveOccurred(), "failed to inspect NodePool CRD schema")
	if !hasField {
		Skip("NodePool CRD does not expose spec.platform.aws.networkInterfaceType (requires AWSEFA feature gate)")
	}

	hc, err := tc.GetHostedCluster()
	Expect(err).NotTo(HaveOccurred(), "failed to get HostedCluster under test")
	Expect(hc.Spec.Platform.AWS).NotTo(BeNil(), "HostedCluster AWS platform spec should be set")
	Expect(hc.Spec.Platform.AWS.CloudProviderConfig).NotTo(BeNil(), "HostedCluster AWS cloudProviderConfig should be set")
	s.hc = hc

	vpcID := hc.Spec.Platform.AWS.CloudProviderConfig.VPC
	Expect(vpcID).NotTo(BeEmpty(), "HostedCluster AWS VPC ID should be set")
	region := hc.Spec.Platform.AWS.Region
	Expect(region).NotTo(BeEmpty(), "HostedCluster AWS region should be set")

	awsCredsFile := internal.GetEnvVarValue("AWS_GUEST_INFRA_CREDENTIALS_FILE")
	Expect(awsCredsFile).NotTo(BeEmpty(), "AWS_GUEST_INFRA_CREDENTIALS_FILE must be set for AWS EFA NodePool test")
	instanceType := internal.GetEnvVarValue("E2E_AWS_EFA_INSTANCE_TYPE")
	s.testImage = internal.GetEnvVarValue("E2E_AWS_EFA_TEST_IMAGE")

	awsSession := awsutil.NewSession(s.ctx, "e2e-aws-efa", awsCredsFile, "", "", region)
	Expect(awsSession).NotTo(BeNil(), "failed to create AWS session")
	awsConfig := awsutil.NewConfig()
	s.ec2Client = ec2.NewFromConfig(*awsSession, func(o *ec2.Options) {
		o.Retryer = awsConfig()
	})

	s.hcClient, err = tc.GetHostedClusterClient(hc)
	Expect(err).NotTo(HaveOccurred(), "failed to get hosted cluster client")
	s.hcRestConfig, err = tc.GetHostedClusterRESTConfig(hc)
	Expect(err).NotTo(HaveOccurred(), "failed to get hosted cluster REST config")
	s.hcClientset, err = kubernetes.NewForConfig(s.hcRestConfig)
	Expect(err).NotTo(HaveOccurred(), "failed to build hosted cluster clientset")

	// Self-referencing all-traffic security group required for EFA SRD traffic.
	sgName := names.SimpleNameGenerator.GenerateName(fmt.Sprintf("%s-efa-", hc.Name))
	createSGOut, err := s.ec2Client.CreateSecurityGroup(s.ctx, &ec2.CreateSecurityGroupInput{
		GroupName:   aws.String(sgName),
		Description: aws.String("Short-lived self-referencing SG for HyperShift AWS EFA e2e"),
		VpcId:       aws.String(vpcID),
		TagSpecifications: []ec2types.TagSpecification{{
			ResourceType: ec2types.ResourceTypeSecurityGroup,
			Tags: []ec2types.Tag{
				{Key: aws.String("Name"), Value: aws.String(sgName)},
				{Key: aws.String("hypershift.openshift.io/e2e-efa"), Value: aws.String(hc.Name)},
			},
		}},
	})
	Expect(err).NotTo(HaveOccurred(), "failed to create EFA security group in VPC %s", vpcID)
	s.efaSGID = aws.ToString(createSGOut.GroupId)
	Expect(s.efaSGID).NotTo(BeEmpty(), "created EFA security group ID should not be empty")
	GinkgoWriter.Printf("Created EFA security group %s (%s) in VPC %s\n", sgName, s.efaSGID, vpcID)

	ec2Client, sgID, ctx := s.ec2Client, s.efaSGID, s.ctx
	DeferCleanup(func() {
		deleteEFASecurityGroup(Default, ctx, ec2Client, sgID)
	})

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

	defaultNP := getDefaultNodePool(s.ctx, tc.MgmtClient, hc)
	Expect(defaultNP).NotTo(BeNil(), "default NodePool should exist")

	var twoReplicas int32 = 2
	s.np = buildTestNodePool(defaultNP, "efa", func(pool *hyperv1.NodePool) {
		// The default NodePool may be autoscaled; replicas and autoScaling are mutually
		// exclusive, so clear the inherited autoscaling before pinning two replicas.
		pool.Spec.AutoScaling = nil
		pool.Spec.Replicas = &twoReplicas
		pool.Spec.Arch = hyperv1.ArchitectureAMD64
		pool.Spec.Release.Image = hc.Spec.Release.Image
		pool.Spec.Platform.AWS.InstanceType = instanceType
		pool.Spec.Platform.AWS.NetworkInterfaceType = hyperv1.AWSNetworkInterfaceTypeEFA
		pool.Spec.Platform.AWS.SecurityGroups = append(
			append([]hyperv1.AWSResourceReference(nil), pool.Spec.Platform.AWS.SecurityGroups...),
			hyperv1.AWSResourceReference{ID: &sgID},
		)
	})
	Expect(tc.MgmtClient.Create(s.ctx, s.np)).To(Succeed(), "failed to create EFA NodePool %s", s.np.Name)
	GinkgoWriter.Printf("Created EFA NodePool %s (%s x2)\n", s.np.Name, instanceType)

	mgmtClient, np := tc.MgmtClient, s.np
	DeferCleanup(func() {
		deleteEFANodePool(Default, ctx, mgmtClient, np)
	})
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
			Name: names.SimpleNameGenerator.GenerateName("e2e-aws-efa-"),
			Labels: map[string]string{
				"pod-security.kubernetes.io/enforce": "privileged",
				"pod-security.kubernetes.io/audit":   "privileged",
				"pod-security.kubernetes.io/warn":    "privileged",
			},
		},
	}
	Expect(s.hcClient.Create(s.ctx, testNS)).To(Succeed(), "failed to create EFA test namespace")
	// Deleted in AfterAll: a DeferCleanup registered inside an ordered It would run as soon
	// as that It finishes, before the later traffic/counter specs use these pods.
	s.testNS = testNS.Name

	serverPod := buildEFATestPod(s.testNS, efaServerPodName, s.nodes[0].Name, s.testImage)
	clientPod := buildEFATestPod(s.testNS, efaClientPodName, s.nodes[1].Name, s.testImage)
	Expect(s.hcClient.Create(s.ctx, serverPod)).To(Succeed(), "failed to create EFA server pod")
	Expect(s.hcClient.Create(s.ctx, clientPod)).To(Succeed(), "failed to create EFA client pod")

	Eventually(func(g Gomega) {
		for _, podName := range []string{efaServerPodName, efaClientPodName} {
			p := &corev1.Pod{}
			g.Expect(s.hcClient.Get(s.ctx, crclient.ObjectKey{Namespace: s.testNS, Name: podName}, p)).To(Succeed(),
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
	}).WithContext(s.ctx).
		WithTimeout(5*time.Minute).
		WithPolling(10*time.Second).
		Should(Succeed(), "EFA test pods should become Ready")
}

// RegisterNodePoolAWSEFATests registers the ordered AWS EFA NodePool specs. A single
// 2-node EFA NodePool is provisioned in BeforeAll and shared; each spec verifies one
// stage, and a failure skips the remaining specs.
func RegisterNodePoolAWSEFATests(getTestCtx internal.TestContextGetter) {
	s := &efaTestState{}

	BeforeAll(func() {
		setupEFANodePool(s, getTestCtx())
	})

	// AfterAll runs before the cleanups registered in BeforeAll, so the traffic pods are
	// gone before the NodePool and then the security group are deleted.
	AfterAll(func() {
		if s.testNS == "" {
			return
		}
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: s.testNS}}
		err := s.hcClient.Delete(s.ctx, ns)
		if err != nil && !apierrors.IsNotFound(err) {
			Expect(err).NotTo(HaveOccurred(), "cleanup: failed to delete EFA test namespace %s", s.testNS)
		}
	})

	It("When an EFA NodePool is created, it should reach two Ready nodes", func() {
		Eventually(func(g Gomega) {
			nodeList := &corev1.NodeList{}
			g.Expect(s.hcClient.List(s.ctx, nodeList, crclient.MatchingLabels{hyperv1.NodePoolLabel: s.np.Name})).To(Succeed(),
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
		}).WithContext(s.ctx).
			WithTimeout(20*time.Minute).
			WithPolling(15*time.Second).
			Should(Succeed(), "EFA NodePool %s should reach 2 Ready nodes", s.np.Name)
	})

	It("When EFA nodes are Ready, it should launch EC2 instances with an EFA primary interface and the EFA security group", func() {
		awsMachines, err := listNodePoolAWSMachines(s.ctx, s.tc.MgmtClient, s.tc.ControlPlaneNamespace, s.np)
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
		createEFATestPods(s)

		for _, podName := range []string{efaServerPodName, efaClientPodName} {
			fiInfoOut, err := v2util.RunCommandInPod(s.ctx, s.hcClientset, s.hcRestConfig, s.testNS, podName, efaTestContainerName, "fi_info", "-p", "efa")
			Expect(err).NotTo(HaveOccurred(), "fi_info -p efa failed in pod %s", podName)
			Expect(fiInfoOut).To(ContainSubstring("provider: efa"), "pod %s should discover EFA provider", podName)
			Expect(fiInfoOut).To(ContainSubstring("FI_EP_RDM"), "pod %s should expose EFA RDM (SRD) endpoint", podName)
			Expect(fiInfoOut).To(ContainSubstring("FI_PROTO_EFA"), "pod %s should report FI_PROTO_EFA protocol", podName)
		}
	})

	It("When fi_pingpong runs across the two EFA nodes, it should complete over the efa RDM endpoint", func() {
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

		var clientOut string
		Eventually(func(g Gomega, pollCtx context.Context) {
			// Bound each attempt so a stalled exec stream cannot outlive the polling window.
			attemptCtx, cancelAttempt := context.WithTimeout(pollCtx, 45*time.Second)
			defer cancelAttempt()
			out, runErr := v2util.RunCommandInPod(attemptCtx, s.hcClientset, s.hcRestConfig, s.testNS, efaClientPodName, efaTestContainerName,
				"/bin/sh", "-c", fmt.Sprintf("ulimit -l unlimited && fi_pingpong -p efa -e rdm -I 100 %s", s.serverPodIP))
			g.Expect(runErr).NotTo(HaveOccurred(), "fi_pingpong client failed against %s", s.serverPodIP)
			clientOut = out
		}).WithContext(s.ctx).
			WithTimeout(2*time.Minute).
			WithPolling(5*time.Second).
			Should(Succeed(), "cross-node fi_pingpong -p efa -e rdm should succeed")

		Eventually(serverErrCh).WithTimeout(30*time.Second).Should(Receive(BeNil()),
			"fi_pingpong server on %s should exit cleanly", efaServerPodName)

		GinkgoWriter.Printf("Cross-node EFA SRD fi_pingpong output:\n%s\n", clientOut)
		Expect(clientOut).To(ContainSubstring("MB/sec"), "fi_pingpong output should report throughput table")
		Expect(clientOut).To(ContainSubstring("=100"), "fi_pingpong should acknowledge all 100 iterations")
	})

	It("When fi_pingpong has completed, it should increase the EFA hardware tx_bytes and rx_bytes counters", func() {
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
