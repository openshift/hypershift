//go:build e2ev2

package lifecycle

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/test/e2e/v2/util/mirrorregistry"

	imagev1 "github.com/openshift/api/image/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestAWSPlatformConfigClusterSpecs(t *testing.T) {
	t.Setenv("HYPERSHIFT_ETCD_KMS_KEY_ARN", "")
	t.Run("When AWS cluster specs are built, it should use public-only networking except for Karpenter and deterministic-lb variants", func(t *testing.T) {
		t.Setenv("EXTRA_ARGS", "")
		t.Setenv("HYPERSHIFT_STORAGE_KMS_KEY_ALIAS", "")
		t.Setenv("HYPERSHIFT_DETERMINISTIC_LB_EIP", "eipalloc-test")
		t.Setenv("HYPERSHIFT_DETERMINISTIC_LB_SUBNET", "subnet-test")
		g := NewWithT(t)
		specs := (&AWSPlatformConfig{}).ClusterSpecs(t.Context(), "release-image", "n1-image")
		g.Expect(specs).To(HaveLen(14))
		for _, spec := range specs {
			switch spec.Variant {
			case "public", "public-rollouts", "managed-dns", "upgrade", "autoscaling", "external-oidc", "image-mirroring", "etcd-sharded", "kms-reencryption", "registry-overrides", "reg-overrides-upgrade":
				g.Expect(spec.CreateArgs).To(ContainElement("--public-only"), "variant %s", spec.Variant)
			case "karpenter", "karpenter-upgrade":
				g.Expect(spec.CreateArgs).NotTo(ContainElement("--public-only"), "variant %s", spec.Variant)
				g.Expect(spec.CreateArgs).To(ContainElement("--endpoint-access=PublicAndPrivate"), "variant %s", spec.Variant)
			case "deterministic-lb":
				g.Expect(spec.CreateArgs).NotTo(ContainElement("--public-only"), "variant %s", spec.Variant)
				g.Expect(spec.CreateArgs).To(ContainElement("--endpoint-access=PublicAndPrivate"), "variant %s", spec.Variant)
				g.Expect(spec.CreateArgs).To(ContainElement("--kas-service-annotations=service.beta.kubernetes.io/aws-load-balancer-eip-allocations=eipalloc-test"), "variant %s", spec.Variant)
				g.Expect(spec.CreateArgs).To(ContainElement("--kas-service-annotations=service.beta.kubernetes.io/aws-load-balancer-subnets=subnet-test"), "variant %s", spec.Variant)
			default:
				t.Fatalf("unexpected AWS variant %q", spec.Variant)
			}
		}
	})
	for _, tc := range []struct{ name, eip, subnet string }{
		{name: "When both deterministic LB inputs are missing, it should retain the variant without annotation flags"},
		{name: "When only the EIP is set, it should retain the variant without annotation flags", eip: "eipalloc-test"},
		{name: "When only the subnet is set, it should retain the variant without annotation flags", subnet: "subnet-test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("EXTRA_ARGS", "")
			t.Setenv("HYPERSHIFT_STORAGE_KMS_KEY_ALIAS", "")
			t.Setenv("HYPERSHIFT_DETERMINISTIC_LB_EIP", tc.eip)
			t.Setenv("HYPERSHIFT_DETERMINISTIC_LB_SUBNET", tc.subnet)
			g := NewWithT(t)
			specs := (&AWSPlatformConfig{}).ClusterSpecs(t.Context(), "release-image", "n1-image")
			g.Expect(specs).To(ContainElement(And(
				HaveField("Variant", "deterministic-lb"),
				HaveField("CreateArgs", Not(ContainElement(HavePrefix("--kas-service-annotations=")))),
			)))
		})
	}
	t.Run("When AWS cluster specs are built, it should omit Azure dump credentials for every variant", func(t *testing.T) {
		g := NewWithT(t)
		specs := (&AWSPlatformConfig{}).ClusterSpecs(t.Context(), "release-image", "n1-image")
		g.Expect(specs).NotTo(BeEmpty())
		for _, spec := range specs {
			g.Expect(spec.DumpArgs).To(BeEmpty(), "variant %s", spec.Variant)
		}
	})

	t.Run("When AWS cluster specs are built, kms-reencryption variant is always present", func(t *testing.T) {
		specs := (&AWSPlatformConfig{}).ClusterSpecs(t.Context(), "release-image", "n1-image")
		var found bool
		for _, s := range specs {
			if s.Variant == "kms-reencryption" {
				found = true
			}
		}
		if !found {
			t.Fatal("kms-reencryption variant missing from ClusterSpecs")
		}
	})

	t.Run("When HYPERSHIFT_ETCD_KMS_KEY_ARN is set, kms-reencryption CreateArgs should include --kms-key-arn", func(t *testing.T) {
		t.Setenv("HYPERSHIFT_ETCD_KMS_KEY_ARN", "arn:aws:kms:us-east-1:123456789012:key/test-key")
		specs := (&AWSPlatformConfig{}).ClusterSpecs(t.Context(), "release-image", "n1-image")
		for _, s := range specs {
			if s.Variant == "kms-reencryption" {
				if !slices.Contains(s.CreateArgs, "--kms-key-arn=arn:aws:kms:us-east-1:123456789012:key/test-key") {
					t.Fatalf("kms-reencryption CreateArgs missing --kms-key-arn: %v", s.CreateArgs)
				}
				return
			}
		}
		t.Fatal("kms-reencryption variant not found")
	})

	t.Run("When HYPERSHIFT_ETCD_KMS_KEY_ARN is an alias, kms-reencryption CreateArgs should use the resolved ARN not the alias", func(t *testing.T) {
		t.Setenv("HYPERSHIFT_ETCD_KMS_KEY_ARN", "alias/hypershift-ci")
		const resolvedARN = "arn:aws:kms:us-east-1:123456789012:key/resolved-test-key"
		cfg := &AWSPlatformConfig{
			resolveKMSKeyARNFn: func(_ context.Context, _ string) (string, error) {
				return resolvedARN, nil
			},
		}
		specs := cfg.ClusterSpecs(t.Context(), "release-image", "n1-image")
		for _, s := range specs {
			if s.Variant == "kms-reencryption" {
				if !slices.Contains(s.CreateArgs, "--kms-key-arn="+resolvedARN) {
					t.Fatalf("kms-reencryption CreateArgs should use resolved ARN %q, got: %v", resolvedARN, s.CreateArgs)
				}
				if slices.Contains(s.CreateArgs, "--kms-key-arn=alias/hypershift-ci") {
					t.Fatalf("kms-reencryption CreateArgs must not use the alias: %v", s.CreateArgs)
				}
				return
			}
		}
		t.Fatal("kms-reencryption variant not found")
	})

	t.Run("When HYPERSHIFT_ETCD_KMS_KEY_ARN is not set, kms-reencryption CreateArgs should not include --kms-key-arn", func(t *testing.T) {
		t.Setenv("HYPERSHIFT_ETCD_KMS_KEY_ARN", "")
		specs := (&AWSPlatformConfig{}).ClusterSpecs(t.Context(), "release-image", "n1-image")
		for _, s := range specs {
			if s.Variant == "kms-reencryption" {
				for _, arg := range s.CreateArgs {
					if strings.HasPrefix(arg, "--kms-key-arn=") {
						t.Fatalf("kms-reencryption CreateArgs should not contain --kms-key-arn when env var is unset, got: %v", s.CreateArgs)
					}
				}
				return
			}
		}
		t.Fatal("kms-reencryption variant not found")
	})

	t.Run("When AWS cluster specs are built, the variant catalog is identical with and without HYPERSHIFT_ETCD_KMS_KEY_ARN", func(t *testing.T) {
		// The variant catalog must be static — create-guests and run-tests run in
		// separate shells, so any env-var-conditional variant would produce different
		// plans in the two steps and cause a mismatch.
		wantVariants := []string{
			"autoscaling", "deterministic-lb", "etcd-sharded", "external-oidc", "image-mirroring", "karpenter",
			"karpenter-upgrade", "kms-reencryption", "managed-dns", "public", "public-rollouts", "reg-overrides-upgrade", "registry-overrides", "upgrade",
		}
		for _, arn := range []string{"", "arn:aws:kms:us-east-1:123456789012:key/test-key"} {
			t.Setenv("HYPERSHIFT_ETCD_KMS_KEY_ARN", arn)
			specs := (&AWSPlatformConfig{}).ClusterSpecs(t.Context(), "release-image", "n1-image")
			got := make([]string, len(specs))
			for i, s := range specs {
				got[i] = s.Variant
			}
			slices.Sort(got)
			if !reflect.DeepEqual(got, wantVariants) {
				t.Errorf("HYPERSHIFT_ETCD_KMS_KEY_ARN=%q: variant catalog mismatch:\n got  %v\n want %v", arn, got, wantVariants)
			}
		}
	})
}

func TestAWSPlatformConfigTestMatrix(t *testing.T) {
	t.Run("When the default AWS plan is built, kms-reencryption is always in the parallel group", func(t *testing.T) {
		cfg := NewAWSPlatformConfig(AWSPlatformOptions{}, t.TempDir())
		matrix := cfg.TestMatrix()
		want := TestGroup{Name: "kms-reencryption", Variant: "kms-reencryption", LabelFilter: "etcd-encryption-reencryption"}
		if !slices.Contains(matrix.Parallel, want) {
			t.Fatalf("TestMatrix parallel group missing kms-reencryption: %+v", matrix.Parallel)
		}
	})

	t.Run("When the default AWS plan is built, ClusterSpecs and TestMatrix are consistent", func(t *testing.T) {
		cfg := NewAWSPlatformConfig(AWSPlatformOptions{}, t.TempDir())
		specs := cfg.ClusterSpecs(t.Context(), "current", "previous")
		plan := cfg.DefaultTestPlan()
		if err := plan.Validate(specs); err != nil {
			t.Fatalf("default AWS plan is invalid: %v", err)
		}
	})

	t.Run("When HYPERSHIFT_ETCD_KMS_KEY_ARN is set, the default plan still validates against ClusterSpecs", func(t *testing.T) {
		t.Setenv("HYPERSHIFT_ETCD_KMS_KEY_ARN", "arn:aws:kms:us-east-1:123456789012:key/test-key")
		cfg := NewAWSPlatformConfig(AWSPlatformOptions{}, t.TempDir())
		specs := cfg.ClusterSpecs(t.Context(), "current", "previous")
		plan := cfg.DefaultTestPlan()
		if err := plan.Validate(specs); err != nil {
			t.Fatalf("default AWS plan is invalid when HYPERSHIFT_ETCD_KMS_KEY_ARN is set: %v", err)
		}
	})

	t.Run("When the default AWS plan is built, it should validate and run the image-mirroring tests as a sequential lane ending with the removal", func(t *testing.T) {
		cfg := NewAWSPlatformConfig(AWSPlatformOptions{}, t.TempDir())
		plan := cfg.DefaultTestPlan()
		if err := plan.Validate(cfg.ClusterSpecs(t.Context(), "current", "previous")); err != nil {
			t.Fatalf("default AWS plan is invalid: %v", err)
		}
		for _, group := range plan.TestMatrix.Parallel {
			if group.Variant == "image-mirroring" {
				t.Fatalf("image-mirroring variant must not run in a parallel group: %+v", group)
			}
		}
		var lanes []SequentialGroup
		for _, group := range plan.TestMatrix.Sequential {
			if slices.ContainsFunc(group.Steps, func(step TestGroup) bool { return step.Variant == "image-mirroring" }) {
				lanes = append(lanes, group)
			}
		}
		if len(lanes) != 1 {
			t.Fatalf("expected exactly one sequential group using the image-mirroring variant, got %+v", lanes)
		}
		want := SequentialGroup{
			Name: "image-mirroring",
			Steps: []TestGroup{
				{Name: "image-mirroring", Variant: "image-mirroring", LabelFilter: "image-mirroring"},
				// The removal mutates the HC without restoring it, so it must be last.
				{Name: "image-mirroring-removal", Variant: "image-mirroring", LabelFilter: "image-mirroring-removal"},
			},
		}
		if !reflect.DeepEqual(lanes[0], want) {
			t.Fatalf("got %+v, want %+v", lanes[0], want)
		}
	})

	t.Run("When the default AWS plan is built, it should run nodepool-aws-efa as a separate sequential step on the public variant", func(t *testing.T) {
		cfg := NewAWSPlatformConfig(AWSPlatformOptions{}, t.TempDir())
		matrix := cfg.TestMatrix()
		var publicLane *SequentialGroup
		for i := range matrix.Sequential {
			if matrix.Sequential[i].Name == "public" {
				publicLane = &matrix.Sequential[i]
				break
			}
		}
		if publicLane == nil {
			t.Fatalf("missing public sequential lane in %+v", matrix.Sequential)
		}
		wantStep := TestGroup{
			Name:        "public-nodepool-aws-efa",
			Variant:     "public",
			LabelFilter: "nodepool-aws-efa",
		}
		if len(publicLane.Steps) < 2 || publicLane.Steps[len(publicLane.Steps)-1] != wantStep {
			t.Fatalf("expected public lane to end with %+v, got %+v", wantStep, publicLane.Steps)
		}
	})
}

// testCLIImage is a digest-pinned openshift/cli image reference used in lookup and setup tests.
const testCLIImage = "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:0a9d58f9d8dd969c7bd107319a2498a674fe4e6477185a44558f168d994b39a5"

func TestNewAWSPlatformConfig(t *testing.T) {
	t.Run("When the AWS config is built, it should retain the shared directory and the mirror registry factory", func(t *testing.T) {
		dir := t.TempDir()
		cfg := NewAWSPlatformConfig(AWSPlatformOptions{Region: "us-east-1", Zones: "us-east-1a,us-east-1b"}, dir)
		if cfg.sharedDir != dir || cfg.newMirrorRegistry == nil {
			t.Fatalf("unexpected config: %+v", cfg)
		}
	})
}

func TestAWSPlatformConfigImageMirroringClusterSpecs(t *testing.T) {
	t.Run("When AWS cluster specs are built, it should declare a single-replica image-mirroring variant consuming the fixture artifacts", func(t *testing.T) {
		t.Setenv("EXTRA_ARGS", "--instance-type=m5.large")
		dir := t.TempDir()
		cfg := NewAWSPlatformConfig(AWSPlatformOptions{}, dir)
		specs := cfg.ClusterSpecs(t.Context(), "current", "previous")
		var mirroring, autoscaling *ClusterSpec
		for i := range specs {
			switch specs[i].Variant {
			case "image-mirroring":
				if mirroring != nil {
					t.Fatal("duplicate image-mirroring variant")
				}
				mirroring = &specs[i]
			case "autoscaling":
				autoscaling = &specs[i]
			}
		}
		if mirroring == nil || autoscaling == nil {
			t.Fatalf("missing image-mirroring or autoscaling variant in %+v", specs)
		}
		// The autoscaling variant uses only the common args plus EXTRA_ARGS.
		commonAndExtra := autoscaling.CreateArgs
		if !slices.Contains(commonAndExtra, "--root-volume-type=gp3") || !slices.Contains(commonAndExtra, "--instance-type=m5.large") {
			t.Fatalf("unexpected common args: %v", commonAndExtra)
		}
		one := 1
		want := ClusterSpec{
			Variant:                 "image-mirroring",
			DestroyArgs:             autoscaling.DestroyArgs,
			InitialNodePoolReplicas: &one,
			CreateArgs: slices.Concat(commonAndExtra, []string{
				"--additional-trust-bundle=" + filepath.Join(dir, "mirror-registry-ca.pem"),
				"--image-content-sources=" + filepath.Join(dir, "mirror-registry-ics.yaml"),
			}),
		}
		if !reflect.DeepEqual(*mirroring, want) {
			t.Fatalf("got %+v, want %+v", *mirroring, want)
		}
	})
}

func TestDeterministicLBTestPlan(t *testing.T) {
	t.Run("When the dedicated deterministic-lb plan is loaded, it should validate against the AWS variant and select the lifecycle lane", func(t *testing.T) {
		t.Setenv("HYPERSHIFT_STORAGE_KMS_KEY_ALIAS", "")
		t.Setenv("HYPERSHIFT_DETERMINISTIC_LB_EIP", "eipalloc-test")
		t.Setenv("HYPERSHIFT_DETERMINISTIC_LB_SUBNET", "subnet-test")
		t.Setenv("E2E_EXPECTED_DETERMINISTIC_LB_IP", "192.0.2.1")
		g := NewWithT(t)

		cfg := NewAWSPlatformConfig(AWSPlatformOptions{}, t.TempDir())
		plan, err := ReadTestPlan(filepath.Join("plans", "deterministic-lb.yaml"))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(plan.Validate(cfg.ClusterSpecs(t.Context(), "current", "previous"))).To(Succeed())

		specs := plan.FilterClusterSpecs(cfg.ClusterSpecs(t.Context(), "current", "previous"))
		g.Expect(specs).To(HaveLen(1))
		g.Expect(specs[0].Variant).To(Equal("deterministic-lb"))
		g.Expect(specs[0].CreateArgs).To(ContainElement("--kas-service-annotations=service.beta.kubernetes.io/aws-load-balancer-eip-allocations=eipalloc-test"))
		g.Expect(specs[0].CreateArgs).To(ContainElement("--kas-service-annotations=service.beta.kubernetes.io/aws-load-balancer-subnets=subnet-test"))

		g.Expect(plan.TestMatrix.Sequential).To(HaveLen(1))
		g.Expect(plan.TestMatrix.Sequential[0].Steps).To(HaveLen(1))
		g.Expect(plan.TestMatrix.Sequential[0].Steps[0].Variant).To(Equal("deterministic-lb"))
		g.Expect(plan.TestMatrix.Sequential[0].Steps[0].LabelFilter).To(Equal("deterministic-lb-ip"))
	})
	for _, tc := range []struct{ name, missing string }{
		{name: "When the EIP allocation is missing, it should reject the plan", missing: "HYPERSHIFT_DETERMINISTIC_LB_EIP"},
		{name: "When the subnet is missing, it should reject the plan", missing: "HYPERSHIFT_DETERMINISTIC_LB_SUBNET"},
		{name: "When the expected IP is missing, it should reject the plan", missing: "E2E_EXPECTED_DETERMINISTIC_LB_IP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HYPERSHIFT_STORAGE_KMS_KEY_ALIAS", "")
			t.Setenv("HYPERSHIFT_DETERMINISTIC_LB_EIP", "eipalloc-test")
			t.Setenv("HYPERSHIFT_DETERMINISTIC_LB_SUBNET", "subnet-test")
			t.Setenv("E2E_EXPECTED_DETERMINISTIC_LB_IP", "192.0.2.1")
			t.Setenv(tc.missing, "")
			g := NewWithT(t)
			cfg := NewAWSPlatformConfig(AWSPlatformOptions{}, t.TempDir())
			plan, err := ReadTestPlan(filepath.Join("plans", "deterministic-lb.yaml"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(plan.Validate(cfg.ClusterSpecs(t.Context(), "current", "previous"))).To(MatchError(ContainSubstring(tc.missing)))
		})
	}
}

func TestRegistryOverridesTestPlan(t *testing.T) {
	t.Run("When the dedicated registry-overrides plan is loaded, it should validate against the AWS variants and trust the job CA", func(t *testing.T) {
		t.Setenv("E2E_REGISTRY_OVERRIDES", "quay-proxy.ci.openshift.org/openshift/ci=mirror.example.com/openshift/release")
		g := NewWithT(t)

		dir := t.TempDir()
		cfg := NewAWSPlatformConfig(AWSPlatformOptions{}, dir)
		plan, err := ReadTestPlan(filepath.Join("plans", "registry-overrides.yaml"))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(plan.Validate(cfg.ClusterSpecs(t.Context(), "current", "previous"))).To(Succeed())

		trust := "--additional-trust-bundle=" + filepath.Join(dir, "mirror-registry-ho-ca.crt")
		specs := plan.FilterClusterSpecs(cfg.ClusterSpecs(t.Context(), "current", "previous"))
		g.Expect(specs).To(HaveLen(2))
		byVariant := map[string]ClusterSpec{}
		for _, spec := range specs {
			byVariant[spec.Variant] = spec
			g.Expect(spec.CreateArgs).To(ContainElements("--public-only", trust), "variant %s", spec.Variant)
			g.Expect(spec.CreateArgs).NotTo(ContainElement(HavePrefix("--feature-set")), "variant %s", spec.Variant)
			g.Expect(spec.InitialNodePoolReplicas).To(HaveValue(Equal(1)), "variant %s", spec.Variant)
			// create-guests appends a 10-character suffix to make the infra
			// ID, which prefixes IAM role names of up to 64 characters such
			// as <infra-id>-cloud-network-config-controller.
			g.Expect(len(spec.Variant)+len("-0123456789")+len("-cloud-network-config-controller")).To(BeNumerically("<=", 64), "variant %s", spec.Variant)
		}
		g.Expect(byVariant).To(HaveKey("registry-overrides"))
		g.Expect(byVariant["registry-overrides"].ReleaseImage).To(BeEmpty())
		g.Expect(byVariant).To(HaveKey("reg-overrides-upgrade"))
		g.Expect(byVariant["reg-overrides-upgrade"].ReleaseImage).To(Equal("previous"))

		g.Expect(plan.TestMatrix.Sequential).To(HaveLen(2))
		g.Expect(plan.TestMatrix.Sequential[0].Steps).To(HaveLen(2))
		g.Expect(plan.TestMatrix.Sequential[0].Steps[0].Variant).To(Equal("registry-overrides"))
		g.Expect(plan.TestMatrix.Sequential[0].Steps[0].LabelFilter).To(Equal("registry-overrides"))
		upgrade := plan.TestMatrix.Sequential[1].Steps
		g.Expect(upgrade).To(HaveLen(3))
		for _, step := range upgrade {
			g.Expect(step.Variant).To(Equal("reg-overrides-upgrade"), "step %s", step.Name)
		}
		g.Expect(upgrade[0].LabelFilter).To(Equal("registry-overrides"))
		g.Expect(upgrade[1].LabelFilter).To(Equal("control-plane-upgrade"))
		g.Expect(upgrade[2].LabelFilter).To(Equal("registry-overrides-upgrade"))
	})
	t.Run("When the registry overrides input is missing, it should reject the plan", func(t *testing.T) {
		t.Setenv("E2E_REGISTRY_OVERRIDES", "")
		g := NewWithT(t)
		cfg := NewAWSPlatformConfig(AWSPlatformOptions{}, t.TempDir())
		plan, err := ReadTestPlan(filepath.Join("plans", "registry-overrides.yaml"))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(plan.Validate(cfg.ClusterSpecs(t.Context(), "current", "previous"))).To(MatchError(ContainSubstring("E2E_REGISTRY_OVERRIDES")))
	})
}

type stubMirrorRegistry struct {
	setup func(context.Context, mirrorregistry.MirrorRequest) (*mirrorregistry.Result, error)
}

func (s stubMirrorRegistry) Setup(ctx context.Context, req mirrorregistry.MirrorRequest) (*mirrorregistry.Result, error) {
	return s.setup(ctx, req)
}

func TestAWSPlatformConfigPreCreate(t *testing.T) {
	for _, tt := range []struct {
		name          string
		emptyDir      bool
		missingStream bool
		newError      bool
		setupError    bool
		emptySources  bool
		writeError    bool
		wantError     string
	}{
		{name: "When the shared directory is set, it should set up the fixture and write artifacts"},
		{name: "When the shared directory is empty, it should fail before setup", emptyDir: true, wantError: "requires a shared directory"},
		{name: "When the CLI ImageStream is missing, it should return the lookup error", missingStream: true, wantError: "read ImageStream"},
		{name: "When registry initialization fails, it should return the error", newError: true, wantError: "initialize mirror registry"},
		{name: "When registry setup fails, it should return the error", setupError: true, wantError: "set up mirror registry"},
		{name: "When setup returns no image content sources, it should return the validation error", emptySources: true, wantError: "no image content sources"},
		{name: "When artifact writing fails, it should return the error", writeError: true, wantError: "write mirror registry file"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.emptyDir {
				dir = ""
			}
			if tt.writeError {
				dir = filepath.Join(dir, "missing")
			}
			cfg := NewAWSPlatformConfig(AWSPlatformOptions{}, dir)
			factoryCalled, setupCalled := false, false
			cfg.newMirrorRegistry = func(_ crclient.Client, opts mirrorregistry.Options) (mirrorRegistry, error) {
				factoryCalled = true
				if opts.CopierImage != testCLIImage {
					t.Fatalf("copier image = %s", opts.CopierImage)
				}
				if tt.newError {
					return nil, errors.New("initialization failed")
				}
				return stubMirrorRegistry{setup: func(ctx context.Context, req mirrorregistry.MirrorRequest) (*mirrorregistry.Result, error) {
					setupCalled = true
					if _, ok := ctx.Deadline(); !ok {
						t.Fatal("setup has no deadline")
					}
					want := mirrorregistry.MirrorRequest{Images: []mirrorregistry.ImageMapping{
						{From: mirrorregistry.DefaultRegistryImage},
						{From: mirrorregistry.DefaultRegistryImage, SourceRepository: "mirror-source.hypershift-e2e.invalid/libpod/registry"},
					}}
					if !reflect.DeepEqual(req, want) {
						t.Fatalf("request = %+v, want %+v", req, want)
					}
					if tt.setupError {
						return nil, errors.New("copy failed")
					}
					host := "mirror-registry-test-mirror-registry.apps.alesross-mc.alesross.hypershift.devcluster.openshift.com"
					result := &mirrorregistry.Result{
						Host:                host,
						CABundlePEM:         []byte("test-ca"),
						ImageContentSources: []hyperv1.ImageContentSource{{Source: "quay.io/libpod/registry", Mirrors: []string{host + "/quay.io/libpod/registry"}}},
					}
					if tt.emptySources {
						result.ImageContentSources = nil
					}
					return result, nil
				}}, nil
			}
			scheme := runtime.NewScheme()
			if err := imagev1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			builder := fake.NewClientBuilder().WithScheme(scheme)
			if !tt.missingStream {
				builder.WithObjects(cliStream(testCLIImage))
			}
			err := cfg.setupImageMirroring(t.Context(), builder.Build())
			if tt.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantError) {
					t.Fatalf("got %v, want error containing %q", err, tt.wantError)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			wantFactory := !tt.emptyDir && !tt.missingStream
			if factoryCalled != wantFactory || setupCalled != (wantFactory && !tt.newError) {
				t.Fatalf("factory called=%v, setup called=%v", factoryCalled, setupCalled)
			}
			if tt.wantError == "" {
				for _, name := range []string{"mirror-registry-ca.pem", "mirror-registry-ics.yaml", "mirror-registry.json"} {
					if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
						t.Fatal(err)
					}
				}
			}
		})
	}
}

func cliStream(ref string) *imagev1.ImageStream {
	return &imagev1.ImageStream{
		ObjectMeta: metav1.ObjectMeta{Namespace: "openshift", Name: "cli"},
		Status:     imagev1.ImageStreamStatus{Tags: []imagev1.NamedTagEventList{{Tag: "latest", Items: []imagev1.TagEvent{{DockerImageReference: ref}}}}},
	}
}
