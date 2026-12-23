package ignitionpayload

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/backwardcompat"
	payloadstore "github.com/openshift/hypershift/support/ignitionpayload"
	"github.com/openshift/hypershift/support/manifests"
	"github.com/openshift/hypershift/support/releaseinfo"

	configv1 "github.com/openshift/api/config/v1"
	imageapi "github.com/openshift/api/image/v1"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const testNS = "hcp"

// fakeMinter mints a deterministic, monotonically-distinct token so tests can detect re-mints.
type fakeMinter struct{ n int }

func (m *fakeMinter) Mint(owner payloadstore.OwnerRef, ttl time.Duration) (string, error) {
	m.n++
	return fmt.Sprintf("token-%s-%s-%d", owner.Namespace, owner.Name, m.n), nil
}

func pullSecret(name string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: name},
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte("{}")},
	}
}

func testCR() *hyperv1.IgnitionPayload {
	return &hyperv1.IgnitionPayload{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "np-1"},
		Spec: hyperv1.IgnitionPayloadSpec{
			ReleaseImage:         "quay.io/ocp@sha256:abc",
			PullSecret:           hyperv1.SecretReference{Name: "ps"},
			RolloutConfigMaps:    []hyperv1.ConfigMapReference{{Name: "user-a"}, {Name: "core-fips"}},
			ManagementConfigMaps: []hyperv1.ConfigMapReference{{Name: "haproxy"}},
		},
	}
}

// fakeReleaseProvider resolves a pullspec to an OCP version for the hashes. version is the default;
// versions overrides per-pullspec; err forces a transient Lookup failure.
type fakeReleaseProvider struct {
	version  string
	versions map[string]string
	err      error
}

func (f *fakeReleaseProvider) Lookup(_ context.Context, image string, _ []byte) (*releaseinfo.ReleaseImage, error) {
	if f.err != nil {
		return nil, f.err
	}
	v := f.version
	if override, ok := f.versions[image]; ok {
		v = override
	}
	if v == "" {
		v = "4.23.0"
	}
	return &releaseinfo.ReleaseImage{ImageStream: &imageapi.ImageStream{ObjectMeta: metav1.ObjectMeta{Name: v}}}, nil
}

// testHCP is the single HostedControlPlane the generator reads for the full-config + cloud-config
// gate hashes. Default platform AWS → cloud-config hash "".
func testHCP() *hyperv1.HostedControlPlane {
	return &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "hcp"},
		Spec: hyperv1.HostedControlPlaneSpec{
			Configuration: &hyperv1.ClusterConfiguration{},
			// The platform detail must be populated: the effective-proxy computation
			// (ReconcileProxyConfigWithStatus) derives the noProxy entries from it, and a real HCP
			// always carries it.
			Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform, AWS: &hyperv1.AWSPlatformSpec{Region: "us-east-1"}},
		},
	}
}

func containsHCP(objs []client.Object) bool {
	for _, o := range objs {
		if _, ok := o.(*hyperv1.HostedControlPlane); ok {
			return true
		}
	}
	return false
}

func newTestReconciler(t *testing.T, objs ...client.Object) (*Reconciler, client.Client, *fakeProvider) {
	t.Helper()
	store := payloadstore.NewMemStore()
	fp := &fakeProvider{payload: []byte("PAYLOAD")}
	// The generator reads the single in-namespace HCP; seed a default one unless the test supplies
	// its own (e.g. to exercise a cloud platform).
	if !containsHCP(objs) {
		objs = append([]client.Object{testHCP()}, objs...)
	}
	c := fake.NewClientBuilder().
		WithScheme(api.Scheme).
		WithObjects(objs...).
		WithStatusSubresource(&hyperv1.IgnitionPayload{}).
		Build()
	r := &Reconciler{
		Client:                 c,
		APIReader:              c,
		Store:                  store,
		Generator:              &payloadGenerator{store: store, provider: fp},
		Minter:                 &fakeMinter{},
		ReleaseProvider:        &fakeReleaseProvider{version: "4.23.0"},
		Namespace:              testNS,
		IgnitionCACert:         []byte("ca"),
		IgnitionServerEndpoint: "ign.example.com",
		TokenTTL:               time.Hour,
	}
	return r, c, fp
}

func reconcileCR(t *testing.T, r *Reconciler) {
	t.Helper()
	g := NewWithT(t)
	_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKey{Namespace: testNS, Name: "np-1"}})
	g.Expect(err).ToNot(HaveOccurred())
}

func getCR(t *testing.T, c client.Client) *hyperv1.IgnitionPayload {
	t.Helper()
	g := NewWithT(t)
	cr := &hyperv1.IgnitionPayload{}
	g.Expect(c.Get(context.Background(), client.ObjectKey{Namespace: testNS, Name: "np-1"}, cr)).To(Succeed())
	return cr
}

func updateCM(t *testing.T, c client.Client, name, cfg string) {
	t.Helper()
	g := NewWithT(t)
	cm := &corev1.ConfigMap{}
	g.Expect(c.Get(context.Background(), client.ObjectKey{Namespace: testNS, Name: name}, cm)).To(Succeed())
	cm.Data[configDataKey] = cfg
	g.Expect(c.Update(context.Background(), cm)).To(Succeed())
}

// TestReconciler_Reconcile exercises the full reconcile state machine; each scenario is a subtest.
// Scenario bodies live in this file plus retirement_test.go and finalfixes_test.go.
func TestReconciler_Reconcile(t *testing.T) {
	t.Run("RolloutThenRefresh", scenarioRolloutThenRefresh)
	t.Run("AToBToCRetainsUntilWatermark", scenarioAToBToCRetainsUntilWatermark)
	t.Run("RebaselineDoesNotRoll", scenarioRebaselineDoesNotRoll)
	t.Run("InvalidConfigNoRollout", scenarioInvalidConfigNoRollout)
	t.Run("AddsFinalizer", scenarioAddsFinalizer)
	t.Run("DeletionFreesPayloadsAndRemovesFinalizer", scenarioDeletionFreesPayloadsAndRemovesFinalizer)
	t.Run("WatermarkRaisesFloor", scenarioWatermarkRaisesFloor)
	t.Run("RenderFailureKeepsRetained", scenarioRenderFailureKeepsRetained)
	t.Run("RenderFailureRecordsObservedGeneration", scenarioRenderFailureRecordsObservedGeneration)
	t.Run("UserDataFailureRecordsObservedGeneration", scenarioUserDataFailureRecordsObservedGeneration)
	t.Run("OversizedFailureMessageIsBounded", scenarioOversizedFailureMessageIsBounded)
	t.Run("PullSecretHashContract", scenarioPullSecretHashContract)
	t.Run("TrustBundleRotationMovesIdentity", scenarioTrustBundleRotationMovesIdentity)
	t.Run("MissingConfigMapRequeues", scenarioMissingConfigMapRequeues)
	t.Run("ReleaseVersionNotPullspec", scenarioReleaseVersionNotPullspec)
	t.Run("FullConfigAndCloudConfigHashes", scenarioFullConfigAndCloudConfigHashes)
	t.Run("PayloadGeneratedRecordsObservedGeneration", scenarioPayloadGeneratedRecordsObservedGeneration)
	t.Run("RolloutInputsReadUncached", scenarioRolloutInputsReadUncached)
	t.Run("UserDataCarriesProxyAndNodePoolRef", scenarioUserDataCarriesProxyAndNodePoolRef)
}

func scenarioRolloutThenRefresh(t *testing.T) {
	g := NewWithT(t)
	r, c, fp := newTestReconciler(t,
		testCR(), pullSecret("ps"),
		cfgMap(testNS, "user-a", mc("00-user-a")),
		cfgMap(testNS, "core-fips", mc("00-core-fips")),
		cfgMap(testNS, "haproxy", mc("00-haproxy")),
	)

	// First reconcile → generation 1, a userData Secret, PayloadGenerated True, one render.
	reconcileCR(t, r)
	cr := getCR(t, c)
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(1)))
	firstUserData := cr.Status.Current.UserDataSecret.Name
	g.Expect(firstUserData).To(Equal("np-1-1"))
	g.Expect(apimeta.IsStatusConditionTrue(cr.Status.Conditions, "PayloadGenerated")).To(BeTrue())
	g.Expect(fp.calls).To(Equal(1))

	// Mgmt-only change → refresh: generation unchanged, SAME userData Secret (Policy A), one render.
	updateCM(t, c, "haproxy", mc("00-haproxy-v2"))
	reconcileCR(t, r)
	cr = getCR(t, c)
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(1)))
	g.Expect(cr.Status.Current.UserDataSecret.Name).To(Equal(firstUserData))
	g.Expect(fp.calls).To(Equal(2))

	// Reconcile again with NO change → no render, no generation change (idempotent steady state).
	reconcileCR(t, r)
	cr = getCR(t, c)
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(1)))
	g.Expect(fp.calls).To(Equal(2))

	// Rollout-relevant change → generation 2, NEW userData Secret, generation 1 still retained, reset.
	updateCM(t, c, "user-a", mc("00-user-a-v2"))
	reconcileCR(t, r)
	cr = getCR(t, c)
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(2)))
	g.Expect(cr.Status.Current.UserDataSecret.Name).To(Equal("np-1-2"))
	g.Expect(cr.Status.Current.UserDataSecret.Name).ToNot(Equal(firstUserData))
	g.Expect(cr.Status.OldestRetainedRolloutGeneration).To(Equal(int64(1)))
	g.Expect(apimeta.IsStatusConditionFalse(cr.Status.Conditions, "IgnitionReached")).To(BeTrue())
}

// scenarioUserDataCarriesProxyAndNodePoolRef: the authored pointer ignition carries the cluster's
// effective proxy settings — the pointer is a booting node's first fetch, so a proxied node cannot
// boot without them — and the NodePool back-reference annotation from the CR, so the NodePool
// controller's Secret watch maps token re-issues to the owning NodePool and its steady-state
// adoption refreshes the adopted legacy-named alias.
func scenarioUserDataCarriesProxyAndNodePoolRef(t *testing.T) {
	ctx := context.Background()
	g := NewWithT(t)
	cr := testCR()
	cr.Annotations = map[string]string{nodePoolAnnotation: "clusters/np-1"}
	hcp := testHCP()
	hcp.Spec.Configuration.Proxy = &configv1.ProxySpec{HTTPProxy: "http://proxy.example.com:3128"}
	r, c, _ := newTestReconciler(t,
		cr, pullSecret("ps"), hcp,
		cfgMap(testNS, "user-a", mc("00-user-a")),
		cfgMap(testNS, "core-fips", mc("00-core-fips")),
		cfgMap(testNS, "haproxy", mc("00-haproxy")),
	)

	reconcileCR(t, r)
	cr = getCR(t, c)
	secret := &corev1.Secret{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: testNS, Name: cr.Status.Current.UserDataSecret.Name}, secret)).To(Succeed())
	g.Expect(secret.Annotations).To(HaveKeyWithValue(nodePoolAnnotation, "clusters/np-1"),
		"the Secret watch maps token re-issues to the owning NodePool")
	value := string(secret.Data[userDataValueKey])
	g.Expect(value).To(ContainSubstring("proxy.example.com:3128"),
		"the node's first fetch goes through the cluster proxy")
	g.Expect(value).To(ContainSubstring(".ec2.internal"),
		"the effective noProxy carries the platform-derived entries")

	// A token re-issue past half the TTL refreshes the bytes and keeps the annotation: the
	// annotation is what makes the re-issue visible to the NodePool controller at all.
	r.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	reconcileCR(t, r)
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(secret), secret)).To(Succeed())
	g.Expect(secret.Annotations).To(HaveKeyWithValue(nodePoolAnnotation, "clusters/np-1"),
		"the back-reference survives token re-issues")
	g.Expect(string(secret.Data[userDataValueKey])).ToNot(Equal(value), "the token was re-minted")
}

// scenarioAToBToCRetainsUntilWatermark: rollouts that overtake each other never free a generation the
// consumer has not released, and raising the watermark frees exactly the released ones.
func scenarioAToBToCRetainsUntilWatermark(t *testing.T) {
	g := NewWithT(t)
	r, c, _ := newTestReconciler(t,
		testCR(), pullSecret("ps"),
		cfgMap(testNS, "user-a", mc("00-user-a")),
		cfgMap(testNS, "core-fips", mc("00-core-fips")),
		cfgMap(testNS, "haproxy", mc("00-haproxy")),
	)
	ctx := context.Background()
	owner := payloadstore.OwnerRef{Namespace: testNS, Name: "np-1"}

	reconcileCR(t, r) // gen 1 (A)
	updateCM(t, c, "user-a", mc("00-user-a-v2"))
	reconcileCR(t, r) // gen 2 (B)
	updateCM(t, c, "user-a", mc("00-user-a-v3"))
	reconcileCR(t, r) // gen 3 (C): the consumer has released nothing, so A and B stay retained
	cr := getCR(t, c)
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(3)))
	g.Expect(cr.Status.OldestRetainedRolloutGeneration).To(Equal(int64(1)))
	g.Expect(apimeta.IsStatusConditionFalse(cr.Status.Conditions, hyperv1.IgnitionPayloadRetentionLimitExceededCondition)).To(BeTrue())
	reconcileCR(t, r)
	gens, err := r.Store.ListByOwner(ctx, owner)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(gens).To(ConsistOf(int64(1), int64(2), int64(3)))

	// The consumer releases A and B: the floor moves to C, and the next reconcile frees A and B.
	cr.Spec.RetiredRolloutGeneration = 2
	g.Expect(c.Update(ctx, cr)).To(Succeed())
	reconcileCR(t, r)
	g.Expect(getCR(t, c).Status.OldestRetainedRolloutGeneration).To(Equal(int64(3)))
	reconcileCR(t, r)
	gens, err = r.Store.ListByOwner(ctx, owner)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(gens).To(ConsistOf(int64(3)))
}

func scenarioRebaselineDoesNotRoll(t *testing.T) {
	g := NewWithT(t)
	r, c, _ := newTestReconciler(t,
		testCR(), pullSecret("ps"),
		cfgMap(testNS, "user-a", mc("00-user-a")),
		cfgMap(testNS, "core-fips", mc("00-core-fips")),
		cfgMap(testNS, "haproxy", mc("00-haproxy")),
	)
	reconcileCR(t, r)
	cr := getCR(t, c)
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(1)))
	g.Expect(cr.Status.RolloutHashVersion).To(Equal(rolloutHashFormulaVersion))

	// Simulate an older stored formula version + a stale rolloutHash.
	cr.Status.RolloutHashVersion = rolloutHashFormulaVersion - 1
	cr.Status.Current.RolloutHash = "STALE"
	g.Expect(c.Status().Update(context.Background(), cr)).To(Succeed())

	// Reconcile → rebaseline: rolloutHash rewritten, version bumped, generation NOT advanced.
	reconcileCR(t, r)
	cr = getCR(t, c)
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(1)), "rebaseline must not advance generation")
	g.Expect(cr.Status.RolloutHashVersion).To(Equal(rolloutHashFormulaVersion))
	g.Expect(cr.Status.Current.RolloutHash).ToNot(Equal("STALE"))
}

func scenarioInvalidConfigNoRollout(t *testing.T) {
	g := NewWithT(t)
	r, c, fp := newTestReconciler(t,
		testCR(), pullSecret("ps"),
		cfgMap(testNS, "user-a", "apiVersion: v1\nkind: NotAThing\n"),
		cfgMap(testNS, "core-fips", mc("00-core-fips")),
		cfgMap(testNS, "haproxy", mc("00-haproxy")),
	)
	reconcileCR(t, r)
	cr := getCR(t, c)
	g.Expect(apimeta.IsStatusConditionFalse(cr.Status.Conditions, "PayloadGenerated")).To(BeTrue())
	g.Expect(cr.Status.Current.UserDataSecret.Name).To(BeEmpty(), "no userData authored for invalid config")
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(0)), "no rollout for invalid config")
	g.Expect(fp.calls).To(Equal(0), "no render for invalid config")
}

// scenarioPayloadGeneratedRecordsObservedGeneration: every PayloadGenerated write records the spec
// generation it processed — on rollout, on refresh, and on a validation failure — so a consumer can
// tell whether status.current reflects its latest spec.
func scenarioPayloadGeneratedRecordsObservedGeneration(t *testing.T) {
	g := NewWithT(t)
	cr := testCR()
	cr.Generation = 3
	r, c, _ := newTestReconciler(t,
		cr, pullSecret("ps"),
		cfgMap(testNS, "user-a", mc("00-user-a")),
		cfgMap(testNS, "core-fips", mc("00-core-fips")),
		cfgMap(testNS, "haproxy", mc("00-haproxy")),
		cfgMap(testNS, "haproxy-extra", mc("00-haproxy-extra")),
		cfgMap(testNS, "user-bad", "apiVersion: v1\nkind: NotAThing\n"),
	)
	ctx := context.Background()
	observedGeneration := func() int64 {
		cond := apimeta.FindStatusCondition(getCR(t, c).Status.Conditions, hyperv1.IgnitionPayloadPayloadGeneratedCondition)
		g.Expect(cond).ToNot(BeNil())
		return cond.ObservedGeneration
	}
	updateSpec := func(generation int64, mutate func(*hyperv1.IgnitionPayloadSpec)) {
		cur := getCR(t, c)
		mutate(&cur.Spec)
		cur.Generation = generation
		g.Expect(c.Update(ctx, cur)).To(Succeed())
	}

	// Rollout.
	reconcileCR(t, r)
	g.Expect(getCR(t, c).Status.Current.RolloutGeneration).To(Equal(int64(1)))
	g.Expect(observedGeneration()).To(Equal(int64(3)))

	// Refresh: a management-only spec change does not roll but is still observed.
	updateSpec(4, func(s *hyperv1.IgnitionPayloadSpec) {
		s.ManagementConfigMaps = append(s.ManagementConfigMaps, hyperv1.ConfigMapReference{Name: "haproxy-extra"})
	})
	reconcileCR(t, r)
	g.Expect(getCR(t, c).Status.Current.RolloutGeneration).To(Equal(int64(1)))
	g.Expect(observedGeneration()).To(Equal(int64(4)))

	// Validation failure: PayloadGenerated=False for the new spec, status.current untouched.
	updateSpec(5, func(s *hyperv1.IgnitionPayloadSpec) {
		s.RolloutConfigMaps = append(s.RolloutConfigMaps, hyperv1.ConfigMapReference{Name: "user-bad"})
	})
	reconcileCR(t, r)
	got := getCR(t, c)
	g.Expect(apimeta.IsStatusConditionFalse(got.Status.Conditions, hyperv1.IgnitionPayloadPayloadGeneratedCondition)).To(BeTrue())
	g.Expect(got.Status.Current.RolloutGeneration).To(Equal(int64(1)))
	g.Expect(observedGeneration()).To(Equal(int64(5)))
}

// staleCacheClient simulates a lagging informer: Get on a ConfigMap named in staleConfigMaps returns
// the recorded (old) contents, and listing HostedControlPlanes returns staleHCP when it is set.
// Every other read and all writes pass through.
type staleCacheClient struct {
	client.Client
	staleConfigMaps map[string]*corev1.ConfigMap
	staleHCP        *hyperv1.HostedControlPlane
}

func (c *staleCacheClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if cm, ok := obj.(*corev1.ConfigMap); ok {
		if old, ok := c.staleConfigMaps[key.Name]; ok {
			old.DeepCopyInto(cm)
			return nil
		}
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c *staleCacheClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if hcps, ok := list.(*hyperv1.HostedControlPlaneList); ok && c.staleHCP != nil {
		hcps.Items = []hyperv1.HostedControlPlane{*c.staleHCP.DeepCopy()}
		return nil
	}
	return c.Client.List(ctx, list, opts...)
}

// scenarioRolloutInputsReadUncached: the rollout ConfigMaps and the HostedControlPlane are read
// through the uncached reader, so a lagging informer cache can neither hide a rollout-relevant change
// nor gate the render on an older configuration than the consumer's rollout signal describes.
func scenarioRolloutInputsReadUncached(t *testing.T) {
	ctx := context.Background()
	newReconciler := func(t *testing.T) (*Reconciler, client.Client, *fakeProvider) {
		r, c, fp := newTestReconciler(t,
			testCR(), pullSecret("ps"),
			cfgMap(testNS, "user-a", mc("00-user-a")),
			cfgMap(testNS, "core-fips", mc("00-core-fips")),
			cfgMap(testNS, "haproxy", mc("00-haproxy")),
		)
		reconcileCR(t, r)
		NewWithT(t).Expect(getCR(t, c).Status.Current.RolloutGeneration).To(Equal(int64(1)))
		return r, c, fp
	}

	t.Run("rollout ConfigMap", func(t *testing.T) {
		g := NewWithT(t)
		r, c, _ := newReconciler(t)

		// The API has the new contents; the cache still returns the old ones.
		old := &corev1.ConfigMap{}
		g.Expect(c.Get(ctx, client.ObjectKey{Namespace: testNS, Name: "user-a"}, old)).To(Succeed())
		r.Client = &staleCacheClient{Client: c, staleConfigMaps: map[string]*corev1.ConfigMap{"user-a": old.DeepCopy()}}
		updateCM(t, c, "user-a", mc("00-user-a-v2"))

		reconcileCR(t, r)
		g.Expect(getCR(t, c).Status.Current.RolloutGeneration).To(Equal(int64(2)),
			"the rollout decision must see the API's contents, not the stale cache")
	})

	t.Run("HostedControlPlane configuration", func(t *testing.T) {
		g := NewWithT(t)
		r, c, fp := newReconciler(t)

		// The API has a new HostedControlPlane configuration; the cache still lists the old one.
		hcp := &hyperv1.HostedControlPlane{}
		g.Expect(c.Get(ctx, client.ObjectKey{Namespace: testNS, Name: testHCP().Name}, hcp)).To(Succeed())
		r.Client = &staleCacheClient{Client: c, staleHCP: hcp.DeepCopy()}
		hcp.Spec.Configuration.Proxy = &configv1.ProxySpec{HTTPProxy: "http://proxy.example.com"}
		g.Expect(c.Update(ctx, hcp)).To(Succeed())

		reconcileCR(t, r)
		want, err := backwardcompat.GetBackwardCompatibleConfigHash(hcp.Spec.Configuration)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(fp.lastHCConfigHash).To(Equal(want),
			"the render must be gated on the API's HostedControlPlane configuration, not the stale cache")
	})
}

// scenarioReleaseVersionNotPullspec: the hashes key on the resolved release Version(), not the
// pullspec, so a re-tag to the same version does not roll, a new version does, and a Lookup failure
// is transient (not a validation failure).
func scenarioReleaseVersionNotPullspec(t *testing.T) {
	g := NewWithT(t)
	r, c, _ := newTestReconciler(t,
		testCR(), pullSecret("ps"),
		cfgMap(testNS, "user-a", mc("00-user-a")),
		cfgMap(testNS, "core-fips", mc("00-core-fips")),
		cfgMap(testNS, "haproxy", mc("00-haproxy")),
	)
	frp := r.ReleaseProvider.(*fakeReleaseProvider)
	frp.versions = map[string]string{}

	reconcileCR(t, r)
	cr := getCR(t, c)
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(1)))
	roll1 := cr.Status.Current.RolloutHash

	// A different pullspec resolving to the SAME version must not roll.
	frp.versions["quay.io/ocp@sha256:same"] = "4.23.0"
	cr.Spec.ReleaseImage = "quay.io/ocp@sha256:same"
	g.Expect(c.Update(context.Background(), cr)).To(Succeed())
	reconcileCR(t, r)
	cr = getCR(t, c)
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(1)), "same resolved version must not roll")
	g.Expect(cr.Status.Current.RolloutHash).To(Equal(roll1))

	// A pullspec resolving to a DIFFERENT version rolls.
	frp.versions["quay.io/ocp@sha256:newver"] = "4.24.0"
	cr.Spec.ReleaseImage = "quay.io/ocp@sha256:newver"
	g.Expect(c.Update(context.Background(), cr)).To(Succeed())
	reconcileCR(t, r)
	cr = getCR(t, c)
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(2)), "new resolved version must roll")
	g.Expect(cr.Status.Current.RolloutHash).ToNot(Equal(roll1))

	// A Lookup failure is transient: the reconcile errors, reports InputsUnavailable (not InvalidConfig)
	// for the spec it processed, and leaves status.current alone.
	frp.err = fmt.Errorf("registry unavailable")
	cr.Spec.ReleaseImage = "quay.io/ocp@sha256:another"
	g.Expect(c.Update(context.Background(), cr)).To(Succeed())
	_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKey{Namespace: testNS, Name: "np-1"}})
	g.Expect(err).To(HaveOccurred())
	cr = getCR(t, c)
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(2)), "lookup failure must not advance generation")
	cond := apimeta.FindStatusCondition(cr.Status.Conditions, "PayloadGenerated")
	g.Expect(cond).ToNot(BeNil())
	g.Expect(cond.Reason).To(Equal("InputsUnavailable"), "lookup failure is not a validation failure")
	g.Expect(cond.ObservedGeneration).To(Equal(cr.Generation), "the failure is recorded for the spec it processed")
}

// scenarioFullConfigAndCloudConfigHashes: the generator computes the MCS gate hash from the
// in-namespace HCP (matching GetBackwardCompatibleConfigHash, so CPO's freshness gate accepts the
// render) and the cloud-config hash from the platform provider config; both feed the payload
// identity (refresh) but never the rollout hash.
func scenarioFullConfigAndCloudConfigHashes(t *testing.T) {
	g := NewWithT(t)
	r, c, fp := newTestReconciler(t,
		testCR(), pullSecret("ps"),
		cfgMap(testNS, "user-a", mc("00-user-a")),
		cfgMap(testNS, "core-fips", mc("00-core-fips")),
		cfgMap(testNS, "haproxy", mc("00-haproxy")),
	)

	reconcileCR(t, r)
	cr := getCR(t, c)
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(1)))
	roll1 := cr.Status.Current.RolloutHash

	// The gate hash passed to GetPayload equals GetBackwardCompatibleConfigHash(hcp config), so CPO's
	// machine-config-server freshness gate accepts the render; AWS has no cloud-config hash.
	wantGate, err := backwardcompat.GetBackwardCompatibleConfigHash(testHCP().Spec.Configuration)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(fp.lastHCConfigHash).To(Equal(wantGate))
	g.Expect(fp.lastCloudConfigHash).To(BeEmpty(), "AWS has no cloud-config hash")

	// A change to hcp.Spec.Configuration refreshes the payload (identity) but does NOT roll.
	live := &hyperv1.HostedControlPlane{}
	g.Expect(c.Get(context.Background(), client.ObjectKey{Namespace: testNS, Name: "hcp"}, live)).To(Succeed())
	live.Spec.Configuration = &hyperv1.ClusterConfiguration{Authentication: &configv1.AuthenticationSpec{ServiceAccountIssuer: "https://issuer.example"}}
	g.Expect(c.Update(context.Background(), live)).To(Succeed())
	callsBefore := fp.calls
	reconcileCR(t, r)
	cr = getCR(t, c)
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(1)), "full-config change must not roll")
	g.Expect(cr.Status.Current.RolloutHash).To(Equal(roll1))
	g.Expect(fp.calls).To(Equal(callsBefore+1), "full-config change refreshes the payload")

	// An Azure platform with a cloud-config ConfigMap yields a non-empty cloud hash feeding identity.
	azureCM := manifests.AzureProviderConfig(testNS)
	azureCM.Data = map[string]string{"config": "azure-cloud-config"}
	azureHCP := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "hcp"},
		Spec: hyperv1.HostedControlPlaneSpec{
			Configuration: &hyperv1.ClusterConfiguration{},
			Platform:      hyperv1.PlatformSpec{Type: hyperv1.AzurePlatform},
		},
	}
	r2, _, fp2 := newTestReconciler(t, azureHCP, azureCM,
		testCR(), pullSecret("ps"),
		cfgMap(testNS, "user-a", mc("00-user-a")),
		cfgMap(testNS, "core-fips", mc("00-core-fips")),
		cfgMap(testNS, "haproxy", mc("00-haproxy")),
	)
	reconcileCR(t, r2)
	g.Expect(fp2.lastCloudConfigHash).ToNot(BeEmpty(), "Azure cloud-config must produce a cloud hash")
}

// scenarioUserDataFailureRecordsObservedGeneration: a new generation's userData Secret that cannot be
// written records PayloadGenerated=False (UserDataUnavailable) for the processed spec generation, so a
// consumer gated on observedGeneration is not left waiting. status.current stays servable.
func scenarioUserDataFailureRecordsObservedGeneration(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	r, c, _ := newTestReconciler(t, coreObjs()...)
	reconcileCR(t, r) // gen 1
	foreignOwned := []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "other", UID: "other-uid", Controller: ptr.To(true)}}

	expectUserDataUnavailable := func(path string) {
		t.Helper()
		before := getCR(t, c)
		advanceSpecGeneration(t, c)
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKey{Namespace: testNS, Name: "np-1"}})
		g.Expect(err).To(HaveOccurred(), "%s: the failure requeues", path)
		cr := getCR(t, c)
		cond := apimeta.FindStatusCondition(cr.Status.Conditions, hyperv1.IgnitionPayloadPayloadGeneratedCondition)
		g.Expect(cond).ToNot(BeNil(), path)
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse), path)
		g.Expect(cond.Reason).To(Equal("UserDataUnavailable"), path)
		g.Expect(cond.ObservedGeneration).To(Equal(before.Generation+1), "%s: the failure is acknowledged for the new spec generation", path)
		g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(1)), path)
	}

	// Rollout: generation 2's Secret name is taken by an object another controller owns.
	g.Expect(c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "np-1-2", OwnerReferences: foreignOwned}})).To(Succeed())
	updateCM(t, c, "user-a", mc("00-user-a-v2"))
	expectUserDataUnavailable("rollout")

	// Refresh: the current generation's Secret is gone and its name taken, so the acknowledgment must
	// not point the consumer at it.
	updateCM(t, c, "user-a", mc("00-user-a"))
	g.Expect(c.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "np-1-1"}})).To(Succeed())
	g.Expect(c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "np-1-1", OwnerReferences: foreignOwned}})).To(Succeed())
	updateCM(t, c, "haproxy", mc("00-haproxy-v2")) // management-only: refresh path
	expectUserDataUnavailable("refresh")
}

// scenarioOversizedFailureMessageIsBounded: a failure whose error exceeds the condition-message
// limit (a render failure can carry a subprocess's full output) is still acknowledged, with the
// message bounded, so the API accepts the patch; the reconcile returns the full error.
func scenarioOversizedFailureMessageIsBounded(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	r, c, fp := newTestReconciler(t, coreObjs()...)
	reconcileCR(t, r) // gen 1
	full := "render failed: " + strings.Repeat("x", 40000)
	fp.err = errors.New(full)
	advanceSpecGeneration(t, c)
	updateCM(t, c, "user-a", mc("00-user-a-v2"))

	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKey{Namespace: testNS, Name: "np-1"}})
	g.Expect(err).To(MatchError(ContainSubstring(full)), "the reconcile returns the full error")
	cr := getCR(t, c)
	cond := apimeta.FindStatusCondition(cr.Status.Conditions, hyperv1.IgnitionPayloadPayloadGeneratedCondition)
	g.Expect(cond).ToNot(BeNil())
	g.Expect(cond.Reason).To(Equal("RenderFailed"))
	g.Expect(cond.ObservedGeneration).To(Equal(cr.Generation))
	g.Expect(len([]rune(cond.Message))).To(Equal(maxConditionMessageLength))
	g.Expect(cond.Message).To(HavePrefix("render failed: "))
	g.Expect(cond.Message).To(HaveSuffix("see the ignition-payload-controller logs for the full error)"))
}

// advanceSpecGeneration bumps the CR's metadata.generation, as a spec write does on the API server
// (the fake client does not), so a test can tell a new acknowledgment from a previous one.
func advanceSpecGeneration(t *testing.T, c client.Client) {
	t.Helper()
	cr := getCR(t, c)
	cr.Generation++
	NewWithT(t).Expect(c.Update(context.Background(), cr)).To(Succeed())
}

// scenarioRenderFailureRecordsObservedGeneration: a render the MCO rejects records PayloadGenerated=False
// (RenderFailed) for the processed spec generation, on both the rollout and the refresh path, so a
// consumer gated on observedGeneration can write the corrected config. status.current stays servable.
func scenarioRenderFailureRecordsObservedGeneration(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	r, c, fp := newTestReconciler(t, coreObjs()...)
	reconcileCR(t, r) // gen 1
	fp.err = errors.New("render rejected the config")

	expectRenderFailed := func(path string) {
		t.Helper()
		before := getCR(t, c)
		advanceSpecGeneration(t, c)
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKey{Namespace: testNS, Name: "np-1"}})
		g.Expect(err).To(MatchError(ContainSubstring("render rejected the config")), path)
		cr := getCR(t, c)
		cond := apimeta.FindStatusCondition(cr.Status.Conditions, hyperv1.IgnitionPayloadPayloadGeneratedCondition)
		g.Expect(cond).ToNot(BeNil(), path)
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse), path)
		g.Expect(cond.Reason).To(Equal("RenderFailed"), path)
		g.Expect(cond.ObservedGeneration).To(Equal(before.Generation+1), "%s: the failure is acknowledged for the new spec generation", path)
		g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(1)), path)
	}

	updateCM(t, c, "haproxy", mc("00-haproxy-v2")) // management-only: refresh path
	expectRenderFailed("refresh")
	updateCM(t, c, "user-a", mc("00-user-a-v2")) // rollout input: rollout path
	expectRenderFailed("rollout")

	// The corrected config renders and rolls out.
	fp.err = nil
	reconcileCR(t, r)
	cr := getCR(t, c)
	g.Expect(cr.Status.Current.RolloutGeneration).To(Equal(int64(2)))
	g.Expect(apimeta.IsStatusConditionTrue(cr.Status.Conditions, hyperv1.IgnitionPayloadPayloadGeneratedCondition)).To(BeTrue())
}
