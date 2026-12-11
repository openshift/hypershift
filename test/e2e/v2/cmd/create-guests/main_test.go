//go:build e2ev2

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/openshift/hypershift/test/e2e/v2/lifecycle"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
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

type fakeConcurrentPlatform struct {
	lifecycle.PlatformConfig
	dependentVariants []string
	preCreateFn       func(ctx context.Context) error
}

func (f *fakeConcurrentPlatform) Name() string              { return "aws" }
func (f *fakeConcurrentPlatform) DefaultBaseDomain() string { return "example.com" }
func (f *fakeConcurrentPlatform) PreCreate(ctx context.Context, _ crclient.WithWatch, _ string) error {
	return f.preCreateFn(ctx)
}
func (f *fakeConcurrentPlatform) PreCreateDependentVariants() []string {
	return f.dependentVariants
}

func TestRunPreCreateAndCreate(t *testing.T) {
	t.Run("When platform supports concurrent PreCreate, it should start independent clusters immediately and defer dependent clusters until PreCreate completes", func(t *testing.T) {
		dir := t.TempDir()
		markerDir := t.TempDir()
		preCreateStarted := make(chan struct{})
		releasePreCreate := make(chan struct{})

		binary := filepath.Join(dir, "hypershift")
		script := "#!/bin/sh\nfor arg in \"$@\"; do\ncase \"$arg\" in --name=*) name=${arg#--name=} ;; esac\ndone\ntouch \"" + markerDir + "/$name\"\n"
		if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
			t.Fatalf("write fake binary: %v", err)
		}

		platform := &fakeConcurrentPlatform{
			dependentVariants: []string{"image-mirroring"},
			preCreateFn: func(_ context.Context) error {
				close(preCreateStarted)
				<-releasePreCreate
				return nil
			},
		}

		cfg := envConfig{
			baseDomain:       "example.com",
			nodeCount:        1,
			namespace:        "clusters",
			releaseImage:     "release-image",
			pullSecret:       "/tmp/pull-secret",
			platform:         platform,
			hypershiftBinary: binary,
		}
		specs := []namedSpec{
			{ClusterSpec: lifecycle.ClusterSpec{Variant: "public"}, name: "public-1"},
			{ClusterSpec: lifecycle.ClusterSpec{Variant: "image-mirroring"}, name: "mirror-1"},
		}

		done := make(chan struct{})
		var (
			results      map[string]error
			preCreateErr error
		)
		go func() {
			defer close(done)
			results, preCreateErr = runPreCreateAndCreate(t.Context(), cfg, nil, specs)
		}()

		<-preCreateStarted
		// Wait for the immediate cluster to finish creating while PreCreate is still blocked.
		for {
			if _, err := os.Stat(filepath.Join(markerDir, "public-1")); err == nil {
				break
			}
		}
		// Dependent cluster must NOT have started yet while PreCreate is blocked.
		if _, err := os.Stat(filepath.Join(markerDir, "mirror-1")); err == nil {
			t.Fatal("dependent cluster started before PreCreate completed")
		}

		close(releasePreCreate)
		<-done

		if preCreateErr != nil {
			t.Fatalf("unexpected preCreateErr: %v", preCreateErr)
		}
		if len(results) != 2 || results["public"] != nil || results["image-mirroring"] != nil {
			t.Fatalf("unexpected results: %+v", results)
		}
		if _, err := os.Stat(filepath.Join(markerDir, "mirror-1")); err != nil {
			t.Fatalf("expected dependent cluster to be created after PreCreate: %v", err)
		}
	})

	t.Run("When concurrent PreCreate fails, it should skip dependent clusters and return the PreCreate error", func(t *testing.T) {
		dir := t.TempDir()
		markerDir := t.TempDir()
		binary := filepath.Join(dir, "hypershift")
		script := "#!/bin/sh\nfor arg in \"$@\"; do\ncase \"$arg\" in --name=*) name=${arg#--name=} ;; esac\ndone\ntouch \"" + markerDir + "/$name\"\n"
		if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
			t.Fatalf("write fake binary: %v", err)
		}

		wantErr := errors.New("mirror setup failed")
		platform := &fakeConcurrentPlatform{
			dependentVariants: []string{"image-mirroring"},
			preCreateFn:       func(_ context.Context) error { return wantErr },
		}
		cfg := envConfig{
			baseDomain:       "example.com",
			nodeCount:        1,
			namespace:        "clusters",
			releaseImage:     "release-image",
			pullSecret:       "/tmp/pull-secret",
			platform:         platform,
			hypershiftBinary: binary,
		}
		specs := []namedSpec{
			{ClusterSpec: lifecycle.ClusterSpec{Variant: "public"}, name: "public-1"},
			{ClusterSpec: lifecycle.ClusterSpec{Variant: "image-mirroring"}, name: "mirror-1"},
		}

		results, preCreateErr := runPreCreateAndCreate(t.Context(), cfg, nil, specs)
		if !errors.Is(preCreateErr, wantErr) {
			t.Fatalf("preCreateErr: got %v, want %v", preCreateErr, wantErr)
		}
		if _, ok := results["image-mirroring"]; ok {
			t.Fatalf("dependent variant should not have been created when PreCreate failed: %+v", results)
		}
	})
}
