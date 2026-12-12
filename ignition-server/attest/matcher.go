package attest

import (
	"context"
	"fmt"
	"strings"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/k8sutil"

	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CAPIMachineMatcher correlates a VerifiedIdentity against active CAPI Machines
// strictly within a single HostedControlPlane namespace.
type CAPIMachineMatcher struct {
	client    client.Reader
	apiReader client.Reader
	namespace string
}

var _ MachineMatcher = (*CAPIMachineMatcher)(nil)

// NewCAPIMachineMatcher constructs a CAPIMachineMatcher scoped to namespace.
func NewCAPIMachineMatcher(c client.Reader, namespace string) *CAPIMachineMatcher {
	return &CAPIMachineMatcher{
		client:    c,
		apiReader: c,
		namespace: namespace,
	}
}

// WithAPIReader configures an uncached API reader used to list Machines in the HCP
// namespace at authorization time so stale informer cache entries cannot mask newly-created
// duplicate Machines, deletions, or identity mutations.
func (m *CAPIMachineMatcher) WithAPIReader(r client.Reader) *CAPIMachineMatcher {
	if r != nil {
		m.apiReader = r
	}
	return m
}

// Match locates the unique active CAPI Machine in the HCP namespace matching identity
// using the uncached API reader (when configured) so uniqueness, deletion state, and
// identity fields reflect live API state, then validates or derives the authoritative
// Kubernetes node name.
func (m *CAPIMachineMatcher) Match(ctx context.Context, identity *VerifiedIdentity, claimedNodeName string) (*MatchedMachine, error) {
	if identity == nil {
		return nil, fmt.Errorf("%w: nil verified identity", ErrInvalidProof)
	}

	reader := m.apiReader
	if reader == nil {
		reader = m.client
	}

	var machines capiv1.MachineList
	if err := reader.List(ctx, &machines, client.InNamespace(m.namespace)); err != nil {
		return nil, fmt.Errorf("failed to list CAPI machines in namespace %s: %w", m.namespace, err)
	}

	var matched *capiv1.Machine
	for i := range machines.Items {
		candidate := &machines.Items[i]
		if machineMatchesIdentity(candidate, identity) {
			if matched != nil {
				return nil, fmt.Errorf("%w: multiple machines in namespace %s match platform=%s instance=%q",
					ErrMachineNotFound, m.namespace, identity.Platform, identity.InstanceID)
			}
			matched = candidate
		}
	}
	if matched == nil {
		return nil, fmt.Errorf("%w: no machine in namespace %s matches platform=%s instance=%q",
			ErrMachineNotFound, m.namespace, identity.Platform, identity.InstanceID)
	}

	if !matched.DeletionTimestamp.IsZero() ||
		matched.Status.Phase == string(capiv1.MachinePhaseDeleting) ||
		matched.Status.Phase == string(capiv1.MachinePhaseDeleted) {
		return nil, fmt.Errorf("%w: machine %s/%s is deleting", ErrMachineDeleting, matched.Namespace, matched.Name)
	}

	// GCP providerIDs embed the instance name rather than an immutable numeric instance ID,
	// so require the verified JWT's iat to post-date the matched Machine's creation timestamp
	// to prevent an unexpired token from a deleted VM binding to a recreated Machine of the same name.
	if identity.Platform == hyperv1.GCPPlatform && !matched.CreationTimestamp.IsZero() {
		if identity.IssuedAt.IsZero() || !identity.IssuedAt.After(matched.CreationTimestamp.Time) {
			return nil, fmt.Errorf("%w: GCP identity proof issued at %s does not post-date machine %s/%s creation at %s",
				ErrExpiredProof, identity.IssuedAt.UTC().Format(time.RFC3339), matched.Namespace, matched.Name, matched.CreationTimestamp.UTC().Format(time.RFC3339))
		}
	}

	nodeName, err := resolveAuthoritativeNodeName(matched, identity, claimedNodeName)
	if err != nil {
		return nil, err
	}

	return &MatchedMachine{
		Name:         matched.Name,
		Namespace:    matched.Namespace,
		UID:          string(matched.UID),
		NodeName:     nodeName,
		ProviderID:   matched.Spec.ProviderID,
		NodePoolName: matched.Annotations[k8sutil.NodePoolAnnotation],
	}, nil
}

func machineMatchesIdentity(machine *capiv1.Machine, id *VerifiedIdentity) bool {
	providerID := strings.TrimSpace(machine.Spec.ProviderID)
	if providerID != "" {
		if len(id.ProviderIDCandidates) > 0 {
			for _, cand := range id.ProviderIDCandidates {
				if cand != "" && strings.EqualFold(providerID, cand) {
					return true
				}
			}
			// Machine already has a populated ProviderID that does not match any verified
			// provider ID candidate; reject rather than falling through to looser heuristics.
			return false
		}
		lowerProviderID := strings.ToLower(providerID)
		if id.InstanceID != "" && strings.HasSuffix(lowerProviderID, "/"+strings.ToLower(id.InstanceID)) {
			return true
		}
		return false
	}

	for key, expected := range id.MachineAnnotations {
		if expected != "" && strings.EqualFold(machine.Annotations[key], expected) {
			return true
		}
	}

	if id.InstanceID != "" {
		if machine.Name == id.InstanceID || machine.Spec.InfrastructureRef.Name == id.InstanceID {
			// When the verified identity carries a zone (e.g. GCE zonal VMs), require the
			// Machine's FailureDomain to match that zone before allowing a name-only fallback
			// while Spec.ProviderID is still propagating.
			if id.Zone != "" {
				if machine.Spec.FailureDomain == "" || !strings.EqualFold(machine.Spec.FailureDomain, id.Zone) {
					return false
				}
			}
			return true
		}
	}

	return false
}

func resolveAuthoritativeNodeName(machine *capiv1.Machine, id *VerifiedIdentity, claimed string) (string, error) {
	claimed = strings.TrimSpace(claimed)
	if claimed != "" {
		if err := validateNodeName(claimed); err != nil {
			return "", err
		}
	}

	allowed := make([]string, 0, len(machine.Status.Addresses)+2)
	if machine.Status.NodeRef.Name != "" {
		allowed = append(allowed, machine.Status.NodeRef.Name)
	}
	for _, addr := range machine.Status.Addresses {
		switch addr.Type {
		case capiv1.MachineInternalDNS, capiv1.MachineHostName, capiv1.MachineExternalDNS:
			if addr.Address != "" {
				allowed = append(allowed, addr.Address)
			}
		}
	}
	if id.Hostname != "" {
		allowed = append(allowed, id.Hostname)
	}

	if len(allowed) > 0 {
		if claimed == "" {
			derived := strings.ToLower(strings.TrimSpace(allowed[0]))
			if err := validateNodeName(derived); err != nil {
				return "", err
			}
			return derived, nil
		}
		for _, a := range allowed {
			if matchesHostname(claimed, a, id.AllowedFQDNSuffixes) {
				return claimed, nil
			}
		}
		return "", fmt.Errorf("%w: claimed node name %q is not among authorized names %v for machine %s/%s",
			ErrNodeNameMismatch, claimed, allowed, machine.Namespace, machine.Name)
	}

	// Early-boot fallback (t=0 launch before CAPI copies Status.Addresses onto the Machine):
	// require an explicit claimed node name that matches the proof's early-boot hostname
	// (with an allowed cloud-internal DNS suffix) or the CAPI Machine name. Do not guess
	// machine.Name when claimed is empty, as that could sign for the wrong kubelet name
	// and consume the Machine UID's single-use replay Lease.
	if claimed == "" {
		return "", fmt.Errorf("%w: no authoritative node name available for early-boot machine %s/%s without a verifiable claimed node name",
			ErrNodeNameMismatch, machine.Namespace, machine.Name)
	}
	if id.EarlyBootHostname != "" && matchesHostname(claimed, id.EarlyBootHostname, id.AllowedFQDNSuffixes) {
		return claimed, nil
	}
	if matchesHostname(claimed, machine.Name, nil) {
		return claimed, nil
	}
	return "", fmt.Errorf("%w: claimed node name %q cannot be verified against early-boot machine %s/%s",
		ErrNodeNameMismatch, claimed, machine.Namespace, machine.Name)
}

// matchesHostname returns true when claimed (already validated as a lowercase ASCII DNS-1123
// subdomain) equals the lowercased authorized hostname, or when authorized is a short hostname
// (no dots) and claimed matches authorized + one of the explicitly allowed cloud-internal DNS
// suffixes. Exact byte equality avoids Unicode case-folding collisions (e.g. U+212A).
func matchesHostname(claimed, authorized string, allowedSuffixes []string) bool {
	authLower := strings.ToLower(strings.TrimSpace(authorized))
	if authLower == "" {
		return false
	}
	if claimed == authLower {
		return true
	}
	if strings.Contains(authLower, ".") {
		return false
	}
	for _, suffix := range allowedSuffixes {
		if suffix != "" && claimed == authLower+strings.ToLower(suffix) {
			return true
		}
	}
	return false
}
