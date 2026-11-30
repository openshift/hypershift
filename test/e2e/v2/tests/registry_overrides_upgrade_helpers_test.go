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
	"k8s.io/apimachinery/pkg/types"
)

// Test inputs are written by hand, independently of the HyperShift code.
const (
	registryOverridesUpgradeTestFrom = "quay-proxy.ci.openshift.org/openshift/ci@sha256:8888888888888888888888888888888888888888888888888888888888888888"
	registryOverridesUpgradeTestTo   = "registry.build09.ci.openshift.org/ci-op-abc/release@sha256:9999999999999999999999999999999999999999999999999999999999999999"
)

func registryOverridesUpgradeTestHC(history ...configv1.UpdateHistory) *hyperv1.HostedCluster {
	hc := &hyperv1.HostedCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "clusters", Name: "upgrade"}}
	if history != nil {
		hc.Status.Version = &hyperv1.ClusterVersionStatus{History: history}
	}
	return hc
}

func TestRegistryOverridesUpgradeRecord(t *testing.T) {
	started := metav1.NewTime(time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC))
	completed := configv1.UpdateHistory{Image: registryOverridesUpgradeTestTo, State: configv1.CompletedUpdate, StartedTime: started}
	previous := configv1.UpdateHistory{Image: registryOverridesUpgradeTestFrom, State: configv1.CompletedUpdate}
	for _, tt := range []struct {
		name    string
		hc      *hyperv1.HostedCluster
		target  string
		want    *registryOverridesUpgrade
		wantErr string
	}{
		{name: "When the newest entry is the completed target after a completed release, it should return the upgrade", hc: registryOverridesUpgradeTestHC(completed, previous), target: registryOverridesUpgradeTestTo, want: &registryOverridesUpgrade{From: registryOverridesUpgradeTestFrom, To: registryOverridesUpgradeTestTo, Started: started.Time}},
		{name: "When the source release is a tag, it should still return the upgrade", hc: registryOverridesUpgradeTestHC(completed, configv1.UpdateHistory{Image: "quay-proxy.ci.openshift.org/openshift/ci:rc_payload", State: configv1.CompletedUpdate}), target: registryOverridesUpgradeTestTo, want: &registryOverridesUpgrade{From: "quay-proxy.ci.openshift.org/openshift/ci:rc_payload", To: registryOverridesUpgradeTestTo, Started: started.Time}},
		{name: "When the HostedCluster is nil, it should return an error", target: registryOverridesUpgradeTestTo, wantErr: "nil"},
		{name: "When there is no target image, it should return an error", hc: registryOverridesUpgradeTestHC(completed, previous), wantErr: "no upgrade target"},
		{name: "When the HostedCluster has no version status, it should return an error", hc: registryOverridesUpgradeTestHC(), target: registryOverridesUpgradeTestTo, wantErr: "fewer than 2"},
		{name: "When the history has only the installed release, it should return an error", hc: registryOverridesUpgradeTestHC(previous), target: registryOverridesUpgradeTestTo, wantErr: "fewer than 2"},
		{name: "When the newest entry is another release, it should return an error", hc: registryOverridesUpgradeTestHC(previous, completed), target: registryOverridesUpgradeTestTo, wantErr: "want " + registryOverridesUpgradeTestTo},
		{name: "When the upgrade is still partial, it should return an error", hc: registryOverridesUpgradeTestHC(configv1.UpdateHistory{Image: registryOverridesUpgradeTestTo, State: configv1.PartialUpdate, StartedTime: started}, previous), target: registryOverridesUpgradeTestTo, wantErr: "is Partial"},
		{name: "When the entry before the target is the same release, it should return an error", hc: registryOverridesUpgradeTestHC(completed, configv1.UpdateHistory{Image: registryOverridesUpgradeTestTo, State: configv1.CompletedUpdate}), target: registryOverridesUpgradeTestTo, wantErr: "no other release"},
		{name: "When the previous release never completed, it should return an error", hc: registryOverridesUpgradeTestHC(completed, configv1.UpdateHistory{Image: registryOverridesUpgradeTestFrom, State: configv1.PartialUpdate}), target: registryOverridesUpgradeTestTo, wantErr: "didn't reach it"},
		{name: "When the upgrade has no start time, it should return an error", hc: registryOverridesUpgradeTestHC(configv1.UpdateHistory{Image: registryOverridesUpgradeTestTo, State: configv1.CompletedUpdate}, previous), target: registryOverridesUpgradeTestTo, wantErr: "no start time"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := registryOverridesUpgradeRecord(tt.hc, tt.target, nil)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want text %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}

func TestRegistryOverridesCurrentReplicaSet(t *testing.T) {
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Namespace: "hypershift", Name: "operator", UID: "deploy-uid",
		Annotations: map[string]string{"deployment.kubernetes.io/revision": "2"},
	}}
	rs := func(name, ownerUID, revision string) appsv1.ReplicaSet {
		return appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
			Namespace: "hypershift", Name: name,
			OwnerReferences: []metav1.OwnerReference{{UID: types.UID(ownerUID)}},
			Annotations:     map[string]string{"deployment.kubernetes.io/revision": revision},
		}}
	}
	for _, tt := range []struct {
		name        string
		deployment  *appsv1.Deployment
		replicaSets []appsv1.ReplicaSet
		want        string
		wantError   bool
	}{
		{name: "When the Deployment owns a ReplicaSet at its revision, it should return it", deployment: deployment, replicaSets: []appsv1.ReplicaSet{rs("old", "deploy-uid", "1"), rs("new", "deploy-uid", "2")}, want: "new"},
		{name: "When the ReplicaSet at the revision belongs to another Deployment, it should fail", deployment: deployment, replicaSets: []appsv1.ReplicaSet{rs("other", "other-uid", "2")}, wantError: true},
		{name: "When the Deployment has no revision, it should fail", deployment: &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "x"}}, wantError: true},
		{name: "When the Deployment is nil, it should fail without panic", wantError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := registryOverridesCurrentReplicaSet(tt.deployment, tt.replicaSets)
			if (err != nil) != tt.wantError || (!tt.wantError && got.Name != tt.want) {
				t.Fatalf("got %v, %v; want %q, error %t", got, err, tt.want, tt.wantError)
			}
		})
	}
}

func TestRegistryOverridesCheckCreatedAfterOperator(t *testing.T) {
	base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	hc := &hyperv1.HostedCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "clusters", Name: "upgrade", CreationTimestamp: metav1.NewTime(base)}}
	rs := func(created time.Time) *appsv1.ReplicaSet {
		return &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Namespace: "hypershift", Name: "operator-abc", CreationTimestamp: metav1.NewTime(created)}}
	}
	t.Run("When the HC was created after the operator ReplicaSet, it should report done", func(t *testing.T) {
		if done, reason := registryOverridesCheckCreatedAfterOperator(hc, rs(base.Add(-time.Hour))); !done {
			t.Fatal(reason)
		}
	})
	t.Run("When the operator ReplicaSet is newer than the HC, it should name it", func(t *testing.T) {
		done, reason := registryOverridesCheckCreatedAfterOperator(hc, rs(base.Add(time.Hour)))
		if done || !strings.Contains(reason, "not after the HyperShift operator ReplicaSet hypershift/operator-abc") {
			t.Fatalf("got %t, %q", done, reason)
		}
	})
	t.Run("When the HC and the operator ReplicaSet were created in the same second, it should report the order as unknown", func(t *testing.T) {
		done, reason := registryOverridesCheckCreatedAfterOperator(hc, rs(base))
		if done || !strings.Contains(reason, "can't establish their order") {
			t.Fatalf("got %t, %q", done, reason)
		}
	})
	t.Run("When an input is nil, it should report it without panic", func(t *testing.T) {
		if done, _ := registryOverridesCheckCreatedAfterOperator(nil, nil); done {
			t.Fatal("want false")
		}
	})
}

func TestRegistryOverridesAtRelease(t *testing.T) {
	hc := &hyperv1.HostedCluster{}
	hc.Spec.Release.Image = registryOverridesUpgradeTestTo
	hc.Spec.ControlPlaneRelease = &hyperv1.Release{Image: "cp"}
	at := registryOverridesAtRelease(hc, registryOverridesUpgradeTestFrom)
	if at.Spec.Release.Image != registryOverridesUpgradeTestFrom || at.Spec.ControlPlaneRelease != nil {
		t.Fatalf("When a history release is given, it should return a copy at that release: got %+v", at.Spec)
	}
	if hc.Spec.Release.Image != registryOverridesUpgradeTestTo || hc.Spec.ControlPlaneRelease == nil {
		t.Fatal("When a history release is given, it should not modify the HostedCluster")
	}
}

func TestRegistryOverridesEventTime(t *testing.T) {
	first := time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC)
	last := first.Add(time.Hour)
	eventTime := first.Add(2 * time.Hour)
	series := first.Add(3 * time.Hour)
	for _, tt := range []struct {
		name  string
		event corev1.Event
		want  time.Time
	}{
		{name: "When only the first timestamp is set, it should use it", event: corev1.Event{FirstTimestamp: metav1.NewTime(first)}, want: first},
		{name: "When the last timestamp is set, it should prefer it", event: corev1.Event{FirstTimestamp: metav1.NewTime(first), LastTimestamp: metav1.NewTime(last)}, want: last},
		{name: "When the event time is set, it should prefer it", event: corev1.Event{LastTimestamp: metav1.NewTime(last), EventTime: metav1.NewMicroTime(eventTime)}, want: eventTime},
		{name: "When the event has a series, it should prefer its last observation", event: corev1.Event{EventTime: metav1.NewMicroTime(eventTime), Series: &corev1.EventSeries{LastObservedTime: metav1.NewMicroTime(series)}}, want: series},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := registryOverridesEventTime(&tt.event); !got.Equal(tt.want) {
				t.Fatalf("got %s, want %s", got, tt.want)
			}
		})
	}
}

func TestRegistryOverridesImageOnMirror(t *testing.T) {
	overrides := registryOverridesTestOverrides()
	for _, tt := range []struct {
		name, image string
		want        bool
	}{
		{name: "When the image is on a mirror repository, it should report it", image: registryOverridesTestMirror + registryOverridesTestDigest, want: true},
		{name: "When the image is on the source, it should not report it", image: registryOverridesTestSource + registryOverridesTestDigest},
		{name: "When the image only shares a prefix with a mirror repository, it should not report it", image: registryOverridesTestMirror + "-other@sha256:1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := registryOverridesImageOnMirror(tt.image, overrides); got != tt.want {
				t.Fatalf("got %t, want %t", got, tt.want)
			}
		})
	}
}

func TestRegistryOverridesPullFailures(t *testing.T) {
	overrides := registryOverridesTestOverrides()
	mirrored := registryOverridesTestMirror + registryOverridesTestDigest
	other := "registry.redhat.io/other@sha256:3"
	waiting := func(name, reason string) corev1.ContainerStatus {
		return corev1.ContainerStatus{Name: name, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: "msg"}}}
	}
	running := func(name string) corev1.ContainerStatus {
		return corev1.ContainerStatus{Name: name, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}
	}
	pod := func(name string, deleting bool, init, regular []corev1.Container, initStatuses, statuses []corev1.ContainerStatus) corev1.Pod {
		p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "clusters-upgrade", Name: name}}
		if deleting {
			now := metav1.Now()
			p.DeletionTimestamp = &now
		}
		p.Spec.InitContainers, p.Spec.Containers = init, regular
		p.Status.InitContainerStatuses, p.Status.ContainerStatuses = initStatuses, statuses
		return p
	}
	for _, tt := range []struct {
		name string
		pods []corev1.Pod
		want []string
	}{
		{name: "When every container runs, it should report nothing", pods: []corev1.Pod{pod("a", false, nil, []corev1.Container{{Name: "main", Image: mirrored}}, nil, []corev1.ContainerStatus{running("main")})}},
		{
			name: "When containers with a mirror image fail to pull or reject their image, it should report each of them, init containers included",
			pods: []corev1.Pod{pod("a", false,
				[]corev1.Container{{Name: "init", Image: mirrored}},
				[]corev1.Container{{Name: "main", Image: mirrored}, {Name: "bad", Image: mirrored}},
				[]corev1.ContainerStatus{waiting("init", "ErrImagePull")},
				[]corev1.ContainerStatus{waiting("main", "ImagePullBackOff"), waiting("bad", "InvalidImageName")})},
			want: []string{
				"pod clusters-upgrade/a container init (" + mirrored + "): ErrImagePull: msg",
				"pod clusters-upgrade/a container main (" + mirrored + "): ImagePullBackOff: msg",
				"pod clusters-upgrade/a container bad (" + mirrored + "): InvalidImageName: msg",
			},
		},
		{
			name: "When a container with an image outside the mirror fails to pull next to a mirror init container, it should not report it",
			pods: []corev1.Pod{pod("a", false,
				[]corev1.Container{{Name: "init", Image: mirrored}},
				[]corev1.Container{{Name: "main", Image: other}},
				[]corev1.ContainerStatus{running("init")},
				[]corev1.ContainerStatus{waiting("main", "ImagePullBackOff")})},
		},
		{name: "When a container is still creating or cannot be configured, it should not report it as a pull failure", pods: []corev1.Pod{pod("a", false, nil, []corev1.Container{{Name: "c", Image: mirrored}, {Name: "d", Image: mirrored}}, nil, []corev1.ContainerStatus{waiting("c", "ContainerCreating"), waiting("d", "CreateContainerConfigError")})}},
		{name: "When the failing pod is being deleted, it should ignore it", pods: []corev1.Pod{pod("a", true, nil, []corev1.Container{{Name: "main", Image: mirrored}}, nil, []corev1.ContainerStatus{waiting("main", "ImagePullBackOff")})}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := registryOverridesPullFailures(tt.pods, overrides); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRegistryOverridesPullFailureEvents(t *testing.T) {
	overrides := registryOverridesTestOverrides()
	mirrored := registryOverridesTestMirror + registryOverridesTestDigest
	since := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	event := func(kind, name, reason, message string, at time.Time) corev1.Event {
		return corev1.Event{
			InvolvedObject: corev1.ObjectReference{Kind: kind, Namespace: "clusters-upgrade", Name: name},
			Reason:         reason, Message: message, LastTimestamp: metav1.NewTime(at),
		}
	}
	after := since.Add(time.Minute)
	failed := `Failed to pull image "` + mirrored + `": unauthorized`
	backOff := `Back-off pulling image "` + mirrored + `"`
	for _, tt := range []struct {
		name   string
		events []corev1.Event
		want   []string
	}{
		{
			name:   "When the kubelet reports failed pulls of a mirror image after the start, it should report each of them",
			events: []corev1.Event{event("Pod", "p", "Failed", failed, after), event("Pod", "p", "BackOff", backOff, after)},
			want: []string{
				"pod clusters-upgrade/p at 2026-11-10T12:01:00Z: BackOff: " + backOff,
				"pod clusters-upgrade/p at 2026-11-10T12:01:00Z: Failed: " + failed,
			},
		},
		{name: "When the event aggregates similar pull failures, it should still report it", events: []corev1.Event{event("Pod", "p", "Failed", "(combined from similar events): "+failed, after)}, want: []string{"pod clusters-upgrade/p at 2026-11-10T12:01:00Z: Failed: (combined from similar events): " + failed}},
		{name: "When an aggregated event is about a container restart, it should ignore it", events: []corev1.Event{event("Pod", "p", "BackOff", "(combined from similar events): Back-off restarting failed container x in pod p", after)}},
		{name: "When the event is about a pod that no longer exists, it should still report it", events: []corev1.Event{event("Pod", "replaced-abc", "Failed", failed, after)}, want: []string{"pod clusters-upgrade/replaced-abc at 2026-11-10T12:01:00Z: Failed: " + failed}},
		{name: "When the failed pull is of an image outside the mirror, it should ignore it", events: []corev1.Event{event("Pod", "p", "Failed", `Failed to pull image "registry.redhat.io/other@sha256:3": unauthorized`, after)}},
		{name: "When the pull failure happened before the start, it should ignore it", events: []corev1.Event{event("Pod", "p", "Failed", failed, since.Add(-time.Second))}},
		{name: "When an event at the start time reports a failed pull, it should report it", events: []corev1.Event{event("Pod", "p", "BackOff", backOff, since)}, want: []string{"pod clusters-upgrade/p at 2026-11-10T12:00:00Z: BackOff: " + backOff}},
		{
			name: "When events are not about pulling images, it should ignore them, even when a container is named after an image",
			events: []corev1.Event{
				event("Pod", "p", "BackOff", "Back-off restarting failed container image-puller in pod p", after),
				event("Pod", "p", "Failed", "Error: ErrImagePull", after),
				event("Pod", "p", "Pulled", `Successfully pulled image "`+mirrored+`"`, after),
			},
		},
		{name: "When the event is not about a pod, it should ignore it", events: []corev1.Event{event("Deployment", "p", "Failed", failed, after)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := registryOverridesPullFailureEvents(tt.events, since, overrides); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRegistryOverridesSplitImage(t *testing.T) {
	for _, tt := range []struct{ name, image, repository, digest string }{
		{name: "When the image has a digest, it should split it", image: "m.io/e2e/release@sha256:1", repository: "m.io/e2e/release", digest: "sha256:1"},
		{name: "When the image has a tag, it should drop it", image: "registry.ci.openshift.org/ocp/release:5.1.0-0.ci", repository: "registry.ci.openshift.org/ocp/release"},
		{name: "When the image has a tag and a digest, it should drop the tag", image: "m.io/x:v1@sha256:1", repository: "m.io/x", digest: "sha256:1"},
		{name: "When the host has a port, it should keep it", image: "m.io:5000/x@sha256:1", repository: "m.io:5000/x", digest: "sha256:1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if repository, digest := registryOverridesSplitImage(tt.image); repository != tt.repository || digest != tt.digest {
				t.Fatalf("got %q, %q; want %q, %q", repository, digest, tt.repository, tt.digest)
			}
		})
	}
}

func TestRegistryOverridesReleaseImageMatches(t *testing.T) {
	overrides := map[string]string{"quay-proxy.ci.openshift.org/openshift/ci": "m.io/e2e/release", "quay-proxy.ci.openshift.org": "m.io/other"}
	expected := "quay-proxy.ci.openshift.org/openshift/ci@sha256:9"
	for _, tt := range []struct {
		name, actual string
		overrides    map[string]string
		want         bool
	}{
		{name: "When the image is the expected one, it should match", actual: expected, want: true},
		{name: "When the image is the same digest on the mirror of the longest matching source, it should match", actual: "m.io/e2e/release@sha256:9", overrides: overrides, want: true},
		{name: "When the image is the same digest on the mirror of a shorter matching source, it should match", actual: "m.io/other/openshift/ci@sha256:9", overrides: overrides, want: true},
		{name: "When the image is on a repository no matching source maps to, it should not match", actual: "m.io/elsewhere@sha256:9", overrides: overrides},
		{name: "When the image is another digest on the mirror, it should not match", actual: "m.io/e2e/release@sha256:8", overrides: overrides},
		{name: "When there are no overrides, it should not accept a mirror reference", actual: "m.io/e2e/release@sha256:9"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := registryOverridesReleaseImageMatches(tt.actual, expected, tt.overrides); got != tt.want {
				t.Fatalf("got %t, want %t", got, tt.want)
			}
		})
	}
	t.Run("When the expected image is a tag, it should not accept a mirror reference", func(t *testing.T) {
		if registryOverridesReleaseImageMatches("m.io/e2e/release@sha256:9", "quay-proxy.ci.openshift.org/openshift/ci:latest", overrides) {
			t.Fatal("want false")
		}
	})
}

func TestRegistryOverridesUpgradeRecordWithOverrides(t *testing.T) {
	overrides := map[string]string{"quay-proxy.ci.openshift.org/openshift/ci": "m.io/e2e/release", "registry.build09.ci.openshift.org/ci-op-abc/release": "m.io/e2e/release"}
	cvoStarted := metav1.NewTime(time.Date(2026, 11, 10, 12, 5, 0, 0, time.UTC))
	cpoStarted := metav1.NewTime(time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC))
	mirroredTo := "m.io/e2e/release@sha256:9999999999999999999999999999999999999999999999999999999999999999"
	mirroredFrom := "m.io/e2e/release@sha256:8888888888888888888888888888888888888888888888888888888888888888"
	hc := func(cpoHistory ...hyperv1.ControlPlaneUpdateHistory) *hyperv1.HostedCluster {
		h := registryOverridesUpgradeTestHC(
			configv1.UpdateHistory{Image: mirroredTo, State: configv1.CompletedUpdate, StartedTime: cvoStarted},
			configv1.UpdateHistory{Image: mirroredFrom, State: configv1.CompletedUpdate},
		)
		h.Status.ControlPlaneVersion.History = cpoHistory
		return h
	}
	t.Run("When the history records the mirror reference of the target, it should return the upgrade", func(t *testing.T) {
		got, err := registryOverridesUpgradeRecord(hc(), registryOverridesUpgradeTestTo, overrides)
		want := &registryOverridesUpgrade{From: mirroredFrom, To: mirroredTo, Started: cvoStarted.Time}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, %v; want %+v", got, err, want)
		}
	})
	t.Run("When the control plane operator started the upgrade earlier, it should use its start time", func(t *testing.T) {
		got, err := registryOverridesUpgradeRecord(hc(hyperv1.ControlPlaneUpdateHistory{Image: mirroredTo, StartedTime: cpoStarted}), registryOverridesUpgradeTestTo, overrides)
		if err != nil || !got.Started.Equal(cpoStarted.Time) {
			t.Fatalf("got %+v, %v; want start %s", got, err, cpoStarted.Time)
		}
	})
	t.Run("When the control plane operator history is about another release, it should keep the cluster version start time", func(t *testing.T) {
		got, err := registryOverridesUpgradeRecord(hc(hyperv1.ControlPlaneUpdateHistory{Image: mirroredFrom, StartedTime: cpoStarted}), registryOverridesUpgradeTestTo, overrides)
		if err != nil || !got.Started.Equal(cvoStarted.Time) {
			t.Fatalf("got %+v, %v; want start %s", got, err, cvoStarted.Time)
		}
	})
	t.Run("When there are no overrides, it should reject the mirror reference", func(t *testing.T) {
		if _, err := registryOverridesUpgradeRecord(hc(), registryOverridesUpgradeTestTo, nil); err == nil || !strings.Contains(err.Error(), "or its mirror reference") {
			t.Fatalf("got %v", err)
		}
	})
}
