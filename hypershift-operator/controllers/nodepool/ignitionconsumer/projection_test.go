package ignitionconsumer

import (
	"context"
	"sort"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/api"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func refNames(refs []hyperv1.ConfigMapReference) []string {
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		out = append(out, r.Name)
	}
	sort.Strings(out)
	return out
}

var (
	testUserConfigs = []corev1.ConfigMap{
		{ObjectMeta: metav1.ObjectMeta{Name: "user-mc", Namespace: "clusters"}, Data: map[string]string{configDataKey: "user-data"}},
	}
	testNTOConfigs = []corev1.ConfigMap{
		{ObjectMeta: metav1.ObjectMeta{Name: "nto-cfg", Namespace: "hcp"}, Data: map[string]string{configDataKey: "nto-data"}},
	}
)

// testProjection builds the projection for np-1 with the live NTO output tracked.
func testProjection(userConfigs []corev1.ConfigMap) configMapProjection {
	return testProjectionWithPlatform(userConfigs, nil)
}

func testProjectionWithPlatform(userConfigs, platformConfigs []corev1.ConfigMap) configMapProjection {
	return buildProjection("np-1", userConfigs, "core-data", platformConfigs, liveNTOCopies("np-1", testNTOConfigs), "haproxy-raw")
}

// TestBuildProjection pins the classification and that it is pure (no cluster writes): every rollout
// input — user copies, the rendered core MachineConfigs, NTO copies — is a CR-owned ConfigMap the
// consumer writes, classified rollout; the HAProxy config is management-only.
func TestBuildProjection(t *testing.T) {
	g := NewWithT(t)
	p := testProjection(testUserConfigs)

	userCopy := userConfigCopyName("np-1", "user-mc")
	core := coreConfigMapName("np-1")
	ntoCopy := ntoCopyName("np-1", testNTOConfigs[0])
	g.Expect(refNames(p.rolloutRefs)).To(Equal([]string{core, ntoCopy, userCopy}))
	g.Expect(refNames(p.mgmtRefs)).To(Equal([]string{haproxyConfigMapName("np-1")}))
	g.Expect(p.rolloutWrites).To(Equal(map[string]map[string]string{
		userCopy: {configDataKey: "user-data"},
		core:     {configDataKey: "core-data"},
	}))
	g.Expect(p.ntoWrites).To(Equal(map[string]map[string]string{ntoCopy: {configDataKey: "nto-data"}}))
	g.Expect(p.mgmtWrites).To(Equal(map[string]map[string]string{haproxyConfigMapName("np-1"): {configDataKey: "haproxy-raw"}}))

	t.Run("When the pool has platform configs, they project as a rollout ConfigMap", func(t *testing.T) {
		g := NewWithT(t)
		platform := []corev1.ConfigMap{{Data: map[string]string{configDataKey: "platform-mc"}}}
		p := testProjectionWithPlatform(testUserConfigs, platform)
		platformCM := platformConfigMapName("np-1")
		g.Expect(refNames(p.rolloutRefs)).To(ContainElement(platformCM))
		g.Expect(p.rolloutWrites[platformCM]).To(Equal(map[string]string{configDataKey: "platform-mc"}))
	})

	t.Run("When the pool has no platform configs, no platform ConfigMap is projected", func(t *testing.T) {
		g := NewWithT(t)
		p := testProjection(testUserConfigs)
		g.Expect(refNames(p.rolloutRefs)).ToNot(ContainElement(platformConfigMapName("np-1")))
	})
}

// TestUserConfigCopyName pins that copied user ConfigMaps live in their own naming domain, so a user
// ConfigMap named like a generated one neither lands in both reference lists (rejected by the API)
// nor gets overwritten by the generated content, and that every copy name is a valid ConfigMap name,
// shortened only when it does not fit.
func TestUserConfigCopyName(t *testing.T) {
	testCases := []struct {
		name       string
		sourceName string
		// expectedName, when set, is the exact copy name.
		expectedName string
	}{
		{name: "When a user ConfigMap name fits, it should not be shortened", sourceName: "user-mc", expectedName: "user-user-mc-np-1"},
		{name: "When a user ConfigMap is named apiserver-haproxy, it should not collide with the HAProxy ConfigMap", sourceName: "apiserver-haproxy"},
		{name: "When a user ConfigMap is named core-machineconfig, it should not collide with the core ConfigMap", sourceName: "core-machineconfig"},
		{name: "When a user ConfigMap is named like an NTO copy, it should not collide with it", sourceName: "nto-copy-nto-cfg"},
		{
			name:       "When a long dotted user ConfigMap name is shortened right after a dot, it should still be a valid name",
			sourceName: strings.Repeat("a.", 117) + "bbbbbbbbbb",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			userConfigs := []corev1.ConfigMap{{ObjectMeta: metav1.ObjectMeta{Name: tc.sourceName, Namespace: "clusters"}}}

			copyName := userConfigCopyName("np-1", tc.sourceName)
			g.Expect(validation.IsDNS1123Subdomain(copyName)).To(BeEmpty(), "copy name %q", copyName)
			if tc.expectedName != "" {
				g.Expect(copyName).To(Equal(tc.expectedName))
			}
			g.Expect(copyName).ToNot(Equal(haproxyConfigMapName("np-1")))
			g.Expect(copyName).ToNot(Equal(coreConfigMapName("np-1")))
			g.Expect(copyName).ToNot(Equal(ntoCopyName("np-1", testNTOConfigs[0])))

			p := testProjection(userConfigs)
			g.Expect(p.rolloutRefs).To(HaveLen(3), "every rollout ConfigMap name is distinct")
			for _, ref := range p.mgmtRefs {
				g.Expect(refNames(p.rolloutRefs)).ToNot(ContainElement(ref.Name))
			}
		})
	}
}

// TestWriteConfigMaps pins that projected ConfigMaps are written CR-owned in the HCP namespace and
// that compareConfigMaps reports a pass with nothing to change, and a content change apart from an
// ownership-only one.
func TestWriteConfigMaps(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	const hcpNS = "hcp"

	owner := &hyperv1.IgnitionPayload{
		ObjectMeta: metav1.ObjectMeta{Name: "np-1", Namespace: hcpNS, UID: "uid-1"},
	}
	c := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
	p := testProjection(testUserConfigs)

	state, err := compareConfigMaps(ctx, c, hcpNS, owner, p.rolloutWrites)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(state.contentMatches).To(BeFalse(), "missing ConfigMaps do not carry the desired content")

	g.Expect(writeConfigMaps(ctx, c, hcpNS, owner, p.rolloutWrites, false)).To(Succeed())
	g.Expect(writeConfigMaps(ctx, c, hcpNS, owner, p.mgmtWrites, false)).To(Succeed())
	g.Expect(writeConfigMaps(ctx, c, hcpNS, owner, p.ntoWrites, true)).To(Succeed())

	// NTO copies are created immutable; the other projected ConfigMaps are not.
	ntoCopy := &corev1.ConfigMap{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: hcpNS, Name: ntoCopyName("np-1", testNTOConfigs[0])}, ntoCopy)).To(Succeed())
	g.Expect(ntoCopy.Immutable).To(HaveValue(BeTrue()))
	g.Expect(metav1.IsControlledBy(ntoCopy, owner)).To(BeTrue())
	userCopy := &corev1.ConfigMap{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: hcpNS, Name: userConfigCopyName("np-1", "user-mc")}, userCopy)).To(Succeed())
	g.Expect(userCopy.Immutable).To(BeNil())

	for name, data := range p.rolloutWrites {
		cm := &corev1.ConfigMap{}
		g.Expect(c.Get(ctx, client.ObjectKey{Namespace: hcpNS, Name: name}, cm)).To(Succeed())
		g.Expect(cm.Data).To(Equal(data))
		g.Expect(metav1.IsControlledBy(cm, owner)).To(BeTrue())
	}
	state, err = compareConfigMaps(ctx, c, hcpNS, owner, p.rolloutWrites)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(state).To(Equal(configMapComparison{contentMatches: true, controlled: true}))

	// A content change is detected.
	changed := testProjection([]corev1.ConfigMap{{ObjectMeta: metav1.ObjectMeta{Name: "user-mc", Namespace: "clusters"}, Data: map[string]string{configDataKey: "user-data-v2"}}})
	state, err = compareConfigMaps(ctx, c, hcpNS, owner, changed.rolloutWrites)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(state).To(Equal(configMapComparison{contentMatches: false, controlled: true}))

	// A lost controller reference is an ownership-only change: the content still matches.
	userCopy.OwnerReferences = nil
	g.Expect(c.Update(ctx, userCopy)).To(Succeed())
	state, err = compareConfigMaps(ctx, c, hcpNS, owner, p.rolloutWrites)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(state).To(Equal(configMapComparison{contentMatches: true, controlled: false}))
}
