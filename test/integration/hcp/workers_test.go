//go:build hcpsim

package hcp

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/controllers/nodepool"
	"github.com/openshift/hypershift/test/integration/internal/hcpsim"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	currentConfigAnnotation  = "hypershift.openshift.io/nodePoolCurrentConfig"
	appliedPayloadAnnotation = "hypershift.openshift.io/nodePoolCurrentConfigVersion"
	rolloutConfigAnnotation  = "hypershift.openshift.io/nodePoolInProgressRolloutConfig"
)

var _ = Describe("[sig-hypershift][Jira:Hypershift][Feature:ImageMirroring] NodePool rollout", Label("hosted-mirrors", "workers"), func() {
	It("replaces a Ready worker when HostedCluster imageContentSources are removed", func(ctx SpecContext) {
		sources := []hyperv1.ImageContentSource{{
			Source: "source.example.invalid/workers", Mirrors: []string{"mirror.example.invalid/workers"},
		}}
		hc := hostedClusterFixture()
		hc.Spec.ImageContentSources = sources
		hc.Spec.Capabilities = &hyperv1.Capabilities{Disabled: []hyperv1.OptionalCapability{hyperv1.NodeTuningCapability}}
		const role = "arn:aws:iam::123456789012:role/simulator"
		hc.Spec.Platform = hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform, AWS: &hyperv1.AWSPlatformSpec{
			Region: "eu-west-1", RolesRef: hyperv1.AWSRolesRef{IngressARN: role, ImageRegistryARN: role,
				StorageARN: role, NetworkARN: role, KubeCloudControllerARN: role, NodePoolManagementARN: role, ControlPlaneOperatorARN: role},
		}}
		env, demo := startScenario(ctx, workerRollout(hc))
		management, guest := env.Management, env.Guest
		expectMirrors(ctx, env, sources)
		capi := env.CAPI
		machineView := managementView("-n", env.ControlPlaneNamespace, "get", "machinedeployment,machineset,machine", "-o", "wide")
		nodeView := guestView("get", "nodes", "-o", "wide")
		demo.checkpoint(ctx, "Worker profile: CAPI subprocess started",
			fmt.Sprintf("Ginkgo started CAPI core against management. There is no NodePool or guest Node yet. Press Enter to create the NodePool and let its controllers provision the first worker.\n  Inspect: ps -p %d -o pid,ppid,command\n  Follow CAPI logs: tail -f %q", capi.PID, capi.LogPath),
			managementView("-n", env.ControlPlaneNamespace, "get", "cluster"), nodeView)

		pool := &hyperv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{Name: "workers", Namespace: env.Namespace},
			Spec: hyperv1.NodePoolSpec{ClusterName: hc.Name, Release: hc.Spec.Release, Arch: "amd64", Replicas: ptr.To[int32](1),
				Platform: hyperv1.NodePoolPlatform{Type: hyperv1.AWSPlatform, AWS: &hyperv1.AWSNodePoolPlatform{
					InstanceType: "m5.large", AMI: "ami-0a1b2c3d4e5f67890", Subnet: hyperv1.AWSResourceReference{ID: ptr.To("subnet-0a1b2c3d4e5f67890")},
				}},
				Management: hyperv1.NodePoolManagement{UpgradeType: hyperv1.UpgradeTypeReplace, Replace: &hyperv1.ReplaceUpgrade{
					Strategy:      hyperv1.UpgradeStrategyRollingUpdate,
					RollingUpdate: &hyperv1.RollingUpdate{MaxSurge: ptr.To(intstr.FromInt32(1)), MaxUnavailable: ptr.To(intstr.FromInt32(0))},
				}},
			},
		}
		Expect(management.Create(ctx, pool)).To(Succeed(), "create the original NodePool")
		original := waitForMachine(ctx, env, "")
		originalProviderID, err := env.ProvisionMachine(ctx, original)
		Expect(err).NotTo(HaveOccurred())
		Expect(env.RegisterWorker(ctx, original.Name, originalProviderID)).To(Succeed())
		waitForMachineHealthy(ctx, management, original)
		originalBootstrap := ptr.Deref(original.Spec.Bootstrap.DataSecretName, "")
		Expect(originalBootstrap).NotTo(BeEmpty())
		completedRollout := waitForRolloutConfig(ctx, management, pool, "", originalBootstrap)
		demo.checkpoint(ctx, "Worker rollout: original worker is ready",
			fmt.Sprintf("NodePool wrote %s; the fixture registered %s in the guest and CAPI linked it.", originalBootstrap, original.Name), machineView, nodeView)

		By("removing HostedCluster imageContentSources without changing the release or NodePool spec")
		updateHostedCluster(ctx, env, func(hc *hyperv1.HostedCluster) { hc.Spec.ImageContentSources = nil })
		expectMirrorRemoval(ctx, env)
		replacement := waitForMachine(ctx, env, original.Name)
		newBootstrap := ptr.Deref(replacement.Spec.Bootstrap.DataSecretName, "")
		Expect(newBootstrap).NotTo(Or(BeEmpty(), Equal(originalBootstrap)))
		Expect(replacement.Spec.Version).To(Equal(original.Spec.Version))
		replacementProviderID, err := env.ProvisionMachine(ctx, replacement)
		Expect(err).NotTo(HaveOccurred())

		By("observing that CAPI cannot complete the rollout before the new Node registers")
		Eventually(func(g Gomega, ctx context.Context) {
			current := &capiv1.Machine{}
			g.Expect(management.Get(ctx, client.ObjectKeyFromObject(replacement), current)).To(Succeed())
			g.Expect(current.Spec.ProviderID).To(Equal(replacementProviderID))
			health := meta.FindStatusCondition(current.Status.Conditions, capiv1.MachineNodeHealthyCondition)
			g.Expect(health).NotTo(BeNil())
			g.Expect(health.Status).NotTo(Equal(metav1.ConditionTrue))
			g.Expect(current.Status.NodeRef.Name).To(BeEmpty())
		}).WithContext(ctx).WithTimeout(hcpsim.EventuallyTimeout).Should(Succeed())
		stillServing := &corev1.Node{}
		Expect(guest.Get(ctx, client.ObjectKey{Name: original.Name}, stillServing)).To(Succeed())
		Expect(stillServing.Status.Conditions).To(ContainElement(And(
			HaveField("Type", corev1.NodeReady), HaveField("Status", corev1.ConditionTrue),
		)))
		currentPool := &hyperv1.NodePool{}
		Eventually(func(g Gomega, ctx context.Context) {
			g.Expect(management.Get(ctx, client.ObjectKeyFromObject(pool), currentPool)).To(Succeed())
			g.Expect(currentPool.Annotations[rolloutConfigAnnotation]).NotTo(BeEmpty(), "NodePool must observe the new rollout")
		}).WithContext(ctx).WithTimeout(hcpsim.EventuallyTimeout).Should(Succeed())
		Consistently(func(g Gomega, ctx context.Context) {
			current := &capiv1.Machine{}
			g.Expect(management.Get(ctx, client.ObjectKeyFromObject(original), current)).To(Succeed())
			g.Expect(current.DeletionTimestamp.IsZero()).To(BeTrue(), "original Machine must not start deleting")
			g.Expect(management.Get(ctx, client.ObjectKeyFromObject(pool), currentPool)).To(Succeed())
			g.Expect(currentPool.Annotations[currentConfigAnnotation]).To(Equal(completedRollout))
		}).WithContext(ctx).WithTimeout(2 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())
		demo.checkpoint(ctx, "Worker rollout: replacement Machine has no Node yet",
			fmt.Sprintf("Removing HostedCluster.spec.imageContentSources changed the NodePool bootstrap Secret reference from %s to %s. CAPI created %s, but its Node has not registered, so the original worker is still Ready.", originalBootstrap, newBootstrap, replacement.Name),
			absentConfigView(env), guestView("get", "imagedigestmirrorset", "cluster", "-o", "yaml"), machineView, nodeView)

		By("registering the replacement and letting CAPI complete the rollout")
		Expect(env.RegisterWorker(ctx, replacement.Name, replacementProviderID)).To(Succeed(), "register replacement Node %s", replacement.Name)
		waitForMachineHealthy(ctx, management, replacement)
		Eventually(func(g Gomega, ctx context.Context) {
			g.Expect(apierrors.IsNotFound(management.Get(ctx, client.ObjectKeyFromObject(original), &capiv1.Machine{}))).To(BeTrue(), "old Machine still exists")
			g.Expect(apierrors.IsNotFound(guest.Get(ctx, client.ObjectKey{Name: original.Name}, &corev1.Node{}))).To(BeTrue(), "old Node still exists")
		}).WithContext(ctx).WithTimeout(50 * time.Second).Should(Succeed())
		newRollout := waitForRolloutConfig(ctx, management, pool, completedRollout, newBootstrap)
		demo.checkpoint(ctx, "Worker rollout: replacement is ready and the old worker is gone",
			fmt.Sprintf("CAPI linked %s, calculated NodeHealthy and removed %s. NodePool recorded %s as completed.", replacement.Name, original.Name, newRollout), machineView, nodeView)
		GinkgoWriter.Printf("CAPI replaced %s with %s; bootstrap changed from %s to %s\n", original.Name, replacement.Name, originalBootstrap, newBootstrap)
	}, SpecTimeout(workerSpecTimeout(activeRun.demo)))
})

func workerSpecTimeout(demo bool) time.Duration {
	if demo {
		// Demo checkpoints wait for the operator. Individual convergence checks
		// retain their own deadlines.
		return 0
	}
	return 3 * time.Minute
}

func waitForMachine(ctx context.Context, env *hcpsim.Environment, previous string) *capiv1.Machine {
	GinkgoHelper()
	var selected *capiv1.Machine
	Eventually(func(g Gomega, ctx context.Context) {
		machines := &capiv1.MachineList{}
		g.Expect(env.Management.List(ctx, machines, client.InNamespace(env.ControlPlaneNamespace))).To(Succeed())
		for i := range machines.Items {
			machine := &machines.Items[i]
			if machine.Name != previous && machine.DeletionTimestamp.IsZero() {
				selected = machine
				return
			}
		}
		g.Expect(selected).NotTo(BeNil(), "CAPI has not created the expected Machine")
	}).WithContext(ctx).WithTimeout(45 * time.Second).Should(Succeed())
	return selected
}

func waitForMachineHealthy(ctx context.Context, management client.Client, machine *capiv1.Machine) {
	GinkgoHelper()
	Eventually(func(g Gomega, ctx context.Context) {
		current := &capiv1.Machine{}
		g.Expect(management.Get(ctx, client.ObjectKeyFromObject(machine), current)).To(Succeed())
		g.Expect(current.Status.NodeRef.Name).To(Equal(machine.Name), "CAPI conditions: %+v", current.Status.Conditions)
		g.Expect(meta.IsStatusConditionTrue(current.Status.Conditions, capiv1.MachineNodeHealthyCondition)).To(BeTrue(), "CAPI conditions: %+v", current.Status.Conditions)
	}).WithContext(ctx).WithTimeout(40 * time.Second).Should(Succeed())
}

func waitForRolloutConfig(ctx context.Context, management client.Client, pool *hyperv1.NodePool, previous, bootstrapSecret string) string {
	GinkgoHelper()
	payloadHash, found := strings.CutPrefix(bootstrapSecret, nodepool.UserDataSecrePrefix+"-"+pool.Name+"-")
	Expect(found).To(BeTrue(), "bootstrap Secret %s must belong to NodePool %s", bootstrapSecret, pool.Name)
	Expect(payloadHash).NotTo(BeEmpty(), "bootstrap Secret %s must contain a payload hash", bootstrapSecret)
	var hash string
	Eventually(func(g Gomega, ctx context.Context) {
		current := &hyperv1.NodePool{}
		g.Expect(management.Get(ctx, client.ObjectKeyFromObject(pool), current)).To(Succeed())
		hash = current.Annotations[currentConfigAnnotation]
		g.Expect(hash).NotTo(Or(BeEmpty(), Equal(previous)), "pool conditions: %+v", current.Status.Conditions)
		g.Expect(current.Annotations).To(HaveKeyWithValue(appliedPayloadAnnotation, payloadHash), "NodePool %s must record the payload from bootstrap Secret %s", pool.Name, bootstrapSecret)
		for conditionType, status := range map[string]corev1.ConditionStatus{
			hyperv1.NodePoolUpdatingConfigConditionType:  corev1.ConditionFalse,
			hyperv1.NodePoolAllNodesHealthyConditionType: corev1.ConditionTrue,
		} {
			condition := nodepool.FindStatusCondition(current.Status.Conditions, conditionType)
			g.Expect(condition).NotTo(BeNil(), "missing %s", conditionType)
			g.Expect(condition.Status).To(Equal(status), "%+v", condition)
		}
	}).WithContext(ctx).WithTimeout(40 * time.Second).Should(Succeed())
	return hash
}
