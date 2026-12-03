package util

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/openshift/hypershift/support/podspec"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/ptr"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// errNamedCertRolloutNotObserved reports that the kube-apiserver Deployment settled without evidence that the
// rollout was caused by removing the named certificate.
var errNamedCertRolloutNotObserved = errors.New("kube-apiserver rollout for the named certificate removal was not observed")

// kasRolloutBaseline is the kube-apiserver Deployment state captured before the named certificate Secret
// secretName is removed from the HostedCluster configuration.
type kasRolloutBaseline struct {
	namespace        string
	name             string
	secretName       string
	uid              types.UID
	generation       int64
	referencedSecret bool
}

// podSpecReferencesSecret reports whether a volume of the pod spec mounts the named Secret.
func podSpecReferencesSecret(spec *corev1.PodSpec, secretName string) bool {
	for _, volume := range spec.Volumes {
		if volume.Secret != nil && volume.Secret.SecretName == secretName {
			return true
		}
		if volume.Projected == nil {
			continue
		}
		for _, source := range volume.Projected.Sources {
			if source.Secret != nil && source.Secret.Name == secretName {
				return true
			}
		}
	}
	return false
}

// namedCertCleanupRolloutStatus reports whether the kube-apiserver Deployment has finished rolling out a pod
// template without the baseline's named certificate Secret. done requires the current pod template to not mount the
// Secret, no matching pod to be terminating, exactly the desired number of active (non-terminal) matching pods, each
// Running, Ready and free of the Secret, and the current generation to be observed and fully rolled out. When the
// baseline template mounted the Secret and the Deployment UID is unchanged, done also requires the generation to
// have advanced past the baseline, and attributed reports that the rollout is tied to the removal. Otherwise done
// only reports a settled Deployment and attributed is false. reason describes the first unmet requirement or the
// completed state.
func namedCertCleanupRolloutStatus(ctx context.Context, baseline kasRolloutBaseline, current *appsv1.Deployment, pods []corev1.Pod) (done, attributed bool, reason string) {
	secretName := baseline.secretName
	attributable := baseline.referencedSecret && current.UID == baseline.uid
	if podSpecReferencesSecret(&current.Spec.Template.Spec, secretName) {
		return false, false, fmt.Sprintf("pod template at generation %d still mounts secret %s", current.Generation, secretName)
	}
	if attributable && current.Generation <= baseline.generation {
		return false, false, fmt.Sprintf("generation %d has not advanced past pre-removal generation %d", current.Generation, baseline.generation)
	}
	// Default like podspec.IsDeploymentReady, so a nil replica count is reported instead of never matching.
	desired := ptr.Deref(current.Spec.Replicas, 0)
	if desired < 1 {
		return false, false, fmt.Sprintf("generation %d has no desired replicas", current.Generation)
	}

	// Check pods before the Deployment counts so that an in-progress rollout reports the specific pod it waits for.
	var activePods []string
	for i := range pods {
		pod := &pods[i]
		switch {
		case pod.DeletionTimestamp != nil:
			return false, false, fmt.Sprintf("pod %s is terminating", pod.Name)
		case pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed:
			// Terminal pods, such as evicted ones, no longer serve and are not active replicas.
			continue
		case podSpecReferencesSecret(&pod.Spec, secretName):
			return false, false, fmt.Sprintf("pod %s still mounts secret %s", pod.Name, secretName)
		case pod.Status.Phase != corev1.PodRunning || !podspec.IsPodReady(pod):
			return false, false, fmt.Sprintf("pod %s is not running and ready (phase %s)", pod.Name, pod.Status.Phase)
		}
		activePods = append(activePods, pod.Name)
	}
	if len(activePods) != int(desired) {
		return false, false, fmt.Sprintf("%d active pods, want %d", len(activePods), desired)
	}
	if !podspec.IsDeploymentReady(ctx, current) {
		return false, false, fmt.Sprintf("generation %d (observed %d) not rolled out: %d desired, %d replicas, %d updated, %d ready, %d available, %d unavailable",
			current.Generation, current.Status.ObservedGeneration, desired, current.Status.Replicas, current.Status.UpdatedReplicas,
			current.Status.ReadyReplicas, current.Status.AvailableReplicas, current.Status.UnavailableReplicas)
	}

	summary := fmt.Sprintf("generation %d rolled out without secret %s to %d ready pods (%s)", current.Generation, secretName, len(activePods), strings.Join(activePods, ", "))
	switch {
	case !baseline.referencedSecret:
		return true, false, summary + ", but the pre-removal pod template did not mount the secret"
	case !attributable:
		return true, false, fmt.Sprintf("%s, but the Deployment was recreated (uid %s, pre-removal uid %s)", summary, current.UID, baseline.uid)
	}
	return true, true, summary
}

// waitForNamedCertCleanupRollout polls the kube-apiserver Deployment and its pods until
// namedCertCleanupRolloutStatus reports done, the context ends or the timeout elapses. It returns an error wrapping
// errNamedCertRolloutNotObserved when the Deployment settled but the rollout could not be attributed to the removal.
func waitForNamedCertCleanupRollout(ctx context.Context, logf func(format string, args ...any), c crclient.Client, baseline kasRolloutBaseline, interval, timeout time.Duration) error {
	logf("Waiting for Deployment %s/%s to roll out without secret %s (pre-removal uid %s, generation %d, mounted secret: %t)",
		baseline.namespace, baseline.name, baseline.secretName, baseline.uid, baseline.generation, baseline.referencedSecret)
	start := time.Now()
	var lastReason, notObserved string
	report := func(reason string) {
		if reason != lastReason {
			logf("[%s] Deployment %s/%s: %s", time.Since(start).Round(time.Second), baseline.namespace, baseline.name, reason)
			lastReason = reason
		}
	}
	err := wait.PollUntilContextTimeout(ctx, interval, timeout, true, func(ctx context.Context) (bool, error) {
		deployment := &appsv1.Deployment{}
		if err := c.Get(ctx, crclient.ObjectKey{Namespace: baseline.namespace, Name: baseline.name}, deployment); err != nil {
			report(fmt.Sprintf("failed to get Deployment: %v", err))
			return false, nil
		}
		selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
		if err != nil {
			return false, fmt.Errorf("invalid selector: %w", err)
		}
		pods := &corev1.PodList{}
		if err := c.List(ctx, pods, crclient.InNamespace(baseline.namespace), crclient.MatchingLabelsSelector{Selector: selector}); err != nil {
			report(fmt.Sprintf("failed to list pods: %v", err))
			return false, nil
		}
		done, attributed, reason := namedCertCleanupRolloutStatus(ctx, baseline, deployment, pods.Items)
		report(reason)
		if done && !attributed {
			notObserved = reason
		}
		return done, nil
	})
	if err != nil {
		return fmt.Errorf("deployment %s/%s did not roll out without secret %s within %s (last status: %s): %w",
			baseline.namespace, baseline.name, baseline.secretName, time.Since(start).Round(time.Second), lastReason, err)
	}
	if notObserved != "" {
		return fmt.Errorf("%w: %s", errNamedCertRolloutNotObserved, notObserved)
	}
	return nil
}
