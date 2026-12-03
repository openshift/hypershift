package util

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/blang/semver"
	"github.com/onsi/gomega"
)

// WaitForNodePoolVersion waits until the NodePool status.version reports the
// wanted payload version.
//
// On the CAPI path status.version is only written once the MachineDeployment
// (or the in-place rollout) for the NodePool reports complete, which can lag
// behind the nodes themselves becoming Ready. Comparing against the exact
// payload version is race-free: it observes the value it asserts rather than a
// condition that may have been computed before the spec change. It is also safe
// for in-place upgrades, where a failed rollout leaves status.version at the old
// value.
func WaitForNodePoolVersion(g gomega.Gomega, ctx context.Context, client crclient.Client, key crclient.ObjectKey, want semver.Version, timeout, pollInterval time.Duration) {
	g.Eventually(func(inner gomega.Gomega) {
		nodePool := &hyperv1.NodePool{}
		inner.Expect(client.Get(ctx, key, nodePool)).To(gomega.Succeed())
		inner.Expect(nodePool.Status.Version).NotTo(gomega.BeEmpty(), "status.version is empty")
		observed, err := semver.ParseTolerant(nodePool.Status.Version)
		inner.Expect(err).NotTo(gomega.HaveOccurred(), "status.version %q is not valid semver", nodePool.Status.Version)
		inner.Expect(observed.Equals(want)).To(gomega.BeTrue(), "status.version is %s, want %s", observed, want)
	}).WithContext(ctx).WithTimeout(timeout).WithPolling(pollInterval).Should(gomega.Succeed())
}

// FindSingleActiveNodePool returns the single active NodePool for the HostedCluster.
func FindSingleActiveNodePool(ctx context.Context, client crclient.Reader, cluster crclient.ObjectKey) (*hyperv1.NodePool, error) {
	var pools hyperv1.NodePoolList
	if err := client.List(ctx, &pools, crclient.InNamespace(cluster.Namespace)); err != nil {
		return nil, fmt.Errorf("listing NodePools for HostedCluster %s: %w", cluster, err)
	}
	var matches []*hyperv1.NodePool
	for i := range pools.Items {
		pool := &pools.Items[i]
		if pool.Spec.ClusterName == cluster.Name && pool.DeletionTimestamp.IsZero() {
			matches = append(matches, pool)
		}
	}
	if len(matches) != 1 {
		return nil, fmt.Errorf("expected one active NodePool for HostedCluster %s, found %d", cluster, len(matches))
	}
	return matches[0], nil
}

// SetNodePoolReplicas changes the desired replica count with optimistic concurrency control.
func SetNodePoolReplicas(ctx context.Context, client crclient.Client, key crclient.ObjectKey, replicas int32) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var np hyperv1.NodePool
		if err := client.Get(ctx, key, &np); err != nil {
			return err
		}
		if np.Spec.AutoScaling != nil {
			return fmt.Errorf("NodePool %s has autoscaling enabled", key)
		}
		if np.Spec.Replicas != nil && *np.Spec.Replicas == replicas {
			return nil
		}
		original := np.DeepCopy()
		np.Spec.Replicas = ptr.To(replicas)
		return client.Patch(ctx, &np, crclient.MergeFromWithOptions(original, crclient.MergeFromWithOptimisticLock{}))
	})
}

// CheckNodePoolReplicas checks that the requested and available counts match
// the target, optionally requiring the Ready condition as well.
func CheckNodePoolReplicas(np *hyperv1.NodePool, want int32, requireReady bool) error {
	if np.Spec.Replicas == nil || *np.Spec.Replicas != want || np.Status.Replicas != want {
		return fmt.Errorf("NodePool %s/%s has desired replicas %d and available replicas %d, want %d of each",
			np.Namespace, np.Name, ptr.Deref(np.Spec.Replicas, 0), np.Status.Replicas, want)
	}
	if requireReady {
		for _, cond := range np.Status.Conditions {
			if cond.Type == hyperv1.NodePoolReadyConditionType && cond.Status == corev1.ConditionTrue {
				return nil
			}
		}
		return fmt.Errorf("NodePool %s/%s has %d available replicas and is waiting for Ready=True", np.Namespace, np.Name, want)
	}
	return nil
}

// WaitForNodePoolReplicas reads fresh NodePool status until the target replica
// count is available and any requested readiness condition is satisfied.
func WaitForNodePoolReplicas(ctx context.Context, client crclient.Reader, key crclient.ObjectKey, want int32, requireReady bool, timeout, pollInterval time.Duration) error {
	var lastStatus error
	err := wait.PollUntilContextTimeout(ctx, pollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		var np hyperv1.NodePool
		if err := client.Get(ctx, key, &np); err != nil {
			if isRetryableNodePoolRead(err) {
				lastStatus = err
				return false, nil
			}
			return false, fmt.Errorf("reading NodePool %s: %w", key, err)
		}
		lastStatus = CheckNodePoolReplicas(&np, want, requireReady)
		return lastStatus == nil, nil
	})
	if wait.Interrupted(err) {
		return fmt.Errorf("waiting for NodePool %s to have %d available replicas: %w", key, want, errors.Join(err, lastStatus))
	}
	return err
}

func isRetryableNodePoolRead(err error) bool {
	var networkError net.Error
	return apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) ||
		apierrors.IsTooManyRequests(err) || apierrors.IsServiceUnavailable(err) || apierrors.IsInternalError(err) ||
		utilnet.IsConnectionRefused(err) || utilnet.IsConnectionReset(err) ||
		utilnet.IsProbableEOF(err) || (errors.As(err, &networkError) && networkError.Timeout())
}
