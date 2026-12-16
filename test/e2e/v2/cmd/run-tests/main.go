//go:build e2ev2

// run-tests dispatches the v2 e2e test suites in parallel, one per
// pre-created hosted cluster. Test groups and label filters are
// determined by the platform (HYPERSHIFT_PLATFORM env var).
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/openshift/hypershift/test/e2e/v2/lifecycle"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	defaultTestBinary    = "bin/test-e2e-v2"
	defaultVerbose       = "false"
	defaultGinkgoTimeout = "3h"
	defaultRolloutWait   = 45 * time.Minute
)

// testResult captures the outcome of a single test group execution.
type testResult struct {
	name    string
	variant string
	err     error
}

type rolloutWaitState struct {
	done chan struct{}
	err  error
}

// deferredRolloutWaiter coordinates per-variant initial version rollout waits
// for clusters whose create-guests rollout wait was deferred (RolloutPending=true).
// Multiple sequential steps targeting the same variant share a single wait.
type deferredRolloutWaiter struct {
	platform      lifecycle.PlatformConfig
	artifactDir   string
	waitTimeout   time.Duration
	newClientFn   func() (crclient.WithWatch, error)
	guestClientFn lifecycle.GuestClientFunc
	providerLogFn lifecycle.ProviderLogFunc

	clientOnce sync.Once
	client     crclient.WithWatch
	clientErr  error

	mu     sync.Mutex
	states map[string]*rolloutWaitState
}

func newDeferredRolloutWaiter(platform lifecycle.PlatformConfig, artifactDir string) *deferredRolloutWaiter {
	return &deferredRolloutWaiter{
		platform:      platform,
		artifactDir:   artifactDir,
		waitTimeout:   defaultRolloutWait,
		newClientFn:   lifecycle.NewMgmtClient,
		guestClientFn: lifecycle.DefaultGuestClient,
		providerLogFn: lifecycle.DefaultSaveProviderLogs,
		states:        make(map[string]*rolloutWaitState),
	}
}

func (w *deferredRolloutWaiter) ensureReady(ctx context.Context, entry lifecycle.ClusterEntry) error {
	if w == nil || !entry.RolloutPending {
		return nil
	}

	w.mu.Lock()
	state, exists := w.states[entry.Variant]
	if !exists {
		state = &rolloutWaitState{done: make(chan struct{})}
		w.states[entry.Variant] = state
	}
	w.mu.Unlock()

	if exists {
		select {
		case <-state.done:
			return state.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	defer close(state.done)
	state.err = w.waitCluster(ctx, entry)
	return state.err
}

func (w *deferredRolloutWaiter) waitCluster(ctx context.Context, entry lifecycle.ClusterEntry) error {
	w.clientOnce.Do(func() {
		w.client, w.clientErr = w.newClientFn()
	})
	if w.clientErr != nil {
		return fmt.Errorf("creating management cluster client for deferred rollout wait (%s): %w", entry.Variant, w.clientErr)
	}

	log.Printf("Waiting for deferred initial version rollout on %s (%s) before starting tests...", entry.Name, entry.Variant)
	err := lifecycle.WaitForSingleClusterVersionRollout(ctx, w.client, lifecycle.RolloutWaitOptions{
		Namespace:     entry.Namespace,
		Name:          entry.Name,
		Variant:       entry.Variant,
		ArtifactDir:   w.artifactDir,
		WaitTimeout:   w.waitTimeout,
		GuestClientFn: w.guestClientFn,
		ProviderLogFn: w.providerLogFn,
	})
	if err != nil {
		log.Printf("ERROR: deferred version rollout failed for %s (%s): %v", entry.Name, entry.Variant, err)
		lifecycle.EmitRolloutJUnitFailure(ctx, w.client, w.artifactDir, entry.Namespace, entry.Name, entry.Variant)
		return fmt.Errorf("deferred version rollout for %s (%s): %w", entry.Name, entry.Variant, err)
	}

	log.Printf("Deferred version rollout completed for %s (%s)", entry.Name, entry.Variant)
	lifecycle.EmitRolloutJUnitSuccess(w.artifactDir, entry.Name, entry.Variant)

	if perCluster, ok := w.platform.(lifecycle.PerClusterPostVersionRolloutPlatform); ok {
		if err := perCluster.PostVersionRolloutCluster(ctx, w.client, entry.Namespace, entry.Variant, entry.Name); err != nil {
			return fmt.Errorf("platform post-version-rollout hook (%s): %w", entry.Variant, err)
		}
	}
	return nil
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

	ctx := context.Background()
	rolloutWaiter := newDeferredRolloutWaiter(platform, artifactDir)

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
			if err := rolloutWaiter.ensureReady(ctx, entry); err != nil {
				mu.Lock()
				results = append(results, testResult{name: g.Name, variant: g.Variant, err: err})
				mu.Unlock()
				log.Printf("%s skipped because deferred cluster rollout failed: %v", g.Name, err)
				return
			}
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
				if err := rolloutWaiter.ensureReady(ctx, entry); err != nil {
					mu.Lock()
					results = append(results, testResult{name: step.Name, variant: step.Variant, err: err})
					mu.Unlock()
					log.Printf("%s skipped because deferred cluster rollout failed: %v — skipping remaining steps in %s", step.Name, err, sg.Name)
					return
				}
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
