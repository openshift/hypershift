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

// dump-guests collects diagnostic artifacts from all v2 e2e
// HostedClusters in parallel. Cluster identities are read from
// the cluster manifest written by create-guests to SHARED_DIR.
// It always exits 0 so that dump failures never block teardown.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/openshift/hypershift/test/e2e/v2/lifecycle"
)

type dumpClusterOptions struct {
	dumpGuestCluster      bool
	skipManagementCluster bool
	skipPodLogs           bool
}

func main() {
	hypershiftBinary := flag.String("hypershift-binary", "hypershift", "Path to the hypershift CLI binary")
	flag.Parse()

	sharedDir := os.Getenv("SHARED_DIR")
	if sharedDir == "" {
		log.Fatal("SHARED_DIR environment variable is required")
	}
	artifactDir := os.Getenv("ARTIFACT_DIR")
	if artifactDir == "" {
		log.Fatal("ARTIFACT_DIR environment variable is required")
	}

	manifest, err := lifecycle.ReadManifest(sharedDir)
	if err != nil {
		log.Fatalf("Failed to read cluster manifest: %v", err)
	}
	platform, err := lifecycle.NewPlatformConfig(os.Getenv("HYPERSHIFT_PLATFORM"), sharedDir)
	if err != nil {
		log.Fatalf("Failed to initialize platform config: %v", err)
	}

	alwaysDumpAll := strings.EqualFold(os.Getenv("E2E_ALWAYS_DUMP_ALL"), "true")
	var testResults *lifecycle.TestResults
	if alwaysDumpAll {
		log.Println("E2E_ALWAYS_DUMP_ALL=true; collecting full diagnostics for all clusters")
	} else {
		testResults, err = lifecycle.ReadTestResults(sharedDir)
		if err != nil {
			log.Printf("No test results available (%v); collecting full diagnostics for all clusters", err)
			testResults = nil
		}
	}

	log.Printf("Dumping %d clusters from manifest", len(manifest.Clusters))
	dumpClusters(*hypershiftBinary, artifactDir, manifest.Clusters, platform.ClusterSpecs(context.Background(), os.Getenv("RELEASE_IMAGE_LATEST"), os.Getenv("OCP_IMAGE_N1")), testResults, alwaysDumpAll)
	log.Println("All cluster dumps complete")
}

func dumpClusters(hypershiftBinary, artifactDir string, entries []lifecycle.ClusterEntry, specs []lifecycle.ClusterSpec, testResults *lifecycle.TestResults, alwaysDumpAll bool) {
	specsByVariant := make(map[string]lifecycle.ClusterSpec, len(specs))
	for _, spec := range specs {
		specsByVariant[spec.Variant] = spec
	}

	isPassing := func(variant string) bool {
		return !alwaysDumpAll && testResults != nil && testResults.Variants[variant]
	}

	// Dump shared management-cluster resources once, preferring the first failed
	// or unknown cluster so management-cluster pod logs are collected whenever
	// any failure occurred.
	mgmtDumpIndex := 0
	for i, entry := range entries {
		if !isPassing(entry.Variant) {
			mgmtDumpIndex = i
			break
		}
	}

	var wg sync.WaitGroup
	for i, entry := range entries {
		wg.Add(1)
		go func() {
			defer wg.Done()
			spec, ok := specsByVariant[entry.Variant]
			if !ok {
				log.Printf("WARNING: No cluster spec for variant %s; collecting generic diagnostics for %s", entry.Variant, entry.Name)
			}
			lightweight := isPassing(entry.Variant)
			opts := dumpClusterOptions{
				dumpGuestCluster:      !lightweight,
				skipManagementCluster: i != mgmtDumpIndex,
				skipPodLogs:           lightweight,
			}
			var platformArgs []string
			if !lightweight {
				platformArgs = spec.DumpArgs
			} else {
				log.Printf("Variant %s passed all tests; collecting lightweight YAML-only dump for %s", entry.Variant, entry.Name)
			}
			dumpCluster(hypershiftBinary, artifactDir, entry.Name, entry.Namespace, opts, platformArgs)
		}()
	}
	wg.Wait()
}

func dumpCluster(hypershiftBinary, artifactDir, clusterName, namespace string, opts dumpClusterOptions, platformArgs []string) {
	dumpDir := filepath.Join(artifactDir, clusterName)
	if err := os.MkdirAll(dumpDir, 0755); err != nil {
		log.Printf("WARNING: Failed to create artifact directory %s: %v", dumpDir, err)
		return
	}

	args := dumpClusterArgs(dumpDir, clusterName, namespace, opts, platformArgs)

	log.Printf("Dumping cluster %s -> %s", clusterName, dumpDir)
	log.Printf("Running: %s %v", hypershiftBinary, args)

	cmd := exec.Command(hypershiftBinary, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		log.Printf("WARNING: Failed to dump cluster %s: %v", clusterName, err)
	} else {
		log.Printf("Successfully dumped cluster %s", clusterName)
	}
}

func dumpClusterArgs(dumpDir, clusterName, namespace string, opts dumpClusterOptions, platformArgs []string) []string {
	args := []string{
		"dump", "cluster",
		"--artifact-dir=" + dumpDir,
		"--dump-guest-cluster=" + strconv.FormatBool(opts.dumpGuestCluster),
		"--name=" + clusterName,
		"--namespace=" + namespace,
	}
	if opts.skipManagementCluster {
		args = append(args, "--skip-management-cluster")
	}
	if opts.skipPodLogs {
		args = append(args, "--skip-pod-logs")
	}
	return append(args, platformArgs...)
}
