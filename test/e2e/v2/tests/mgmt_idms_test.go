//go:build e2ev2

package tests

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/capabilities"
	"github.com/openshift/hypershift/test/e2e/v2/internal"

	configv1 "github.com/openshift/api/config/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// RegisterMgmtIDMSTests registers the management cluster IDMS checks
// (CNTRLPLANE-3932, CNTRLPLANE-3933). They only read state: the job deploys
// and populates the mirror, configures the management cluster IDMS with it
// before installing the HyperShift operator and creating the hosted clusters,
// and passes the mirrors it configured in E2E_MGMT_IDMS_MIRRORS. The specs skip
// when the management cluster has no ImageDigestMirrorSet API, or when the
// input is unset or empty.
func RegisterMgmtIDMSTests(getTestCtx internal.TestContextGetter) {
	var (
		tc         *internal.TestContext
		hc         *hyperv1.HostedCluster
		input      sets.Set[string]
		hasICSPAPI bool
	)

	BeforeEach(func() {
		tc = getTestCtx()
		Expect(tc).NotTo(BeNil(), "test context must be initialized")
		var err error
		hc, err = tc.GetHostedCluster()
		Expect(err).NotTo(HaveOccurred(), "read HC %s/%s", tc.ClusterNamespace, tc.ClusterName)
		Expect(hc).NotTo(BeNil(), "HC %s/%s", tc.ClusterNamespace, tc.ClusterName)

		discoveryClient, err := discovery.NewDiscoveryClientForConfig(tc.MgmtRESTConfig)
		Expect(err).NotTo(HaveOccurred(), "management cluster discovery client")
		caps, err := capabilities.DetectManagementClusterCapabilities(discoveryClient)
		Expect(err).NotTo(HaveOccurred(), "detect management cluster capabilities")
		if !caps.Has(capabilities.CapabilityIDMS) {
			Skip("the management cluster has no ImageDigestMirrorSet API")
		}
		hasICSPAPI = caps.Has(capabilities.CapabilityICSP)

		var configured bool
		input, configured, err = mgmtIDMSInput(internal.GetEnvVarValue(mgmtIDMSInputEnv))
		Expect(err).NotTo(HaveOccurred(), "management cluster IDMS input")
		if !configured {
			Skip(mgmtIDMSInputEnv + " is unset or empty: the job configured no management cluster mirrors")
		}
		Expect(tc.ControlPlaneNamespace).NotTo(BeEmpty(), "HC %s/%s must have a control plane namespace", hc.Namespace, hc.Name)
	})

	// listPolicies returns the management cluster ImageDigestMirrorSets and
	// the "source=mirror" pairs of every IDMS and ICSP, as the HyperShift
	// operator reads them.
	listPolicies := func() ([]configv1.ImageDigestMirrorSet, sets.Set[string]) {
		GinkgoHelper()
		idms := &configv1.ImageDigestMirrorSetList{}
		Expect(tc.MgmtClient.List(tc.Context, idms)).To(Succeed(), "list management cluster ImageDigestMirrorSets")
		var icsp []unstructured.Unstructured
		if hasICSPAPI {
			list := &unstructured.UnstructuredList{}
			list.SetGroupVersionKind(schema.GroupVersionKind{Group: "operator.openshift.io", Version: "v1alpha1", Kind: "ImageContentSourcePolicyList"})
			Expect(tc.MgmtClient.List(tc.Context, list)).To(Succeed(), "list management cluster ImageContentSourcePolicies")
			icsp = list.Items
		}
		pairs, err := mgmtIDMSPolicyPairs(idms.Items, icsp)
		Expect(err).NotTo(HaveOccurred(), "management cluster mirror policies")
		return idms.Items, pairs
	}

	// componentPairs returns the mirror pairs on a control plane component
	// Deployment.
	componentPairs := func(name string) sets.Set[string] {
		GinkgoHelper()
		key := crclient.ObjectKey{Namespace: tc.ControlPlaneNamespace, Name: name}
		deployment := &appsv1.Deployment{}
		Expect(tc.MgmtClient.Get(tc.Context, key, deployment)).To(Succeed(), "read Deployment %s", key)
		value, err := mgmtIDMSPrimaryEnv(deployment)
		Expect(err).NotTo(HaveOccurred(), "Deployment %s", key)
		pairs, err := mgmtIDMSParsePairs(value)
		Expect(err).NotTo(HaveOccurred(), "Deployment %s %s", key, mgmtIDMSEnv)
		return pairs
	}

	It("should configure the management cluster mirror policies with the job mirrors", func() {
		_, pairs := listPolicies()
		done, reason := mgmtIDMSCheckContains("management cluster IDMS/ICSP", pairs, input)
		Expect(done).To(BeTrue(), reason)
	})

	// The HyperShift operator re-reads the IDMS/ICSP at each HostedCluster
	// reconcile and writes them on the CPO Deployment.
	It("should pass the management cluster mirrors from the HyperShift operator to the control plane operator", func() {
		_, pairs := listPolicies()
		cpo := componentPairs("control-plane-operator")
		Expect(sets.List(cpo)).To(Equal(sets.List(pairs)),
			"control-plane-operator %s must equal the management cluster IDMS/ICSP mirrors", mgmtIDMSEnv)
	})

	// The CPO merges the mirrors with its --registry-overrides, so HCCO and
	// ignition-server carry at least the management cluster mirrors.
	It("should give a HostedCluster created after the IDMS the mirrors on HCCO and ignition-server", func() {
		idms, pairs := listPolicies()
		done, reason := mgmtIDMSCheckCreatedAfter(hc, idms, input)
		Expect(done).To(BeTrue(), reason)
		for _, name := range mgmtIDMSComponents[1:] {
			done, reason = mgmtIDMSCheckContains("Deployment "+name+" "+mgmtIDMSEnv, componentPairs(name), pairs)
			Expect(done).To(BeTrue(), reason)
		}
	})

	// The ignition-server looks the NodePool release up through the IDMS/ICSP
	// release decorator, which logs the mirrored release image when a mirror
	// served it. Each pod has its own cache, so every pod of the current
	// ReplicaSet must have logged it.
	It("should read the release through the management cluster mirror in the ignition-server", func() {
		nodePools := &hyperv1.NodePoolList{}
		Expect(tc.MgmtClient.List(tc.Context, nodePools, crclient.InNamespace(hc.Namespace))).To(Succeed(), "list NodePools in %s", hc.Namespace)
		done, reason := mgmtIDMSCheckReleaseCovered(mgmtIDMSNodePoolReleaseImages(nodePools.Items, hc.Name), input)
		Expect(done).To(BeTrue(), reason)

		key := crclient.ObjectKey{Namespace: tc.ControlPlaneNamespace, Name: mgmtIDMSIgnitionServerName}
		deployment := &appsv1.Deployment{}
		Expect(tc.MgmtClient.Get(tc.Context, key, deployment)).To(Succeed(), "read Deployment %s", key)
		done, reason = mgmtIDMSCheckDeploymentRolledOut(deployment)
		Expect(done).To(BeTrue(), reason)
		replicaSets := &appsv1.ReplicaSetList{}
		Expect(tc.MgmtClient.List(tc.Context, replicaSets, crclient.InNamespace(key.Namespace))).To(Succeed(), "list ReplicaSets in %s", key.Namespace)
		templateHash, err := mgmtIDMSCurrentTemplateHash(deployment, replicaSets.Items)
		Expect(err).NotTo(HaveOccurred(), "current ReplicaSet of %s", key)
		pods := &corev1.PodList{}
		Expect(tc.MgmtClient.List(tc.Context, pods, crclient.InNamespace(key.Namespace), crclient.MatchingLabels{"app": mgmtIDMSIgnitionServerName})).To(Succeed(), "list %s pods", key)
		current, err := mgmtIDMSCurrentPods(pods.Items, templateHash)
		Expect(err).NotTo(HaveOccurred(), "current %s pods", key)
		Expect(current).To(HaveLen(int(ptr.Deref(deployment.Spec.Replicas, 1))), "Ready pods of the current %s ReplicaSet", key)

		kubeClient, err := kubernetes.NewForConfig(tc.MgmtRESTConfig)
		Expect(err).NotTo(HaveOccurred(), "management cluster clientset")
		for _, name := range current {
			stream, err := kubeClient.CoreV1().Pods(key.Namespace).GetLogs(name, &corev1.PodLogOptions{Container: mgmtIDMSIgnitionServerName}).Stream(tc.Context)
			Expect(err).NotTo(HaveOccurred(), "stream log of pod %s/%s", key.Namespace, name)
			found, err := mgmtIDMSLogHasMirroredRelease(stream, input)
			_ = stream.Close()
			Expect(err).NotTo(HaveOccurred(), "read log of pod %s/%s", key.Namespace, name)
			Expect(found).To(BeTrue(), "pod %s/%s must log %q with a mirror of %s", key.Namespace, name, mgmtIDMSMirroredReleaseLine, mgmtIDMSInputEnv)
		}

		fresh, err := tc.GetHostedCluster()
		Expect(err).NotTo(HaveOccurred(), "read HC %s/%s", hc.Namespace, hc.Name)
		done, reason = mgmtIDMSCheckAvailable(fresh)
		Expect(done).To(BeTrue(), reason)
	})
}

var _ = Describe("[sig-hypershift][Jira:Hypershift][Feature:ManagementClusterIDMS] Management Cluster IDMS", Label("mgmt-idms", internal.InformingLabel), func() {
	RegisterMgmtIDMSTests(internal.GetTestContext)
})
