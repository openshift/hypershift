package ignitionconsumer

import (
	"context"
	"fmt"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/controllers/manifests/controlplaneoperator"
	"github.com/openshift/hypershift/support/manifests"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// nodePoolAnnotation is the back-reference annotation (namespace/name) from an IgnitionPayload CR
// to its NodePool. It matches the NodePool controller's nodePoolAnnotation.
const nodePoolAnnotation = "hypershift.openshift.io/nodePool"

// consumerFinalizer guards the NodePool controller's IgnitionPayload CR so the controller can tear
// down its projected ConfigMaps before the CR is removed. The generator holds a separate
// store-cleanup finalizer; the CR and its owned objects are reclaimed once both clear.
const consumerFinalizer = "hypershift.openshift.io/ignition-payload-consumer"

// ignitionPayloadSpec assembles the consumer inputs into an IgnitionPayloadSpec. The consumer only
// declares inputs and classifies config sources — it never opens a ConfigMap's contents.
// additionalRolloutInputs carries the API-server endpoint identity (the endpointConfig term that fed
// today's NodePool RolloutHash), so an endpoint change rolls running nodes even though the HAProxy
// config stays in managementConfigMaps (where an image-only bump does not roll), and the
// global-config term, so a change to the hosted cluster's rollout-relevant global configuration
// rolls them too. retiredRolloutGeneration (owned by AdvanceRetiredRolloutGeneration) and paused
// (owned by the write-pass bracket) are left unset here and carried over by desiredSpec.
func ignitionPayloadSpec(nodePool *hyperv1.NodePool, hc *hyperv1.HostedCluster,
	rolloutRefs, mgmtRefs []hyperv1.ConfigMapReference, osStream, additionalRolloutInputs string) hyperv1.IgnitionPayloadSpec {
	spec := hyperv1.IgnitionPayloadSpec{
		ReleaseImage: nodePool.Spec.Release.Image,
		// The CR lives in the HCP namespace, and the generator resolves its references there. The
		// HostedCluster names its pull secret and trust bundle in its own namespace; the control plane
		// copies them into the HCP namespace under fixed names, so reference those copies. pullSecret is
		// immutable, so it must be right on first write.
		PullSecret:              hyperv1.SecretReference{Name: manifests.PullSecret("").Name},
		AdditionalRolloutInputs: additionalRolloutInputs,
		RolloutConfigMaps:       rolloutRefs,
		ManagementConfigMaps:    mgmtRefs,
	}
	// osImageStream is optional and CEL-validated to an enum, so set it only when the consumer
	// supplies a value; an empty value lets the generator default it by release version.
	if osStream != "" {
		spec.OSImageStream = hyperv1.OSImageStreamReference{Name: osStream}
	}
	if hc.Spec.AdditionalTrustBundle != nil {
		spec.AdditionalTrustBundle = hyperv1.ConfigMapReference{Name: controlplaneoperator.UserCABundle("").Name}
	}
	return spec
}

// setCRMetadata sets the back-reference annotation (ns/name) used by the reverse watch, the NodePool
// label, the consumer finalizer, and the given extra annotations. It reports
// whether anything changed.
func setCRMetadata(cr *hyperv1.IgnitionPayload, nodePool *hyperv1.NodePool, annotations map[string]string) bool {
	before := cr.DeepCopy()
	if cr.Annotations == nil {
		cr.Annotations = map[string]string{}
	}
	cr.Annotations[nodePoolAnnotation] = client.ObjectKeyFromObject(nodePool).String()
	for k, v := range annotations {
		cr.Annotations[k] = v
	}
	if cr.Labels == nil {
		cr.Labels = map[string]string{}
	}
	cr.Labels[hyperv1.NodePoolLabel] = nodePool.GetName()
	if !sets.New(cr.Finalizers...).Has(consumerFinalizer) {
		cr.Finalizers = append(cr.Finalizers, consumerFinalizer)
	}
	return !equality.Semantic.DeepEqual(before.ObjectMeta, cr.ObjectMeta)
}

// desiredSpec returns spec with the fields the consumer's spec authoring does not own carried over
// from the existing CR: retiredRolloutGeneration (owned by AdvanceRetiredRolloutGeneration) and
// paused (owned by the write-pass bracket).
func desiredSpec(existing *hyperv1.IgnitionPayload, spec hyperv1.IgnitionPayloadSpec) hyperv1.IgnitionPayloadSpec {
	spec.RetiredRolloutGeneration = existing.Spec.RetiredRolloutGeneration
	spec.Reconciliation = existing.Spec.Reconciliation
	return spec
}

// isPaused reports whether the CR's rollout is paused (a consumer write pass is in progress, or one
// was interrupted).
func isPaused(cr *hyperv1.IgnitionPayload) bool {
	return cr.Spec.Reconciliation == hyperv1.IgnitionPayloadReconciliationRolloutsPaused
}

// createIgnitionPayloadCR creates the per-NodePool IgnitionPayload CR in hcpNamespace, already paused:
// the CR must exist before its projected ConfigMaps (they are owned by it), and the pause keeps the
// generator from rendering until the pass that writes them unpauses it.
func createIgnitionPayloadCR(ctx context.Context, c client.Client, hcpNamespace string,
	nodePool *hyperv1.NodePool, spec hyperv1.IgnitionPayloadSpec, annotations map[string]string) (*hyperv1.IgnitionPayload, error) {
	cr := &hyperv1.IgnitionPayload{
		ObjectMeta: metav1.ObjectMeta{Name: nodePool.GetName(), Namespace: hcpNamespace},
		Spec:       spec,
	}
	cr.Spec.Reconciliation = hyperv1.IgnitionPayloadReconciliationRolloutsPaused
	setCRMetadata(cr, nodePool, annotations)
	if err := c.Create(ctx, cr); err != nil {
		return nil, fmt.Errorf("failed to create IgnitionPayload %s/%s: %w", hcpNamespace, nodePool.GetName(), err)
	}
	return cr, nil
}

// pauseIgnitionPayloadCR sets spec.reconciliation to RolloutsPaused. The Update carries the CR's resourceVersion, so
// it fails on a concurrent change rather than overwriting it.
func pauseIgnitionPayloadCR(ctx context.Context, c client.Client, cr *hyperv1.IgnitionPayload) error {
	cr.Spec.Reconciliation = hyperv1.IgnitionPayloadReconciliationRolloutsPaused
	if err := c.Update(ctx, cr); err != nil {
		return fmt.Errorf("failed to pause IgnitionPayload %s/%s: %w", cr.Namespace, cr.Name, err)
	}
	return nil
}

// completeIgnitionPayloadCR ends a write pass: in one Update it writes the full spec, the metadata
// (including any extra annotations), and reconciliation=Active, so the generator sees the new spec and
// the unpause together, after every ConfigMap of the pass has landed. retiredRolloutGeneration is
// preserved.
func completeIgnitionPayloadCR(ctx context.Context, c client.Client, cr *hyperv1.IgnitionPayload,
	nodePool *hyperv1.NodePool, spec hyperv1.IgnitionPayloadSpec, annotations map[string]string) error {
	setCRMetadata(cr, nodePool, annotations)
	cr.Spec = desiredSpec(cr, spec)
	cr.Spec.Reconciliation = hyperv1.IgnitionPayloadReconciliationActive
	if err := c.Update(ctx, cr); err != nil {
		return fmt.Errorf("failed to update IgnitionPayload %s/%s: %w", cr.Namespace, cr.Name, err)
	}
	return nil
}
