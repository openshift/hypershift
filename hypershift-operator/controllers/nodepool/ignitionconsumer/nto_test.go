package ignitionconsumer

import (
	"context"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/api"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func TestDecideNTOCopies(t *testing.T) {
	const (
		ns   = "hcp"
		cpR1 = "quay.io/ocp:r1"
		cpR2 = "quay.io/ocp:r2"
	)
	live := []corev1.ConfigMap{{ObjectMeta: metav1.ObjectMeta{Name: "nto-mc-np-1"}, Data: map[string]string{configDataKey: "new"}}}
	old := corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "nto-mc-np-1"}, Data: map[string]string{configDataKey: "old"}}
	oldCopy := ntoCopyName("np-1", old)
	liveCopy := ntoCopyName("np-1", live[0])
	adopted := func(cp, tuning string) *hyperv1.IgnitionPayload {
		return &hyperv1.IgnitionPayload{
			ObjectMeta: metav1.ObjectMeta{Name: "np-1", Namespace: ns, Annotations: map[string]string{
				ntoAdoptedControlPlaneReleaseAnnotation: cp,
				ntoAdoptedTuningInputHashAnnotation:     tuning,
			}},
			Spec: hyperv1.IgnitionPayloadSpec{RolloutConfigMaps: []hyperv1.ConfigMapReference{
				{Name: userConfigCopyName("np-1", "u")}, {Name: coreConfigMapName("np-1")}, {Name: oldCopy},
			}},
		}
	}
	hcpAt := func(release string, cpOverride *string) *hyperv1.HostedControlPlane {
		return &hyperv1.HostedControlPlane{Spec: hyperv1.HostedControlPlaneSpec{ReleaseImage: release, ControlPlaneReleaseImage: cpOverride}}
	}
	recorded := func(cp, tuning string) map[string]string {
		return map[string]string{ntoAdoptedControlPlaneReleaseAnnotation: cp, ntoAdoptedTuningInputHashAnnotation: tuning}
	}
	existingCopy := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: oldCopy, Namespace: ns}, Data: old.Data}

	tests := []struct {
		name            string
		cr              *hyperv1.IgnitionPayload
		hcp             *hyperv1.HostedControlPlane
		tuning          string
		objects         []client.Object
		wantRefs        []string
		wantWrites      bool
		wantAnnotations map[string]string
		wantDeferred    bool
	}{
		{
			name: "When the pool has no CR yet, it should adopt and record the control-plane release",
			cr:   nil, hcp: hcpAt(cpR1, nil), tuning: "t1",
			wantRefs: []string{liveCopy}, wantWrites: true, wantAnnotations: recorded(cpR1, "t1"),
		},
		{
			name: "When the CR has no adoption state, it should adopt",
			cr:   &hyperv1.IgnitionPayload{ObjectMeta: metav1.ObjectMeta{Name: "np-1", Namespace: ns}}, hcp: hcpAt(cpR1, nil), tuning: "t1",
			wantRefs: []string{liveCopy}, wantWrites: true, wantAnnotations: recorded(cpR1, "t1"),
		},
		{
			name: "When the tuning input changed, it should adopt even during control-plane skew",
			cr:   adopted(cpR1, "t1"), hcp: hcpAt(cpR2, nil), tuning: "t2",
			wantRefs: []string{liveCopy}, wantWrites: true, wantAnnotations: recorded(cpR2, "t2"),
		},
		{
			name: "When the control-plane release is the recorded one, it should track the live output without re-recording",
			cr:   adopted(cpR1, "t1"), hcp: hcpAt(cpR1, nil), tuning: "t1",
			wantRefs: []string{liveCopy}, wantWrites: true,
		},
		{
			name: "When only the control-plane release moved, it should defer and keep the referenced copies",
			cr:   adopted(cpR1, "t1"), hcp: hcpAt(cpR2, nil), tuning: "t1", objects: []client.Object{existingCopy},
			wantRefs: []string{oldCopy}, wantDeferred: true,
		},
		{
			name: "When only controlPlaneReleaseImage moved, it should defer",
			cr:   adopted(cpR1, "t1"), hcp: hcpAt(cpR1, ptr.To(cpR2)), tuning: "t1", objects: []client.Object{existingCopy},
			wantRefs: []string{oldCopy}, wantDeferred: true,
		},
		{
			name: "When deferring but a referenced copy is missing, it should adopt instead",
			cr:   adopted(cpR1, "t1"), hcp: hcpAt(cpR2, nil), tuning: "t1",
			wantRefs: []string{liveCopy}, wantWrites: true, wantAnnotations: recorded(cpR2, "t1"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tt.objects...).Build()
			got, err := decideNTOCopies(context.Background(), c, ns, tt.cr, tt.hcp, "np-1", tt.tuning, live)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(refNames(got.set.refs)).To(Equal(tt.wantRefs))
			if tt.wantWrites {
				g.Expect(got.set.writes).To(Equal(map[string]map[string]string{liveCopy: live[0].Data}))
			} else {
				g.Expect(got.set.writes).To(BeEmpty())
			}
			if tt.wantAnnotations == nil {
				g.Expect(got.annotations).To(BeNil())
			} else {
				g.Expect(got.annotations).To(Equal(tt.wantAnnotations))
			}
			g.Expect(got.deferred).To(Equal(tt.wantDeferred))
		})
	}
}

func TestNtoCopyName(t *testing.T) {
	g := NewWithT(t)
	cm := corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "nto-mc-np-1"}, Data: map[string]string{configDataKey: "a", "other": "b"}}
	name := ntoCopyName("np-1", cm)
	g.Expect(validation.IsDNS1123Subdomain(name)).To(BeEmpty(), "copy name %q", name)
	g.Expect(name).To(HavePrefix(ntoCopyPrefix + "nto-mc-np-1-"))
	g.Expect(ntoCopyName("np-1", cm)).To(Equal(name), "the name is deterministic")

	changed := cm.DeepCopy()
	changed.Data[configDataKey] = "a2"
	g.Expect(ntoCopyName("np-1", *changed)).ToNot(Equal(name), "different content gets a different name")

	long := corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: strings.Repeat("x", 250)}, Data: cm.Data}
	g.Expect(validation.IsDNS1123Subdomain(ntoCopyName("np-1", long))).To(BeEmpty())
}

func TestPruneNTOCopies(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	const ns = "hcp"
	cr := &hyperv1.IgnitionPayload{
		ObjectMeta: metav1.ObjectMeta{Name: "np-1", Namespace: ns, UID: "cr-uid"},
		Spec:       hyperv1.IgnitionPayloadSpec{RolloutConfigMaps: []hyperv1.ConfigMapReference{{Name: "nto-copy-kept"}}},
	}
	owned := func(name string) *corev1.ConfigMap {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
		g.Expect(controllerutil.SetControllerReference(cr, cm, api.Scheme)).To(Succeed())
		return cm
	}
	notOwned := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "nto-copy-foreign", Namespace: ns}}
	c := fake.NewClientBuilder().WithScheme(api.Scheme).
		WithObjects(owned("nto-copy-kept"), owned("nto-copy-stale"), owned("user-cfg-np-1"), notOwned).Build()

	g.Expect(pruneNTOCopies(ctx, c, ns, cr)).To(Succeed())
	exists := func(name string) bool {
		return c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &corev1.ConfigMap{}) == nil
	}
	g.Expect(exists("nto-copy-kept")).To(BeTrue(), "a referenced copy is kept")
	g.Expect(exists("nto-copy-stale")).To(BeFalse(), "an unreferenced copy the CR controls is deleted")
	g.Expect(exists("user-cfg-np-1")).To(BeTrue(), "only NTO copies are pruned")
	g.Expect(exists("nto-copy-foreign")).To(BeTrue(), "a copy the CR does not control is left alone")
}
