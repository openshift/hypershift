package ignitionconsumer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/netutil"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// NTO adoption state, recorded on the IgnitionPayload CR in the same write as the spec, so the CR is
// the record of which NTO output the pool has adopted. Annotations do not advance
// metadata.generation, so recording them never touches the generator gate.
const (
	ntoAdoptedControlPlaneReleaseAnnotation = "hypershift.openshift.io/ignition-nto-adopted-control-plane-release"
	ntoAdoptedTuningInputHashAnnotation     = "hypershift.openshift.io/ignition-nto-adopted-tuning-input-hash"
)

// ntoCopyPrefix reserves the copied-NTO-ConfigMap naming domain in the HCP namespace. No user copy
// (userConfigCopyPrefix), core, or HAProxy ConfigMap name starts with it.
const ntoCopyPrefix = "nto-copy-"

// ntoCopyName is the content-addressed, per-CR name of the copy of an NTO-generated ConfigMap. The
// name carries a digest of the copied data and copies are immutable, so a copy that exists under a
// name always holds that content: the set of names the spec references fully identifies the NTO
// output the pool uses, and checking that those copies exist is a complete integrity check.
func ntoCopyName(crName string, source corev1.ConfigMap) string {
	return netutil.ShortenName(ntoCopyPrefix+source.GetName()+"-"+dataDigest(source.Data), crName, validation.DNS1123SubdomainMaxLength)
}

// dataDigest is a short, collision-resistant digest of ConfigMap data, independent of key order.
func dataDigest(data map[string]string) string {
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write([]byte{0})
		h.Write([]byte(data[k]))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// ntoCopySet is the NTO output a pass references: the copy names, and the copies it must create
// (none when the pass keeps the copies the CR already references).
type ntoCopySet struct {
	refs   []hyperv1.ConfigMapReference
	writes map[string]map[string]string
}

// liveNTOCopies is the copy set for NTO's current output.
func liveNTOCopies(crName string, live []corev1.ConfigMap) ntoCopySet {
	set := ntoCopySet{writes: map[string]map[string]string{}}
	for i := range live {
		name := ntoCopyName(crName, live[i])
		set.refs = append(set.refs, hyperv1.ConfigMapReference{Name: name})
		set.writes[name] = live[i].Data
	}
	return set
}

// referencedNTOCopies returns the NTO copies the CR's spec references.
func referencedNTOCopies(cr *hyperv1.IgnitionPayload) []hyperv1.ConfigMapReference {
	var refs []hyperv1.ConfigMapReference
	for _, ref := range cr.Spec.RolloutConfigMaps {
		if strings.HasPrefix(ref.Name, ntoCopyPrefix) {
			refs = append(refs, ref)
		}
	}
	return refs
}

// controlPlaneRelease is the release the control plane's NTO runs at: the desired one, so deferral
// starts as soon as an upgrade starts, before the new NTO re-renders.
func controlPlaneRelease(hcp *hyperv1.HostedControlPlane) string {
	return ptr.Deref(hcp.Spec.ControlPlaneReleaseImage, hcp.Spec.ReleaseImage)
}

// ntoDecision is which NTO output a pass references.
type ntoDecision struct {
	set ntoCopySet
	// annotations is the adoption state to record (nil when it is unchanged).
	annotations map[string]string
	// deferred is true when the pass keeps the referenced copies although NTO's output differs,
	// because only the control-plane release moved. A pass that rolls the pool for another reason
	// takes the current output instead (see adoptWithRollout).
	deferred bool
}

// adoptNTO takes NTO's current output and records the control-plane release and tuning input it was
// adopted at.
func adoptNTO(crName string, hcp *hyperv1.HostedControlPlane, tuningInputHash string, live []corev1.ConfigMap) ntoDecision {
	return ntoDecision{
		set: liveNTOCopies(crName, live),
		annotations: map[string]string{
			ntoAdoptedControlPlaneReleaseAnnotation: controlPlaneRelease(hcp),
			ntoAdoptedTuningInputHashAnnotation:     tuningInputHash,
		},
	}
}

// adoptWithRollout takes NTO's current output for a pass that rolls the pool for another reason,
// without recording a new adoption: the recorded control-plane release and tuning input stay as they
// are. Recording the current release here would be wrong during a control-plane upgrade: NTO may not
// have re-rendered for it yet, so the copied output can predate it, and the new NTO's re-render would
// then match the recorded release and be tracked as a rollout input, rolling the pool a second time.
// The recorded release only serves to track NTO output that follows the pool's own tuning change,
// and no such output is pending when the pool rolls for another reason.
func adoptWithRollout(crName string, live []corev1.ConfigMap) ntoDecision {
	return ntoDecision{set: liveNTOCopies(crName, live)}
}

// decideNTOCopies decides which NTO output a pool's rollout inputs carry.
//
// NTO output is a rollout input, but NTO runs at the control plane's release, so a control-plane
// upgrade alone can re-render it. Referencing it live would let a control-plane upgrade roll every
// pool. The consumer copies it instead and decides when a change becomes an input. NTO records
// neither the input nor the version that produced its output, so the cause of a change is inferred:
//
//   - adopt (and record the current control-plane release) on the first adoption or when the pool's
//     tuning input changed;
//   - track NTO's live output while the control-plane release is still the recorded one: NTO then
//     only changes its output in response to the pool's own tuning input, including output that
//     arrives after the input changed (kernel arguments are computed on the nodes and written once
//     every joined node has reported them);
//   - defer (keep the referenced copies) once the control-plane release moved without the pool
//     changing: that re-render is control-plane-only. If a referenced copy is missing — a pass that
//     created the references was interrupted before writing the copies — adopt instead.
//
// A pass that rolls the pool for another reason also takes NTO's current output, without recording
// a new adoption (see adoptWithRollout); the caller handles that, because only it knows whether
// anything else changed.
func decideNTOCopies(ctx context.Context, c client.Client, hcpNamespace string, cr *hyperv1.IgnitionPayload,
	hcp *hyperv1.HostedControlPlane, crName, tuningInputHash string, live []corev1.ConfigMap) (ntoDecision, error) {
	if cr == nil {
		return adoptNTO(crName, hcp, tuningInputHash, live), nil
	}
	adoptedCP, recorded := cr.Annotations[ntoAdoptedControlPlaneReleaseAnnotation]
	adoptedTuning, recordedTuning := cr.Annotations[ntoAdoptedTuningInputHashAnnotation]
	if !recorded || !recordedTuning || adoptedTuning != tuningInputHash {
		return adoptNTO(crName, hcp, tuningInputHash, live), nil
	}
	if adoptedCP == controlPlaneRelease(hcp) {
		return ntoDecision{set: liveNTOCopies(crName, live)}, nil
	}
	refs := referencedNTOCopies(cr)
	for _, ref := range refs {
		if err := c.Get(ctx, client.ObjectKey{Namespace: hcpNamespace, Name: ref.Name}, &corev1.ConfigMap{}); err != nil {
			if apierrors.IsNotFound(err) {
				return adoptNTO(crName, hcp, tuningInputHash, live), nil
			}
			return ntoDecision{}, fmt.Errorf("failed to get NTO copy %s/%s: %w", hcpNamespace, ref.Name, err)
		}
	}
	return ntoDecision{set: ntoCopySet{refs: refs}, deferred: true}, nil
}

// pruneNTOCopies deletes the NTO copies the CR controls that its spec no longer references. It runs
// only after the spec that stopped referencing them has been written, so a copy is never deleted
// while the spec still names it.
func pruneNTOCopies(ctx context.Context, c client.Client, hcpNamespace string, cr *hyperv1.IgnitionPayload) error {
	referenced := sets.New[string]()
	for _, ref := range referencedNTOCopies(cr) {
		referenced.Insert(ref.Name)
	}
	cms := &corev1.ConfigMapList{}
	if err := c.List(ctx, cms, client.InNamespace(hcpNamespace)); err != nil {
		return fmt.Errorf("failed to list ConfigMaps in %s: %w", hcpNamespace, err)
	}
	for i := range cms.Items {
		cm := &cms.Items[i]
		if !strings.HasPrefix(cm.Name, ntoCopyPrefix) || referenced.Has(cm.Name) || !metav1.IsControlledBy(cm, cr) {
			continue
		}
		if err := c.Delete(ctx, cm); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete unreferenced NTO copy %s/%s: %w", hcpNamespace, cm.Name, err)
		}
	}
	return nil
}
