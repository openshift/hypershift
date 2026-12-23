//go:build e2ev2

package tests

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	configv1 "github.com/openshift/api/config/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	// Started is when the upgrade to To started: the earlier of the start
	// times recorded by the control plane operator and by the cluster version
	// operator. The control plane operator records it before it rolls out the
	// new cluster version operator, whose pods pull images too.
	Started time.Time
}

// registryOverridesSplitImage returns the repository of image (without tag)
// and its digest, empty when image has none.
func registryOverridesSplitImage(image string) (repository, digest string) {
	repository = image
	if at := strings.LastIndex(image, "@"); at >= 0 {
		repository, digest = image[:at], image[at+1:]
	}
	if slash := strings.LastIndex(repository, "/"); strings.Contains(repository[slash+1:], ":") {
		repository = repository[:strings.LastIndex(repository, ":")]
	}
	return repository, digest
}

// registryOverridesMirrorRepositories returns the repositories that the
// overrides can rewrite repository to: one per matching source. The control
// plane operator metadata provider tries the matching sources in map order and
// uses the first mirror that answers, so any of them can be recorded.
func registryOverridesMirrorRepositories(repository string, overrides map[string]string) []string {
	var mirrors []string
	for source, mirror := range overrides {
		if registryOverridesMatchesPrefix(repository, source) {
			mirrors = append(mirrors, mirror+repository[len(source):])
		}
	}
	return mirrors
}

// registryOverridesReleaseImageMatches reports whether a release image
// recorded in the HostedCluster status is expected: either expected itself, or
// with overrides, the same digest on a mirror repository that the overrides
// can map the repository of expected to. The control plane operator resolves
// the release through the overrides, so the control plane and cluster version
// status record the mirror reference.
func registryOverridesReleaseImageMatches(actual, expected string, overrides map[string]string) bool {
	if actual == expected {
		return true
	}
	expectedRepository, expectedDigest := registryOverridesSplitImage(expected)
	actualRepository, actualDigest := registryOverridesSplitImage(actual)
	if expectedDigest == "" || actualDigest != expectedDigest {
		return false
	}
	return slices.Contains(registryOverridesMirrorRepositories(expectedRepository, overrides), actualRepository)
}

// registryOverridesUpgradeRecord returns the upgrade to targetImage from the
// HostedCluster version history: the newest entry must be targetImage (or its
// mirror reference, see registryOverridesReleaseImageMatches) and Completed,
// the entry before it another release, also Completed (the cluster reached it
// before the upgrade). The newest entry must have a start time.
func registryOverridesUpgradeRecord(hc *hyperv1.HostedCluster, targetImage string, overrides map[string]string) (*registryOverridesUpgrade, error) {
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
	case !registryOverridesReleaseImageMatches(latest.Image, targetImage, overrides):
		return nil, fmt.Errorf("HC %s/%s newest version history entry is %s, want %s or its mirror reference", hc.Namespace, hc.Name, latest.Image, targetImage)
	case latest.State != configv1.CompletedUpdate:
		return nil, fmt.Errorf("HC %s/%s upgrade to %s is %s, want %s", hc.Namespace, hc.Name, latest.Image, latest.State, configv1.CompletedUpdate)
	case previous.Image == latest.Image:
		return nil, fmt.Errorf("HC %s/%s version history has no other release before %s", hc.Namespace, hc.Name, latest.Image)
	case previous.State != configv1.CompletedUpdate:
		return nil, fmt.Errorf("HC %s/%s previous release %s is %s, want %s: the cluster didn't reach it before the upgrade", hc.Namespace, hc.Name, previous.Image, previous.State, configv1.CompletedUpdate)
	case latest.StartedTime.IsZero():
		return nil, fmt.Errorf("HC %s/%s upgrade to %s has no start time", hc.Namespace, hc.Name, latest.Image)
	}
	started := latest.StartedTime.Time
	if history := hc.Status.ControlPlaneVersion.History; len(history) > 0 && registryOverridesReleaseImageMatches(history[0].Image, targetImage, overrides) &&
		!history[0].StartedTime.IsZero() && history[0].StartedTime.Before(&latest.StartedTime) {
		started = history[0].StartedTime.Time
	}
	return &registryOverridesUpgrade{From: previous.Image, To: latest.Image, Started: started}, nil
}

// registryOverridesDeploymentRevisionAnnotation is set by the Deployment
// controller on a Deployment and on its ReplicaSets to their revision.
const registryOverridesDeploymentRevisionAnnotation = "deployment.kubernetes.io/revision"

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
	if hc.CreationTimestamp.Equal(&operatorReplicaSet.CreationTimestamp) {
		return false, fmt.Sprintf("HC %s/%s and the HyperShift operator ReplicaSet %s/%s with the overrides were created in the same second (%s): the timestamps can't establish their order",
			hc.Namespace, hc.Name, operatorReplicaSet.Namespace, operatorReplicaSet.Name, hc.CreationTimestamp.UTC().Format(time.RFC3339))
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

// registryOverridesImageOnMirror reports whether image is on a mirror
// repository of overrides.
func registryOverridesImageOnMirror(image string, overrides map[string]string) bool {
	for _, target := range overrides {
		if registryOverridesMatchesPrefix(image, target) {
			return true
		}
	}
	return false
}

// registryOverridesPullFailures returns, for pods not being deleted, every
// init or regular container that the kubelet currently reports as unable to
// pull its image or as rejecting its image reference, when that container's
// image is on a mirror repository of overrides. Failures of images outside the
// mirror, including other containers of the same pod, don't count.
func registryOverridesPullFailures(pods []corev1.Pod, overrides map[string]string) []string {
	var failures []string
	for i := range pods {
		pod := &pods[i]
		if pod.DeletionTimestamp != nil {
			continue
		}
		images := map[string]string{}
		for _, c := range append(slices.Clone(pod.Spec.InitContainers), pod.Spec.Containers...) {
			images[c.Name] = c.Image
		}
		statuses := append(slices.Clone(pod.Status.InitContainerStatuses), pod.Status.ContainerStatuses...)
		for j := range statuses {
			status := &statuses[j]
			switch imageMirroringClassifyContainer(status) {
			case imageMirroringContainerPullFailed, imageMirroringContainerImageRejected:
				if image := images[status.Name]; registryOverridesImageOnMirror(image, overrides) {
					failures = append(failures, fmt.Sprintf("pod %s/%s container %s (%s): %s: %s", pod.Namespace, pod.Name, status.Name, image, status.State.Waiting.Reason, status.State.Waiting.Message))
				}
			}
		}
	}
	return failures
}

// registryOverridesPullFailureMessages are the kubelet event reasons and
// message prefixes of a failed image pull (pkg/kubelet/images/image_manager.go):
// each prefix is followed by the quoted image.
var registryOverridesPullFailureMessages = map[string]string{
	"Failed":  "Failed to pull image ",
	"BackOff": "Back-off pulling image ",
}

// registryOverridesAggregatedEventPrefix is prepended by the client-go event
// correlator to an event that aggregates similar events
// (k8s.io/client-go/tools/record/events_cache.go).
const registryOverridesAggregatedEventPrefix = "(combined from similar events): "

// registryOverridesPullFailureImage returns the image of a kubelet event that
// reports a failed image pull, also when the event aggregates similar ones,
// and false for any other event.
func registryOverridesPullFailureImage(event *corev1.Event) (string, bool) {
	prefix, ok := registryOverridesPullFailureMessages[event.Reason]
	message := strings.TrimPrefix(event.Message, registryOverridesAggregatedEventPrefix)
	if !ok || !strings.HasPrefix(message, prefix) {
		return "", false
	}
	quoted, err := strconv.QuotedPrefix(strings.TrimPrefix(message, prefix))
	if err != nil {
		return "", false
	}
	image, err := strconv.Unquote(quoted)
	if err != nil {
		return "", false
	}
	return image, true
}

// registryOverridesPullFailureEvents returns the kubelet events about pods,
// last seen at or after since, that report a failed pull of an image on a
// mirror repository of overrides. The image comes from the event message, so
// events about pods that were replaced since then count too, and failures of
// other images don't.
func registryOverridesPullFailureEvents(events []corev1.Event, since time.Time, overrides map[string]string) []string {
	var failures []string
	for i := range events {
		event := &events[i]
		if event.InvolvedObject.Kind != "Pod" || registryOverridesEventTime(event).Before(since) {
			continue
		}
		if image, ok := registryOverridesPullFailureImage(event); ok && registryOverridesImageOnMirror(image, overrides) {
			failures = append(failures, fmt.Sprintf("pod %s/%s at %s: %s: %s", event.InvolvedObject.Namespace, event.InvolvedObject.Name,
				registryOverridesEventTime(event).UTC().Format(time.RFC3339), event.Reason, event.Message))
		}
	}
	sort.Strings(failures)
	return failures
}
