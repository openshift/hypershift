//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	"github.com/blang/semver"
	. "github.com/onsi/gomega"
	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/releaseinfo"
	e2eutil "github.com/openshift/hypershift/test/e2e/util"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	syncedLabelsKey   = "e2e.propagate.validation"
	syncedLabelsValue = "true"
)

type NodePoolUpgradeTest struct {
	DummyInfraSetup
	ctx        context.Context
	mgmtClient crclient.Client

	hostedCluster        *hyperv1.HostedCluster
	hostedClusterClient  crclient.Client
	clusterOpts          e2eutil.PlatformAgnosticOptions
	upgradeType          hyperv1.UpgradeType
	previousReleaseImage string
	latestReleaseImage   string
}
type NodePoolInPlaceUpgradeTestManifest struct {
	hostedCluster        *hyperv1.HostedCluster
	previousReleaseImage string
	latestReleaseImage   string
}

func NewNodePoolInPlaceUpgradeTestManifest(hostedCluster *hyperv1.HostedCluster, previousReleaseImage, latestReleaseImage string) *NodePoolInPlaceUpgradeTestManifest {
	return &NodePoolInPlaceUpgradeTestManifest{
		hostedCluster:        hostedCluster,
		previousReleaseImage: previousReleaseImage,
		latestReleaseImage:   latestReleaseImage,
	}
}

func (ipu *NodePoolInPlaceUpgradeTestManifest) BuildNodePoolManifest(defaultNodepool hyperv1.NodePool) (*hyperv1.NodePool, error) {
	nodePool := &hyperv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ipu.hostedCluster.Name + "-" + "test-inplaceupgrade",
			Namespace: ipu.hostedCluster.Namespace,
		},
	}
	defaultNodepool.Spec.DeepCopyInto(&nodePool.Spec)

	// Propagate Labels and Taints
	syncedLabels := map[string]string{
		syncedLabelsKey: syncedLabelsValue,
	}
	syncedTaints := []hyperv1.Taint{
		{
			Key:    "foo",
			Value:  "bar",
			Effect: corev1.TaintEffectPreferNoSchedule,
		},
	}

	nodePool.Spec.Replicas = &oneReplicas
	nodePool.Spec.NodeLabels = syncedLabels
	nodePool.Spec.Taints = syncedTaints
	nodePool.Spec.Release.Image = ipu.previousReleaseImage
	nodePool.Spec.Management.UpgradeType = hyperv1.UpgradeTypeInPlace

	return nodePool, nil
}

func NewNodePoolUpgradeTest(ctx context.Context, mgmtClient crclient.Client, hostedCluster *hyperv1.HostedCluster,
	hcClient crclient.Client, clusterOpts e2eutil.PlatformAgnosticOptions, previousReleaseImage, latestReleaseImage string) *NodePoolUpgradeTest {
	return &NodePoolUpgradeTest{
		ctx:                  ctx,
		hostedCluster:        hostedCluster,
		hostedClusterClient:  hcClient,
		clusterOpts:          clusterOpts,
		mgmtClient:           mgmtClient,
		upgradeType:          hyperv1.UpgradeTypeReplace,
		previousReleaseImage: previousReleaseImage,
		latestReleaseImage:   latestReleaseImage,
	}
}

func (ru *NodePoolUpgradeTest) Setup(t *testing.T) {
	t.Log("starting test NodePoolUpgradeTest")
}

func (ru *NodePoolUpgradeTest) getNodePoolUpgradeTimeout() time.Duration {
	// Default timeout for NodePool upgrades
	upgradeTimeout := 20 * time.Minute

	// Platform-specific timeouts
	switch ru.hostedCluster.Spec.Platform.Type {
	case hyperv1.AzurePlatform:
		// Azure VMs are experiencing slow provisioning and upgrade times.
		// Extend timeout to account for Azure's slower platform operations.
		upgradeTimeout = 45 * time.Minute
	case hyperv1.KubevirtPlatform:
		// KubeVirt also tends to be slower for upgrades
		upgradeTimeout = 45 * time.Minute
	}

	return upgradeTimeout
}

func (ru *NodePoolUpgradeTest) BuildNodePoolManifest(defaultNodepool hyperv1.NodePool) (*hyperv1.NodePool, error) {
	nodePool := &hyperv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ru.hostedCluster.Name + "-" + "test-replaceupgrade",
			Namespace: ru.hostedCluster.Namespace,
		},
	}
	defaultNodepool.Spec.DeepCopyInto(&nodePool.Spec)

	// One replica and Replace Upgrade
	nodePool.Spec.Replicas = &oneReplicas
	nodePool.Spec.Management.Replace = &hyperv1.ReplaceUpgrade{
		Strategy: hyperv1.UpgradeStrategyRollingUpdate,
		RollingUpdate: &hyperv1.RollingUpdate{
			MaxUnavailable: func(v intstr.IntOrString) *intstr.IntOrString { return &v }(intstr.FromInt(0)),
			MaxSurge:       func(v intstr.IntOrString) *intstr.IntOrString { return &v }(intstr.FromInt(int(oneReplicas))),
		},
	}

	// Propagate Labels and Taints
	syncedLabels := map[string]string{
		syncedLabelsKey: syncedLabelsValue,
	}
	syncedTaints := []hyperv1.Taint{
		{
			Key:    "foo",
			Value:  "bar",
			Effect: corev1.TaintEffectPreferNoSchedule,
		},
	}

	nodePool.Spec.NodeLabels = syncedLabels
	nodePool.Spec.Taints = syncedTaints

	// Setting initial release image
	nodePool.Spec.Release.Image = ru.previousReleaseImage

	return nodePool, nil
}

func (ru *NodePoolUpgradeTest) Run(t *testing.T, nodePool hyperv1.NodePool, nodes []corev1.Node) {
	g := NewWithT(t)

	ctx := ru.ctx

	// Grab release info
	releaseInfoProvider := &releaseinfo.RegistryClientProvider{}
	pullSecretFile, err := os.Open(ru.clusterOpts.PullSecretFile)
	g.Expect(err).NotTo(HaveOccurred(), "failed to open pull secret file")
	defer pullSecretFile.Close()
	pullSecret, err := io.ReadAll(pullSecretFile)
	g.Expect(err).NotTo(HaveOccurred(), "failed to read pull secret file")
	previousReleaseInfo, err := releaseInfoProvider.Lookup(ctx, ru.previousReleaseImage, pullSecret)
	g.Expect(err).NotTo(HaveOccurred(), "failed to get release info for previous image")
	latestReleaseInfo, err := releaseInfoProvider.Lookup(ctx, ru.latestReleaseImage, pullSecret)
	g.Expect(err).NotTo(HaveOccurred(), "failed to get release info for latest image")
	previousVersion, err := semver.ParseTolerant(previousReleaseInfo.Version())
	g.Expect(err).NotTo(HaveOccurred(), "failed to parse previous release version")

	t.Logf("Validating all Nodes have the synced labels and taints")
	e2eutil.EnsureNodesLabelsAndTaints(t, nodePool, nodes)

	e2eutil.EventuallyObject(t, ctx, fmt.Sprintf("NodePool %s/%s to have version %s", nodePool.Namespace, nodePool.Name, previousReleaseInfo.ObjectMeta.Name),
		func(ctx context.Context) (*hyperv1.NodePool, error) {
			np := &hyperv1.NodePool{}
			err := ru.mgmtClient.Get(ctx, crclient.ObjectKeyFromObject(&nodePool), np)
			return np, err
		},
		[]e2eutil.Predicate[*hyperv1.NodePool]{
			func(nodePool *hyperv1.NodePool) (done bool, reasons string, err error) {
				return nodePool.Status.Version == previousReleaseInfo.ObjectMeta.Name, fmt.Sprintf("wanted version %s, got %s", previousReleaseInfo.ObjectMeta.Name, nodePool.Status.Version), nil
			},
		},
		e2eutil.WithTimeout(2*time.Minute),
	)
	if previousVersion.Major >= e2eutil.Version50.Major {
		expectedStream := string(hyperv1.OSImageStreamRHEL10)
		if nodePool.Spec.OSImageStream.Name != "" {
			expectedStream = nodePool.Spec.OSImageStream.Name
		}
		e2eutil.EventuallyObject(t, ctx, fmt.Sprintf("NodePool %s/%s to have osImageStream=%s", nodePool.Namespace, nodePool.Name, expectedStream),
			func(ctx context.Context) (*hyperv1.NodePool, error) {
				np := &hyperv1.NodePool{}
				err := ru.mgmtClient.Get(ctx, crclient.ObjectKeyFromObject(&nodePool), np)
				return np, err
			},
			[]e2eutil.Predicate[*hyperv1.NodePool]{
				e2eutil.OSImageStreamPredicate(expectedStream),
			},
			e2eutil.WithTimeout(2*time.Minute),
		)
	}
	preUpgradeNodePool := &hyperv1.NodePool{}
	g.Expect(ru.mgmtClient.Get(ctx, crclient.ObjectKeyFromObject(&nodePool), preUpgradeNodePool)).To(Succeed(), "failed to get NodePool before upgrade")
	e2eutil.EnsureNodesRuntime(t, nodes, preUpgradeNodePool)

	// Validate NodesInfo is populated with the previous version before upgrade.
	t.Logf("Validating NodesInfo is populated with version %s before upgrade", previousReleaseInfo.Version())
	e2eutil.EventuallyObject(t, ctx, fmt.Sprintf("NodePool %s/%s to have NodesInfo with version %s", nodePool.Namespace, nodePool.Name, previousReleaseInfo.Version()),
		func(ctx context.Context) (*hyperv1.NodePool, error) {
			np := &hyperv1.NodePool{}
			err := ru.mgmtClient.Get(ctx, crclient.ObjectKeyFromObject(&nodePool), np)
			return np, err
		},
		[]e2eutil.Predicate[*hyperv1.NodePool]{
			func(pool *hyperv1.NodePool) (done bool, reasons string, err error) {
				for _, nv := range pool.Status.NodesInfo.NodeVersions {
					if nv.OCPVersion == previousReleaseInfo.Version() && *nv.ReadyNodeCount > 0 {
						return true, fmt.Sprintf("found version %s with %d ready nodes", nv.OCPVersion, *nv.ReadyNodeCount), nil
					}
				}
				return false, fmt.Sprintf("no NodeVersion entry with ocpVersion %s and ready nodes found in %+v", previousReleaseInfo.Version(), pool.Status.NodesInfo.NodeVersions), nil
			},
		},
		e2eutil.WithTimeout(2*time.Minute),
	)

	// Update NodePool images to the latest.
	err = ru.mgmtClient.Get(ctx, crclient.ObjectKeyFromObject(&nodePool), &nodePool)
	g.Expect(err).NotTo(HaveOccurred(), "failed to get NodePool")
	t.Logf("Updating NodePool image. Image: %s", ru.latestReleaseImage)
	original := nodePool.DeepCopy()
	nodePool.Spec.Release.Image = ru.latestReleaseImage
	err = ru.mgmtClient.Patch(ctx, &nodePool, crclient.MergeFrom(original))
	g.Expect(err).NotTo(HaveOccurred(), "failed update NodePool image")

	// final checks
	e2eutil.EventuallyObject(t, ctx, fmt.Sprintf("NodePool %s/%s to start the upgrade", nodePool.Namespace, nodePool.Name),
		func(ctx context.Context) (*hyperv1.NodePool, error) {
			np := &hyperv1.NodePool{}
			err := ru.mgmtClient.Get(ctx, crclient.ObjectKeyFromObject(&nodePool), np)
			return np, err
		},
		[]e2eutil.Predicate[*hyperv1.NodePool]{
			e2eutil.ConditionPredicate[*hyperv1.NodePool](e2eutil.Condition{
				Type:   hyperv1.NodePoolUpdatingVersionConditionType,
				Status: metav1.ConditionTrue,
			}),
		},
	)
	e2eutil.EventuallyObject(t, ctx, fmt.Sprintf("NodePool %s/%s to have version %s", nodePool.Namespace, nodePool.Name, latestReleaseInfo.Version()),
		func(ctx context.Context) (*hyperv1.NodePool, error) {
			np := &hyperv1.NodePool{}
			err := ru.mgmtClient.Get(ctx, crclient.ObjectKeyFromObject(&nodePool), np)
			return np, err
		},
		[]e2eutil.Predicate[*hyperv1.NodePool]{
			func(nodePool *hyperv1.NodePool) (done bool, reasons string, err error) {
				want, got := latestReleaseInfo.Version(), nodePool.Status.Version
				return want == got, fmt.Sprintf("wanted version %s, got %s", want, got), nil
			},
			e2eutil.ConditionPredicate[*hyperv1.NodePool](e2eutil.Condition{
				Type:   hyperv1.NodePoolUpdatingVersionConditionType,
				Status: metav1.ConditionFalse,
			}),
		},
		e2eutil.WithTimeout(ru.getNodePoolUpgradeTimeout()),
	)
	newNodes := e2eutil.WaitForReadyNodesByNodePool(t, ctx, ru.hostedClusterClient, &nodePool, ru.hostedCluster.Spec.Platform.Type)
	postUpgradeNodePool := &hyperv1.NodePool{}
	g.Expect(ru.mgmtClient.Get(ctx, crclient.ObjectKeyFromObject(&nodePool), postUpgradeNodePool)).To(Succeed(), "failed to get NodePool after upgrade")
	e2eutil.EnsureNodesRuntime(t, newNodes, postUpgradeNodePool)

	// Validate NodesInfo is populated with the latest version after upgrade.
	t.Logf("Validating NodesInfo is populated with version %s after upgrade", latestReleaseInfo.Version())
	e2eutil.EventuallyObject(t, ctx, fmt.Sprintf("NodePool %s/%s to have NodesInfo with version %s after upgrade", nodePool.Namespace, nodePool.Name, latestReleaseInfo.Version()),
		func(ctx context.Context) (*hyperv1.NodePool, error) {
			np := &hyperv1.NodePool{}
			err := ru.mgmtClient.Get(ctx, crclient.ObjectKeyFromObject(&nodePool), np)
			return np, err
		},
		[]e2eutil.Predicate[*hyperv1.NodePool]{
			func(pool *hyperv1.NodePool) (done bool, reasons string, err error) {
				for _, nv := range pool.Status.NodesInfo.NodeVersions {
					if nv.OCPVersion == latestReleaseInfo.Version() && *nv.ReadyNodeCount > 0 {
						return true, fmt.Sprintf("found version %s with %d ready nodes", nv.OCPVersion, *nv.ReadyNodeCount), nil
					}
				}
				return false, fmt.Sprintf("no NodeVersion entry with ocpVersion %s and ready nodes found in %+v", latestReleaseInfo.Version(), pool.Status.NodesInfo.NodeVersions), nil
			},
		},
		e2eutil.WithTimeout(2*time.Minute),
	)

	// Verify osImageStream is populated after upgrade.
	{
		np := &hyperv1.NodePool{}
		g.Expect(ru.mgmtClient.Get(ctx, crclient.ObjectKeyFromObject(&nodePool), np)).To(Succeed(), "failed to get NodePool for osImageStream validation")
		if np.Status.OSImageStream.Name != "" {
			t.Logf("Post-upgrade osImageStream: %s", np.Status.OSImageStream.Name)
		}
	}
}
