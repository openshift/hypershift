package attest

import (
	"context"
	"fmt"
	"strings"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	defaultReplayTTL    = DefaultCertValidity
	replayLeasePrefix   = "node-attest-"
	replayLeaseMaxChars = 63
)

// LeaseReplayGuard enforces HA-safe, single-use certificate issuance per CAPI Machine UID
// across multiple ignition-server replicas and pod restarts by atomically creating a
// coordination.k8s.io/v1 Lease in the HCP namespace.
type LeaseReplayGuard struct {
	client    client.Client
	namespace string
	ttl       time.Duration
	now       func() time.Time
}

var _ ReplayGuard = (*LeaseReplayGuard)(nil)

// NewLeaseReplayGuard creates a Kubernetes Lease-backed ReplayGuard scoped to namespace.
func NewLeaseReplayGuard(c client.Client, namespace string, ttl time.Duration) *LeaseReplayGuard {
	if ttl <= 0 {
		ttl = defaultReplayTTL
	}
	return &LeaseReplayGuard{
		client:    c,
		namespace: namespace,
		ttl:       ttl,
		now:       time.Now,
	}
}

// Allow atomically creates a Lease named "node-attest-<machineUID>" in the HCP namespace,
// owned by the CAPI Machine so Kubernetes garbage collection removes the Lease when the
// Machine is deleted. If the Lease already exists, Allow returns (false, nil) to signal
// replay across all replicas.
func (g *LeaseReplayGuard) Allow(ctx context.Context, machine *MatchedMachine) (bool, error) {
	if machine == nil || machine.UID == "" {
		return false, nil
	}
	machineUID := machine.UID

	now := metav1.NewMicroTime(g.now().UTC())
	durationSeconds := int32(g.ttl.Seconds())
	if durationSeconds <= 0 {
		durationSeconds = int32(defaultReplayTTL.Seconds())
	}

	var ownerRefs []metav1.OwnerReference
	if machine.Name != "" {
		ownerRefs = []metav1.OwnerReference{
			{
				APIVersion: capiv1.GroupVersion.String(),
				Kind:       "Machine",
				Name:       machine.Name,
				UID:        types.UID(machineUID),
			},
		}
	}

	lease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:            replayLeaseName(machineUID),
			Namespace:       g.namespace,
			OwnerReferences: ownerRefs,
			Labels: map[string]string{
				"hypershift.openshift.io/node-attestation": "true",
			},
		},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity:       ptr.To(machineUID),
			AcquireTime:          &now,
			LeaseDurationSeconds: ptr.To(durationSeconds),
		},
	}

	if err := g.client.Create(ctx, lease); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to record attestation lease for machine UID %q: %w", machineUID, err)
	}
	return true, nil
}

// Release deletes the attestation Lease for machineUID so a transient certificate signing
// failure does not permanently burn the machine's single-use attestation slot.
func (g *LeaseReplayGuard) Release(ctx context.Context, machineUID string) error {
	if machineUID == "" {
		return nil
	}
	lease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      replayLeaseName(machineUID),
			Namespace: g.namespace,
		},
	}
	if err := g.client.Delete(ctx, lease); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to release attestation lease for machine UID %q: %w", machineUID, err)
	}
	return nil
}

func replayLeaseName(machineUID string) string {
	sanitized := strings.ToLower(strings.TrimSpace(machineUID))
	name := replayLeasePrefix + sanitized
	if len(name) > replayLeaseMaxChars {
		name = name[:replayLeaseMaxChars]
	}
	return strings.TrimRight(name, "-")
}
