package util

import (
	"context"
	"fmt"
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

// kasRolloutBaseline is the kube-apiserver Deployment observed before the named certificate Secret secretName is
// removed from the HostedCluster configuration.
type kasRolloutBaseline struct {
	namespace    string
	name         string
	secretName   string
	uid          types.UID
	generation   int64
	mountsSecret bool
}

// podSpecMountsSecret reports whether the pod spec has a Secret volume for secretName. The control plane operator
// mounts named certificates as Secret volumes.
func podSpecMountsSecret(spec *corev1.PodSpec, secretName string) bool {
	for _, volume := range spec.Volumes {
		if volume.Secret != nil && volume.Secret.SecretName == secretName {
			return true
		}
	}
	return false
}

// namedCertRolloutComplete reports whether the baseline kube-apiserver Deployment has rolled out a generation newer
// than the baseline whose template no longer mounts the named certificate Secret: podspec.IsDeploymentReady holds for
// at least one desired replica, no matching pod is terminating, and each desired replica is a Ready pod without the
// Secret. It returns an error when the Deployment was recreated, because generations of different objects cannot be
// compared.
func namedCertRolloutComplete(ctx context.Context, baseline kasRolloutBaseline, current *appsv1.Deployment, pods []corev1.Pod) (bool, string, error) {
	if current.UID != baseline.uid {
		return false, "", fmt.Errorf("deployment %s/%s was recreated (uid %s, pre-removal uid %s)", current.Namespace, current.Name, current.UID, baseline.uid)
	}
	desired := ptr.Deref(current.Spec.Replicas, 0)
	switch {
	case current.Generation <= baseline.generation:
		return false, fmt.Sprintf("generation %d has not advanced past %d", current.Generation, baseline.generation), nil
	case podSpecMountsSecret(&current.Spec.Template.Spec, baseline.secretName):
		return false, fmt.Sprintf("generation %d still mounts secret %s", current.Generation, baseline.secretName), nil
	case desired < 1 || !podspec.IsDeploymentReady(ctx, current):
		return false, fmt.Sprintf("generation %d not rolled out: observed %d, %d desired, %d updated, %d ready, %d available",
			current.Generation, current.Status.ObservedGeneration, desired, current.Status.UpdatedReplicas,
			current.Status.ReadyReplicas, current.Status.AvailableReplicas), nil
	}
	var readyPods int32
	for i := range pods {
		pod := &pods[i]
		switch {
		case pod.DeletionTimestamp != nil:
			return false, fmt.Sprintf("pod %s is terminating", pod.Name), nil
		case pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed:
			// Evicted or completed pods are no longer replicas.
			continue
		case !podspec.IsPodReady(pod):
			return false, fmt.Sprintf("pod %s is not ready", pod.Name), nil
		case podSpecMountsSecret(&pod.Spec, baseline.secretName):
			return false, fmt.Sprintf("pod %s still mounts secret %s", pod.Name, baseline.secretName), nil
		}
		readyPods++
	}
	if readyPods != desired {
		return false, fmt.Sprintf("%d ready pods, want %d", readyPods, desired), nil
	}
	return true, "", nil
}

// waitForNamedCertCleanupRollout polls the baseline kube-apiserver Deployment and its pods until
// namedCertRolloutComplete reports the rollout that removed the named certificate, the Deployment is recreated, the
// context ends or the timeout elapses. A baseline that did not mount the Secret is an error, because the rollout
// could not be told apart from a Deployment that was already ready.
func waitForNamedCertCleanupRollout(ctx context.Context, c crclient.Client, baseline kasRolloutBaseline, interval, timeout time.Duration) error {
	if !baseline.mountsSecret {
		return fmt.Errorf("deployment %s/%s did not mount secret %s before the named certificate was removed", baseline.namespace, baseline.name, baseline.secretName)
	}
	status := "no status yet"
	err := wait.PollUntilContextTimeout(ctx, interval, timeout, true, func(ctx context.Context) (bool, error) {
		deployment := &appsv1.Deployment{}
		if err := c.Get(ctx, crclient.ObjectKey{Namespace: baseline.namespace, Name: baseline.name}, deployment); err != nil {
			// Keep polling through transient API errors; the timeout bounds the wait.
			status = fmt.Sprintf("failed to get deployment: %v", err)
			return false, nil
		}
		pods := &corev1.PodList{}
		if err := c.List(ctx, pods, crclient.InNamespace(baseline.namespace), crclient.MatchingLabels(deployment.Spec.Selector.MatchLabels)); err != nil {
			status = fmt.Sprintf("failed to list pods: %v", err)
			return false, nil
		}
		done, reason, err := namedCertRolloutComplete(ctx, baseline, deployment, pods.Items)
		if err != nil {
			return false, err
		}
		status = reason
		return done, nil
	})
	if err != nil {
		return fmt.Errorf("deployment %s/%s did not roll out without secret %s (last status: %s): %w", baseline.namespace, baseline.name, baseline.secretName, status, err)
	}
	return nil
}

// deleteUnmountedNamedCertSecret deletes the copied named certificate Secret unless the kube-apiserver Deployment
// template still mounts it, so that cleanup after a failed rollout check never removes a Secret new pods still need.
func deleteUnmountedNamedCertSecret(ctx context.Context, c crclient.Client, baseline kasRolloutBaseline) error {
	deployment := &appsv1.Deployment{}
	if err := c.Get(ctx, crclient.ObjectKey{Namespace: baseline.namespace, Name: baseline.name}, deployment); err != nil {
		return fmt.Errorf("not deleting secret %s/%s: %w", baseline.namespace, baseline.secretName, err)
	}
	if podSpecMountsSecret(&deployment.Spec.Template.Spec, baseline.secretName) {
		return fmt.Errorf("not deleting secret %s/%s: deployment %s still mounts it", baseline.namespace, baseline.secretName, baseline.name)
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: baseline.namespace, Name: baseline.secretName}}
	if err := c.Delete(ctx, secret); err != nil {
		return fmt.Errorf("failed to delete secret %s/%s: %w", baseline.namespace, baseline.secretName, err)
	}
	return nil
}
