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

// create-guests creates HostedClusters in parallel for v2 e2e
// lifecycle tests. The number and configuration of clusters is
// determined by the platform (HYPERSHIFT_PLATFORM env var).
// It shells out to the hypershift CLI for cluster creation, runs
// platform-specific post-create hooks, then uses controller-runtime
// watches to wait for Available condition and version rollout
// completion. Cluster names are derived deterministically from
// PROW_JOB_ID and written to SHARED_DIR for downstream CI steps.
// JUnit XML is emitted to ARTIFACT_DIR on rollout failure.
package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/test/e2e/v2/lifecycle"

	configv1 "github.com/openshift/api/config/v1"
	imagev1 "github.com/openshift/api/image/v1"
	routev1 "github.com/openshift/api/route/v1"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"
	toolswatch "k8s.io/client-go/tools/watch"
	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

var scheme = runtime.NewScheme()

func init() {
	utilruntime.Must(hyperv1.AddToScheme(scheme))
	utilruntime.Must(corev1.AddToScheme(scheme))
	utilruntime.Must(appsv1.AddToScheme(scheme))
	utilruntime.Must(routev1.AddToScheme(scheme))
	utilruntime.Must(configv1.AddToScheme(scheme))
	utilruntime.Must(imagev1.AddToScheme(scheme))
	utilruntime.Must(batchv1.AddToScheme(scheme))
	utilruntime.Must(capiv1.AddToScheme(scheme))
}

const defaultNamespace = "clusters"

// envConfig captures the common environment configuration.
type envConfig struct {
	testPlanPath string
	prowJobID    string
	sharedDir    string
	artifactDir  string
	releaseImage string
	n1Image      string

	baseDomain  string
	nodeCount   int
	namespace   string
	externalDNS string
	etcdSC      string
	pullSecret  string

	platform         lifecycle.PlatformConfig
	hypershiftBinary string
	waitTimeout      time.Duration
	eventCollector   *clusterEventCollector
	guestClientFn    guestClientFunc
	providerLogFn    providerLogFunc
}

func main() {
	cfg := loadEnvConfig()

	ctx, cancel := context.WithTimeout(context.Background(), cfg.waitTimeout+10*time.Minute)
	defer cancel()

	if err := run(ctx, cfg); err != nil {
		log.Fatalf("Error: %v", err)
	}
}

func loadEnvConfig() envConfig {
	sharedDir := mustGetenv("SHARED_DIR")

	platform, err := lifecycle.NewPlatformConfig(os.Getenv("HYPERSHIFT_PLATFORM"), sharedDir)
	if err != nil {
		log.Fatalf("Failed to initialize platform config: %v", err)
	}

	cfg := envConfig{
		testPlanPath: os.Getenv("TEST_PLAN"),
		prowJobID:    mustGetenv("PROW_JOB_ID"),
		sharedDir:    sharedDir,
		artifactDir:  mustGetenv("ARTIFACT_DIR"),
		releaseImage: mustGetenv("RELEASE_IMAGE_LATEST"),
		n1Image:      os.Getenv("OCP_IMAGE_N1"),

		baseDomain:  envOrDefault("HYPERSHIFT_BASE_DOMAIN", platform.DefaultBaseDomain()),
		nodeCount:   envOrDefaultInt("HYPERSHIFT_NODE_COUNT", 3),
		namespace:   envOrDefault("HYPERSHIFT_NAMESPACE", defaultNamespace),
		externalDNS: os.Getenv("HYPERSHIFT_EXTERNAL_DNS_DOMAIN"),
		etcdSC:      os.Getenv("HYPERSHIFT_ETCD_STORAGE_CLASS"),
		pullSecret:  envOrDefault("PULL_SECRET", "/etc/ci-pull-credentials/.dockerconfigjson"),

		platform:         platform,
		hypershiftBinary: envOrDefault("HYPERSHIFT_BINARY", "hypershift"),
		waitTimeout:      45 * time.Minute,
		guestClientFn:    defaultGuestClient,
		providerLogFn:    defaultSaveProviderLogs,
	}

	if cfg.n1Image == "" {
		cfg.n1Image = cfg.releaseImage
	}

	return cfg
}

func run(ctx context.Context, cfg envConfig) error {
	plan, err := lifecycle.ResolveTestPlan(cfg.testPlanPath, cfg.platform)
	if err != nil {
		return fmt.Errorf("resolving test plan: %w", err)
	}
	log.Printf("Using test plan %q", plan.Name)

	allSpecs := cfg.platform.ClusterSpecs(ctx, cfg.releaseImage, cfg.n1Image)
	if err := plan.Validate(allSpecs); err != nil {
		return err
	}
	specs := plan.FilterClusterSpecs(allSpecs)
	if azure, ok := cfg.platform.(*lifecycle.AzurePlatformConfig); ok {
		if err := azure.ValidateDeterministicLBInput(plan.TestMatrix.Variants()); err != nil {
			return fmt.Errorf("validating Azure provisioning prerequisites: %w", err)
		}
	}

	// Phase 0: The manifest must exist before any infra is provisioned so
	// destroy-guests can always clean up, even if create-guests fails
	// before the HostedCluster CR is applied.
	log.Println("Phase 0: Computing cluster identities and writing manifest")
	named := make([]namedSpec, len(specs))
	clusterNames := make(map[string]string) // variant -> name
	entries := make([]lifecycle.ClusterEntry, len(specs))
	for i, spec := range specs {
		name := lifecycle.DeriveClusterName(cfg.prowJobID, spec.Variant)
		named[i] = namedSpec{ClusterSpec: spec, name: name}
		clusterNames[spec.Variant] = name
		entries[i] = lifecycle.ClusterEntry{
			Variant:     spec.Variant,
			Name:        name,
			InfraID:     name,
			Namespace:   cfg.namespace,
			DestroyArgs: spec.DestroyArgs,
			RequiredEnv: spec.RequiredEnv,
		}
		log.Printf("Cluster %s: name=%s", spec.Variant, name)
	}

	manifest := &lifecycle.ClusterManifest{
		Clusters: entries,
	}
	if err := lifecycle.WriteManifest(cfg.sharedDir, manifest); err != nil {
		return fmt.Errorf("writing cluster manifest: %w", err)
	}
	log.Printf("Wrote cluster manifest to %s/%s", cfg.sharedDir, lifecycle.ManifestFileName)

	// Phase 1 & 2: Run platform pre-create hooks and create clusters. Platforms
	// implementing ConcurrentPreCreatePlatform overlap PreCreate with creating
	// clusters that do not depend on PreCreate artifacts.
	log.Printf("Phase 1 & 2: Running platform pre-create hooks and creating %d clusters", len(named))
	mgmtClientPre, err := newMgmtClient()
	if err != nil {
		return fmt.Errorf("creating management cluster client for pre-create: %w", err)
	}
	collector := startClusterEventCollector(ctx, mgmtClientPre, cfg.namespace, named)
	defer collector.StopAll()
	cfg.eventCollector = collector
	createErrors, preCreateErr := runPreCreateAndCreate(ctx, cfg, mgmtClientPre, named)
	if err := checkCreateResults(named, createErrors, preCreateErr); err != nil {
		return err
	}

	// Phase 3: Some platforms need configuration applied after the HC CR
	// exists but before it becomes Available (e.g., patching OperatorConfiguration).
	log.Println("Phase 3: Running platform post-create hooks")
	mgmtClient, err := newMgmtClient()
	if err != nil {
		return fmt.Errorf("creating management cluster client: %w", err)
	}
	if err := cfg.platform.PostCreate(ctx, mgmtClient, cfg.namespace, clusterNames); err != nil {
		return fmt.Errorf("platform post-create hook: %w", err)
	}

	// Phase 4: Control plane components must exist before post-available
	// hooks can run; Available guarantees that.
	log.Println("Phase 4: Waiting for all clusters to become Available")
	availableErrors := waitForClustersAvailable(ctx, mgmtClient, cfg.namespace, named, cfg.waitTimeout)
	for _, ns := range named {
		if err := availableErrors[ns.Variant]; err != nil {
			log.Printf("ERROR: cluster %s (%s) did not become Available: %v", ns.name, ns.Variant, err)
		} else {
			log.Printf("Cluster %s (%s) is Available", ns.name, ns.Variant)
		}
	}
	for _, err := range availableErrors {
		if err != nil {
			return fmt.Errorf("one or more clusters did not become Available")
		}
	}

	// Phase 5: Some platforms need to wait for day-2 config transitions
	// that depend on control plane components existing.
	log.Println("Phase 5: Running platform post-available hooks")
	if err := cfg.platform.PostAvailable(ctx, mgmtClient, cfg.namespace, clusterNames); err != nil {
		return fmt.Errorf("platform post-available hook: %w", err)
	}

	// Phase 6 & 7: Wait for version rollout completion on all clusters. Platforms
	// implementing PerClusterPostVersionRolloutPlatform run day-2 operations for
	// each cluster as soon as its rollout completes, overlapping them with slower
	// clusters instead of waiting for a global barrier.
	log.Println("Phase 6: Waiting for version rollout completion on all clusters")
	perClusterPostRollout, hasPerClusterPostRollout := cfg.platform.(lifecycle.PerClusterPostVersionRolloutPlatform)
	var (
		postRolloutMu     sync.Mutex
		postRolloutErrors = make(map[string]error)
	)
	var onClusterRolledOut func(namedSpec)
	if hasPerClusterPostRollout {
		onClusterRolledOut = func(ns namedSpec) {
			log.Printf("Running post-version-rollout hook for %s (%s)", ns.name, ns.Variant)
			err := perClusterPostRollout.PostVersionRolloutCluster(ctx, mgmtClient, cfg.namespace, ns.Variant, ns.name)
			if err != nil {
				postRolloutMu.Lock()
				postRolloutErrors[ns.Variant] = err
				postRolloutMu.Unlock()
			}
		}
	}

	rolloutErrors := waitForVersionRollout(ctx, mgmtClient, cfg, named, onClusterRolledOut)
	anyRolloutFailed := false
	for _, ns := range named {
		if err := rolloutErrors[ns.Variant]; err != nil {
			log.Printf("ERROR: version rollout failed for %s (%s): %v", ns.name, ns.Variant, err)
			emitJUnitFailure(ctx, mgmtClient, cfg, ns.name, ns.Variant)
			anyRolloutFailed = true
		} else {
			log.Printf("Version rollout completed for %s (%s)", ns.name, ns.Variant)
			emitJUnitSuccess(cfg, ns.name, ns.Variant)
		}
	}

	if hasPerClusterPostRollout {
		for _, ns := range named {
			if err := postRolloutErrors[ns.Variant]; err != nil {
				return fmt.Errorf("platform post-version-rollout hook (%s): %w", ns.Variant, err)
			}
		}
	} else {
		// Phase 7: Day-2 operations that disrupt ClusterOperators (e.g., External OIDC)
		// run after rollout so they don't block the initial version completion.
		log.Println("Phase 7: Running platform post-version-rollout hooks (day-2 operations)")
		if err := cfg.platform.PostVersionRollout(ctx, mgmtClient, cfg.namespace, clusterNames); err != nil {
			return fmt.Errorf("platform post-version-rollout hook: %w", err)
		}
	}

	if anyRolloutFailed {
		return fmt.Errorf("one or more cluster version rollouts failed")
	}

	log.Println("All clusters are ready")
	return nil
}

func checkCreateResults(named []namedSpec, createErrors map[string]error, preCreateErr error) error {
	for _, ns := range named {
		if err, created := createErrors[ns.Variant]; created {
			if err != nil {
				log.Printf("ERROR: cluster %s (%s) creation failed: %v", ns.name, ns.Variant, err)
			} else {
				log.Printf("Cluster %s (%s) creation command completed", ns.name, ns.Variant)
			}
		}
	}
	if preCreateErr != nil {
		return fmt.Errorf("platform pre-create hook: %w", preCreateErr)
	}
	for _, err := range createErrors {
		if err != nil {
			return fmt.Errorf("one or more cluster create commands failed")
		}
	}
	return nil
}

// buildCreateArgs returns CLI arguments for creating a cluster.
func buildCreateArgs(cfg envConfig, ns namedSpec) []string {
	releaseImage := cfg.releaseImage
	if ns.ReleaseImage != "" {
		releaseImage = ns.ReleaseImage
	}
	nodeCount := cfg.nodeCount
	if ns.InitialNodePoolReplicas != nil {
		nodeCount = *ns.InitialNodePoolReplicas
	}

	args := []string{
		"create", "cluster", cfg.platform.Name(),
		"--name=" + ns.name,
		"--namespace=" + cfg.namespace,
		"--infra-id=" + ns.name,
		"--node-pool-replicas=" + strconv.Itoa(nodeCount),
		"--base-domain=" + cfg.baseDomain,
		"--pull-secret=" + cfg.pullSecret,
		"--release-image=" + releaseImage,
		"--generate-ssh",
	}

	if cfg.externalDNS != "" {
		args = append(args, "--external-dns-domain="+cfg.externalDNS)
	}
	if cfg.etcdSC != "" {
		args = append(args, "--etcd-storage-class="+cfg.etcdSC)
	}

	args = append(args, ns.CreateArgs...)

	return args
}

type namedSpec struct {
	lifecycle.ClusterSpec
	name string
}

func partitionPreCreateSpecs(specs []namedSpec, dependentVariants []string) (immediate, dependent []namedSpec) {
	depSet := make(map[string]struct{}, len(dependentVariants))
	for _, v := range dependentVariants {
		depSet[v] = struct{}{}
	}
	for _, ns := range specs {
		if _, ok := depSet[ns.Variant]; ok {
			dependent = append(dependent, ns)
		} else {
			immediate = append(immediate, ns)
		}
	}
	return immediate, dependent
}

func runPreCreateAndCreate(ctx context.Context, cfg envConfig, mgmtClientPre crclient.WithWatch, named []namedSpec) (map[string]error, error) {
	concurrentPlatform, ok := cfg.platform.(lifecycle.ConcurrentPreCreatePlatform)
	if !ok {
		if err := cfg.platform.PreCreate(ctx, mgmtClientPre, cfg.namespace); err != nil {
			return nil, err
		}
		return createClustersParallel(ctx, cfg, named), nil
	}

	immediate, dependent := partitionPreCreateSpecs(named, concurrentPlatform.PreCreateDependentVariants())
	log.Printf("Overlapping PreCreate with %d immediate cluster creates (%d deferred until PreCreate finishes)", len(immediate), len(dependent))

	results := make(map[string]error, len(named))
	var (
		mu           sync.Mutex
		wg           sync.WaitGroup
		preCreateErr error
	)

	launchCreate := func(ns namedSpec) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := createSingleCluster(ctx, cfg, ns)
			mu.Lock()
			results[ns.Variant] = err
			mu.Unlock()
		}()
	}

	for _, ns := range immediate {
		launchCreate(ns)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		preCreateErr = cfg.platform.PreCreate(ctx, mgmtClientPre, cfg.namespace)
		if preCreateErr != nil {
			return
		}
		for _, ns := range dependent {
			launchCreate(ns)
		}
	}()

	wg.Wait()
	return results, preCreateErr
}

func createSingleCluster(ctx context.Context, cfg envConfig, ns namedSpec) error {
	args := buildCreateArgs(cfg, ns)
	log.Printf("Creating %s cluster %s", ns.Variant, ns.name)
	log.Printf("Running: %s %v", cfg.hypershiftBinary, args)

	cmd := exec.CommandContext(ctx, cfg.hypershiftBinary, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func createClustersParallel(ctx context.Context, cfg envConfig, specs []namedSpec) map[string]error {
	results := make(map[string]error)
	var mu sync.Mutex
	var wg sync.WaitGroup

	for _, ns := range specs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := createSingleCluster(ctx, cfg, ns)

			mu.Lock()
			results[ns.Variant] = err
			mu.Unlock()
		}()
	}
	wg.Wait()
	return results
}

func newMgmtClient() (crclient.WithWatch, error) {
	restConfig, err := ctrl.GetConfig()
	if err != nil {
		return nil, fmt.Errorf("getting management cluster kubeconfig: %w", err)
	}
	restConfig.Dial = (&net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext
	return crclient.NewWithWatch(restConfig, crclient.Options{Scheme: scheme})
}

func waitForClustersAvailable(ctx context.Context, cl crclient.WithWatch, namespace string, specs []namedSpec, timeout time.Duration) map[string]error {
	results := make(map[string]error)
	var mu sync.Mutex
	var wg sync.WaitGroup

	for _, ns := range specs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			watchCtx, watchCancel := context.WithTimeout(ctx, timeout)
			defer watchCancel()

			err := watchForCondition(watchCtx, cl, namespace, ns.name, func(hc *hyperv1.HostedCluster) bool {
				for _, cond := range hc.Status.Conditions {
					if cond.Type == string(hyperv1.HostedClusterAvailable) && cond.Status == metav1.ConditionTrue {
						return true
					}
				}
				return false
			})

			mu.Lock()
			results[ns.Variant] = err
			mu.Unlock()
		}()
	}
	wg.Wait()
	return results
}

func waitForVersionRollout(ctx context.Context, cl crclient.WithWatch, cfg envConfig, specs []namedSpec, onComplete func(namedSpec)) map[string]error {
	results := make(map[string]error)
	var mu sync.Mutex
	var wg sync.WaitGroup

	for _, ns := range specs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			watchCtx, watchCancel := context.WithTimeout(ctx, cfg.waitTimeout)
			defer watchCancel()

			err := watchForCondition(watchCtx, cl, cfg.namespace, ns.name, func(hc *hyperv1.HostedCluster) bool {
				if hc.Status.Version == nil || len(hc.Status.Version.History) == 0 {
					return false
				}
				for _, entry := range hc.Status.Version.History {
					if entry.State != "" && entry.State != configv1.CompletedUpdate {
						return false
					}
					if entry.State == "" {
						return false
					}
				}
				var collected []recordedEvent
				if cfg.eventCollector != nil {
					collected = cfg.eventCollector.Snapshot(ns.name)
					cfg.eventCollector.Stop(ns.name)
				}
				if err := collectAndWriteInstallTiming(ctx, cl, cfg.guestClientFn, cfg.providerLogFn, cfg.artifactDir, ns.Variant, hc, collected); err != nil {
					log.Printf("WARNING: could not record install timing for %s: %v", ns.name, err)
				}
				return true
			})

			mu.Lock()
			results[ns.Variant] = err
			mu.Unlock()

			if err == nil && onComplete != nil {
				onComplete(ns)
			}
		}()
	}
	wg.Wait()
	return results
}

func watchForCondition(ctx context.Context, cl crclient.WithWatch, namespace, name string, predicate func(*hyperv1.HostedCluster) bool) error {
	fieldSelector := fields.OneTermEqualSelector("metadata.name", name).String()
	lw := &cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, opts metav1.ListOptions) (runtime.Object, error) {
			opts.FieldSelector = fieldSelector
			list := &hyperv1.HostedClusterList{}
			err := cl.List(ctx, list, &crclient.ListOptions{Raw: &opts, Namespace: namespace})
			return list, err
		},
		WatchFuncWithContext: func(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
			opts.FieldSelector = fieldSelector
			list := &hyperv1.HostedClusterList{}
			return cl.Watch(ctx, list, &crclient.ListOptions{Raw: &opts, Namespace: namespace})
		},
	}

	_, err := toolswatch.UntilWithSync(ctx, lw, &hyperv1.HostedCluster{}, nil,
		func(event watch.Event) (bool, error) {
			hc, ok := event.Object.(*hyperv1.HostedCluster)
			if !ok || hc == nil {
				return false, nil
			}
			logClusterProgress(hc)
			return predicate(hc), nil
		},
	)
	if err != nil {
		return fmt.Errorf("waiting for %s/%s: %w", namespace, name, err)
	}
	return nil
}

func logClusterProgress(hc *hyperv1.HostedCluster) {
	available := "Unknown"
	for _, cond := range hc.Status.Conditions {
		if cond.Type == string(hyperv1.HostedClusterAvailable) {
			available = string(cond.Status)
			break
		}
	}

	versionState := "<none>"
	if hc.Status.Version != nil && len(hc.Status.Version.History) > 0 {
		versionState = string(hc.Status.Version.History[0].State)
	}

	log.Printf("Cluster %s/%s: Available=%s, VersionState=%s",
		hc.Namespace, hc.Name, available, versionState)
}

func emitJUnitFailure(ctx context.Context, cl crclient.WithWatch, cfg envConfig, name, variant string) {
	hc := &hyperv1.HostedCluster{}
	_ = cl.Get(ctx, crclient.ObjectKey{Namespace: cfg.namespace, Name: name}, hc)

	degradedMsg := conditionMessage(hc, "Degraded")
	cvSucceedingMsg := conditionMessage(hc, string(hyperv1.ClusterVersionSucceeding))
	diagnostics := collectDiagnostics(ctx, cl, cfg.namespace, name, hc)

	junitXML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<testsuite name="hypershift install %s" tests="1" failures="1">
  <testcase name="hosted cluster version rollout succeeds">
    <failure message="hosted cluster version rollout never completed">
      <![CDATA[
error: hosted cluster version rollout never completed for %s (%s)
Degraded: %s
ClusterVersionSucceeding: %s
%s
      ]]>
    </failure>
  </testcase>
</testsuite>
`, name, name, variant, degradedMsg, cvSucceedingMsg, diagnostics)

	junitPath := filepath.Join(cfg.artifactDir, fmt.Sprintf("junit_hosted_cluster_%s.xml", name))
	if err := os.WriteFile(junitPath, []byte(junitXML), 0600); err != nil {
		log.Printf("WARNING: failed to write JUnit XML to %s: %v", junitPath, err)
	} else {
		log.Printf("Wrote JUnit failure XML to %s", junitPath)
	}
}

func emitJUnitSuccess(cfg envConfig, name, variant string) {
	junitXML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<testsuite name="hypershift install %s" tests="1" failures="0">
  <testcase name="hosted cluster version rollout succeeds">
    <system-out>
      <![CDATA[
info: hosted cluster version rollout completed successfully for %s (%s)
      ]]>
    </system-out>
  </testcase>
</testsuite>
`, name, name, variant)

	junitPath := filepath.Join(cfg.artifactDir, fmt.Sprintf("junit_hosted_cluster_%s.xml", name))
	if err := os.WriteFile(junitPath, []byte(junitXML), 0600); err != nil {
		log.Printf("WARNING: failed to write JUnit XML to %s: %v", junitPath, err)
	}
}

func conditionMessage(hc *hyperv1.HostedCluster, condType string) string {
	if hc == nil {
		return "<unknown>"
	}
	for _, cond := range hc.Status.Conditions {
		if cond.Type == condType {
			return cond.Message
		}
	}
	return "<unknown>"
}

func collectDiagnostics(ctx context.Context, cl crclient.WithWatch, namespace, name string, hc *hyperv1.HostedCluster) string {
	var sb strings.Builder

	if hc != nil && len(hc.Status.Conditions) > 0 {
		sb.WriteString("HostedCluster conditions:\n")
		for _, cond := range hc.Status.Conditions {
			fmt.Fprintf(&sb, "  %s\t%s\t%s\t%s\n", cond.Type, cond.Status, cond.Reason, cond.Message)
		}
	}

	np := &hyperv1.NodePool{}
	if err := cl.Get(ctx, crclient.ObjectKey{Namespace: namespace, Name: name}, np); err == nil {
		sb.WriteString("NodePool conditions:\n")
		for _, cond := range np.Status.Conditions {
			fmt.Fprintf(&sb, "  %s\t%s\t%s\t%s\n", cond.Type, cond.Status, cond.Reason, cond.Message)
		}
	}

	return sb.String()
}

func mustGetenv(key string) string {
	val := os.Getenv(key)
	if val == "" {
		log.Fatalf("%s environment variable is required", key)
	}
	return val
}

func envOrDefault(key, defaultVal string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return defaultVal
}

func envOrDefaultInt(key string, defaultVal int) int {
	val := os.Getenv(key)
	if val == "" {
		return defaultVal
	}
	n, err := strconv.Atoi(val)
	if err != nil {
		log.Printf("WARNING: invalid integer for %s=%q, using default %d", key, val, defaultVal)
		return defaultVal
	}
	return n
}
