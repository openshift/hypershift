//go:build e2ev2

package lifecycle

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"strings"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// ClusterSpec describes a single cluster and its CLI arguments for lifecycle tests.
type ClusterSpec struct {
	Variant      string   `json:"variant"`
	CreateArgs   []string `json:"createArgs,omitempty"`
	DestroyArgs  []string `json:"destroyArgs,omitempty"`
	DumpArgs     []string `json:"dumpArgs,omitempty"`
	ReleaseImage string   `json:"releaseImage,omitempty"` // override (empty = use default)

	// InitialNodePoolReplicas overrides the default initial NodePool replica count.
	// A nil value uses HYPERSHIFT_NODE_COUNT.
	InitialNodePoolReplicas *int `json:"initialNodePoolReplicas,omitempty"`

	// DeferRolloutWait allows create-guests to exit once this cluster is Available
	// and has guest CVO prerequisites ready, deferring its initial version rollout
	// wait to run-tests so independent test suites start without waiting on slow
	// N-1 upgrade guests.
	DeferRolloutWait bool `json:"deferRolloutWait,omitempty"`

	// RequiredEnv lists environment variables needed to provision and test this
	// variant. A missing input does not hide the variant from the catalog.
	RequiredEnv []string `json:"-"`
}

// TestGroup describes one logical group of e2e tests to execute.
type TestGroup struct {
	Name        string `json:"name"`
	Variant     string `json:"variant"`
	LabelFilter string `json:"labelFilter"`
	Skip        string `json:"skip,omitempty"`
}

// JUnitFile returns the deterministic JUnit XML filename for this
// test group, derived from the group name. It panics if the name
// contains path separators or traversal sequences; callers must
// validate the matrix before use.
func (g TestGroup) JUnitFile() string {
	if err := validateGroupName(g.Name); err != nil {
		panic(err.Error())
	}
	return fmt.Sprintf("junit_%s.xml", g.Name)
}

// validateGroupName checks that name is safe for use as a path
// component in JUnit filenames (no separators or traversal sequences).
func validateGroupName(name string) error {
	if strings.Contains(name, "/") || strings.Contains(name, "\\") || strings.Contains(name, "..") {
		return fmt.Errorf("invalid path component in test group name: %q", name)
	}
	return nil
}

// SequentialGroup runs its Steps one after another within a single
// goroutine. If any step fails, subsequent steps are skipped.
type SequentialGroup struct {
	Name  string      `json:"name"`
	Steps []TestGroup `json:"steps"`
}

// TestMatrix defines the full set of test groups for a platform.
// Parallel groups all run concurrently. Each SequentialGroup also
// runs concurrently with everything else, but its internal Steps
// run one after another.
type TestMatrix struct {
	Parallel   []TestGroup       `json:"parallel,omitempty"`
	Sequential []SequentialGroup `json:"sequential,omitempty"`
}

// Validate checks that all group names within the matrix are unique and safe
// for use as JUnit filename components. It also rejects variants assigned to
// different top-level execution lanes, because those lanes run concurrently.
func (m TestMatrix) Validate() error {
	seen := make(map[string]bool)
	variantLanes := make(map[string]string)
	var errs []error
	check := func(name string) {
		if err := validateGroupName(name); err != nil {
			errs = append(errs, err)
		}
		if seen[name] {
			errs = append(errs, fmt.Errorf("duplicate test group name: %q", name))
		}
		seen[name] = true
	}
	checkVariant := func(variant, lane string) {
		if previousLane, ok := variantLanes[variant]; ok && previousLane != lane {
			errs = append(errs, fmt.Errorf("variant %q is used by concurrent lanes %q and %q", variant, previousLane, lane))
			return
		}
		variantLanes[variant] = lane
	}
	for _, g := range m.Parallel {
		check(g.Name)
		checkVariant(g.Variant, "parallel/"+g.Name)
	}
	for i, sg := range m.Sequential {
		lane := fmt.Sprintf("sequential/%d/%s", i, sg.Name)
		for _, step := range sg.Steps {
			check(step.Name)
			checkVariant(step.Variant, lane)
		}
	}
	return errors.Join(errs...)
}

// Variants returns the unique cluster variants referenced by the
// matrix. No ordering is guaranteed.
func (m TestMatrix) Variants() []string {
	seen := make(map[string]bool)
	for _, g := range m.Parallel {
		seen[g.Variant] = true
	}
	for _, sg := range m.Sequential {
		for _, step := range sg.Steps {
			seen[step.Variant] = true
		}
	}
	variants := make([]string, 0, len(seen))
	for v := range seen {
		variants = append(variants, v)
	}
	return variants
}

// ResolveVariants resolves the selected manifest entries and checks that
// their prerequisites are still present before tests are dispatched.
func (m TestMatrix) ResolveVariants(manifest *ClusterManifest) (map[string]ClusterEntry, error) {
	resolved := make(map[string]ClusterEntry)
	var missing []string
	var errs []error

	for _, variant := range m.Variants() {
		entry, err := manifest.LookupCluster(variant)
		if err != nil {
			missing = append(missing, variant)
			continue
		}
		if err := validateRequiredEnv(variant, entry.RequiredEnv); err != nil {
			errs = append(errs, err)
		}
		resolved[variant] = entry
	}

	if len(missing) > 0 {
		errs = append(errs, fmt.Errorf("manifest missing variants: %v", missing))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return resolved, nil
}

func validateRequiredEnv(variant string, requiredEnv []string) error {
	var missing []string
	for _, key := range requiredEnv {
		if os.Getenv(key) == "" {
			missing = append(missing, key)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("variant %q requires %s, which are not set", variant, strings.Join(missing, ", "))
	}
	return nil
}

// PlatformConfig provides all platform-specific configuration for
// the v2 lifecycle binaries. Adding a new platform means implementing
// this interface — the cmd binaries should not need modification.
type PlatformConfig interface {
	// Name returns the CLI subcommand name (e.g., "azure", "aws").
	Name() string

	// DefaultBaseDomain returns the platform's default base domain.
	DefaultBaseDomain() string

	// ClusterSpecs returns the cluster variants this platform creates.
	//
	// Arguments:
	//   - ctx:          used for cancellable setup I/O (e.g. resolving a KMS key alias to an ARN).
	//   - releaseImage: pullspec of the current release under test (a tag or digest
	//     reference, not an OCP version string).
	//   - n1Image:      pullspec of the N-1 release used as the upgrade starting point.
	ClusterSpecs(ctx context.Context, releaseImage, n1Image string) []ClusterSpec

	// PreCreate runs platform-specific setup before clusters are
	// created (e.g., deploying OIDC providers that must be ready
	// before the cluster exists).
	PreCreate(ctx context.Context, cl crclient.WithWatch, namespace string) error

	// PostCreate runs platform-specific setup after clusters are
	// created (e.g., patching OperatorConfiguration).
	PostCreate(ctx context.Context, cl crclient.WithWatch, namespace string, clusterNames map[string]string) error

	// PostAvailable runs platform-specific operations after all
	// clusters reach the Available condition (e.g., waiting for
	// day-2 configuration transitions to complete). Control plane
	// components are guaranteed to exist at this point.
	PostAvailable(ctx context.Context, cl crclient.WithWatch, namespace string, clusterNames map[string]string) error

	// PostVersionRollout runs day-2 operations after all clusters
	// reach VersionState=Completed. Use this for configuration changes
	// that disrupt ClusterOperators (e.g., External OIDC), which would
	// block the initial version rollout if applied earlier.
	PostVersionRollout(ctx context.Context, cl crclient.WithWatch, namespace string, clusterNames map[string]string) error

	// DefaultTestPlan returns the full test plan for this platform,
	// selecting the variants referenced by its test matrix.
	DefaultTestPlan() TestPlan

	// TestMatrix returns the test groups for this platform.
	TestMatrix() TestMatrix

	// SetupTestEnv sets platform-specific environment variables
	// before test execution (e.g., reading subnet IDs from
	// SHARED_DIR files).
	SetupTestEnv(sharedDir string)
}

// ConcurrentPreCreatePlatform is an optional interface for platforms whose
// PreCreate setup can run concurrently with creating clusters that do not
// depend on PreCreate artifacts. Variants returned by PreCreateDependentVariants
// wait for PreCreate to succeed before their create command starts; all other
// variants begin immediately while PreCreate runs in the background.
type ConcurrentPreCreatePlatform interface {
	PreCreateDependentVariants() []string
}

// PerClusterPostVersionRolloutPlatform is an optional interface for platforms
// whose PostVersionRollout hook can run for each cluster independently as soon
// as that cluster completes its version rollout, overlapping day-2 transitions
// (such as External OIDC) with slower clusters still rolling out.
type PerClusterPostVersionRolloutPlatform interface {
	PostVersionRolloutCluster(ctx context.Context, cl crclient.WithWatch, namespace, variant, name string) error
}

// NewPlatformConfig creates a PlatformConfig for the given platform
// name. The sharedDir is passed for platforms that read fallback
// config from files.
func NewPlatformConfig(platform, sharedDir string) (PlatformConfig, error) {
	switch platform {
	case "azure", "":
		return NewAzurePlatformConfig(sharedDir), nil
	case "aws":
		return NewAWSPlatformConfig(AWSPlatformOptions{
			Region:    envOrDefault("HYPERSHIFT_AWS_REGION", "us-east-1"),
			Zones:     envOrDefault("HYPERSHIFT_AWS_ZONES", "us-east-1a"),
			ProwJobId: envOrDefault("PROW_JOB_ID", ""),
		}, sharedDir), nil
	case "gcp":
		return NewGCPPlatformConfig(sharedDir)
	default:
		return nil, fmt.Errorf("unsupported platform %q (supported: azure, aws, gcp)", platform)
	}
}

// DeriveClusterName builds a human-readable, deterministic cluster name
// from the prow job ID and cluster variant. The format is
// "{variant}-{hash10}" where hash10 is the first 10 hex characters of
// SHA-256(prowJobID), giving uniqueness per CI run while keeping the
// variant visible in artifacts and namespaces.
func DeriveClusterName(prowJobID, variant string) string {
	hash := sha256.Sum256([]byte(prowJobID))
	return variant + "-" + fmt.Sprintf("%x", hash)[:10]
}
