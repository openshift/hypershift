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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/podspec"
	"github.com/openshift/hypershift/test/e2e/v2/internal"
	v2util "github.com/openshift/hypershift/test/e2e/v2/util"

	appsv1 "k8s.io/api/apps/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// autoscalerDeploymentName is the cluster-autoscaler Deployment, and also the name of its only
	// container, in the control plane namespace. The control plane operator creates it for every
	// hosted control plane unless machine management is disabled, and renders its arguments even
	// while it is scaled to zero. It only runs a pod while at least one NodePool has autoScaling
	// set; otherwise the HyperShift operator marks the HostedControlPlane with
	// hypershift.openshift.io/disable-cluster-autoscaler and the Deployment has zero replicas.
	autoscalerDeploymentName = "cluster-autoscaler"

	// autoscalerRolloutTimeout bounds the wait for the control plane operator to render new
	// arguments and for the autoscaler to come back ready on them.
	autoscalerRolloutTimeout = 10 * time.Minute

	// autoscalerPollInterval is the polling interval for the autoscaler Deployment.
	autoscalerPollInterval = 10 * time.Second
)

// autoscalerFlagsBaseline is what the cluster-autoscaler is run with when none of the
// HostedClusterAutoscalerConfiguration-gated fields are set. These three flags are rendered exactly
// once on every hosted control plane and keep HyperShift's historical behavior.
var autoscalerFlagsBaseline = []string{
	"--skip-nodes-with-local-storage=false",
	"--balance-similar-node-groups=true",
	"--v=4",
}

// autoscalerFlagsGatedOnlyWhenSet are flags that are only rendered when the matching gated field
// is set. Their absence from the baseline is what proves an unset field changes nothing.
var autoscalerFlagsGatedOnlyWhenSet = []string{
	"--cores-total",
	"--memory-total",
	"--gpu-total",
	"--cordon-node-before-terminating",
	"--new-pod-scale-up-delay",
	"--ignore-daemonsets-utilization",
}

// autoscalerFlagsFullyConfigured is what fullyConfiguredAutoscaling is expected to render.
var autoscalerFlagsFullyConfigured = []string{
	"--skip-nodes-with-local-storage=true",
	"--balance-similar-node-groups=false",
	"--ignore-daemonsets-utilization=true",
	"--cores-total=2:1000",
	"--memory-total=8:4000",
	"--gpu-total=nvidia-tesla-t4:0:8",
	"--v=6",
	"--new-pod-scale-up-delay=30s",
	"--cordon-node-before-terminating=false",
	"--scale-down-enabled=true",
	"--scale-down-delay-after-delete=60s",
}

// autoscalerFlagsChanged is what changedAutoscaling is expected to render once it has been applied
// on top of fullyConfiguredAutoscaling.
var autoscalerFlagsChanged = []string{
	"--skip-nodes-with-local-storage=false",
	"--balance-similar-node-groups=true",
	"--ignore-daemonsets-utilization=false",
	"--cores-total=2:2000",
	"--memory-total=8:4000",
	"--v=2",
	"--new-pod-scale-up-delay=60s",
	"--cordon-node-before-terminating=true",
	"--scale-down-enabled=true",
	"--scale-down-delay-after-delete=60s",
}

// autoscalerFlagsRemovedByChange are flags fullyConfiguredAutoscaling rendered that
// changedAutoscaling stops rendering.
var autoscalerFlagsRemovedByChange = []string{
	"--gpu-total",
}

func RegisterHostedClusterAutoscalerFlagsTests(getTestCtx internal.TestContextGetter) {
	AutoscalerFlagsTest(getTestCtx)
}

// hostedClusterCRDHasField reports whether the installed HostedCluster CRD exposes the field at
// path below the root of its served schema. Fields behind a management cluster feature gate are
// only present in the TechPreviewNoUpgrade CRD variant. On a Default management cluster the API
// server silently prunes them from any write, which would otherwise leave these specs waiting for
// a rendering that can never happen.
func hostedClusterCRDHasField(tc *internal.TestContext, path ...string) (bool, error) {
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := tc.MgmtClient.Get(tc.Context, crclient.ObjectKey{Name: hostedClusterCRDName}, crd); err != nil {
		return false, fmt.Errorf("failed to get %s CRD: %w", hostedClusterCRDName, err)
	}

	for _, version := range crd.Spec.Versions {
		if version.Name != hyperv1.GroupVersion.Version || version.Schema == nil || version.Schema.OpenAPIV3Schema == nil {
			continue
		}

		schema := version.Schema.OpenAPIV3Schema
		for _, field := range path {
			next, ok := schema.Properties[field]
			if !ok {
				return false, nil
			}
			schema = &next
		}
		return true, nil
	}

	return false, fmt.Errorf("%s CRD does not serve version %s", hostedClusterCRDName, hyperv1.GroupVersion.Version)
}

// autoscalingUsesGatedFields reports whether any field behind HostedClusterAutoscalerConfiguration
// is already set. The specs assume a cluster that has not opted in, so they skip rather than
// overwrite someone else's configuration.
func autoscalingUsesGatedFields(a hyperv1.ClusterAutoscaling) bool {
	if a.ResourceLimits.Cores != (hyperv1.ResourceRange{}) ||
		a.ResourceLimits.Memory != (hyperv1.ResourceRange{}) ||
		len(a.ResourceLimits.GPUs) > 0 {
		return true
	}
	if a.ScaleUp != (hyperv1.ScaleUpConfig{}) || a.LogLevel != "" {
		return true
	}
	return a.ScaleDown != nil &&
		(a.ScaleDown.NodeTerminationPolicy != "" ||
			a.ScaleDown.NodesWithLocalStoragePolicy != "" ||
			a.ScaleDown.DaemonSetUtilization != "")
}

// fullyConfiguredAutoscaling sets every gated field. The scale down delay satisfies the CEL rule
// that requires delayAfterDeleteSeconds >= 60 alongside a positive resource minimum.
func fullyConfiguredAutoscaling(a *hyperv1.ClusterAutoscaling) {
	a.Scaling = hyperv1.ScaleUpAndScaleDown
	if a.ScaleDown == nil {
		a.ScaleDown = &hyperv1.ScaleDownConfig{}
	}
	a.ScaleDown.DelayAfterDeleteSeconds = ptr.To[int32](60)
	a.ScaleDown.NodeTerminationPolicy = hyperv1.NodeTerminationPolicyDoNotCordon
	a.ScaleDown.NodesWithLocalStoragePolicy = hyperv1.NodesWithLocalStorageSkip
	a.ScaleDown.DaemonSetUtilization = hyperv1.DaemonSetUtilizationExclude
	a.ScaleUp = hyperv1.ScaleUpConfig{
		NewPodScaleUpDelaySeconds: ptr.To[int32](30),
		SimilarNodePoolsBalancing: hyperv1.SimilarNodePoolsBalancingDoNotBalance,
	}
	a.ResourceLimits = hyperv1.ResourceLimits{
		Cores:  hyperv1.ResourceRange{Min: ptr.To[int32](2), Max: 1000},
		Memory: hyperv1.ResourceRange{Min: ptr.To[int32](8), Max: 4000},
		GPUs: []hyperv1.GPULimit{
			{Type: "nvidia-tesla-t4", Min: ptr.To[int32](0), Max: ptr.To[int32](8)},
		},
	}
	a.LogLevel = hyperv1.Trace
}

// changedAutoscaling changes some of the fields fullyConfiguredAutoscaling set, flips others, and
// removes one, so that a rollout has to both add and drop arguments.
func changedAutoscaling(a *hyperv1.ClusterAutoscaling) {
	a.ScaleDown.NodeTerminationPolicy = hyperv1.NodeTerminationPolicyCordon
	a.ScaleDown.NodesWithLocalStoragePolicy = hyperv1.NodesWithLocalStorageDelete
	a.ScaleDown.DaemonSetUtilization = hyperv1.DaemonSetUtilizationInclude
	a.ScaleUp.NewPodScaleUpDelaySeconds = ptr.To[int32](60)
	a.ScaleUp.SimilarNodePoolsBalancing = hyperv1.SimilarNodePoolsBalancingBalance
	a.ResourceLimits.Cores.Max = 2000
	a.ResourceLimits.GPUs = nil
	a.LogLevel = hyperv1.Normal
}

// autoscalerDeployment reads the cluster-autoscaler Deployment from the control plane namespace.
func autoscalerDeployment(tc *internal.TestContext) (*appsv1.Deployment, error) {
	deployment := &appsv1.Deployment{}
	key := crclient.ObjectKey{Namespace: tc.ControlPlaneNamespace, Name: autoscalerDeploymentName}
	if err := tc.MgmtClient.Get(tc.Context, key, deployment); err != nil {
		return nil, fmt.Errorf("failed to get the %s deployment: %w", autoscalerDeploymentName, err)
	}
	return deployment, nil
}

// autoscalerArgs returns the arguments of the cluster-autoscaler container.
func autoscalerArgs(deployment *appsv1.Deployment) ([]string, error) {
	for _, container := range deployment.Spec.Template.Spec.Containers {
		if container.Name == autoscalerDeploymentName {
			return container.Args, nil
		}
	}
	return nil, fmt.Errorf("%s deployment has no %s container", autoscalerDeploymentName, autoscalerDeploymentName)
}

// expectAutoscalerArgs asserts that args carries each wanted flag exactly once with the wanted
// value, and carries none of the flags named in absent. A flag is matched by name, so a rendering
// of the same flag with a different value, or a duplicate, is a failure rather than a pass.
func expectAutoscalerArgs(g Gomega, args, want, absent []string) {
	GinkgoHelper()
	for _, arg := range want {
		name, _, found := strings.Cut(arg, "=")
		g.Expect(found).To(BeTrue(), "test bug: wanted argument %q has no value", arg)
		var rendered []string
		for _, got := range args {
			if strings.HasPrefix(got, name+"=") {
				rendered = append(rendered, got)
			}
		}
		g.Expect(rendered).To(Equal([]string{arg}),
			"autoscaler should render %s exactly once as %q; all arguments: %v", name, arg, args)
	}
	for _, name := range absent {
		for _, got := range args {
			g.Expect(got).NotTo(HavePrefix(name),
				"autoscaler should not render %s; all arguments: %v", name, args)
		}
	}
}

// waitForAutoscalerFlags waits for the control plane operator to render the wanted arguments into
// the cluster-autoscaler Deployment and for that Deployment to be ready on them. Readiness is what
// proves the autoscaler binary accepted the flags: one it rejects exits at startup, so the new pod
// never becomes available.
func waitForAutoscalerFlags(tc *internal.TestContext, want, absent []string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		deployment, err := autoscalerDeployment(tc)
		g.Expect(err).NotTo(HaveOccurred(), "failed to read the %s deployment", autoscalerDeploymentName)

		args, err := autoscalerArgs(deployment)
		g.Expect(err).NotTo(HaveOccurred(), "failed to read the arguments of the %s container", autoscalerDeploymentName)
		expectAutoscalerArgs(g, args, want, absent)

		// A Deployment scaled to zero is trivially ready, which would prove nothing about the flags.
		g.Expect(ptr.Deref(deployment.Spec.Replicas, 0)).To(BeNumerically(">=", 1),
			"%s deployment should run at least one replica; is a NodePool autoscaling?", autoscalerDeploymentName)
		g.Expect(podspec.IsDeploymentReady(tc.Context, deployment)).To(BeTrue(),
			"%s deployment should be ready on the rendered arguments; status: %+v", autoscalerDeploymentName, deployment.Status)
	}).WithContext(tc.Context).WithTimeout(autoscalerRolloutTimeout).WithPolling(autoscalerPollInterval).Should(Succeed(),
		"the %s deployment should roll out and become ready on the configured arguments", autoscalerDeploymentName)
}

// patchAutoscaling applies mutate to hc.Spec.Autoscaling and sends only the resulting difference.
func patchAutoscaling(tc *internal.TestContext, hc *hyperv1.HostedCluster, mutate func(*hyperv1.ClusterAutoscaling)) {
	GinkgoHelper()
	before := hc.DeepCopy()
	mutate(&hc.Spec.Autoscaling)
	Expect(tc.MgmtClient.Patch(tc.Context, hc, crclient.MergeFrom(before))).To(Succeed(),
		"failed to patch spec.autoscaling on the HostedCluster")
}

// restoreAutoscaling returns spec.autoscaling to original and waits for the autoscaler to be back on
// the baseline arguments. It does nothing when the cluster is already there, so a spec that
// restored explicitly is not charged for a second rollout in cleanup.
func restoreAutoscaling(tc *internal.TestContext, original *hyperv1.HostedCluster) {
	GinkgoHelper()
	current := &hyperv1.HostedCluster{}
	Expect(tc.MgmtClient.Get(tc.Context, crclient.ObjectKeyFromObject(original), current)).To(Succeed(),
		"failed to re-read the HostedCluster to restore spec.autoscaling")
	if equality.Semantic.DeepEqual(current.Spec.Autoscaling, original.Spec.Autoscaling) {
		return
	}

	patchAutoscaling(tc, current, func(a *hyperv1.ClusterAutoscaling) {
		*a = *original.Spec.Autoscaling.DeepCopy()
	})
	waitForAutoscalerFlags(tc, autoscalerFlagsBaseline, autoscalerFlagsGatedOnlyWhenSet)
}

// nodePoolToPin chooses how to make the HyperShift operator run the cluster-autoscaler for
// clusterName. If one of its active NodePools already autoscales, the autoscaler is already running
// and alreadyAutoscaling is true. Otherwise it returns the first active NodePool with a fixed,
// positive replica count, which can be pinned at that count without adding or removing nodes. It
// returns nil when there is no such NodePool.
func nodePoolToPin(pools []hyperv1.NodePool, clusterName string) (pool *hyperv1.NodePool, alreadyAutoscaling bool) {
	for i := range pools {
		np := &pools[i]
		if np.Spec.ClusterName != clusterName || !np.DeletionTimestamp.IsZero() {
			continue
		}
		if np.Spec.AutoScaling != nil {
			return nil, true
		}
		if pool == nil && ptr.Deref(np.Spec.Replicas, 0) >= 1 {
			pool = np
		}
	}
	return pool, false
}

// ensureAutoscalerRuns makes sure at least one NodePool of hc has autoScaling set, so the
// HyperShift operator stops scaling the cluster-autoscaler to zero and its readiness means
// something. If none does, it switches one NodePool from replicas: N to autoScaling min = max = N,
// which leaves the nodes as they are, and registers a cleanup that switches it back. Register it
// before the cleanup that restores spec.autoscaling: cleanups run last-in first-out, and that
// restore waits for the autoscaler to be ready again.
func ensureAutoscalerRuns(tc *internal.TestContext, hc *hyperv1.HostedCluster) {
	GinkgoHelper()
	pools := &hyperv1.NodePoolList{}
	Expect(tc.MgmtClient.List(tc.Context, pools, crclient.InNamespace(hc.Namespace))).To(Succeed(),
		"failed to list NodePools in %s", hc.Namespace)

	pool, alreadyAutoscaling := nodePoolToPin(pools.Items, hc.Name)
	if alreadyAutoscaling {
		return
	}
	if pool == nil {
		Skip("HostedCluster has no NodePool with autoScaling or with at least one fixed replica, so " +
			"its cluster-autoscaler cannot be run without adding nodes")
	}

	key := crclient.ObjectKeyFromObject(pool)
	replicas := *pool.Spec.Replicas
	By(fmt.Sprintf("pinning NodePool %s at %d replicas with autoScaling so the cluster-autoscaler runs", key, replicas))
	DeferCleanup(func() {
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			np := &hyperv1.NodePool{}
			if err := tc.MgmtClient.Get(tc.Context, key, np); err != nil {
				return err
			}
			if np.Spec.AutoScaling == nil {
				return nil
			}
			original := np.DeepCopy()
			np.Spec.AutoScaling = nil
			np.Spec.Replicas = ptr.To(replicas)
			return tc.MgmtClient.Patch(tc.Context, np, crclient.MergeFromWithOptions(original, crclient.MergeFromWithOptimisticLock{}))
		})
		if apierrors.IsNotFound(err) {
			return
		}
		Expect(err).NotTo(HaveOccurred(), "failed to return NodePool %s to %d fixed replicas", key, replicas)
	})

	Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		np := &hyperv1.NodePool{}
		if err := tc.MgmtClient.Get(tc.Context, key, np); err != nil {
			return err
		}
		original := np.DeepCopy()
		np.Spec.Replicas = nil
		np.Spec.AutoScaling = &hyperv1.NodePoolAutoScaling{Min: ptr.To(replicas), Max: replicas}
		return tc.MgmtClient.Patch(tc.Context, np, crclient.MergeFromWithOptions(original, crclient.MergeFromWithOptimisticLock{}))
	})).To(Succeed(), "failed to pin NodePool %s with autoScaling", key)
}

func AutoscalerFlagsTest(getTestCtx internal.TestContextGetter) {
	When("the cluster autoscaler is configured on a running HostedCluster", func() {
		var tc *internal.TestContext
		var hc *hyperv1.HostedCluster

		BeforeEach(func() {
			tc = getTestCtx()

			// The control plane operator that renders these flags comes from the hosted cluster's
			// release image, and release-branch presubmits run older ones that ignore the fields.
			tc.SkipIfVersionBelow(v2util.Version52)

			var err error
			hc, err = tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred(), "failed to read the HostedCluster under test")

			// The control plane operator does not create the cluster-autoscaler at all when machine
			// management is disabled; the annotation is mirrored from the HostedCluster.
			if _, disabled := hc.Annotations[hyperv1.DisableMachineManagement]; disabled {
				Skip("HostedCluster has the " + hyperv1.DisableMachineManagement + " annotation, so it has no cluster-autoscaler")
			}

			supported, err := hostedClusterCRDHasField(tc, "spec", "autoscaling", "resourceLimits")
			Expect(err).NotTo(HaveOccurred(), "failed to inspect the installed %s CRD schema", hostedClusterCRDName)
			if !supported {
				Skip("spec.autoscaling.resourceLimits is gated on HostedClusterAutoscalerConfiguration and is " +
					"absent from the installed HostedCluster CRD. Install the HyperShift operator with " +
					"--tech-preview-no-upgrade to enable it.")
			}

			if autoscalingUsesGatedFields(hc.Spec.Autoscaling) {
				Skip("HostedCluster already sets spec.autoscaling fields gated on HostedClusterAutoscalerConfiguration")
			}
		})

		It("should render only the historical flags when no gated field is set", Label(internal.InformingLabel), func() {
			deployment, err := autoscalerDeployment(tc)
			Expect(err).NotTo(HaveOccurred(), "failed to read the %s deployment", autoscalerDeploymentName)
			args, err := autoscalerArgs(deployment)
			Expect(err).NotTo(HaveOccurred(), "failed to read the arguments of the %s container", autoscalerDeploymentName)

			expectAutoscalerArgs(Default, args, autoscalerFlagsBaseline, autoscalerFlagsGatedOnlyWhenSet)
		})

		It("should render every configured field, follow day-2 changes, and return to the baseline once the fields are unset", Label(internal.InformingLabel), func() {
			// Cleanups run last-in first-out: spec.autoscaling is restored, and the autoscaler waited
			// on, before the NodePool is unpinned and the autoscaler scales back to zero.
			ensureAutoscalerRuns(tc, hc)
			original := hc.DeepCopy()
			DeferCleanup(func() {
				current := &hyperv1.HostedCluster{}
				err := tc.MgmtClient.Get(tc.Context, crclient.ObjectKeyFromObject(original), current)
				if apierrors.IsNotFound(err) {
					return
				}
				Expect(err).NotTo(HaveOccurred(), "failed to read the HostedCluster before restoring spec.autoscaling")
				restoreAutoscaling(tc, original)
			})

			By("setting every field behind HostedClusterAutoscalerConfiguration")
			patchAutoscaling(tc, hc, fullyConfiguredAutoscaling)
			waitForAutoscalerFlags(tc, autoscalerFlagsFullyConfigured, nil)

			By("changing and removing fields on the running HostedCluster")
			patchAutoscaling(tc, hc, changedAutoscaling)
			waitForAutoscalerFlags(tc, autoscalerFlagsChanged, autoscalerFlagsRemovedByChange)

			By("unsetting every field")
			restoreAutoscaling(tc, original)
		})
	})
}

var _ = Describe("[sig-hypershift][Jira:Hypershift][OCPFeatureGate:HostedClusterAutoscalerConfiguration] Hosted Cluster Autoscaler Flags", Label("lifecycle", "hosted-cluster-autoscaler-flags"), func() {
	var testCtx *internal.TestContext

	BeforeEach(func() {
		testCtx = internal.GetTestContext()
		Expect(testCtx).NotTo(BeNil(), "test context should be set up in BeforeSuite")
	})

	RegisterHostedClusterAutoscalerFlagsTests(func() *internal.TestContext { return testCtx })
})
