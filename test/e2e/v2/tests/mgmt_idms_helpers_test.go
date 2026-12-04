//go:build e2ev2

package tests

import (
	"reflect"
	"strings"
	"testing"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	configv1 "github.com/openshift/api/config/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
)

// Test inputs are written by hand, independently of the HyperShift code.
const (
	mgmtIDMSTestSource = "quay-proxy.ci.openshift.org/openshift/ci"
	mgmtIDMSTestMirror = "mirror-registry.apps.mgmt.example.com/openshift/ci"
	mgmtIDMSTestPair   = mgmtIDMSTestSource + "=" + mgmtIDMSTestMirror
	mgmtIDMSTestDigest = "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

func mgmtIDMSTestIDMS(name string, created time.Time, source string, mirrors ...string) configv1.ImageDigestMirrorSet {
	idms := configv1.ImageDigestMirrorSet{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.NewTime(created)}}
	entry := configv1.ImageDigestMirrors{Source: source}
	for _, m := range mirrors {
		entry.Mirrors = append(entry.Mirrors, configv1.ImageMirror(m))
	}
	idms.Spec.ImageDigestMirrors = []configv1.ImageDigestMirrors{entry}
	return idms
}

func TestMgmtIDMSParsePairs(t *testing.T) {
	for _, tt := range []struct {
		name      string
		value     string
		want      []string
		wantError bool
	}{
		{name: "When the value is empty, it should return no pairs", value: ""},
		{name: "When the value is \"=\", it should return no pairs", value: "="},
		{name: "When a source has two mirrors, it should return both pairs", value: "a.io/x=m1.io/x,a.io/x=m2.io/x", want: []string{"a.io/x=m1.io/x", "a.io/x=m2.io/x"}},
		{name: "When a pair repeats, it should de-duplicate it", value: "a.io/x=m.io/x,a.io/x=m.io/x", want: []string{"a.io/x=m.io/x"}},
		{name: "When a pair has no mirror, it should fail", value: "a.io/x=", wantError: true},
		{name: "When a pair has no '=', it should fail", value: "a.io/x", wantError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := mgmtIDMSParsePairs(tt.value)
			if (err != nil) != tt.wantError {
				t.Fatalf("got error %v, want error %t", err, tt.wantError)
			}
			if !tt.wantError && !got.Equal(sets.New(tt.want...)) {
				t.Fatalf("got %v, want %v", sets.List(got), tt.want)
			}
		})
	}
}

func TestMgmtIDMSInput(t *testing.T) {
	for _, tt := range []struct {
		name           string
		value          string
		wantConfigured bool
		wantError      bool
	}{
		{name: "When the input is unset or empty, it should report not configured", value: ""},
		{name: "When the input holds pairs, it should parse them", value: mgmtIDMSTestPair, wantConfigured: true},
		{name: "When the input is malformed, it should fail", value: "false", wantConfigured: true, wantError: true},
		{name: "When the input holds no pair, it should fail", value: "=", wantConfigured: true, wantError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, configured, err := mgmtIDMSInput(tt.value)
			if configured != tt.wantConfigured || (err != nil) != tt.wantError {
				t.Fatalf("got configured %t, error %v; want configured %t, error %t", configured, err, tt.wantConfigured, tt.wantError)
			}
			if tt.wantConfigured && !tt.wantError && !got.Has(mgmtIDMSTestPair) {
				t.Fatalf("got %v, want %s", sets.List(got), mgmtIDMSTestPair)
			}
		})
	}
}

func TestMgmtIDMSPolicyPairs(t *testing.T) {
	now := time.Now()
	idms := []configv1.ImageDigestMirrorSet{
		mgmtIDMSTestIDMS("a", now, mgmtIDMSTestSource, mgmtIDMSTestMirror, ""),
		mgmtIDMSTestIDMS("b", now, "", "ignored.io/x"),
	}
	icsp := unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"name": "legacy"},
		"spec": map[string]interface{}{"repositoryDigestMirrors": []interface{}{
			map[string]interface{}{"source": "quay.io/legacy", "mirrors": []interface{}{"m.io/legacy"}},
		}},
	}}
	badICSP := unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"name": "bad"},
		"spec":     map[string]interface{}{"repositoryDigestMirrors": []interface{}{"not-an-object"}},
	}}
	t.Run("When IDMS and ICSP carry mirrors, it should return every pair and skip empty sources and mirrors", func(t *testing.T) {
		got, err := mgmtIDMSPolicyPairs(idms, []unstructured.Unstructured{icsp})
		want := []string{mgmtIDMSTestPair, "quay.io/legacy=m.io/legacy"}
		if err != nil || !reflect.DeepEqual(sets.List(got), want) {
			t.Fatalf("got %v, %v; want %v", sets.List(got), err, want)
		}
	})
	t.Run("When an ICSP entry is not an object, it should fail", func(t *testing.T) {
		if _, err := mgmtIDMSPolicyPairs(nil, []unstructured.Unstructured{badICSP}); err == nil {
			t.Fatal("want error")
		}
	})
}

func TestMgmtIDMSCheckContains(t *testing.T) {
	have := sets.New("a=1", "b=2")
	t.Run("When every wanted pair is present, it should report done", func(t *testing.T) {
		if done, reason := mgmtIDMSCheckContains("x", have, sets.New("a=1")); !done {
			t.Fatal(reason)
		}
	})
	t.Run("When a wanted pair is missing, it should name it", func(t *testing.T) {
		done, reason := mgmtIDMSCheckContains("x", have, sets.New("a=1", "c=3"))
		if done || !strings.Contains(reason, "x lacks [c=3]") {
			t.Fatalf("got %t, %q", done, reason)
		}
	})
}

func TestMgmtIDMSPrimaryEnv(t *testing.T) {
	deployment := func(name string, env ...corev1.EnvVar) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: "clusters-hc", Name: name},
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "sidecar", Env: []corev1.EnvVar{{Name: "OPENSHIFT_IMG_OVERRIDES", Value: "wrong"}}},
				{Name: name, Env: env},
			}}}},
		}
	}
	t.Run("When the primary container has the variable, it should return its value", func(t *testing.T) {
		got, err := mgmtIDMSPrimaryEnv(deployment("control-plane-operator", corev1.EnvVar{Name: "OPENSHIFT_IMG_OVERRIDES", Value: mgmtIDMSTestPair}))
		if err != nil || got != mgmtIDMSTestPair {
			t.Fatalf("got %q, %v", got, err)
		}
	})
	t.Run("When only a sidecar has the variable, it should fail", func(t *testing.T) {
		if _, err := mgmtIDMSPrimaryEnv(deployment("control-plane-operator")); err == nil {
			t.Fatal("want error")
		}
	})
	t.Run("When there is no primary container, it should fail", func(t *testing.T) {
		if _, err := mgmtIDMSPrimaryEnv(&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "x"}}); err == nil {
			t.Fatal("want error")
		}
	})
	t.Run("When the Deployment is nil, it should fail without panic", func(t *testing.T) {
		if _, err := mgmtIDMSPrimaryEnv(nil); err == nil {
			t.Fatal("want error")
		}
	})
}

func TestMgmtIDMSCheckCreatedAfter(t *testing.T) {
	base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	input := sets.New(mgmtIDMSTestPair)
	hc := &hyperv1.HostedCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "clusters", Name: "hc", CreationTimestamp: metav1.NewTime(base)}}
	for _, tt := range []struct {
		name   string
		idms   []configv1.ImageDigestMirrorSet
		want   bool
		reason string
	}{
		{name: "When the HC was created after the IDMS carrying the input, it should report done", idms: []configv1.ImageDigestMirrorSet{mgmtIDMSTestIDMS("cluster", base.Add(-time.Hour), mgmtIDMSTestSource, mgmtIDMSTestMirror)}, want: true},
		{name: "When only an unrelated IDMS is newer, it should ignore it", idms: []configv1.ImageDigestMirrorSet{
			mgmtIDMSTestIDMS("cluster", base.Add(-time.Hour), mgmtIDMSTestSource, mgmtIDMSTestMirror),
			mgmtIDMSTestIDMS("other", base.Add(time.Hour), "quay.io/other", "m.io/other"),
		}, want: true},
		{name: "When the IDMS carrying the input is newer than the HC, it should name it", idms: []configv1.ImageDigestMirrorSet{mgmtIDMSTestIDMS("cluster", base.Add(time.Hour), mgmtIDMSTestSource, mgmtIDMSTestMirror)}, reason: "not after ImageDigestMirrorSet cluster"},
		{name: "When no IDMS carries the input, it should report it", idms: []configv1.ImageDigestMirrorSet{mgmtIDMSTestIDMS("other", base.Add(-time.Hour), "quay.io/other", "m.io/other")}, reason: "no ImageDigestMirrorSet carries"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, reason := mgmtIDMSCheckCreatedAfter(hc, tt.idms, input)
			if got != tt.want || !strings.Contains(reason, tt.reason) {
				t.Fatalf("got %t, %q; want %t, %q", got, reason, tt.want, tt.reason)
			}
		})
	}
	t.Run("When the HostedCluster is nil, it should report it without panic", func(t *testing.T) {
		if got, _ := mgmtIDMSCheckCreatedAfter(nil, nil, input); got {
			t.Fatal("want false")
		}
	})
}

func TestMgmtIDMSCheckReleaseCovered(t *testing.T) {
	input := sets.New(mgmtIDMSTestPair)
	for _, tt := range []struct {
		name   string
		images []string
		want   bool
		reason string
	}{
		{name: "When every release contains an input source, it should report done", images: []string{mgmtIDMSTestSource + mgmtIDMSTestDigest, mgmtIDMSTestSource + ":tag"}, want: true},
		{name: "When a release contains no input source, it should name it", images: []string{mgmtIDMSTestSource + mgmtIDMSTestDigest, "quay.io/openshift-release-dev/ocp-release" + mgmtIDMSTestDigest}, reason: "ocp-release"},
		{name: "When there is no release image, it should report it", reason: "no release image"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, reason := mgmtIDMSCheckReleaseCovered(tt.images, input)
			if got != tt.want || !strings.Contains(reason, tt.reason) {
				t.Fatalf("got %t, %q; want %t, %q", got, reason, tt.want, tt.reason)
			}
		})
	}
}

func TestMgmtIDMSNodePoolReleaseImages(t *testing.T) {
	np := func(cluster, image string) hyperv1.NodePool {
		n := hyperv1.NodePool{Spec: hyperv1.NodePoolSpec{ClusterName: cluster}}
		n.Spec.Release.Image = image
		return n
	}
	got := mgmtIDMSNodePoolReleaseImages([]hyperv1.NodePool{np("hc", "b"), np("hc", "a"), np("hc", "a"), np("other", "c"), np("hc", "")}, "hc")
	if !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Fatalf("When NodePools of several clusters exist, it should return the sorted unique releases of the cluster: got %v", got)
	}
}

func TestMgmtIDMSCheckDeploymentRolledOut(t *testing.T) {
	rolled := func() *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: "clusters-hc", Name: "ignition-server", Generation: 2},
			Spec:       appsv1.DeploymentSpec{Replicas: ptr.To(int32(2))},
			Status:     appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 2, UpdatedReplicas: 2, AvailableReplicas: 2},
		}
	}
	for _, tt := range []struct {
		name   string
		change func(*appsv1.Deployment)
		want   bool
		reason string
	}{
		{name: "When every replica is updated and available, it should report done", change: func(*appsv1.Deployment) {}, want: true},
		{name: "When the latest spec is not observed, it should report it", change: func(d *appsv1.Deployment) { d.Status.ObservedGeneration = 1 }, reason: "observed generation 1, want 2"},
		{name: "When a surge pod exists, it should report it", change: func(d *appsv1.Deployment) { d.Status.Replicas = 3 }, reason: "(3 total)"},
		{name: "When a replica is unavailable, it should report it", change: func(d *appsv1.Deployment) { d.Status.AvailableReplicas = 1 }, reason: "1 available of 2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := rolled()
			tt.change(d)
			got, reason := mgmtIDMSCheckDeploymentRolledOut(d)
			if got != tt.want || !strings.Contains(reason, tt.reason) {
				t.Fatalf("got %t, %q; want %t, %q", got, reason, tt.want, tt.reason)
			}
		})
	}
	t.Run("When the Deployment is nil, it should report it without panic", func(t *testing.T) {
		if got, _ := mgmtIDMSCheckDeploymentRolledOut(nil); got {
			t.Fatal("want false")
		}
	})
}

func TestMgmtIDMSCurrentTemplateHash(t *testing.T) {
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Namespace: "clusters-hc", Name: "ignition-server", UID: "deploy-uid",
		Annotations: map[string]string{"deployment.kubernetes.io/revision": "3"},
	}}
	rs := func(name, ownerUID, revision, hash string) appsv1.ReplicaSet {
		return appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
			Namespace: "clusters-hc", Name: name,
			OwnerReferences: []metav1.OwnerReference{{UID: types.UID(ownerUID)}},
			Annotations:     map[string]string{"deployment.kubernetes.io/revision": revision},
			Labels:          map[string]string{"pod-template-hash": hash},
		}}
	}
	for _, tt := range []struct {
		name        string
		deployment  *appsv1.Deployment
		replicaSets []appsv1.ReplicaSet
		want        string
		wantError   bool
	}{
		{name: "When the Deployment owns a ReplicaSet at its revision, it should return its hash", deployment: deployment, replicaSets: []appsv1.ReplicaSet{rs("old", "deploy-uid", "2", "aaa"), rs("new", "deploy-uid", "3", "bbb")}, want: "bbb"},
		{name: "When the ReplicaSet at the revision belongs to another Deployment, it should fail", deployment: deployment, replicaSets: []appsv1.ReplicaSet{rs("other", "other-uid", "3", "ccc")}, wantError: true},
		{name: "When the current ReplicaSet has no hash label, it should fail", deployment: deployment, replicaSets: []appsv1.ReplicaSet{rs("new", "deploy-uid", "3", "")}, wantError: true},
		{name: "When the Deployment has no revision, it should fail", deployment: &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "x"}}, wantError: true},
		{name: "When the Deployment is nil, it should fail without panic", wantError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := mgmtIDMSCurrentTemplateHash(tt.deployment, tt.replicaSets)
			if (err != nil) != tt.wantError || got != tt.want {
				t.Fatalf("got %q, %v; want %q, error %t", got, err, tt.want, tt.wantError)
			}
		})
	}
}

func TestMgmtIDMSCurrentPods(t *testing.T) {
	pod := func(name, hash string, ready bool) corev1.Pod {
		status := corev1.ConditionFalse
		if ready {
			status = corev1.ConditionTrue
		}
		return corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"pod-template-hash": hash}},
			Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}},
		}
	}
	terminating := pod("terminating", "cur", true)
	terminating.DeletionTimestamp = &metav1.Time{}
	t.Run("When pods of several revisions exist, it should return the Ready pods of the current one sorted", func(t *testing.T) {
		got, err := mgmtIDMSCurrentPods([]corev1.Pod{pod("b", "cur", true), pod("old", "prev", true), pod("a", "cur", true), pod("notready", "cur", false), terminating}, "cur")
		if err != nil || !reflect.DeepEqual(got, []string{"a", "b"}) {
			t.Fatalf("got %v, %v", got, err)
		}
	})
	t.Run("When there is no template hash, it should fail", func(t *testing.T) {
		if _, err := mgmtIDMSCurrentPods(nil, ""); err == nil {
			t.Fatal("want error")
		}
	})
}

func TestMgmtIDMSLogHasMirroredRelease(t *testing.T) {
	input := sets.New(mgmtIDMSTestPair)
	for _, tt := range []struct {
		name, log string
		want      bool
	}{
		{name: "When the line names an input mirror, it should report it", log: "a\n{\"level\":\"info\",\"logger\":\"get-payload\",\"msg\":\"using mirrored release image\",\"releaseImage\":\"" + mgmtIDMSTestMirror + mgmtIDMSTestDigest + "\"}\nb\n", want: true},
		{name: "When the line names another mirror, it should report not found", log: "using mirrored release image releaseImage=other.example.com/x" + mgmtIDMSTestDigest + "\n"},
		{name: "When the mirror appears on another line, it should report not found", log: "using mirrored release image\n" + mgmtIDMSTestMirror + "\n"},
		{name: "When the log is empty, it should report not found"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := mgmtIDMSLogHasMirroredRelease(strings.NewReader(tt.log), input)
			if err != nil || got != tt.want {
				t.Fatalf("got %t, %v; want %t", got, err, tt.want)
			}
		})
	}
	t.Run("When a line exceeds the scanner buffer, it should fail", func(t *testing.T) {
		if _, err := mgmtIDMSLogHasMirroredRelease(strings.NewReader(strings.Repeat("x", 2*1024*1024)), input); err == nil {
			t.Fatal("want error")
		}
	})
}

func TestMgmtIDMSCheckAvailable(t *testing.T) {
	hc := func(conditions ...metav1.Condition) *hyperv1.HostedCluster {
		return &hyperv1.HostedCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "clusters", Name: "hc"}, Status: hyperv1.HostedClusterStatus{Conditions: conditions}}
	}
	for _, tt := range []struct {
		name   string
		hc     *hyperv1.HostedCluster
		want   bool
		reason string
	}{
		{name: "When Available is True, it should report done", hc: hc(metav1.Condition{Type: "Available", Status: metav1.ConditionTrue}), want: true},
		{name: "When Available is False, it should report the reason", hc: hc(metav1.Condition{Type: "Available", Status: metav1.ConditionFalse, Reason: "Broken", Message: "x"}), reason: "Available=False: Broken"},
		{name: "When there is no Available condition, it should report it", hc: hc(), reason: "no Available condition"},
		{name: "When the HostedCluster is nil, it should report it without panic", reason: "HostedCluster is nil"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, reason := mgmtIDMSCheckAvailable(tt.hc)
			if got != tt.want || !strings.Contains(reason, tt.reason) {
				t.Fatalf("got %t, %q; want %t, %q", got, reason, tt.want, tt.reason)
			}
		})
	}
}
