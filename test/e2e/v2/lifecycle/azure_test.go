//go:build e2ev2

package lifecycle

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
)

func TestAzureCredentialsFileFromEnv(t *testing.T) {
	tests := []struct {
		name string
		env  string
		want string
	}{
		{
			name: "When AZURE_CREDS is set, it should return the configured path",
			env:  "/etc/azure/custom-credentials.json",
			want: "/etc/azure/custom-credentials.json",
		},
		{
			name: "When AZURE_CREDS is unset, it should return the self-managed Azure default",
			want: defaultAzureCreds,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("AZURE_CREDS", test.env)
			if got := AzureCredentialsFileFromEnv(); got != test.want {
				t.Fatalf("AzureCredentialsFileFromEnv() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestAzurePlatformConfigClusterSpecs(t *testing.T) {
	t.Parallel()

	specs := (&AzurePlatformConfig{
		creds:     "/etc/hypershift-ci-jobs-self-managed-azure/credentials.json",
		location:  "centralus",
		dnsZoneRG: "os4-common",
	}).ClusterSpecs(t.Context(), "release-image", "n1-image")
	specsByVariant := make(map[string]ClusterSpec, len(specs))
	for _, spec := range specs {
		specsByVariant[spec.Variant] = spec
	}

	tests := []struct {
		name    string
		variant string
		want    int
	}{
		{
			name:    "When public Azure variant is configured, it should request two initial replicas",
			variant: "public",
			want:    2,
		},
		{
			name:    "When public-rollouts Azure variant is configured, it should request one initial replica",
			variant: "public-rollouts",
			want:    1,
		},
		{
			name:    "When the Azure performance variant is configured, it should request two initial replicas",
			variant: AzurePerformanceVariant,
			want:    2,
		},
		{
			name:    "When the deterministic LB Azure variant is configured, it should request one initial replica",
			variant: azureDeterministicLBVariant,
			want:    1,
		},
		{
			name:    "When upgrade Azure variant is configured, it should request two initial replicas",
			variant: "upgrade",
			want:    2,
		},
		{
			name:    "When private Azure variant is configured, it should request one initial replica",
			variant: "private",
			want:    1,
		},
		{
			name:    "When OAuth LoadBalancer Azure variant is configured, it should request one initial replica",
			variant: "oauth-lb",
			want:    1,
		},
		{
			name:    "When OAuth LoadBalancer private Azure variant is configured, it should request one initial replica",
			variant: "oauth-lb-private",
			want:    1,
		},
		{
			name:    "When external OIDC Azure variant is configured, it should request one initial replica",
			variant: "external-oidc",
			want:    1,
		},
		{
			name:    "When etcd sharded Azure variant is configured, it should request two initial replicas",
			variant: "etcd-sharded",
			want:    2,
		},
	}

	if len(specsByVariant) != len(tests) {
		t.Fatalf("got %d Azure variants, want %d", len(specsByVariant), len(tests))
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			spec, ok := specsByVariant[tt.variant]
			if !ok {
				t.Fatalf("Azure variant %q was not configured", tt.variant)
			}
			wantDestroyArgs := []string{
				"--azure-creds=/etc/hypershift-ci-jobs-self-managed-azure/credentials.json",
				"--location=centralus",
				"--dns-zone-rg-name=os4-common",
			}
			if !slices.Equal(spec.DestroyArgs, wantDestroyArgs) {
				t.Errorf("Azure variant %q destroy args = %v, want %v", tt.variant, spec.DestroyArgs, wantDestroyArgs)
			}
			for _, arg := range spec.DestroyArgs {
				if strings.HasPrefix(arg, "--diagnostics-") {
					t.Fatalf("teardown cannot accept %s", arg)
				}
			}
			if spec.InitialNodePoolReplicas == nil {
				t.Fatalf("Azure variant %q has no initial replica override", tt.variant)
			}
			if got := *spec.InitialNodePoolReplicas; got != tt.want {
				t.Errorf("Azure variant %q requests %d initial replicas, want %d", tt.variant, got, tt.want)
			}
			g := NewWithT(t)
			g.Expect(spec.CreateArgs).To(ContainElement("--diagnostics-storage-account-type=Managed"))
			g.Expect(spec.DumpArgs).To(Equal([]string{"--azure-creds=/etc/hypershift-ci-jobs-self-managed-azure/credentials.json"}))
			g.Expect(spec.DeferRolloutWait).To(Equal(tt.variant == "upgrade"), "variant %s DeferRolloutWait", tt.variant)
		})
	}
}

func TestAzureOAuthLBPrivateCreateArgs(t *testing.T) {
	t.Parallel()

	specs := (&AzurePlatformConfig{}).ClusterSpecs(t.Context(), "release-image", "n1-image")
	var spec *ClusterSpec
	for i := range specs {
		if specs[i].Variant == "oauth-lb-private" {
			spec = &specs[i]
			break
		}
	}
	if spec == nil {
		t.Fatal("oauth-lb-private variant was not configured")
	}

	// The oauth-lb-private variant combines private endpoint access with the
	// LoadBalancer OAuth publishing strategy; each flag encodes a distinct
	// contract that a regression could silently drop.
	wantArgs := []string{
		"--endpoint-access=Private",
		"--endpoint-access-private-nat-subnet-id=", // empty subnet id with zero-value config
		"--oauth-publishing-strategy=LoadBalancer",
	}
	for _, arg := range wantArgs {
		if !slices.Contains(spec.CreateArgs, arg) {
			t.Errorf("oauth-lb-private CreateArgs %v missing %q", spec.CreateArgs, arg)
		}
	}
}

func TestAzurePlatformConfigTestMatrix(t *testing.T) {
	t.Run("When the default Azure plan runs, it should exclude dedicated guests", func(t *testing.T) {
		plan := (&AzurePlatformConfig{}).DefaultTestPlan()
		g := NewWithT(t)
		g.Expect(plan.TestMatrix.Variants()).NotTo(ContainElement(AzurePerformanceVariant))
		g.Expect(plan.TestMatrix.Variants()).NotTo(ContainElement(azureDeterministicLBVariant))
	})
	t.Run("When the default Azure plan runs, it should select diagnostics checks on public and private clusters", func(t *testing.T) {
		matrix := (&AzurePlatformConfig{}).TestMatrix()
		var foundPublic, foundPrivate, foundBootstrap bool
		for _, group := range matrix.Parallel {
			if group.Variant == "private" && strings.Contains(group.LabelFilter, "azure-machine-diagnostics") {
				foundPrivate = true
			}
		}
		for _, lane := range matrix.Sequential {
			for _, group := range lane.Steps {
				if group.Variant == "public" {
					if strings.Contains(group.LabelFilter, "azure-machine-diagnostics-bootstrap") {
						foundBootstrap = true
					} else if strings.Contains(group.LabelFilter, "azure-machine-diagnostics") {
						foundPublic = true
					}
				}
			}
		}
		if !foundPublic || !foundPrivate || !foundBootstrap {
			t.Fatal("Azure diagnostics checks are missing from the default test matrix")
		}
	})
}

func TestAzureDeterministicLBPlan(t *testing.T) {
	plan, err := ReadTestPlan(filepath.Join("plans", "azure-deterministic-lb.yaml"))
	g := NewWithT(t)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(plan.Platform).To(Equal("azure"))
	g.Expect(plan.TestMatrix.Parallel).To(ConsistOf(TestGroup{
		Name: "azure-deterministic-lb", Variant: azureDeterministicLBVariant, LabelFilter: "azure-deterministic-lb-ip",
	}))

	t.Run("When Azure reserved an IPv4 address, it should configure the dedicated guest and export the expected IP to the suite", func(t *testing.T) {
		g := NewWithT(t)
		t.Setenv(deterministicLBIPEnv, "")
		t.Setenv("AZURE_PRIVATE_NAT_SUBNET_ID", "")
		sharedDir := t.TempDir()
		g.Expect(os.WriteFile(filepath.Join(sharedDir, azureDeterministicLBIPFile), []byte("192.0.2.42\n"), 0600)).To(Succeed())
		platform := NewAzurePlatformConfig(sharedDir)
		allSpecs := platform.ClusterSpecs(t.Context(), "release-image", "n1-image")
		g.Expect(plan.Validate(allSpecs)).To(Succeed())
		g.Expect(platform.ValidateDeterministicLBInput(plan.TestMatrix.Variants())).To(Succeed())
		specs := plan.FilterClusterSpecs(allSpecs)
		g.Expect(specs).To(HaveLen(1))
		g.Expect(specs[0].CreateArgs).To(ContainElements(
			"--external-dns-domain=",
			"--endpoint-access=Public",
			"--kas-service-annotations=service.beta.kubernetes.io/azure-load-balancer-ipv4=192.0.2.42",
		))
		platform.SetupTestEnv(sharedDir)
		g.Expect(os.Getenv(deterministicLBIPEnv)).To(Equal("192.0.2.42"))
	})

	t.Run("When the reserved IPv4 address is missing or invalid, it should reject only the dedicated plan", func(t *testing.T) {
		g := NewWithT(t)
		for address, want := range map[string]string{
			"":             "must provide the reserved Azure public IPv4 address",
			"invalid":      "invalid reserved Azure public IPv4 address from " + deterministicLBIPEnv,
			"2001:db8::42": "is not IPv4",
		} {
			t.Setenv(deterministicLBIPEnv, address)
			platform := NewAzurePlatformConfig("")
			allSpecs := platform.ClusterSpecs(t.Context(), "release-image", "n1-image")
			g.Expect(plan.Validate(allSpecs)).To(Succeed())
			g.Expect(platform.ValidateDeterministicLBInput(plan.TestMatrix.Variants())).To(MatchError(ContainSubstring(want)), "input %q", address)
			defaultPlan := platform.DefaultTestPlan()
			g.Expect(platform.ValidateDeterministicLBInput(defaultPlan.TestMatrix.Variants())).To(Succeed())
		}
	})

	t.Run("When the reservation path is unreadable, it should report the read error only for the dedicated variant", func(t *testing.T) {
		g := NewWithT(t)
		t.Setenv(deterministicLBIPEnv, "")
		sharedDir := t.TempDir()
		reservationPath := filepath.Join(sharedDir, azureDeterministicLBIPFile)
		g.Expect(os.Mkdir(reservationPath, 0700)).To(Succeed())
		platform := NewAzurePlatformConfig(sharedDir)
		err := platform.ValidateDeterministicLBInput(plan.TestMatrix.Variants())
		g.Expect(err).To(MatchError(ContainSubstring(reservationPath)))
		var readErr *os.PathError
		g.Expect(errors.As(err, &readErr)).To(BeTrue(), "preserve the underlying file read error")
		defaultPlan := platform.DefaultTestPlan()
		g.Expect(platform.ValidateDeterministicLBInput(defaultPlan.TestMatrix.Variants())).To(Succeed())
		t.Setenv(deterministicLBIPEnv, "192.0.2.42")
		g.Expect(NewAzurePlatformConfig(sharedDir).ValidateDeterministicLBInput(plan.TestMatrix.Variants())).To(Succeed())
	})
}
