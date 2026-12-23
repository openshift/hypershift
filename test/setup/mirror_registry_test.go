package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/test/e2e/v2/util/mirrorregistry"
)

const (
	mirrorRegistryTestHost   = "mirror-registry-test-mirror-registry-ho.apps.mgmt.example.com"
	mirrorRegistryTestSource = "quay-proxy.ci.openshift.org/openshift/ci"
	mirrorRegistryTestMirror = mirrorRegistryTestHost + "/openshift/ci"
)

func TestMirrorRegistryOptions_Validate(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("working directory: %v", err)
	}
	valid := func() MirrorRegistryOptions {
		return MirrorRegistryOptions{
			CACertFile: "ca.crt", CAKeyFile: "ca.key", PullSecretFile: "ps.json",
			ReleaseImages: []string{"quay.io/x/release@sha256:1"}, StorageSize: "40Gi",
			OverridesFile: "overrides", EnvFile: "env", Namespace: "test-mirror-registry-ho", Timeout: time.Hour,
		}
	}
	for _, tt := range []struct {
		name   string
		change func(*MirrorRegistryOptions)
		reason string
	}{
		{name: "When every required option is set, it should accept them", change: func(*MirrorRegistryOptions) {}},
		{name: "When the CA key is missing, it should reject the options", change: func(o *MirrorRegistryOptions) { o.CAKeyFile = "" }, reason: "--ca-cert-file and --ca-key-file"},
		{name: "When no release is given, it should reject the options", change: func(o *MirrorRegistryOptions) { o.ReleaseImages = nil }, reason: "--release-image is required"},
		{name: "When two releases are given without a shared repository, it should reject the options", change: func(o *MirrorRegistryOptions) {
			o.ReleaseImages = append(o.ReleaseImages, "quay.io/x/release@sha256:2")
		}, reason: "--release-mirror-repository is required"},
		{name: "When two releases are given with a shared repository, it should accept them", change: func(o *MirrorRegistryOptions) {
			o.ReleaseImages = append(o.ReleaseImages, "quay.io/x/release@sha256:2")
			o.ReleaseMirrorRepository = "openshift/release"
		}},
		{name: "When the namespace is empty, it should reject the options", change: func(o *MirrorRegistryOptions) { o.Namespace = "" }, reason: "--namespace is required"},
		{name: "When the timeout is not positive, it should reject the options", change: func(o *MirrorRegistryOptions) { o.Timeout = 0 }, reason: "--timeout must be positive"},
		{name: "When both output files are the same file, it should reject the options", change: func(o *MirrorRegistryOptions) { o.EnvFile = "./overrides" }, reason: "must be different files"},
		{name: "When the output files are the same file as a relative and an absolute path, it should reject the options", change: func(o *MirrorRegistryOptions) {
			o.EnvFile = filepath.Join(wd, "overrides")
		}, reason: "must be different files"},
		{name: "When an output file is missing, it should reject the options", change: func(o *MirrorRegistryOptions) { o.EnvFile = "" }, reason: "--overrides-file and --env-file"},
		{name: "When the storage size is not a quantity, it should reject the options", change: func(o *MirrorRegistryOptions) { o.StorageSize = "lots" }, reason: "--storage-size"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := valid()
			tt.change(&o)
			err := o.Validate()
			if tt.reason == "" {
				if err != nil {
					t.Fatalf("got %v, want no error", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.reason) {
				t.Fatalf("got %v, want error containing %q", err, tt.reason)
			}
		})
	}
}

func TestMirrorRegistryOverrides(t *testing.T) {
	result := func(ics ...hyperv1.ImageContentSource) *mirrorregistry.Result {
		return &mirrorregistry.Result{Host: mirrorRegistryTestHost, ImageContentSources: ics}
	}
	for _, tt := range []struct {
		name      string
		result    *mirrorregistry.Result
		want      string
		wantError bool
	}{
		{name: "When every source has one mirror on the host, it should map each source to it", result: result(
			hyperv1.ImageContentSource{Source: mirrorRegistryTestSource, Mirrors: []string{mirrorRegistryTestMirror}},
			hyperv1.ImageContentSource{Source: "registry.build09.ci.openshift.org/ci-op-x/release", Mirrors: []string{mirrorRegistryTestMirror}},
		), want: mirrorRegistryTestSource + "=" + mirrorRegistryTestMirror + ",registry.build09.ci.openshift.org/ci-op-x/release=" + mirrorRegistryTestMirror},
		{name: "When a source has two mirrors, it should fail", result: result(hyperv1.ImageContentSource{Source: mirrorRegistryTestSource, Mirrors: []string{mirrorRegistryTestMirror, mirrorRegistryTestMirror + "2"}}), wantError: true},
		{name: "When a mirror is on another host, it should fail", result: result(hyperv1.ImageContentSource{Source: mirrorRegistryTestSource, Mirrors: []string{"other.example.com/e2e/release"}}), wantError: true},
		{name: "When a source repeats, it should fail", result: result(
			hyperv1.ImageContentSource{Source: mirrorRegistryTestSource, Mirrors: []string{mirrorRegistryTestMirror}},
			hyperv1.ImageContentSource{Source: mirrorRegistryTestSource, Mirrors: []string{mirrorRegistryTestMirror}},
		), wantError: true},
		{name: "When a source is empty, it should fail", result: result(hyperv1.ImageContentSource{Source: "", Mirrors: []string{mirrorRegistryTestMirror}}), wantError: true},
		{name: "When the result has no image content sources, it should fail", result: result(), wantError: true},
		{name: "When the result is nil, it should fail without panic", wantError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := mirrorRegistryOverrides(tt.result)
			if tt.wantError {
				if err == nil {
					t.Fatalf("want error, got %v", got)
				}
				return
			}
			if err != nil || mirrorRegistryFormatOverrides(got) != tt.want {
				t.Fatalf("got %q, %v; want %q", mirrorRegistryFormatOverrides(got), err, tt.want)
			}
		})
	}
}

func TestMirrorRegistryOverridesFile(t *testing.T) {
	overrides := map[string]string{"b.io/x": "m.io/e2e/release", "a.io/y": "m.io/e2e/release"}
	t.Run("When overrides are written to the overrides file, it should write one sorted pair per line", func(t *testing.T) {
		if got := mirrorRegistryOverridesFile(overrides); got != "a.io/y=m.io/e2e/release\nb.io/x=m.io/e2e/release\n" {
			t.Fatalf("got %q", got)
		}
	})
}

func TestMirrorRegistryEnvFile(t *testing.T) {
	overrides := map[string]string{"b.io/x": "m.io/e2e/release", "a.io/y": "m.io/e2e/release"}
	t.Run("When overrides are written to the env file, it should export E2E_REGISTRY_OVERRIDES quoted", func(t *testing.T) {
		if got := mirrorRegistryEnvFile(overrides); got != "export E2E_REGISTRY_OVERRIDES='a.io/y=m.io/e2e/release,b.io/x=m.io/e2e/release'\n" {
			t.Fatalf("got %q", got)
		}
	})
}
