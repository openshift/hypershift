//go:build e2ev2

package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	v2util "github.com/openshift/hypershift/test/e2e/v2/util"

	operatorv1 "github.com/openshift/api/operator/v1"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// AzurePerformanceVariant identifies the guest selected by the performance CI plan.
	AzurePerformanceVariant = "perf"
	// AzurePerformanceInitialReplicas is the starting worker count for that guest.
	AzurePerformanceInitialReplicas = 2

	azureDeterministicLBVariant = "azure-deterministic-lb"
	deterministicLBIPEnv        = "E2E_EXPECTED_DETERMINISTIC_LB_IP"
	azureDeterministicLBIPFile  = "azure_deterministic_lb_ip"

	defaultAzureCreds     = "/etc/hypershift-ci-jobs-self-managed-azure/credentials.json"
	defaultAzureLocation  = "centralus"
	defaultAzureDNSZoneRG = "os4-common"

	defaultOIDCIssuerURL      = "https://smazure.blob.core.windows.net/smazure"
	defaultSATokenKeyPath     = "/etc/hypershift-ci-jobs-self-managed-azure-e2e/serviceaccount-signer.private"
	defaultWorkloadIdentities = "/etc/hypershift-ci-jobs-self-managed-azure-e2e/workload-identities.json"
	defaultEncryptionKeyID    = "/etc/hypershift-ci-jobs-self-managed-azure-e2e/AZURE_ENCRYPTION_KEY_ID"
)

// AzurePlatformConfig holds Azure-specific configuration for the
// hypershift CLI.
type AzurePlatformConfig struct {
	creds              string
	location           string
	oidcIssuerURL      string
	saTokenKeyPath     string
	workloadIdentities string
	dnsZoneRG          string
	privateNATSubnetID string
	sharedDir          string
	encryptionKeyID    string
	deterministicLBIP  string
	deterministicLBSrc string
	deterministicLBErr error

	marketplacePublisher string
	marketplaceOffer     string
	marketplaceSKU       string
	marketplaceVersion   string

	externalOIDC externalOIDCSetup
}

// NewAzurePlatformConfig reads Azure-specific configuration from
// environment variables with CI defaults.
func NewAzurePlatformConfig(sharedDir string) *AzurePlatformConfig {
	cfg := &AzurePlatformConfig{
		creds:              AzureCredentialsFileFromEnv(),
		location:           envOrDefault("HYPERSHIFT_AZURE_LOCATION", defaultAzureLocation),
		oidcIssuerURL:      envOrDefault("AZURE_OIDC_ISSUER_URL", defaultOIDCIssuerURL),
		saTokenKeyPath:     envOrDefault("AZURE_SA_TOKEN_ISSUER_KEY_PATH", defaultSATokenKeyPath),
		workloadIdentities: envOrDefault("AZURE_WORKLOAD_IDENTITIES_FILE", defaultWorkloadIdentities),
		dnsZoneRG:          defaultAzureDNSZoneRG,
		sharedDir:          sharedDir,
		externalOIDC:       externalOIDCSetup{sharedDir: sharedDir},
		deterministicLBIP:  strings.TrimSpace(os.Getenv(deterministicLBIPEnv)),
		deterministicLBSrc: deterministicLBIPEnv,

		marketplacePublisher: os.Getenv("HYPERSHIFT_AZURE_MARKETPLACE_IMAGE_PUBLISHER"),
		marketplaceOffer:     os.Getenv("HYPERSHIFT_AZURE_MARKETPLACE_IMAGE_OFFER"),
		marketplaceSKU:       os.Getenv("HYPERSHIFT_AZURE_MARKETPLACE_IMAGE_SKU"),
		marketplaceVersion:   os.Getenv("HYPERSHIFT_AZURE_MARKETPLACE_IMAGE_VERSION"),
	}

	if cfg.deterministicLBIP == "" && sharedDir != "" {
		path := filepath.Join(sharedDir, azureDeterministicLBIPFile)
		data, err := os.ReadFile(path)
		if err == nil {
			cfg.deterministicLBIP = strings.TrimSpace(string(data))
			cfg.deterministicLBSrc = path
		} else if !errors.Is(err, os.ErrNotExist) {
			cfg.deterministicLBErr = fmt.Errorf("reading the reserved Azure LoadBalancer IP: %w", err)
		}
	}

	cfg.privateNATSubnetID = os.Getenv("AZURE_PRIVATE_NAT_SUBNET_ID")
	if cfg.privateNATSubnetID == "" && sharedDir != "" {
		if data, err := os.ReadFile(filepath.Join(sharedDir, "azure_private_nat_subnet_id")); err == nil {
			cfg.privateNATSubnetID = strings.TrimSpace(string(data))
		}
	}
	if cfg.privateNATSubnetID == "" {
		log.Printf("WARNING: AZURE_PRIVATE_NAT_SUBNET_ID is not set; private cluster creation will fail")
	}

	cfg.encryptionKeyID = os.Getenv("AZURE_ENCRYPTION_KEY_ID")
	if cfg.encryptionKeyID == "" {
		if data, err := os.ReadFile(defaultEncryptionKeyID); err == nil {
			cfg.encryptionKeyID = strings.TrimSpace(string(data))
		}
	}
	if cfg.encryptionKeyID == "" {
		log.Printf("WARNING: AZURE_ENCRYPTION_KEY_ID is not set; secret encryption tests will be skipped")
	}

	if cfg.marketplaceSKU == "" && cfg.marketplacePublisher != "" && sharedDir != "" {
		if data, err := os.ReadFile(filepath.Join(sharedDir, "azure-marketplace-image-sku")); err == nil {
			cfg.marketplaceSKU = strings.TrimSpace(string(data))
		}
	}
	if cfg.marketplaceVersion == "" && cfg.marketplacePublisher != "" && sharedDir != "" {
		if data, err := os.ReadFile(filepath.Join(sharedDir, "azure-marketplace-image-version")); err == nil {
			cfg.marketplaceVersion = strings.TrimSpace(string(data))
		}
	}

	return cfg
}

// AzureCredentialsFileFromEnv returns the configured Azure credentials path,
// using the self-managed E2E default when AZURE_CREDS is unset.
func AzureCredentialsFileFromEnv() string {
	return envOrDefault("AZURE_CREDS", defaultAzureCreds)
}

func (a *AzurePlatformConfig) Name() string { return "azure" }

// ValidateDeterministicLBInput checks the reserved IPv4 only when the dedicated
// Azure variant is selected for provisioning or test execution.
func (a *AzurePlatformConfig) ValidateDeterministicLBInput(variants []string) error {
	if !slices.Contains(variants, azureDeterministicLBVariant) {
		return nil
	}
	if a.deterministicLBErr != nil {
		return a.deterministicLBErr
	}
	if a.deterministicLBIP == "" {
		return fmt.Errorf("%s or SHARED_DIR/%s must provide the reserved Azure public IPv4 address", deterministicLBIPEnv, azureDeterministicLBIPFile)
	}
	ip, err := netip.ParseAddr(a.deterministicLBIP)
	if err != nil {
		return fmt.Errorf("invalid reserved Azure public IPv4 address from %s: %w", a.deterministicLBSrc, err)
	}
	if !ip.Is4() {
		return fmt.Errorf("reserved Azure public address %s from %s is not IPv4", ip, a.deterministicLBSrc)
	}
	return nil
}

func (a *AzurePlatformConfig) DefaultBaseDomain() string {
	return "hcp-sm-azure.azure.devcluster.openshift.com"
}

func (a *AzurePlatformConfig) ClusterSpecs(_ context.Context, releaseImage, n1Image string) []ClusterSpec {
	destroyArgs := []string{
		"--azure-creds=" + a.creds,
		"--location=" + a.location,
		"--dns-zone-rg-name=" + a.dnsZoneRG,
	}

	commonArgs := []string{
		"--azure-creds=" + a.creds,
		"--diagnostics-storage-account-type=Managed",
		"--location=" + a.location,
		"--oidc-issuer-url=" + a.oidcIssuerURL,
		"--sa-token-issuer-private-key-path=" + a.saTokenKeyPath,
		"--workload-identities-file=" + a.workloadIdentities,
		"--assign-service-principal-roles",
		"--dns-zone-rg-name=" + a.dnsZoneRG,
	}

	if a.marketplacePublisher != "" {
		commonArgs = append(commonArgs, "--marketplace-publisher="+a.marketplacePublisher)
		commonArgs = append(commonArgs, "--marketplace-offer="+a.marketplaceOffer)
		if a.marketplaceSKU != "" {
			commonArgs = append(commonArgs, "--marketplace-sku="+a.marketplaceSKU)
		}
		if a.marketplaceVersion != "" {
			commonArgs = append(commonArgs, "--marketplace-version="+a.marketplaceVersion)
		}
	}

	// Parse EXTRA_ARGS from environment if provided
	var extraArgs []string
	if envArgs := os.Getenv("EXTRA_ARGS"); envArgs != "" {
		extraArgs = strings.Fields(envArgs)
	}

	clusterArgs := func(args ...string) []string {
		return slices.Concat(commonArgs, args, extraArgs)
	}

	var kmsExtraArgs []string
	if a.encryptionKeyID != "" {
		kmsExtraArgs = append(kmsExtraArgs, "--encryption-key-id="+a.encryptionKeyID)
	}

	oneInitialReplica := 1
	twoInitialReplicas := 2
	performanceInitialReplicas := AzurePerformanceInitialReplicas

	return []ClusterSpec{
		{
			Variant:                 "public",
			DestroyArgs:             destroyArgs,
			CreateArgs:              clusterArgs(kmsExtraArgs...),
			DumpArgs:                []string{"--azure-creds=" + a.creds},
			InitialNodePoolReplicas: &twoInitialReplicas,
		},
		{
			// Dedicated single-replica guest for heavy nodepool rollout tests so
			// rollout suites run in parallel with the public suite instead of
			// serially behind it.
			Variant:                 "public-rollouts",
			DestroyArgs:             destroyArgs,
			CreateArgs:              clusterArgs(),
			DumpArgs:                []string{"--azure-creds=" + a.creds},
			InitialNodePoolReplicas: &oneInitialReplica,
		},
		{
			// Scaling changes the guest's capacity, so the benchmark runs in
			// isolation from other specs. Use the legacy benchmark's default
			// etcd encryption configuration.
			Variant:                 AzurePerformanceVariant,
			DestroyArgs:             destroyArgs,
			CreateArgs:              clusterArgs(),
			DumpArgs:                []string{"--azure-creds=" + a.creds},
			InitialNodePoolReplicas: &performanceInitialReplicas,
		},
		{
			// The management HyperShift Operator must be installed with
			// TechPreviewNoUpgrade for the HostedCluster to persist the annotation.
			Variant:                 azureDeterministicLBVariant,
			DestroyArgs:             destroyArgs,
			DumpArgs:                []string{"--azure-creds=" + a.creds},
			InitialNodePoolReplicas: &oneInitialReplica,
			CreateArgs: append(clusterArgs(),
				// Keep the dedicated scenario's topology and publishing mode even
				// when EXTRA_ARGS or job defaults specify a different setup.
				"--external-dns-domain=",
				"--endpoint-access=Public",
				"--kas-service-annotations=service.beta.kubernetes.io/azure-load-balancer-ipv4="+a.deterministicLBIP,
			),
		},
		{
			Variant:                 "private",
			DestroyArgs:             destroyArgs,
			DumpArgs:                []string{"--azure-creds=" + a.creds},
			InitialNodePoolReplicas: &oneInitialReplica,
			CreateArgs: clusterArgs(
				"--endpoint-access=Private",
				"--endpoint-access-private-nat-subnet-id="+a.privateNATSubnetID,
			),
		},
		{
			Variant:                 "oauth-lb",
			DestroyArgs:             destroyArgs,
			DumpArgs:                []string{"--azure-creds=" + a.creds},
			InitialNodePoolReplicas: &oneInitialReplica,
			CreateArgs:              clusterArgs("--oauth-publishing-strategy=LoadBalancer"),
		},
		{
			Variant:                 "oauth-lb-private",
			DestroyArgs:             destroyArgs,
			DumpArgs:                []string{"--azure-creds=" + a.creds},
			InitialNodePoolReplicas: &oneInitialReplica,
			CreateArgs: clusterArgs(append(kmsExtraArgs,
				"--endpoint-access=Private",
				"--endpoint-access-private-nat-subnet-id="+a.privateNATSubnetID,
				"--oauth-publishing-strategy=LoadBalancer",
			)...),
		},
		{
			Variant:                 "upgrade",
			DestroyArgs:             destroyArgs,
			DumpArgs:                []string{"--azure-creds=" + a.creds},
			ReleaseImage:            n1Image,
			DeferRolloutWait:        true,
			InitialNodePoolReplicas: &twoInitialReplicas,
			CreateArgs:              clusterArgs("--control-plane-availability-policy=HighlyAvailable"),
		},
		{
			Variant:                 "external-oidc",
			DestroyArgs:             destroyArgs,
			DumpArgs:                []string{"--azure-creds=" + a.creds},
			InitialNodePoolReplicas: &oneInitialReplica,
			CreateArgs:              clusterArgs(),
		},
		// Etcd sharding can only be configured at creation time, so it needs a
		// dedicated cluster rather than being layered onto an existing variant.
		// The EtcdSharding feature gate is TechPreviewNoUpgrade and gates the
		// spec.etcd.managed.shards field itself, so unless the HyperShift
		// Operator is installed with --tech-preview-no-upgrade the field is
		// absent from the CRD, the shards are dropped at admission, and the
		// specs skip via etcdShardsOrSkip.
		{
			Variant:                 "etcd-sharded",
			DestroyArgs:             destroyArgs,
			DumpArgs:                []string{"--azure-creds=" + a.creds},
			InitialNodePoolReplicas: &twoInitialReplicas,
			CreateArgs: clusterArgs(append(
				// Shards run 3 replicas, which needs an HA control plane.
				[]string{"--control-plane-availability-policy=HighlyAvailable"},
				v2util.EtcdShardingCreateArgs("")...,
			)...),
		},
	}
}

// PreCreateDependentVariants reports that no Azure cluster variant requires
// PreCreate artifacts (Keycloak) at creation time; Keycloak is only consumed
// in PostVersionRollout, so all Azure clusters can start creating concurrently.
func (a *AzurePlatformConfig) PreCreateDependentVariants() []string {
	return nil
}

// PreCreate deploys infrastructure needed before PostVersionRollout
// (e.g., the Keycloak OIDC provider for the external-oidc variant).
func (a *AzurePlatformConfig) PreCreate(ctx context.Context, cl crclient.WithWatch, namespace string) error {
	return a.externalOIDC.preCreate(ctx, cl)
}

// PostCreate runs variant-specific post-creation hooks for each cluster
// that was created by the lifecycle orchestrator.
func (a *AzurePlatformConfig) PostCreate(ctx context.Context, cl crclient.WithWatch, namespace string, clusterNames map[string]string) error {
	if publicName, ok := clusterNames["public"]; ok {
		if err := a.postCreatePublic(ctx, cl, namespace, publicName); err != nil {
			return err
		}
	}
	return nil
}

// PostAvailable runs after all clusters reach the Available condition.
// External OIDC setup runs here because the HC must be fully reconciled
// before the authentication config is patched: the HO needs to have
// created the HCP namespace and the HCCO must be running so that the
// issuer CA configmap and console client secret are propagated from the
// HC namespace → HCP namespace → guest openshift-config namespace
// before the console-operator deploys the console pod with OIDC auth.
func (a *AzurePlatformConfig) PostAvailable(ctx context.Context, cl crclient.WithWatch, namespace string, clusterNames map[string]string) error {
	return nil
}

func (a *AzurePlatformConfig) PostVersionRollout(ctx context.Context, cl crclient.WithWatch, namespace string, clusterNames map[string]string) error {
	return a.externalOIDC.postVersionRollout(ctx, cl, namespace, clusterNames)
}

func (a *AzurePlatformConfig) PostVersionRolloutCluster(ctx context.Context, cl crclient.WithWatch, namespace, variant, name string) error {
	return a.externalOIDC.postVersionRollout(ctx, cl, namespace, map[string]string{variant: name})
}

func (a *AzurePlatformConfig) postCreatePublic(ctx context.Context, cl crclient.Client, namespace, name string) error {
	hc := &hyperv1.HostedCluster{}
	if err := cl.Get(ctx, crclient.ObjectKey{Namespace: namespace, Name: name}, hc); err != nil {
		return fmt.Errorf("getting HostedCluster %s/%s: %w", namespace, name, err)
	}

	patch := crclient.MergeFrom(hc.DeepCopy())
	if hc.Spec.OperatorConfiguration == nil {
		hc.Spec.OperatorConfiguration = &hyperv1.OperatorConfiguration{}
	}
	hc.Spec.OperatorConfiguration.IngressOperator = &hyperv1.IngressOperatorSpec{
		EndpointPublishingStrategy: &operatorv1.EndpointPublishingStrategy{
			Type: operatorv1.LoadBalancerServiceStrategyType,
			LoadBalancer: &operatorv1.LoadBalancerStrategy{
				Scope: operatorv1.InternalLoadBalancer,
			},
		},
	}
	if err := cl.Patch(ctx, hc, patch); err != nil {
		return fmt.Errorf("patching HostedCluster %s/%s OperatorConfiguration: %w", namespace, name, err)
	}
	log.Printf("Patched public cluster %s/%s with OperatorConfiguration", namespace, name)
	return nil
}

func (a *AzurePlatformConfig) DefaultTestPlan() TestPlan {
	return TestPlan{
		Name:       "azure-full",
		Platform:   "azure",
		TestMatrix: a.TestMatrix(),
	}
}

func (a *AzurePlatformConfig) TestMatrix() TestMatrix {
	return TestMatrix{
		Parallel: []TestGroup{
			{
				Name:        "private",
				Variant:     "private",
				LabelFilter: "self-managed-azure-private || hosted-cluster-compliance || azure-machine-diagnostics",
			},
		},
		Sequential: []SequentialGroup{
			{
				Name: "public",
				Steps: []TestGroup{
					{
						Name:        "public",
						Variant:     "public",
						LabelFilter: "azure-machine-diagnostics || self-managed-azure-public || hosted-cluster-node-communication || hosted-cluster-cpo || nodepool-arm64 || secret-encryption || control-plane-workloads || hosted-cluster-security || nodepool-osimagestream || hosted-cluster-ingress || installation-diagnostics",
						Skip:        "KAS allowed CIDRs",
					},
					{
						Name:        "public-nodepool-rollouts",
						Variant:     "public",
						LabelFilter: "azure-machine-diagnostics-bootstrap || nodepool-vm-size-rollout || nodepool-disk-encryption || nodepool-ip-forwarding",
					},
				},
			},
			{
				Name: "public-rollouts",
				Steps: []TestGroup{
					{
						Name:    "public-nodepool-rollouts-2",
						Variant: "public-rollouts",
						LabelFilter: "nodepool-auto-repair || nodepool-replace-version-upgrade || nodepool-inplace-version-upgrade || " +
							"nodepool-n1-release || nodepool-n2-release || nodepool-osimagestream-upgrade",
					},
				},
			},
			{
				Name: "oauth-lb",
				Steps: []TestGroup{
					{
						Name:        "oauth-lb",
						Variant:     "oauth-lb",
						LabelFilter: "self-managed-azure-oauth-lb || hosted-cluster-health || hosted-cluster-metrics || hosted-cluster-image-registry",
					},
					{
						Name:    "oauth-lb-nodepool-config",
						Variant: "oauth-lb",
						LabelFilter: "nodepool-nto-replace-rollout || nodepool-nto-inplace-rollout || " +
							"nodepool-performance-profile || nodepool-mirror-config || nodepool-machineconfig-rollout",
					},
					{
						Name:        "oauth-lb-autoscaling",
						Variant:     "oauth-lb",
						LabelFilter: "nodepool-autoscaling-balancing",
					},
				},
			},
			{
				Name: "oauth-lb-private",
				Steps: []TestGroup{
					{
						Name:        "oauth-lb-private",
						Variant:     "oauth-lb-private",
						LabelFilter: "self-managed-azure-oauth-lb-private",
					},
					{
						// KMS rotation tests run after oauth-lb-private specs so they do not
						// disrupt the existing tests. oauth-lb-private is provisioned with
						// --encryption-key-id so the HostedCluster has KMS configured from
						// creation, which is required by the re-encryption test.
						// This lane finishes in ~14s today, so adding ~21min here does not
						// affect the critical path or approach the 150-minute job timeout.
						Name:        "oauth-lb-private-kms-reencryption",
						Variant:     "oauth-lb-private",
						LabelFilter: "etcd-encryption-reencryption",
					},
				},
			},
			{
				Name: "external-oidc",
				Steps: []TestGroup{
					{
						Name:        "external-oidc",
						Variant:     "external-oidc",
						LabelFilter: "external-oidc || global-pull-secret",
					},
					{
						Name:        "external-oidc-autoscaling",
						Variant:     "external-oidc",
						LabelFilter: "nodepool-autoscaling-scale-up-down",
					},
					{
						Name:        "external-oidc-trust-bundle",
						Variant:     "external-oidc",
						LabelFilter: "nodepool-trust-bundle",
					},
				},
			},
			{
				Name: "upgrade-and-chaos",
				Steps: []TestGroup{
					{
						Name:        "upgrade",
						Variant:     "upgrade",
						LabelFilter: "control-plane-upgrade",
					},
					{
						Name:        "post-upgrade-health",
						Variant:     "upgrade",
						LabelFilter: "hosted-cluster-health || control-plane-workloads",
					},
					{
						Name:        "control-plane-tls",
						Variant:     "upgrade",
						LabelFilter: "control-plane-pki-operator",
					},
					{
						Name:        "etcd-chaos",
						Variant:     "upgrade",
						LabelFilter: "etcd-chaos",
					},
				},
			},
			{
				Name: "etcd-sharding",
				Steps: []TestGroup{
					// Shard deployment, kube-apiserver routing, per-kind key
					// placement, shard member restart and day-2 immutability.
					{
						Name:        "etcd-sharding",
						Variant:     "etcd-sharded",
						LabelFilter: "etcd-sharding",
					},
					// Cluster operations with sharding enabled: runs after the
					// sharding specs so it also covers recovery from the shard
					// member restart.
					{
						Name:        "post-sharding-health",
						Variant:     "etcd-sharded",
						LabelFilter: "hosted-cluster-health || control-plane-workloads",
					},
				},
			},
		},
	}
}

// SetupTestEnv reads Azure-specific config from SHARED_DIR and sets
// environment variables for the test subprocesses.
func (a *AzurePlatformConfig) SetupTestEnv(sharedDir string) {
	azurePrivateNATSubnetID := os.Getenv("AZURE_PRIVATE_NAT_SUBNET_ID")
	if data, err := os.ReadFile(filepath.Join(sharedDir, "azure_private_nat_subnet_id")); err == nil {
		azurePrivateNATSubnetID = strings.TrimSpace(string(data))
	}
	os.Setenv("AZURE_PRIVATE_NAT_SUBNET_ID", azurePrivateNATSubnetID)
	if a.deterministicLBIP != "" {
		os.Setenv(deterministicLBIPEnv, a.deterministicLBIP)
	}

	setupExternalOIDCTestEnv(sharedDir)
}

func envOrDefault(key, defaultVal string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return defaultVal
}
