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
	"k8s.io/apimachinery/pkg/util/sets"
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
			got, err := registryOverridesUpgradeRecord(tt.hc, tt.target)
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

func TestRegistryOverridesPodsOnMirror(t *testing.T) {
	overrides := registryOverridesTestOverrides()
	mirrored := registryOverridesTestMirror + registryOverridesTestDigest
	pod := func(name string, init, regular string) corev1.Pod {
		p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: name}}
		if init != "" {
			p.Spec.InitContainers = []corev1.Container{{Name: "init", Image: init}}
		}
		p.Spec.Containers = []corev1.Container{{Name: "main", Image: regular}}
		return p
	}
	deleting := pod("deleting", "", mirrored)
	deleting.DeletionTimestamp = &metav1.Time{}
	got := registryOverridesPodsOnMirror([]corev1.Pod{
		pod("on-mirror", "", mirrored),
		pod("init-on-mirror", mirrored, "quay.io/x@sha256:1"),
		pod("source", "", registryOverridesTestSource+registryOverridesTestDigest),
		pod("prefix-only", "", registryOverridesTestMirror+"-other@sha256:1"),
		deleting,
	}, overrides)
	names := sets.New[string]()
	for _, p := range got {
		names.Insert(p.Name)
	}
	if !names.Equal(sets.New("on-mirror", "init-on-mirror")) {
		t.Fatalf("When pods run images on and off the mirror, it should return only the non-terminating ones on the mirror: got %v", sets.List(names))
	}
}

func TestRegistryOverridesPullFailureEventsByPod(t *testing.T) {
	since := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	event := func(name string) corev1.Event {
		return corev1.Event{
			InvolvedObject: corev1.ObjectReference{Kind: "Pod", Namespace: "kube-system", Name: name},
			Reason:         "ErrImagePull", Message: "x", LastTimestamp: metav1.NewTime(since.Add(time.Minute)),
		}
	}
	got := registryOverridesPullFailureEvents([]corev1.Event{event("on-mirror"), event("other")}, since, sets.New("kube-system/on-mirror"))
	if !reflect.DeepEqual(got, []string{"pod kube-system/on-mirror at 2026-11-10T12:01:00Z: ErrImagePull: x"}) {
		t.Fatalf("When pod names are given, it should report only events about those pods: got %q", got)
	}
}

func registryOverridesUpgradeTestPod(name string, deleting bool, init, regular []corev1.ContainerStatus) corev1.Pod {
	pod := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "clusters-upgrade", Name: name}}
	if deleting {
		now := metav1.Now()
		pod.DeletionTimestamp = &now
	}
	pod.Status.InitContainerStatuses = init
	pod.Status.ContainerStatuses = regular
	return pod
}

func registryOverridesUpgradeTestWaiting(name, reason string) corev1.ContainerStatus {
	return corev1.ContainerStatus{Name: name, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: "msg"}}}
}

func TestRegistryOverridesPullFailures(t *testing.T) {
	running := corev1.ContainerStatus{Name: "ok", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}
	for _, tt := range []struct {
		name string
		pods []corev1.Pod
		want []string
	}{
		{name: "When every container runs, it should report nothing", pods: []corev1.Pod{registryOverridesUpgradeTestPod("a", false, nil, []corev1.ContainerStatus{running})}},
		{
			name: "When containers fail to pull or reject their image, it should report each of them, init containers included",
			pods: []corev1.Pod{registryOverridesUpgradeTestPod("a", false,
				[]corev1.ContainerStatus{registryOverridesUpgradeTestWaiting("init", "ErrImagePull")},
				[]corev1.ContainerStatus{running, registryOverridesUpgradeTestWaiting("main", "ImagePullBackOff"), registryOverridesUpgradeTestWaiting("bad", "InvalidImageName")})},
			want: []string{
				"pod clusters-upgrade/a container init: ErrImagePull: msg",
				"pod clusters-upgrade/a container main: ImagePullBackOff: msg",
				"pod clusters-upgrade/a container bad: InvalidImageName: msg",
			},
		},
		{name: "When a container is still creating or cannot be configured, it should not report it as a pull failure", pods: []corev1.Pod{registryOverridesUpgradeTestPod("a", false, nil, []corev1.ContainerStatus{registryOverridesUpgradeTestWaiting("c", "ContainerCreating"), registryOverridesUpgradeTestWaiting("d", "CreateContainerConfigError")})}},
		{name: "When the failing pod is being deleted, it should ignore it", pods: []corev1.Pod{registryOverridesUpgradeTestPod("a", true, nil, []corev1.ContainerStatus{registryOverridesUpgradeTestWaiting("main", "ImagePullBackOff")})}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := registryOverridesPullFailures(tt.pods); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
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

func TestRegistryOverridesPullFailureEvents(t *testing.T) {
	since := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	event := func(kind, reason, message string, at time.Time) corev1.Event {
		return corev1.Event{
			InvolvedObject: corev1.ObjectReference{Kind: kind, Namespace: "clusters-upgrade", Name: "p"},
			Reason:         reason, Message: message, LastTimestamp: metav1.NewTime(at),
		}
	}
	after := since.Add(time.Minute)
	for _, tt := range []struct {
		name   string
		events []corev1.Event
		want   []string
	}{
		{
			name: "When the kubelet reports pull failures after the start, it should report each of them",
			events: []corev1.Event{
				event("Pod", "Failed", `Failed to pull image "m/x@sha256:1": unauthorized`, after),
				event("Pod", "BackOff", `Back-off pulling image "m/x@sha256:1"`, after),
				event("Pod", "ErrImagePull", "x", after),
				event("Pod", "InvalidImageName", "x", after),
			},
			want: []string{
				`pod clusters-upgrade/p at 2026-11-10T12:01:00Z: BackOff: Back-off pulling image "m/x@sha256:1"`,
				"pod clusters-upgrade/p at 2026-11-10T12:01:00Z: ErrImagePull: x",
				`pod clusters-upgrade/p at 2026-11-10T12:01:00Z: Failed: Failed to pull image "m/x@sha256:1": unauthorized`,
				"pod clusters-upgrade/p at 2026-11-10T12:01:00Z: InvalidImageName: x",
			},
		},
		{name: "When the pull failure happened before the start, it should ignore it", events: []corev1.Event{event("Pod", "Failed", `Failed to pull image "x"`, since.Add(-time.Second))}},
		{name: "When an event at the start time reports a pull failure, it should report it", events: []corev1.Event{event("Pod", "ErrImagePull", "x", since)}, want: []string{"pod clusters-upgrade/p at 2026-11-10T12:00:00Z: ErrImagePull: x"}},
		{
			name: "When events are not about pulling images, it should ignore them",
			events: []corev1.Event{
				event("Pod", "BackOff", "Back-off restarting failed container", after),
				event("Pod", "Failed", "Error: container create failed", after),
				event("Pod", "Pulled", `Successfully pulled image "x"`, after),
			},
		},
		{name: "When the event is not about a pod, it should ignore it", events: []corev1.Event{event("Deployment", "Failed", `Failed to pull image "x"`, after)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := registryOverridesPullFailureEvents(tt.events, since, nil); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}
