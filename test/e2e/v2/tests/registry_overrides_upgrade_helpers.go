//go:build e2ev2

package tests

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	configv1 "github.com/openshift/api/config/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
)

// registryOverridesUpgradeTargetEnv is the release image the control plane
// upgrade spec upgrades the cluster to (run-tests sets it from
// RELEASE_IMAGE_LATEST).
const registryOverridesUpgradeTargetEnv = "E2E_LATEST_RELEASE_IMAGE"

// registryOverridesUpgrade is the upgrade recorded in the HostedCluster
// version history.
type registryOverridesUpgrade struct {
	// From is the release the cluster was created at and upgraded from.
	From string
	// To is the release the cluster upgraded to.
	To string
	// Started is when the upgrade to To started.
	Started time.Time
}

// registryOverridesUpgradeRecord returns the upgrade to targetImage from the
// HostedCluster version history: the newest entry must be targetImage and
// Completed, the entry before it another release, also Completed (the cluster
// reached it before the upgrade). The newest entry must have a start time.
func registryOverridesUpgradeRecord(hc *hyperv1.HostedCluster, targetImage string) (*registryOverridesUpgrade, error) {
	if hc == nil {
		return nil, fmt.Errorf("hostedCluster is nil")
	}
	if targetImage == "" {
		return nil, fmt.Errorf("no upgrade target image")
	}
	if hc.Status.Version == nil || len(hc.Status.Version.History) < 2 {
		return nil, fmt.Errorf("HC %s/%s version history has fewer than 2 entries: no upgrade recorded", hc.Namespace, hc.Name)
	}
	latest, previous := hc.Status.Version.History[0], hc.Status.Version.History[1]
	switch {
	case latest.Image != targetImage:
		return nil, fmt.Errorf("HC %s/%s newest version history entry is %s, want %s", hc.Namespace, hc.Name, latest.Image, targetImage)
	case latest.State != configv1.CompletedUpdate:
		return nil, fmt.Errorf("HC %s/%s upgrade to %s is %s, want %s", hc.Namespace, hc.Name, latest.Image, latest.State, configv1.CompletedUpdate)
	case previous.Image == latest.Image:
		return nil, fmt.Errorf("HC %s/%s version history has no other release before %s", hc.Namespace, hc.Name, latest.Image)
	case previous.State != configv1.CompletedUpdate:
		return nil, fmt.Errorf("HC %s/%s previous release %s is %s, want %s: the cluster didn't reach it before the upgrade", hc.Namespace, hc.Name, previous.Image, previous.State, configv1.CompletedUpdate)
	case latest.StartedTime.IsZero():
		return nil, fmt.Errorf("HC %s/%s upgrade to %s has no start time", hc.Namespace, hc.Name, latest.Image)
	}
	return &registryOverridesUpgrade{From: previous.Image, To: latest.Image, Started: latest.StartedTime.Time}, nil
}

// registryOverridesCurrentReplicaSet returns the current ReplicaSet of the
// Deployment: the one it owns at its own revision.
func registryOverridesCurrentReplicaSet(deployment *appsv1.Deployment, replicaSets []appsv1.ReplicaSet) (*appsv1.ReplicaSet, error) {
	if deployment == nil {
		return nil, fmt.Errorf("deployment is nil")
	}
	revision := deployment.Annotations[registryOverridesDeploymentRevisionAnnotation]
	if revision == "" {
		return nil, fmt.Errorf("deployment %s/%s has no %s annotation", deployment.Namespace, deployment.Name, registryOverridesDeploymentRevisionAnnotation)
	}
	for i := range replicaSets {
		rs := &replicaSets[i]
		owned := slices.ContainsFunc(rs.OwnerReferences, func(ref metav1.OwnerReference) bool { return ref.UID == deployment.UID })
		if owned && rs.Annotations[registryOverridesDeploymentRevisionAnnotation] == revision {
			return rs, nil
		}
	}
	return nil, fmt.Errorf("deployment %s/%s has no ReplicaSet at revision %s", deployment.Namespace, deployment.Name, revision)
}

// registryOverridesCheckCreatedAfterOperator reports whether the HostedCluster
// was created after the current ReplicaSet of the HyperShift operator, whose
// pod template carries the overrides, so the operator ran with the overrides
// when the cluster was created.
func registryOverridesCheckCreatedAfterOperator(hc *hyperv1.HostedCluster, operatorReplicaSet *appsv1.ReplicaSet) (bool, string) {
	if hc == nil || operatorReplicaSet == nil {
		return false, "HostedCluster and operator ReplicaSet must not be nil"
	}
	if hc.CreationTimestamp.After(operatorReplicaSet.CreationTimestamp.Time) {
		return true, ""
	}
	return false, fmt.Sprintf("HC %s/%s created at %s, not after the HyperShift operator ReplicaSet %s/%s with the overrides (%s)",
		hc.Namespace, hc.Name, hc.CreationTimestamp.UTC().Format(time.RFC3339),
		operatorReplicaSet.Namespace, operatorReplicaSet.Name, operatorReplicaSet.CreationTimestamp.UTC().Format(time.RFC3339))
}

// registryOverridesAtRelease returns a copy of hc whose release (and no
// control plane release) is image, so the release checks of the current
// release can be applied to a release from the version history.
func registryOverridesAtRelease(hc *hyperv1.HostedCluster, image string) *hyperv1.HostedCluster {
	at := hc.DeepCopy()
	at.Spec.Release.Image = image
	at.Spec.ControlPlaneRelease = nil
	return at
}

// registryOverridesPodsOnMirror returns the non-terminating pods with at least
// one init or regular container image on a mirror repository of overrides:
// the pods whose pulls go to the mirror.
func registryOverridesPodsOnMirror(pods []corev1.Pod, overrides map[string]string) []corev1.Pod {
	var result []corev1.Pod
	for i := range pods {
		pod := &pods[i]
		if pod.DeletionTimestamp != nil {
			continue
		}
		containers := append(slices.Clone(pod.Spec.InitContainers), pod.Spec.Containers...)
		if slices.ContainsFunc(containers, func(c corev1.Container) bool {
			for _, target := range overrides {
				if registryOverridesMatchesPrefix(c.Image, target) {
					return true
				}
			}
			return false
		}) {
			result = append(result, *pod)
		}
	}
	return result
}

// registryOverridesPullFailures returns, for pods not being deleted, every
// init or regular container that the kubelet currently reports as unable to
// pull its image or as rejecting its image reference.
func registryOverridesPullFailures(pods []corev1.Pod) []string {
	var failures []string
	for i := range pods {
		pod := &pods[i]
		if pod.DeletionTimestamp != nil {
			continue
		}
		statuses := append(slices.Clone(pod.Status.InitContainerStatuses), pod.Status.ContainerStatuses...)
		for j := range statuses {
			status := &statuses[j]
			switch imageMirroringClassifyContainer(status) {
			case imageMirroringContainerPullFailed, imageMirroringContainerImageRejected:
				failures = append(failures, fmt.Sprintf("pod %s/%s container %s: %s: %s", pod.Namespace, pod.Name, status.Name, status.State.Waiting.Reason, status.State.Waiting.Message))
			}
		}
	}
	return failures
}

// registryOverridesEventTime returns when an event was last seen: its last
// series observation, its event time, its last timestamp or its first
// timestamp, in that order of preference.
func registryOverridesEventTime(event *corev1.Event) time.Time {
	switch {
	case event.Series != nil && !event.Series.LastObservedTime.IsZero():
		return event.Series.LastObservedTime.Time
	case !event.EventTime.IsZero():
		return event.EventTime.Time
	case !event.LastTimestamp.IsZero():
		return event.LastTimestamp.Time
	}
	return event.FirstTimestamp.Time
}

// registryOverridesPullFailureEvents returns the kubelet events about pods
// last seen at or after since that report a failed image pull: reason
// "Failed" with a message about pulling an image (the kubelet's
// ErrImagePull), "ErrImagePull", "InvalidImageName", or "BackOff" with a
// message about pulling an image (the kubelet's ImagePullBackOff). When
// podNames is not nil, only events about those pods count.
func registryOverridesPullFailureEvents(events []corev1.Event, since time.Time, podNames sets.Set[string]) []string {
	var failures []string
	for i := range events {
		event := &events[i]
		if event.InvolvedObject.Kind != "Pod" || registryOverridesEventTime(event).Before(since) {
			continue
		}
		if podNames != nil && !podNames.Has(event.InvolvedObject.Namespace+"/"+event.InvolvedObject.Name) {
			continue
		}
		message := strings.ToLower(event.Message)
		aboutPull := strings.Contains(message, "pull") && strings.Contains(message, "image")
		switch {
		case event.Reason == "ErrImagePull", event.Reason == "InvalidImageName",
			event.Reason == "Failed" && aboutPull,
			event.Reason == "BackOff" && aboutPull:
			failures = append(failures, fmt.Sprintf("pod %s/%s at %s: %s: %s", event.InvolvedObject.Namespace, event.InvolvedObject.Name,
				registryOverridesEventTime(event).UTC().Format(time.RFC3339), event.Reason, event.Message))
		}
	}
	sort.Strings(failures)
	return failures
}
