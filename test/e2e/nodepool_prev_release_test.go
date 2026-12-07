//go:build e2e

package e2e

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/blang/semver"
	"github.com/google/go-cmp/cmp"
	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	azurenodepool "github.com/openshift/hypershift/cmd/nodepool/azure"
	"github.com/openshift/hypershift/support/releaseinfo"
	e2eutil "github.com/openshift/hypershift/test/e2e/util"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/utils/ptr"
)

// azureMarketplaceDefaultingMinVersion is the oldest NodePool release for which the NodePool controller
// selects the Azure Marketplace image from the release payload (defaultAzureNodePoolImage in
// hypershift-operator/controllers/nodepool/azure.go). It is compared with the same semver rules, so
// 4.20.0 pre-releases are below it.
var azureMarketplaceDefaultingMinVersion = e2eutil.Version420

type NodePoolPrevReleaseCreateTest struct {
	DummyInfraSetup
	hostedCluster                *hyperv1.HostedCluster
	release                      string
	clusterOpts                  e2eutil.PlatformAgnosticOptions
	expectedSupportedVersionSkew bool
	// releaseVersion is the version of the release payload, looked up in Setup on Azure.
	releaseVersion *semver.Version
}

func NewNodePoolPrevReleaseCreateTest(hostedCluster *hyperv1.HostedCluster, release string, clusterOpts e2eutil.PlatformAgnosticOptions, expectedSupportedVersionSkew bool) *NodePoolPrevReleaseCreateTest {
	return &NodePoolPrevReleaseCreateTest{
		hostedCluster:                hostedCluster,
		release:                      release,
		clusterOpts:                  clusterOpts,
		expectedSupportedVersionSkew: expectedSupportedVersionSkew,
	}
}

func (npPrevTest *NodePoolPrevReleaseCreateTest) Setup(t *testing.T) {
	t.Log("Starting NodePoolPrevReleaseCreateTest.")

	if npPrevTest.release == "" {
		t.Skip("previous release wasn't set, skipping")
	}

	if npPrevTest.hostedCluster.Spec.Platform.Type != hyperv1.AzurePlatform || npPrevTest.pinsAzureMarketplaceImage() {
		return
	}
	// The Azure NodePool manifest depends on whether the controller can select the marketplace image
	// from this release payload, so look up the payload version the same way the controller does.
	pullSecret, err := os.ReadFile(npPrevTest.clusterOpts.PullSecretFile)
	if err != nil {
		t.Fatalf("failed to read pull secret file: %v", err)
	}
	ctx, cancel := context.WithCancel(testContext)
	defer cancel()
	releaseInfo, err := (&releaseinfo.RegistryClientProvider{}).Lookup(ctx, npPrevTest.release, pullSecret)
	if err != nil {
		t.Fatalf("failed to look up release image %s: %v", npPrevTest.release, err)
	}
	releaseVersion, err := semver.Parse(releaseInfo.Version())
	if err != nil {
		t.Fatalf("failed to parse version %q of release image %s: %v", releaseInfo.Version(), npPrevTest.release, err)
	}
	npPrevTest.releaseVersion = &releaseVersion
	t.Logf("NodePool release %s is version %s; Azure Marketplace image selected from this release: %t",
		npPrevTest.release, releaseVersion, npPrevTest.releaseDefaultsAzureMarketplaceImage())
}

func (npPrevTest *NodePoolPrevReleaseCreateTest) BuildNodePoolManifest(defaultNodepool hyperv1.NodePool) (*hyperv1.NodePool, error) {
	nodePool := &hyperv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      npPrevTest.hostedCluster.Name + "-" + utilrand.String(5),
			Namespace: npPrevTest.hostedCluster.Namespace,
		},
	}

	defaultNodepool.Spec.DeepCopyInto(&nodePool.Spec)

	nodePool.Spec.Release.Image = npPrevTest.release
	nodePool.Spec.Replicas = &oneReplicas

	npPrevTest.resetCopiedAzureMarketplaceImage(&nodePool.Spec)

	return nodePool, nil
}

// resetCopiedAzureMarketplaceImage drops the Azure Marketplace image coordinates copied from the
// default NodePool so that the NodePool controller selects the image advertised by this NodePool's
// own, older release payload.
//
// The controller writes the marketplace image it defaults from the latest release payload into the
// default NodePool's spec, and it treats a fully populated image as user provided. Without this
// reset the older release would boot from the latest release's image. The image generation is kept
// when set; otherwise the marketplace image is left unset. The API accepts both for the
// AzureMarketplace image type.
//
// The copied image is kept when the e2e options pin it, or when the controller would not select an
// image for this release (below azureMarketplaceDefaultingMinVersion), so those NodePools keep booting
// as before. It is also kept when the release version is unknown because Setup did not look it up.
// ImageID images and other platforms are left unchanged.
func (npPrevTest *NodePoolPrevReleaseCreateTest) resetCopiedAzureMarketplaceImage(spec *hyperv1.NodePoolSpec) {
	if spec.Platform.Type != hyperv1.AzurePlatform || spec.Platform.Azure == nil {
		return
	}
	image := &spec.Platform.Azure.Image
	if image.Type != hyperv1.AzureMarketplace || image.AzureMarketplace == nil {
		return
	}
	if npPrevTest.pinsAzureMarketplaceImage() || !npPrevTest.releaseDefaultsAzureMarketplaceImage() {
		return
	}

	if image.AzureMarketplace.ImageGeneration == nil {
		image.AzureMarketplace = nil
		return
	}
	image.AzureMarketplace = &hyperv1.AzureMarketplaceImage{
		ImageGeneration: image.AzureMarketplace.ImageGeneration,
	}
}

// pinsAzureMarketplaceImage reports whether the e2e options pin the Azure Marketplace image. Only a
// complete set of publisher, offer, SKU and version is a pin: the CLI writes only a complete set into
// the default NodePool and the controller honors only a complete image.
func (npPrevTest *NodePoolPrevReleaseCreateTest) pinsAzureMarketplaceImage() bool {
	opts := npPrevTest.clusterOpts.AzurePlatform.NodePoolOpts
	if opts == nil || opts.AzureMarketPlaceImageInfo == nil {
		return false
	}
	return opts.MarketplacePublisher != "" && opts.MarketplaceOffer != "" &&
		opts.MarketplaceSKU != "" && opts.MarketplaceVersion != ""
}

// releaseDefaultsAzureMarketplaceImage reports whether the NodePool controller selects the Azure
// Marketplace image from this NodePool's release payload.
func (npPrevTest *NodePoolPrevReleaseCreateTest) releaseDefaultsAzureMarketplaceImage() bool {
	return npPrevTest.releaseVersion != nil && npPrevTest.releaseVersion.GTE(azureMarketplaceDefaultingMinVersion)
}

func (npPrevTest *NodePoolPrevReleaseCreateTest) Run(t *testing.T, nodePool hyperv1.NodePool, nodes []corev1.Node) {
	t.Log("NodePoolPrevReleaseCreateTest tests the creation of a NodePool with previous OCP release.")

	t.Logf("Validating all Nodes have the synced labels and taints")
	e2eutil.EnsureNodesLabelsAndTaints(t, nodePool, nodes)
}

func (npPrevTest *NodePoolPrevReleaseCreateTest) ExpectedSupportedVersionSkew() bool {
	return npPrevTest.expectedSupportedVersionSkew
}

func TestNodePoolPrevReleaseCreateTest_BuildNodePoolManifest(t *testing.T) {
	t.Parallel()

	const (
		latestReleaseImage   = "quay.io/openshift-release-dev/ocp-release:5.1.0-x86_64"
		previousReleaseImage = "quay.io/openshift-release-dev/ocp-release:4.22.15-x86_64"
		marketplacePublisher = "azureopenshift"
		marketplaceOffer     = "aro4"
		marketplaceGen2SKU   = "419-v2"
		marketplaceGen1SKU   = "aro_419"
		marketplaceVersion   = "419.6.20250523"
	)

	hostedCluster := &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "node-pool-x7k2p", Namespace: "e2e-clusters-x7k2p"},
	}

	defaultNodePool := func(platform hyperv1.NodePoolPlatform) hyperv1.NodePool {
		return hyperv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{Name: hostedCluster.Name, Namespace: hostedCluster.Namespace},
			Spec: hyperv1.NodePoolSpec{
				ClusterName: hostedCluster.Name,
				Replicas:    ptr.To[int32](0),
				Release:     hyperv1.Release{Image: latestReleaseImage},
				Arch:        hyperv1.ArchitectureAMD64,
				Platform:    platform,
			},
		}
	}

	azureNodePool := func(image hyperv1.AzureVMImage) hyperv1.NodePool {
		return defaultNodePool(hyperv1.NodePoolPlatform{
			Type: hyperv1.AzurePlatform,
			Azure: &hyperv1.AzureNodePoolPlatform{
				VMSize:   "Standard_D4s_v5",
				SubnetID: "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/node-pool-x7k2p/providers/Microsoft.Network/virtualNetworks/node-pool-x7k2p/subnets/default",
				OSDisk: hyperv1.AzureNodePoolOSDisk{
					SizeGiB:                120,
					DiskStorageAccountType: hyperv1.DiskStorageAccountTypesPremiumLRS,
				},
				Image: image,
			},
		})
	}

	// defaultedMarketplaceNodePool returns an Azure default NodePool carrying a fully populated
	// marketplace image, as written by the NodePool controller.
	defaultedMarketplaceNodePool := func(sku string, generation *hyperv1.AzureVMImageGeneration) hyperv1.NodePool {
		return azureNodePool(hyperv1.AzureVMImage{
			Type: hyperv1.AzureMarketplace,
			AzureMarketplace: &hyperv1.AzureMarketplaceImage{
				Publisher:       marketplacePublisher,
				Offer:           marketplaceOffer,
				SKU:             sku,
				Version:         marketplaceVersion,
				ImageGeneration: generation,
			},
		})
	}

	generationOnlyImage := func(generation hyperv1.AzureVMImageGeneration) *hyperv1.AzureVMImage {
		return &hyperv1.AzureVMImage{
			Type:             hyperv1.AzureMarketplace,
			AzureMarketplace: &hyperv1.AzureMarketplaceImage{ImageGeneration: ptr.To(generation)},
		}
	}

	clusterOptions := func(marketplace azurenodepool.AzureMarketPlaceImageInfo) e2eutil.PlatformAgnosticOptions {
		opts := e2eutil.PlatformAgnosticOptions{}
		opts.AzurePlatform.NodePoolOpts = azurenodepool.DefaultOptions()
		*opts.AzurePlatform.NodePoolOpts.AzureMarketPlaceImageInfo = marketplace
		return opts
	}

	completePin := azurenodepool.AzureMarketPlaceImageInfo{
		MarketplacePublisher: marketplacePublisher,
		MarketplaceOffer:     marketplaceOffer,
		MarketplaceSKU:       marketplaceGen2SKU,
		MarketplaceVersion:   marketplaceVersion,
	}
	partialPin := func(clear func(*azurenodepool.AzureMarketPlaceImageInfo)) e2eutil.PlatformAgnosticOptions {
		marketplace := completePin
		clear(&marketplace)
		return clusterOptions(marketplace)
	}

	testCases := []struct {
		name            string
		defaultNodePool hyperv1.NodePool
		clusterOpts     e2eutil.PlatformAgnosticOptions
		releaseVersion  *semver.Version
		// expectedImage is the Azure image expected on the new NodePool; nil means the copied image is unchanged.
		expectedImage *hyperv1.AzureVMImage
	}{
		{
			name:            "When the default Azure NodePool has a defaulted Gen2 marketplace image, it should keep only the image generation",
			defaultNodePool: defaultedMarketplaceNodePool(marketplaceGen2SKU, ptr.To(hyperv1.Gen2)),
			clusterOpts:     clusterOptions(azurenodepool.AzureMarketPlaceImageInfo{}),
			releaseVersion:  ptr.To(semver.MustParse("4.22.15")),
			expectedImage:   generationOnlyImage(hyperv1.Gen2),
		},
		{
			name:            "When the default Azure NodePool has a defaulted Gen1 marketplace image, it should keep only the image generation",
			defaultNodePool: defaultedMarketplaceNodePool(marketplaceGen1SKU, ptr.To(hyperv1.Gen1)),
			clusterOpts:     clusterOptions(azurenodepool.AzureMarketPlaceImageInfo{}),
			releaseVersion:  ptr.To(semver.MustParse("4.22.15")),
			expectedImage:   generationOnlyImage(hyperv1.Gen1),
		},
		{
			name:            "When the default Azure NodePool has a defaulted marketplace image without an image generation, it should leave the marketplace image unset",
			defaultNodePool: defaultedMarketplaceNodePool(marketplaceGen2SKU, nil),
			clusterOpts:     clusterOptions(azurenodepool.AzureMarketPlaceImageInfo{}),
			releaseVersion:  ptr.To(semver.MustParse("4.22.15")),
			expectedImage:   &hyperv1.AzureVMImage{Type: hyperv1.AzureMarketplace},
		},
		{
			name:            "When the default Azure NodePool has a generation-only marketplace image, it should keep the image generation",
			defaultNodePool: azureNodePool(*generationOnlyImage(hyperv1.Gen2)),
			clusterOpts:     clusterOptions(azurenodepool.AzureMarketPlaceImageInfo{}),
			releaseVersion:  ptr.To(semver.MustParse("4.22.15")),
			expectedImage:   generationOnlyImage(hyperv1.Gen2),
		},
		{
			name:            "When the default Azure NodePool has a marketplace image type without marketplace details, it should keep the image unchanged",
			defaultNodePool: azureNodePool(hyperv1.AzureVMImage{Type: hyperv1.AzureMarketplace}),
			clusterOpts:     clusterOptions(azurenodepool.AzureMarketPlaceImageInfo{}),
			releaseVersion:  ptr.To(semver.MustParse("4.22.15")),
		},
		{
			name:            "When the previous release is 4.20.0, it should keep only the image generation",
			defaultNodePool: defaultedMarketplaceNodePool(marketplaceGen2SKU, ptr.To(hyperv1.Gen2)),
			clusterOpts:     clusterOptions(azurenodepool.AzureMarketPlaceImageInfo{}),
			releaseVersion:  ptr.To(semver.MustParse("4.20.0")),
			expectedImage:   generationOnlyImage(hyperv1.Gen2),
		},
		{
			name:            "When the previous release is a 4.22 nightly, it should keep only the image generation",
			defaultNodePool: defaultedMarketplaceNodePool(marketplaceGen2SKU, ptr.To(hyperv1.Gen2)),
			clusterOpts:     clusterOptions(azurenodepool.AzureMarketPlaceImageInfo{}),
			releaseVersion:  ptr.To(semver.MustParse("4.22.0-0.nightly-multi-2026-12-05-101010")),
			expectedImage:   generationOnlyImage(hyperv1.Gen2),
		},
		{
			name:            "When the previous release is older than 4.20, it should keep the copied marketplace image",
			defaultNodePool: defaultedMarketplaceNodePool(marketplaceGen2SKU, ptr.To(hyperv1.Gen2)),
			clusterOpts:     clusterOptions(azurenodepool.AzureMarketPlaceImageInfo{}),
			releaseVersion:  ptr.To(semver.MustParse("4.19.0-0.nightly-multi-2026-12-05-101010")),
		},
		{
			name:            "When the previous release is a 4.20 pre-release, it should keep the copied marketplace image",
			defaultNodePool: defaultedMarketplaceNodePool(marketplaceGen2SKU, ptr.To(hyperv1.Gen2)),
			clusterOpts:     clusterOptions(azurenodepool.AzureMarketPlaceImageInfo{}),
			releaseVersion:  ptr.To(semver.MustParse("4.20.0-0.nightly-multi-2026-12-05-101010")),
		},
		{
			name:            "When the previous release version is unknown, it should keep the copied marketplace image",
			defaultNodePool: defaultedMarketplaceNodePool(marketplaceGen2SKU, ptr.To(hyperv1.Gen2)),
			clusterOpts:     clusterOptions(azurenodepool.AzureMarketPlaceImageInfo{}),
		},
		{
			name:            "When the e2e options pin a complete marketplace image, it should keep the copied marketplace image",
			defaultNodePool: defaultedMarketplaceNodePool(marketplaceGen2SKU, ptr.To(hyperv1.Gen2)),
			clusterOpts:     clusterOptions(completePin),
			releaseVersion:  ptr.To(semver.MustParse("4.22.15")),
		},
		{
			name:            "When the e2e options pin a marketplace image without a publisher, it should keep only the image generation",
			defaultNodePool: defaultedMarketplaceNodePool(marketplaceGen2SKU, ptr.To(hyperv1.Gen2)),
			clusterOpts:     partialPin(func(m *azurenodepool.AzureMarketPlaceImageInfo) { m.MarketplacePublisher = "" }),
			releaseVersion:  ptr.To(semver.MustParse("4.22.15")),
			expectedImage:   generationOnlyImage(hyperv1.Gen2),
		},
		{
			name:            "When the e2e options pin a marketplace image without an offer, it should keep only the image generation",
			defaultNodePool: defaultedMarketplaceNodePool(marketplaceGen2SKU, ptr.To(hyperv1.Gen2)),
			clusterOpts:     partialPin(func(m *azurenodepool.AzureMarketPlaceImageInfo) { m.MarketplaceOffer = "" }),
			releaseVersion:  ptr.To(semver.MustParse("4.22.15")),
			expectedImage:   generationOnlyImage(hyperv1.Gen2),
		},
		{
			name:            "When the e2e options pin a marketplace image without a SKU, it should keep only the image generation",
			defaultNodePool: defaultedMarketplaceNodePool(marketplaceGen2SKU, ptr.To(hyperv1.Gen2)),
			clusterOpts:     partialPin(func(m *azurenodepool.AzureMarketPlaceImageInfo) { m.MarketplaceSKU = "" }),
			releaseVersion:  ptr.To(semver.MustParse("4.22.15")),
			expectedImage:   generationOnlyImage(hyperv1.Gen2),
		},
		{
			name:            "When the e2e options pin a marketplace image without a version, it should keep only the image generation",
			defaultNodePool: defaultedMarketplaceNodePool(marketplaceGen2SKU, ptr.To(hyperv1.Gen2)),
			clusterOpts:     partialPin(func(m *azurenodepool.AzureMarketPlaceImageInfo) { m.MarketplaceVersion = "" }),
			releaseVersion:  ptr.To(semver.MustParse("4.22.15")),
			expectedImage:   generationOnlyImage(hyperv1.Gen2),
		},
		{
			name:            "When the e2e options have no Azure nodepool options, it should keep only the image generation",
			defaultNodePool: defaultedMarketplaceNodePool(marketplaceGen2SKU, ptr.To(hyperv1.Gen2)),
			clusterOpts:     e2eutil.PlatformAgnosticOptions{},
			releaseVersion:  ptr.To(semver.MustParse("4.22.15")),
			expectedImage:   generationOnlyImage(hyperv1.Gen2),
		},
		{
			name:            "When the e2e Azure nodepool options have no marketplace image info, it should keep only the image generation",
			defaultNodePool: defaultedMarketplaceNodePool(marketplaceGen2SKU, ptr.To(hyperv1.Gen2)),
			clusterOpts: func() e2eutil.PlatformAgnosticOptions {
				opts := e2eutil.PlatformAgnosticOptions{}
				opts.AzurePlatform.NodePoolOpts = &azurenodepool.RawAzurePlatformCreateOptions{}
				return opts
			}(),
			releaseVersion: ptr.To(semver.MustParse("4.22.15")),
			expectedImage:  generationOnlyImage(hyperv1.Gen2),
		},
		{
			name:            "When the default Azure NodePool uses an image ID, it should keep the image unchanged",
			defaultNodePool: azureNodePool(hyperv1.AzureVMImage{Type: hyperv1.ImageID, ImageID: ptr.To("/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/node-pool-x7k2p/providers/Microsoft.Compute/images/rhcos.x86_64.vhd")}),
			clusterOpts:     clusterOptions(azurenodepool.AzureMarketPlaceImageInfo{}),
			releaseVersion:  ptr.To(semver.MustParse("4.22.15")),
		},
		{
			name:            "When the default Azure NodePool has no Azure platform block, it should keep the spec unchanged",
			defaultNodePool: defaultNodePool(hyperv1.NodePoolPlatform{Type: hyperv1.AzurePlatform}),
			clusterOpts:     clusterOptions(azurenodepool.AzureMarketPlaceImageInfo{}),
			releaseVersion:  ptr.To(semver.MustParse("4.22.15")),
		},
		{
			name: "When the default NodePool is on AWS, it should keep the platform unchanged",
			defaultNodePool: defaultNodePool(hyperv1.NodePoolPlatform{
				Type: hyperv1.AWSPlatform,
				AWS:  &hyperv1.AWSNodePoolPlatform{InstanceType: "m5.large", AMI: "ami-0123456789abcdef0"},
			}),
			clusterOpts:    clusterOptions(azurenodepool.AzureMarketPlaceImageInfo{}),
			releaseVersion: ptr.To(semver.MustParse("4.22.15")),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			original := tc.defaultNodePool.DeepCopy()
			npPrevTest := NewNodePoolPrevReleaseCreateTest(hostedCluster, previousReleaseImage, tc.clusterOpts, true)
			npPrevTest.releaseVersion = tc.releaseVersion

			nodePool, err := npPrevTest.BuildNodePoolManifest(tc.defaultNodePool)
			if err != nil {
				t.Fatalf("BuildNodePoolManifest returned an unexpected error: %v", err)
			}

			expectedSpec := original.Spec.DeepCopy()
			expectedSpec.Release.Image = previousReleaseImage
			expectedSpec.Replicas = ptr.To[int32](1)
			if tc.expectedImage != nil {
				expectedSpec.Platform.Azure.Image = *tc.expectedImage
			}
			if diff := cmp.Diff(*expectedSpec, nodePool.Spec); diff != "" {
				t.Errorf("unexpected NodePool spec (-want +got):\n%s", diff)
			}

			if nodePool.Namespace != hostedCluster.Namespace {
				t.Errorf("expected namespace %q, got %q", hostedCluster.Namespace, nodePool.Namespace)
			}
			if !strings.HasPrefix(nodePool.Name, hostedCluster.Name+"-") || len(nodePool.Name) != len(hostedCluster.Name)+6 {
				t.Errorf("expected name %q followed by a 5 character suffix, got %q", hostedCluster.Name+"-", nodePool.Name)
			}

			if diff := cmp.Diff(*original, tc.defaultNodePool); diff != "" {
				t.Errorf("BuildNodePoolManifest must not mutate the default NodePool (-want +got):\n%s", diff)
			}
			if got, source := nodePool.Spec.Platform.Azure, tc.defaultNodePool.Spec.Platform.Azure; got != nil && source != nil &&
				got.Image.AzureMarketplace != nil && got.Image.AzureMarketplace == source.Image.AzureMarketplace {
				t.Errorf("the new NodePool must not share the default NodePool's marketplace image")
			}
		})
	}
}
