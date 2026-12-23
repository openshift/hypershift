//go:build e2ev2

package tests

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/test/e2e/v2/internal"

	configv1 "github.com/openshift/api/config/v1"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// RegisterRegistryOverridesUpgradeTests registers the checks of a HostedCluster
// created and upgraded under the HyperShift operator --registry-overrides
// (CNTRLPLANE-3931). They only read state, on the cluster the control plane
// upgrade spec has just upgraded from the previous release to
// E2E_LATEST_RELEASE_IMAGE: the job mirrors both releases and configures the
// operator before creating the cluster, and passes the overrides in
// E2E_REGISTRY_OVERRIDES. When that input is unset or empty the specs skip;
// once it is set, a missing upgrade record fails them.
func RegisterRegistryOverridesUpgradeTests(getTestCtx internal.TestContextGetter) {
	var (
		tc       *internal.TestContext
		hc       *hyperv1.HostedCluster
		expected map[string]string
		target   string
		upgrade  *registryOverridesUpgrade
	)

	BeforeEach(func() {
		tc = getTestCtx()
		Expect(tc).NotTo(BeNil(), "test context must be initialized")
		var err error
		hc, err = tc.GetHostedCluster()
		Expect(err).NotTo(HaveOccurred(), "read HC %s/%s", tc.ClusterNamespace, tc.ClusterName)
		Expect(hc).NotTo(BeNil(), "HC %s/%s", tc.ClusterNamespace, tc.ClusterName)
		var configured bool
		expected, configured, err = registryOverridesInput(internal.GetEnvVarValue(registryOverridesInputEnv))
		Expect(err).NotTo(HaveOccurred(), "registry overrides input")
		if !configured {
			Skip(registryOverridesInputEnv + " is unset or empty: the job configured no registry overrides")
		}
		Expect(tc.ControlPlaneNamespace).NotTo(BeEmpty(), "HC %s/%s must have a control plane namespace", hc.Namespace, hc.Name)
		target = internal.GetEnvVarValue(registryOverridesUpgradeTargetEnv)
		upgrade, err = registryOverridesUpgradeRecord(hc, target, expected)
		Expect(err).NotTo(HaveOccurred(), "HC %s/%s upgrade record: the control plane upgrade spec must run first on this cluster", hc.Namespace, hc.Name)
	})

	// readOperator returns the HyperShift operator Deployment, failing when it
	// doesn't run with the expected overrides, and its image.
	readOperator := func() (*appsv1.Deployment, string) {
		GinkgoHelper()
		key := crclient.ObjectKey{Namespace: registryOverridesHONamespace, Name: registryOverridesHOName}
		deployment := &appsv1.Deployment{}
		Expect(tc.MgmtClient.Get(tc.Context, key, deployment)).To(Succeed(), "read HyperShift operator Deployment %s", key)
		overrides, found, image, err := registryOverridesOperatorState(deployment)
		Expect(err).NotTo(HaveOccurred(), "HyperShift operator Deployment %s", key)
		Expect(found).To(BeTrue(), "HyperShift operator Deployment %s must run with %s", key, registryOverridesFlag)
		Expect(registryOverridesFormatArg(overrides)).To(Equal(registryOverridesFormatArg(expected)),
			"HyperShift operator Deployment %s %s must match %s", key, registryOverridesFlag, registryOverridesInputEnv)
		return deployment, image
	}

	// The cluster reached the previous release before the upgrade (the
	// version history entry is Completed) and was created after the operator
	// ReplicaSet that carries the overrides.
	It("should create the HostedCluster under the operator overrides and reach the previous release", func() {
		operator, _ := readOperator()
		replicaSets := &appsv1.ReplicaSetList{}
		Expect(tc.MgmtClient.List(tc.Context, replicaSets, crclient.InNamespace(operator.Namespace))).To(Succeed(), "list ReplicaSets in %s", operator.Namespace)
		current, err := registryOverridesCurrentReplicaSet(operator, replicaSets.Items)
		Expect(err).NotTo(HaveOccurred(), "current HyperShift operator ReplicaSet")
		done, reason := registryOverridesCheckCreatedAfterOperator(hc, current)
		Expect(done).To(BeTrue(), reason)
	})

	// The upgrade record (BeforeEach) and the conditions come from the same
	// read of the HostedCluster.
	It("should complete the upgrade to the latest release and run every control plane workload from the mirror", func() {
		_, hoImage := readOperator()
		Expect(registryOverridesReleaseImageMatches(hc.Status.ControlPlaneVersion.Desired.Image, target, expected)).To(BeTrue(),
			"HC %s/%s control plane desired release is %s, want %s or its mirror reference", hc.Namespace, hc.Name, hc.Status.ControlPlaneVersion.Desired.Image, target)
		Expect(hc.Status.ControlPlaneVersion.History).NotTo(BeEmpty(), "HC %s/%s control plane version history", hc.Namespace, hc.Name)
		Expect(hc.Status.ControlPlaneVersion.History[0].State).To(Equal(configv1.CompletedUpdate), "HC %s/%s control plane upgrade to %s", hc.Namespace, hc.Name, target)
		Expect(hc.Status.Conditions).To(ContainElement(And(
			HaveField("Type", string(hyperv1.HostedClusterAvailable)),
			HaveField("Status", BeEquivalentTo(corev1.ConditionTrue)),
		)), "HC %s/%s must be Available after the upgrade", hc.Namespace, hc.Name)

		deployments := &appsv1.DeploymentList{}
		Expect(tc.MgmtClient.List(tc.Context, deployments, crclient.InNamespace(tc.ControlPlaneNamespace))).To(Succeed(), "list Deployments in %s", tc.ControlPlaneNamespace)
		statefulSets := &appsv1.StatefulSetList{}
		Expect(tc.MgmtClient.List(tc.Context, statefulSets, crclient.InNamespace(tc.ControlPlaneNamespace))).To(Succeed(), "list StatefulSets in %s", tc.ControlPlaneNamespace)
		cronJobs := &batchv1.CronJobList{}
		Expect(tc.MgmtClient.List(tc.Context, cronJobs, crclient.InNamespace(tc.ControlPlaneNamespace))).To(Succeed(), "list CronJobs in %s", tc.ControlPlaneNamespace)
		done, reason, err := registryOverridesCheckImages(deployments.Items, statefulSets.Items, cronJobs.Items, expected, hoImage, registryOverridesMandatoryWorkloads)
		Expect(err).NotTo(HaveOccurred(), "check control plane workloads in %s", tc.ControlPlaneNamespace)
		Expect(done).To(BeTrue(), reason)
	})

	// The target release starts with an overridden source and no management
	// cluster IDMS/ICSP mirror applies to it, so the operator is configured to
	// rewrite its lookup to the override mirror (as for the current release in
	// the registry overrides specs, this checks the configuration, not which
	// registry served the lookup). The cluster version operator records the
	// release it runs, which the control plane operator resolved through the
	// overrides: both version history entries must be on the mirror, the
	// previous one since the cluster was created at that release. The operator
	// pod template, which carries the overrides, is older than the cluster
	// (first spec), so the overrides didn't change in between.
	It("should cover the target release with the overrides and run both releases from the mirror", func() {
		cpoKey := crclient.ObjectKey{Namespace: tc.ControlPlaneNamespace, Name: "control-plane-operator"}
		cpo := &appsv1.Deployment{}
		Expect(tc.MgmtClient.Get(tc.Context, cpoKey, cpo)).To(Succeed(), "read Deployment %s", cpoKey)
		at := registryOverridesAtRelease(hc, target)
		done, reason := registryOverridesCheckReleaseCovered(at, expected)
		Expect(done).To(BeTrue(), reason)
		done, reason, err := registryOverridesCheckNoPolicyMirror(at, cpo)
		Expect(err).NotTo(HaveOccurred(), "check management cluster mirrors on Deployment %s", cpoKey)
		Expect(done).To(BeTrue(), reason)
		for _, image := range []string{upgrade.From, upgrade.To} {
			Expect(registryOverridesImageOnMirror(image, expected)).To(BeTrue(),
				"HC %s/%s version history release %s must be on a mirror repository of %s", hc.Namespace, hc.Name, image, registryOverridesInputEnv)
		}
	})

	// Kubelet events are kept for the event TTL of the cluster (3h for hosted
	// clusters, including the nested management cluster), which covers the
	// upgrade. Current container statuses are checked too, so a failure that
	// is still going on is reported even without its event. A failure counts
	// only for an image on the mirror, taken from the failing container or from
	// the event message, so pulls from other registries don't count and events
	// about guest pods replaced since then do.
	It("should not fail any image pull from the mirror since the upgrade started", func() {
		started := upgrade.Started
		pods := &corev1.PodList{}
		Expect(tc.MgmtClient.List(tc.Context, pods, crclient.InNamespace(tc.ControlPlaneNamespace))).To(Succeed(), "list pods in %s", tc.ControlPlaneNamespace)
		events := &corev1.EventList{}
		Expect(tc.MgmtClient.List(tc.Context, events, crclient.InNamespace(tc.ControlPlaneNamespace))).To(Succeed(), "list events in %s", tc.ControlPlaneNamespace)
		failures := append(registryOverridesPullFailures(pods.Items, expected), registryOverridesPullFailureEvents(events.Items, started, expected)...)

		hostedClient, err := tc.GetHostedClusterClient(hc)
		Expect(err).NotTo(HaveOccurred(), "HC %s/%s client", hc.Namespace, hc.Name)
		guestPods := &corev1.PodList{}
		Expect(hostedClient.List(tc.Context, guestPods)).To(Succeed(), "list hosted cluster pods")
		guestEvents := &corev1.EventList{}
		Expect(hostedClient.List(tc.Context, guestEvents)).To(Succeed(), "list hosted cluster events")
		failures = append(failures, registryOverridesPullFailures(guestPods.Items, expected)...)
		failures = append(failures, registryOverridesPullFailureEvents(guestEvents.Items, started, expected)...)

		Expect(failures).To(BeEmpty(), "HC %s/%s must have no image pull failure since the upgrade started at %s", hc.Namespace, hc.Name, started.UTC().Format(time.RFC3339))
	})
}

var _ = Describe("[sig-hypershift][Jira:Hypershift][Feature:RegistryOverrides] Registry Overrides Upgrade", Label("registry-overrides-upgrade", internal.InformingLabel), func() {
	RegisterRegistryOverridesUpgradeTests(internal.GetTestContext)
})
