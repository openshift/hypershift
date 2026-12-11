//go:build e2ev2

// run-tests dispatches the v2 e2e test suites in parallel, one per
// pre-created hosted cluster. Test groups and label filters are
// determined by the platform (HYPERSHIFT_PLATFORM env var).
package main

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sync"

	"github.com/openshift/hypershift/test/e2e/v2/lifecycle"
)

const (
	defaultTestBinary    = "bin/test-e2e-v2"
	defaultVerbose       = "false"
	defaultGinkgoTimeout = "3h"
)

// testResult captures the outcome of a single test group execution.
type testResult struct {
	name    string
	variant string
	err     error
}

// computeVariantResults aggregates group-level outcomes into per-variant
// pass/fail status. A variant passes only if every scheduled group/step for
// that variant ran and succeeded.
func computeVariantResults(matrix lifecycle.TestMatrix, results []testResult) *lifecycle.TestResults {
	expected := make(map[string]int)
	for _, g := range matrix.Parallel {
		expected[g.Variant]++
	}
	for _, sg := range matrix.Sequential {
		for _, step := range sg.Steps {
			expected[step.Variant]++
		}
	}

	passed := make(map[string]int, len(expected))
	failed := make(map[string]bool, len(expected))
	for _, r := range results {
		if r.err != nil {
			failed[r.variant] = true
		} else {
			passed[r.variant]++
		}
	}

	variants := make(map[string]bool, len(expected))
	for variant, want := range expected {
		variants[variant] = !failed[variant] && passed[variant] == want
	}
	return &lifecycle.TestResults{Variants: variants}
}

func resolveTestBinary() string {
	if binDir := os.Getenv("E2EV2_BIN_DIR"); binDir != "" {
		return filepath.Join(binDir, "test-e2e-v2")
	}
	return defaultTestBinary
}

func main() {
	log.SetFlags(log.LstdFlags)

	testBinary := resolveTestBinary()

	sharedDir := requireEnv("SHARED_DIR")
	artifactDir := requireEnv("ARTIFACT_DIR")

	eventuallyVerbose := os.Getenv("EVENTUALLY_VERBOSE")
	if eventuallyVerbose == "" {
		eventuallyVerbose = defaultVerbose
	}
	os.Setenv("EVENTUALLY_VERBOSE", eventuallyVerbose)

	if v := os.Getenv("RELEASE_IMAGE_LATEST"); v != "" {
		os.Setenv("E2E_LATEST_RELEASE_IMAGE", v)
	}

	manifest, err := lifecycle.ReadManifest(sharedDir)
	if err != nil {
		log.Fatalf("Failed to read cluster manifest: %v", err)
	}

	platform, err := lifecycle.NewPlatformConfig(os.Getenv("HYPERSHIFT_PLATFORM"), sharedDir)
	if err != nil {
		log.Fatalf("Failed to initialize platform config: %v", err)
	}

	// Let the platform set up any env vars it needs for tests.
	platform.SetupTestEnv(sharedDir)

	testPlanPath := os.Getenv("TEST_PLAN")
	plan, err := lifecycle.ResolveTestPlan(testPlanPath, platform)
	if err != nil {
		log.Fatalf("Failed to resolve test plan: %v", err)
	}
	log.Printf("Using test plan %q", plan.Name)

	if err := plan.TestMatrix.Validate(); err != nil {
		log.Fatalf("Invalid test plan: %v", err)
	}
	if azure, ok := platform.(*lifecycle.AzurePlatformConfig); ok {
		if err := azure.ValidateDeterministicLBInput(plan.TestMatrix.Variants()); err != nil {
			log.Fatalf("Invalid Azure test prerequisites: %v", err)
		}
	}

	clustersByVariant, err := plan.TestMatrix.ResolveVariants(manifest)
	if err != nil {
		log.Fatalf("Cannot resolve test plan variants: %v", err)
	}

	var (
		mu      sync.Mutex
		results []testResult
		wg      sync.WaitGroup
	)

	// Launch parallel test groups.
	for _, g := range plan.TestMatrix.Parallel {
		g := g
		entry := clustersByVariant[g.Variant]
		wg.Add(1)
		go func() {
			defer wg.Done()
			log.Printf("Running %s tests against %s...", g.Name, entry.Name)
			err := runTestBinary(testBinary, entry.Name, entry.Namespace, g.LabelFilter, g.Skip,
				filepath.Join(artifactDir, g.JUnitFile()))
			mu.Lock()
			results = append(results, testResult{name: g.Name, variant: g.Variant, err: err})
			mu.Unlock()
			if err != nil {
				log.Printf("%s tests FAILED: %v", g.Name, err)
			} else {
				log.Printf("%s tests PASSED", g.Name)
			}
		}()
	}

	// Launch sequential groups (each group runs in its own goroutine,
	// but steps within a group run one after another).
	for _, sg := range plan.TestMatrix.Sequential {
		sg := sg
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i, step := range sg.Steps {
				entry := clustersByVariant[step.Variant]
				log.Printf("Running %s tests against %s...", step.Name, entry.Name)
				err := runTestBinary(testBinary, entry.Name, entry.Namespace, step.LabelFilter, step.Skip,
					filepath.Join(artifactDir, step.JUnitFile()))
				mu.Lock()
				results = append(results, testResult{name: step.Name, variant: step.Variant, err: err})
				mu.Unlock()
				if err != nil {
					log.Printf("%s tests FAILED: %v — skipping remaining steps in %s", step.Name, err, sg.Name)
					return
				}
				log.Printf("%s tests PASSED", step.Name)
				if i < len(sg.Steps)-1 {
					log.Printf("Continuing to next step in %s...", sg.Name)
				}
			}
		}()
	}

	log.Println("Waiting for all test suites to complete...")
	wg.Wait()

	variantResults := computeVariantResults(plan.TestMatrix, results)
	if err := lifecycle.WriteTestResults(sharedDir, variantResults); err != nil {
		log.Printf("WARNING: Failed to write test results to %s: %v", sharedDir, err)
	} else {
		log.Printf("Wrote per-variant test results to %s/%s", sharedDir, lifecycle.TestResultsFileName)
	}

	// Summarize and exit.
	failed := 0
	for _, r := range results {
		if r.err != nil {
			log.Printf("FAIL: %s — %v", r.name, r.err)
			failed++
		} else {
			log.Printf("PASS: %s", r.name)
		}
	}
	if failed > 0 {
		log.Fatalf("%d test group(s) failed", failed)
	}
	log.Println("All test groups passed")
}

func runTestBinary(testBinary, clusterName, namespace, labelFilter, skip, junitPath string) error {
	ginkgoTimeout := os.Getenv("GINKGO_TIMEOUT")
	if ginkgoTimeout == "" {
		ginkgoTimeout = defaultGinkgoTimeout
	}

	args := []string{
		fmt.Sprintf("--ginkgo.label-filter=%s", labelFilter),
		// A label filter that matches nothing is a configuration error.
		"--ginkgo.fail-on-empty",
		fmt.Sprintf("--e2e.junit-report=%s", junitPath),
		fmt.Sprintf("--ginkgo.timeout=%s", ginkgoTimeout),
		"--ginkgo.v",
	}
	if skip != "" {
		args = append(args, fmt.Sprintf("--ginkgo.skip=%s", skip))
	}

	cmd := exec.Command(testBinary, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	cmd.Env = append(os.Environ(),
		fmt.Sprintf("E2E_HOSTED_CLUSTER_NAME=%s", clusterName),
		fmt.Sprintf("E2E_HOSTED_CLUSTER_NAMESPACE=%s", namespace),
	)

	return cmd.Run()
}

func requireEnv(key string) string {
	val := os.Getenv(key)
	if val == "" {
		log.Fatalf("Required environment variable %s is not set", key)
	}
	return val
}
