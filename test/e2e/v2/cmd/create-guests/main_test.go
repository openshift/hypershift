//go:build e2ev2

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/test/e2e/v2/lifecycle"

	configv1 "github.com/openshift/api/config/v1"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestWriteInstallTiming(t *testing.T) {
	t.Parallel()
	created := metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	done := metav1.NewTime(created.Add(8 * time.Minute))
	later := metav1.NewTime(created.Add(time.Hour))
	invalid := metav1.NewTime(created.Add(-time.Second))
	for _, tc := range []struct {
		name    string
		history []configv1.UpdateHistory
		wantErr bool
	}{
		{
			name: "When there are multiple releases, it should measure the initial rollout from cluster creation",
			history: []configv1.UpdateHistory{
				{State: configv1.CompletedUpdate, CompletionTime: &later, Version: "5.2.0"},
				{State: configv1.CompletedUpdate, StartedTime: metav1.NewTime(created.Add(time.Minute)), CompletionTime: &done, Version: "5.1.0"},
			},
		},
		{name: "When history is empty, it should omit timing", wantErr: true},
		{name: "When completion time is absent, it should omit timing", history: []configv1.UpdateHistory{{State: configv1.CompletedUpdate}}, wantErr: true},
		{name: "When a partial update has ended, it should omit timing", history: []configv1.UpdateHistory{{State: configv1.PartialUpdate, CompletionTime: &done}}, wantErr: true},
		{name: "When completion predates creation, it should omit timing", history: []configv1.UpdateHistory{{State: configv1.CompletedUpdate, CompletionTime: &invalid}}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			hc := &hyperv1.HostedCluster{ObjectMeta: metav1.ObjectMeta{Name: "public-test", CreationTimestamp: created}}
			hc.Status.Version = &hyperv1.ClusterVersionStatus{History: tc.history}
			err := lifecycle.WriteInstallTiming(dir, "public", hc)
			if (err != nil) != tc.wantErr {
				t.Fatalf("writeInstallTiming error = %v, wantErr = %t", err, tc.wantErr)
			}
			data, err := os.ReadFile(filepath.Join(dir, "install-timing-public-test.json"))
			if tc.wantErr {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected artifact or read error: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var record map[string]any
			if err := json.Unmarshal(data, &record); err != nil {
				t.Fatal(err)
			}
			if record["durationSeconds"] != float64(480) || record["version"] != "5.1.0" || record["variant"] != "public" {
				t.Fatalf("unexpected install record: %v", record)
			}
		})
	}
}

func TestWaitForVersionRollout(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		unwritable bool
	}{
		{name: "When the cluster already completed, it should record timing before the day-2 hook"},
		{name: "When the artifact cannot be written, it should still run the day-2 hook", unwritable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := envConfig{namespace: "clusters", waitTimeout: 5 * time.Second, artifactDir: t.TempDir()}
			if tc.unwritable {
				cfg.artifactDir = filepath.Join(cfg.artifactDir, "missing")
			}
			created := metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
			done := metav1.NewTime(created.Add(8 * time.Minute))
			hc := &hyperv1.HostedCluster{ObjectMeta: metav1.ObjectMeta{Name: "guest", Namespace: cfg.namespace, CreationTimestamp: created}}
			hc.Status.Version = &hyperv1.ClusterVersionStatus{History: []configv1.UpdateHistory{{State: configv1.CompletedUpdate, CompletionTime: &done}}}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hc).WithInterceptorFuncs(interceptor.Funcs{
				Watch: func(ctx context.Context, c crclient.WithWatch, obj crclient.ObjectList, opts ...crclient.ListOption) (watch.Interface, error) {
					// The fake watcher cannot supply initial events. Force client-go's
					// list-then-watch fallback so it sees the existing cluster.
					if raw := (&crclient.ListOptions{}).ApplyOptions(opts).Raw; raw != nil && raw.SendInitialEvents != nil && *raw.SendInitialEvents {
						return nil, errors.New("streaming lists are unsupported")
					}
					return c.Watch(ctx, obj, opts...)
				},
			}).Build()
			spec := namedSpec{name: hc.Name, ClusterSpec: lifecycle.ClusterSpec{Variant: "public"}}
			called := false
			results := waitForVersionRollout(t.Context(), cl, cfg, []namedSpec{spec}, func(ns namedSpec) {
				called = true
				if _, err := os.Stat(filepath.Join(cfg.artifactDir, "install-timing-"+ns.name+".json")); !tc.unwritable && err != nil {
					t.Error(err)
				}
			})
			if err, ok := results[spec.Variant]; !ok || err != nil || !called {
				t.Fatalf("unexpected rollout result: %v, hook called = %t", results, called)
			}
		})
	}
}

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

func TestWaitForPhase6DeferredRollout(t *testing.T) {
	t.Parallel()

	t.Run("When a cluster defers rollout wait, create-guests should return once guest Loki prerequisites exist without waiting for full version rollout", func(t *testing.T) {
		t.Parallel()
		created := metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		done := metav1.NewTime(created.Add(8 * time.Minute))

		publicHC := &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "public-1", Namespace: "clusters", CreationTimestamp: created},
			Status: hyperv1.HostedClusterStatus{
				Version: &hyperv1.ClusterVersionStatus{
					History: []configv1.UpdateHistory{{State: configv1.CompletedUpdate, Version: "5.2.0", CompletionTime: &done}},
				},
			},
		}
		// upgrade-1 is still rolling out (PartialUpdate), but already exposes kubeconfig + guest Loki prereqs.
		upgradeHC := &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "upgrade-1", Namespace: "clusters", CreationTimestamp: created},
			Status: hyperv1.HostedClusterStatus{
				KubeConfig: &corev1.LocalObjectReference{Name: "upgrade-1-admin-kubeconfig"},
				Version: &hyperv1.ClusterVersionStatus{
					History: []configv1.UpdateHistory{{State: configv1.PartialUpdate, Version: "5.1.0"}},
				},
			},
		}

		mgmtCl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(publicHC, upgradeHC).WithInterceptorFuncs(interceptor.Funcs{
			Watch: func(ctx context.Context, c crclient.WithWatch, obj crclient.ObjectList, opts ...crclient.ListOption) (watch.Interface, error) {
				if raw := (&crclient.ListOptions{}).ApplyOptions(opts).Raw; raw != nil && raw.SendInitialEvents != nil && *raw.SendInitialEvents {
					return nil, errors.New("streaming lists are unsupported")
				}
				return c.Watch(ctx, obj, opts...)
			},
		}).Build()

		guestCl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "openshift-monitoring"}},
			&apiextensionsv1.CustomResourceDefinition{
				ObjectMeta: metav1.ObjectMeta{Name: "servicemonitors.monitoring.coreos.com"},
				Status: apiextensionsv1.CustomResourceDefinitionStatus{
					Conditions: []apiextensionsv1.CustomResourceDefinitionCondition{
						{Type: apiextensionsv1.Established, Status: apiextensionsv1.ConditionTrue},
					},
				},
			},
		).Build()

		dir := t.TempDir()
		cfg := envConfig{
			namespace:   "clusters",
			waitTimeout: 5 * time.Second,
			artifactDir: dir,
			guestClientFn: func(_ context.Context, _ crclient.Client, _ *hyperv1.HostedCluster) (crclient.Client, error) {
				return guestCl, nil
			},
		}

		immediate, deferred := partitionRolloutSpecs([]namedSpec{
			{ClusterSpec: lifecycle.ClusterSpec{Variant: "public"}, name: "public-1"},
			{ClusterSpec: lifecycle.ClusterSpec{Variant: "upgrade", DeferRolloutWait: true}, name: "upgrade-1"},
		})
		if len(immediate) != 1 || len(deferred) != 1 {
			t.Fatalf("unexpected partition: immediate=%d deferred=%d", len(immediate), len(deferred))
		}

		rolloutErrs, deferredErrs := waitForPhase6(t.Context(), mgmtCl, cfg, immediate, deferred, nil)
		if rolloutErrs["public"] != nil {
			t.Fatalf("expected public rollout to succeed, got %v", rolloutErrs["public"])
		}
		if deferredErrs["upgrade"] != nil {
			t.Fatalf("expected deferred upgrade prereqs to succeed, got %v", deferredErrs["upgrade"])
		}
		if _, err := os.Stat(filepath.Join(dir, "install-timing-public-1.json")); err != nil {
			t.Fatalf("expected install-timing artifact for immediate cluster: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "install-timing-upgrade-1.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected deferred cluster install-timing to be written in run-tests, got err=%v", err)
		}
	})
}
