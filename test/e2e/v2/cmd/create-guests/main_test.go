//go:build e2ev2

package main

import (
	"slices"
	"strconv"
	"testing"

	"github.com/openshift/hypershift/test/e2e/v2/lifecycle"
)

func TestBuildCreateArgs(t *testing.T) {
	t.Parallel()

	override := 2
	cfg := envConfig{
		baseDomain:   "example.com",
		nodeCount:    6,
		namespace:    "clusters",
		releaseImage: "release-image",
		pullSecret:   "/tmp/pull-secret",
		platform:     lifecycle.NewAzurePlatformConfig(""),
	}

	tests := []struct {
		name     string
		override *int
		want     int
	}{
		{
			name:     "When ClusterSpec has an initial replica override, it should use that value",
			override: &override,
			want:     2,
		},
		{
			name: "When ClusterSpec has no initial replica override, it should use the global node count",
			want: 6,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ns := namedSpec{
				ClusterSpec: lifecycle.ClusterSpec{
					Variant:                 "public",
					CreateArgs:              []string{"--location=centralus", "--encryption-key-id=test-key"},
					DestroyArgs:             []string{"--cluster-grace-period=40m"},
					InitialNodePoolReplicas: tt.override,
				},
				name: "public-test",
			}
			args := buildCreateArgs(cfg, ns)
			if slices.Contains(args, ns.DestroyArgs[0]) {
				t.Errorf("create args %v contain destroy-only argument %q", args, ns.DestroyArgs[0])
			}
			if !slices.Equal(args[len(args)-len(ns.CreateArgs):], ns.CreateArgs) {
				t.Errorf("create args %v do not end with spec arguments %v", args, ns.CreateArgs)
			}
			want := "--node-pool-replicas=" + strconv.Itoa(tt.want)
			for _, arg := range args {
				if arg == want {
					return
				}
			}
			t.Errorf("create args %v do not contain %q", args, want)
		})
	}
}

func TestRunCPOOverrideSkip(t *testing.T) {
	t.Parallel()

	sharedDir := t.TempDir()
	cfg := envConfig{
		sharedDir:   sharedDir,
		platform:    lifecycle.NewAzurePlatformConfig(""),
		cpoOverride: lifecycle.CPOOverrideTest{Enabled: true},
	}

	t.Run("When the platform's testing block does not enable override tests, it should write an empty manifest without creating guests", func(t *testing.T) {
		if err := run(t.Context(), cfg); err != nil {
			t.Fatalf("run() returned an error: %v", err)
		}
		manifest, err := lifecycle.ReadManifest(sharedDir)
		if err != nil {
			t.Fatalf("reading manifest: %v", err)
		}
		if len(manifest.Clusters) != 0 {
			t.Errorf("manifest has %d clusters, want none", len(manifest.Clusters))
		}
	})
}
