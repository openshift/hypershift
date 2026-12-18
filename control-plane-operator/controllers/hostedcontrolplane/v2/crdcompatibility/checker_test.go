package crdcompatibility

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/cvo"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/stretchr/testify/require"
)

func TestCheckerPayloadFilter(t *testing.T) {
	dir := t.TempDir()
	for _, subdir := range []string{"manifests", "release-manifests"} {
		require.NoError(t, os.Mkdir(filepath.Join(dir, subdir), 0700))
	}
	const prefix = "0000_20_crd-compatibility-checker_"
	payload := filepath.Join(dir, "release-manifests")
	for _, filename := range []string{prefix + "00_namespace.yaml", prefix + "01_compatibilityrequirements.crd.yaml", prefix + "03_rbac_bindings.yaml", "0000_21_crd-compatibility-checker-operator_02_rbac-bindings.yaml", "0000_21_crd-compatibility-checker-operator_04_deployment.yaml"} {
		require.NoError(t, os.WriteFile(filepath.Join(payload, filename), []byte("fixture"), 0600))
	}
	mixed := filepath.Join(payload, prefix+"02_rbac_roles.yaml")
	const shared = `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: system:openshift:compatibility-requirements-events
`
	require.NoError(t, os.WriteFile(mixed, []byte(`kind: ClusterRole
metadata:
  name: compatibility-requirements-controllers
---
`+shared+`---
kind: Role
metadata:
  name: compatibility-requirements-controllers
`), 0600))
	script := strings.ReplaceAll(checkerPayloadFilter, "/var/payload", dir)
	out, err := exec.CommandContext(t.Context(), "bash", "-e", "-c", script).CombinedOutput()
	require.NoError(t, err, string(out))
	remaining, err := os.ReadDir(payload)
	require.NoError(t, err)
	require.Len(t, remaining, 3)
	for _, filename := range []string{prefix + "00_namespace.yaml", prefix + "01_compatibilityrequirements.crd.yaml"} {
		require.FileExists(t, filepath.Join(payload, filename))
	}
	got, err := os.ReadFile(mixed)
	require.NoError(t, err)
	require.Equal(t, shared, string(got))

	// Unexpected mixed-file layout must stop prepare-payload, not bootstrap
	// from a partially filtered copy which could recreate a legacy writer.
	require.NoError(t, os.WriteFile(mixed, []byte("kind: Role\nmetadata:\n  name: unexpected\n"), 0600))
	require.Error(t, exec.CommandContext(t.Context(), "bash", "-e", "-c", script).Run())
}

func TestHostedCheckerFencePassed(t *testing.T) {
	for _, tt := range []struct {
		name                                                          string
		oldReplicas                                                   int32
		oldPod, terminating, replacement, unfilteredReplacement, want bool
	}{
		{name: "When only the template is updated, it should wait for a filtered Pod", want: false},
		{name: "When an old ReplicaSet is still scaled up, it should block takeover", oldReplicas: 1, replacement: true},
		{name: "When the old CVO is still running, it should block takeover", oldPod: true, replacement: true},
		{name: "When the old CVO is still terminating, it should block takeover", oldPod: true, terminating: true, replacement: true},
		{name: "When the replacement Pod lacks the filter in its script, it should block takeover", replacement: true, unfilteredReplacement: true},
		{name: "When the old CVO is gone and filtered bootstrap is blocked, it should allow takeover", replacement: true, want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			labels := map[string]string{"app": cvo.ComponentName}
			deployment := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Namespace: "hcp", Name: cvo.ComponentName, UID: "deployment"},
				Spec:       appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: corev1.PodTemplateSpec{Spec: filteredPayloadPodSpec()}},
			}
			replicaSet := func(name string, replicas int32, filtered bool) *appsv1.ReplicaSet {
				rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: deployment.Namespace, UID: types.UID(name), Labels: labels, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(deployment, appsv1.SchemeGroupVersion.WithKind("Deployment"))}}, Spec: appsv1.ReplicaSetSpec{Replicas: ptr.To(replicas)}}
				if filtered {
					rs.Spec.Template.Spec = filteredPayloadPodSpec()
				}
				return rs
			}
			pod := func(rs *appsv1.ReplicaSet, phase corev1.PodPhase) *corev1.Pod {
				return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: rs.Name, Namespace: rs.Namespace, Labels: labels, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rs, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))}}, Spec: rs.Spec.Template.Spec, Status: corev1.PodStatus{Phase: phase}}
			}
			old, replacement := replicaSet("old", tt.oldReplicas, false), replicaSet("filtered", 1, true)
			objects := []client.Object{old, replacement}
			if tt.oldPod {
				p := pod(old, corev1.PodRunning)
				if tt.terminating {
					p.DeletionTimestamp = ptr.To(metav1.Now())
					p.Finalizers = []string{"test.io/finalizer"}
				}
				objects = append(objects, p)
			}
			if tt.replacement {
				p := pod(replacement, corev1.PodPending)
				if tt.unfilteredReplacement {
					p.Spec.InitContainers = nil
				}
				objects = append(objects, p)
			}
			got, err := hostedCheckerFencePassed(t.Context(), fake.NewClientBuilder().WithObjects(objects...).Build(), deployment)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func filteredPayloadPodSpec() corev1.PodSpec {
	return corev1.PodSpec{InitContainers: []corev1.Container{{
		Name:    "prepare-payload",
		Command: []string{"/bin/bash"},
		Args:    []string{"-c", "set -e\n# prepare the local payload\n" + checkerPayloadFilter},
	}}}
}
