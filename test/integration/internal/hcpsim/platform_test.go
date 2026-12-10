//go:build hcpsim

package hcpsim

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestStart(t *testing.T) {
	t.Run("When startup is canceled after creating local API data, it should roll back", func(t *testing.T) {
		g := NewWithT(t)
		dir := t.TempDir()
		t.Setenv("TMPDIR", dir)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		type result struct {
			env *Environment
			err error
		}
		finished := make(chan result, 1)
		go func() {
			env, err := Start(ctx, Config{}, Scenario{})
			finished <- result{env: env, err: err}
		}()
		startup := wait.PollUntilContextTimeout(t.Context(), 20*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
			entries, err := os.ReadDir(dir)
			return len(entries) != 0, err
		})
		cancel()
		got := <-finished
		if got.env != nil {
			t.Cleanup(func() { g.Expect(got.env.Close()).To(Succeed()) })
		}
		g.Expect(startup).To(Succeed())
		g.Expect(got.env).To(BeNil())
		g.Expect(got.err).To(MatchError(context.Canceled))
		entries, err := os.ReadDir(dir)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(entries).To(BeEmpty())
	})
	t.Run("When etcd exits during startup, it should remove the control plane data", func(t *testing.T) {
		g := NewWithT(t)
		binary := filepath.Join(t.TempDir(), "etcd")
		g.Expect(os.WriteFile(binary, []byte("#!/bin/sh\nexit 23\n"), 0700)).To(Succeed())
		dir := t.TempDir()
		t.Setenv("TMPDIR", dir)
		t.Setenv("TEST_ASSET_ETCD", binary)
		env, err := Start(t.Context(), Config{}, Scenario{})
		if env != nil {
			t.Cleanup(func() { g.Expect(env.Close()).To(Succeed()) })
		}
		g.Expect(env).To(BeNil())
		g.Expect(err).To(MatchError(ContainSubstring("start management API")))
		entries, err := os.ReadDir(dir)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(entries).To(BeEmpty(), "envtest startup retries left local API data")
	})
	t.Run("When a guest fixture is rejected, it should remove credentials and runtime data for both APIs", func(t *testing.T) {
		g := NewWithT(t)
		dir := t.TempDir()
		t.Setenv("TMPDIR", dir)
		env, err := Start(t.Context(), Config{}, Scenario{
			Topology:     Topology{Guest: true},
			GuestObjects: []client.Object{&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "Invalid-Namespace"}}},
		})
		if env != nil {
			t.Cleanup(func() { g.Expect(env.Close()).To(Succeed()) })
		}
		g.Expect(env).To(BeNil())
		g.Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected the guest API to reject the fixture: %v", err)
		g.Expect(err.Error()).To(ContainSubstring("seed guest"))
		entries, err := os.ReadDir(dir)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(entries).To(BeEmpty(), "startup rollback left local API data or kubeconfigs")
	})
}

func TestWorkerCRDs(t *testing.T) {
	t.Run("When the override directory contains brackets, it should use manifests from that literal path", func(t *testing.T) {
		g := NewWithT(t)
		root := t.TempDir()
		binary := filepath.Join(root, "core")
		g.Expect(os.WriteFile(binary, []byte("#!/bin/sh\nexit 0\n"), 0700)).To(Succeed())
		crds := filepath.Join(root, "capi[debug]")
		g.Expect(os.Mkdir(crds, 0700)).To(Succeed())
		g.Expect(os.Mkdir(filepath.Join(crds, "directory.yaml"), 0700)).To(Succeed())
		manifest := filepath.Join(crds, "machines.yaml")
		g.Expect(os.WriteFile(manifest, nil, 0600)).To(Succeed())

		paths, err := workerCRDs(Config{CAPIBinary: binary, CAPICRDs: crds, HyperShiftCRDs: root})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(paths).To(ContainElement(manifest))
		g.Expect(paths).NotTo(ContainElement(filepath.Join(crds, "directory.yaml")))
	})
}

func TestEnvironment_Close(t *testing.T) {
	t.Run("When teardown steps fail, it should still close all resources in reverse order once", func(t *testing.T) {
		g := NewWithT(t)
		first := errors.New("API stop failed")
		second := errors.New("controller stop failed")
		var order []string
		env := &Environment{cleanup: []func() error{
			func() error { order = append(order, "files"); return nil },
			func() error { order = append(order, "API"); return first },
			func() error { order = append(order, "controller"); return second },
		}}

		err := env.Close()
		g.Expect(errors.Is(err, first)).To(BeTrue())
		g.Expect(errors.Is(err, second)).To(BeTrue())
		g.Expect(env.Close()).To(Equal(err))
		g.Expect(order).To(Equal([]string{"controller", "API", "files"}))
	})
}

func TestEnvironment_startCAPIProcess(t *testing.T) {
	t.Run("When a CAPI child exits before readiness, it should report the exit and diagnostics", func(t *testing.T) {
		g := NewWithT(t)
		dir := t.TempDir()
		binary := filepath.Join(dir, "failing-capi")
		g.Expect(os.WriteFile(binary, []byte("#!/bin/sh\nprintf '%s\\n' 'startup fixture failed'\nexit 23\n"), 0700)).To(Succeed())
		env := &Environment{dir: dir}
		startupFailure := MatchError(And(
			ContainSubstring("CAPI exited unexpectedly: exit status 23"),
			ContainSubstring("startup fixture failed"),
		))
		t.Cleanup(func() { g.Expect(env.Close()).To(startupFailure) })

		_, err := env.startCAPIProcess(t.Context(), binary)
		g.Expect(err).To(startupFailure)
	})
	t.Run("When readiness ends before a CAPI child exits, it should include logs and report an unexpected shutdown exit", func(t *testing.T) {
		g := NewWithT(t)
		dir := t.TempDir()
		binary := filepath.Join(dir, "unready-capi")
		g.Expect(os.WriteFile(binary, []byte("#!/bin/sh\ntrap 'exit 23' INT\nprintf '%s\\n' 'waiting for webhook'\nwhile :; do sleep 0.1; done\n"), 0700)).To(Succeed())
		env := &Environment{dir: dir}
		t.Cleanup(func() {
			g.Expect(env.Close()).To(MatchError(ContainSubstring("CAPI exited unexpectedly: exit status 23")))
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		finished := make(chan error, 1)
		go func() {
			_, err := env.startCAPIProcess(ctx, binary)
			finished <- err
		}()
		logged := wait.PollUntilContextTimeout(t.Context(), 20*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
			data, err := os.ReadFile(filepath.Join(dir, "capi.log"))
			if os.IsNotExist(err) {
				return false, nil
			}
			return strings.Contains(string(data), "waiting for webhook"), err
		})
		cancel()
		err := <-finished
		g.Expect(logged).To(Succeed())
		g.Expect(err).To(MatchError(And(
			ContainSubstring("wait for CAPI webhook listener"),
			ContainSubstring("CAPI log tail:\nwaiting for webhook"),
		)))
	})
}
