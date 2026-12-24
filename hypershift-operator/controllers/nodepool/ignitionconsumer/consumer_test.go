package ignitionconsumer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/controllers/manifests/controlplaneoperator"
	pkgmanifests "github.com/openshift/hypershift/pkg/manifests"
	"github.com/openshift/hypershift/support/api"
	payloadstore "github.com/openshift/hypershift/support/ignitionpayload"

	configv1 "github.com/openshift/api/config/v1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestEnqueueNodePool(t *testing.T) {
	g := NewWithT(t)

	withAnno := &hyperv1.IgnitionPayload{
		ObjectMeta: metav1.ObjectMeta{Name: "np-1", Namespace: "hcp", Annotations: map[string]string{nodePoolAnnotation: "clusters/np-1"}},
	}
	reqs := EnqueueNodePool(context.Background(), withAnno)
	g.Expect(reqs).To(HaveLen(1))
	g.Expect(reqs[0].Namespace).To(Equal("clusters"))
	g.Expect(reqs[0].Name).To(Equal("np-1"))

	// A CR without the back-reference annotation is ignored (foreign/unlabeled).
	noAnno := &hyperv1.IgnitionPayload{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "hcp"}}
	g.Expect(EnqueueNodePool(context.Background(), noAnno)).To(BeEmpty())

	// A malformed annotation is ignored rather than producing a bogus request.
	bad := &hyperv1.IgnitionPayload{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "hcp", Annotations: map[string]string{nodePoolAnnotation: "no-slash"}}}
	g.Expect(EnqueueNodePool(context.Background(), bad)).To(BeEmpty())
}

func TestAdvanceRetiredRolloutGeneration(t *testing.T) {
	ctx := context.Background()

	newCR := func() *hyperv1.IgnitionPayload {
		return &hyperv1.IgnitionPayload{
			ObjectMeta: metav1.ObjectMeta{Name: "np-1", Namespace: "hcp"},
			Spec:       hyperv1.IgnitionPayloadSpec{ReleaseImage: "img", PullSecret: hyperv1.SecretReference{Name: "ps"}, RetiredRolloutGeneration: 2},
		}
	}

	t.Run("advances forward but never backward", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
		cr := newCR()
		g.Expect(c.Create(ctx, cr)).To(Succeed())

		g.Expect(AdvanceRetiredRolloutGeneration(ctx, c, cr, 5)).To(Succeed())
		g.Expect(cr.Spec.RetiredRolloutGeneration).To(Equal(int64(5)))

		g.Expect(AdvanceRetiredRolloutGeneration(ctx, c, cr, 3)).To(Succeed())
		fetched := &hyperv1.IgnitionPayload{}
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(cr), fetched)).To(Succeed())
		g.Expect(fetched.Spec.RetiredRolloutGeneration).To(Equal(int64(5)))
	})

	// The monotonic contract must be enforced against the server value, not a possibly-stale
	// in-memory object, so a stale caller cannot regress retiredRolloutGeneration (which would
	// resurrect an already-freed payload).
	t.Run("a stale caller cannot regress the server value", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
		cr := newCR()
		g.Expect(c.Create(ctx, cr)).To(Succeed())
		g.Expect(AdvanceRetiredRolloutGeneration(ctx, c, cr, 5)).To(Succeed())

		stale := newCR() // old view at retiredRolloutGeneration=2
		g.Expect(AdvanceRetiredRolloutGeneration(ctx, c, stale, 3)).To(Succeed())

		fetched := &hyperv1.IgnitionPayload{}
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(cr), fetched)).To(Succeed())
		g.Expect(fetched.Spec.RetiredRolloutGeneration).To(Equal(int64(5)))
	})
}

// writeRecorder records the kind of every object written (created or updated), in order, and the
// spec.reconciliation value of every IgnitionPayload write.
type writeRecorder struct {
	client.Client
	writes   []string
	crPaused []bool
}

func (c *writeRecorder) record(obj client.Object) {
	switch o := obj.(type) {
	case *hyperv1.IgnitionPayload:
		c.writes = append(c.writes, "IgnitionPayload")
		c.crPaused = append(c.crPaused, o.Spec.Reconciliation == hyperv1.IgnitionPayloadReconciliationRolloutsPaused)
	case *corev1.ConfigMap:
		c.writes = append(c.writes, "ConfigMap")
	default:
		c.writes = append(c.writes, fmt.Sprintf("%T", obj))
	}
}

func (c *writeRecorder) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	c.record(obj)
	return c.Client.Create(ctx, obj, opts...)
}

func (c *writeRecorder) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	c.record(obj)
	return c.Client.Update(ctx, obj, opts...)
}

// staleCRClient serves a fixed, stale IgnitionPayload for every IgnitionPayload Get, as a lagging
// informer does; everything else passes through.
type staleCRClient struct {
	client.Client
	stale *hyperv1.IgnitionPayload
}

func (c staleCRClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if cr, ok := obj.(*hyperv1.IgnitionPayload); ok {
		c.stale.DeepCopyInto(cr)
		return nil
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// generationTrackingClient increments an IgnitionPayload's metadata.generation when its spec
// changes, as the API server does. The controller-runtime fake client never changes it, which would
// hide a gate that compares observedGeneration against the generation from before a spec write.
type generationTrackingClient struct {
	client.Client
}

func (c generationTrackingClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if cr, ok := obj.(*hyperv1.IgnitionPayload); ok && cr.Generation == 0 {
		cr.Generation = 1
	}
	return c.Client.Create(ctx, obj, opts...)
}

func (c generationTrackingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if cr, ok := obj.(*hyperv1.IgnitionPayload); ok {
		stored := &hyperv1.IgnitionPayload{}
		if err := c.Client.Get(ctx, client.ObjectKeyFromObject(cr), stored); err != nil {
			return err
		}
		cr.Generation = stored.Generation
		if !equality.Semantic.DeepEqual(stored.Spec, cr.Spec) {
			cr.Generation++
		}
	}
	return c.Client.Update(ctx, obj, opts...)
}

// consumerProjection is the spec and projection Reconcile authors for nodePool, hc, and in on a pool
// with no adoption state yet (first adoption tracks the live NTO output), once the HostedControlPlane
// carries hc's configuration.
func consumerProjection(g *WithT, nodePool *hyperv1.NodePool, hc *hyperv1.HostedCluster, in Inputs) (hyperv1.IgnitionPayloadSpec, configMapProjection, ntoDecision) {
	hcp := mirroredHCP(hc)
	coreConfig, err := renderCoreConfig(hc, in.SSHKey)
	g.Expect(err).ToNot(HaveOccurred())
	nto := adoptNTO(nodePool.GetName(), hcp, in.TuningInputHash, in.NTOConfigs)
	p := buildProjection(nodePool.GetName(), in.UserConfigs, coreConfig, in.PlatformConfigs, nto.set, in.HAProxyRaw)
	globalConfigInput, err := globalConfigRolloutInput(hc, hcp, in.ReleaseVersion)
	g.Expect(err).ToNot(HaveOccurred())
	spec := ignitionPayloadSpec(nodePool, hc, p.rolloutRefs, p.mgmtRefs, in.OSStream,
		joinAdditionalRolloutInputs(in.AdditionalRolloutInputs, globalConfigInput, trustBundleRefInput(hc)))
	return spec, p, nto
}

// mirroredHCP returns the HostedControlPlane the HostedCluster controller mirrors hc into: same
// name, in the HCP namespace, with a copy of hc's configuration.
func mirroredHCP(hc *hyperv1.HostedCluster) *hyperv1.HostedControlPlane {
	hcp := controlplaneoperator.HostedControlPlane(pkgmanifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name), hc.Name)
	hcp.Spec.Configuration = hc.Spec.Configuration.DeepCopy()
	hcp.Spec.ReleaseImage = "quay.io/openshift/release:4.23"
	return hcp
}

// seedOpts describes the state seedConsumerCR builds.
type seedOpts struct {
	// observedGeneration is the spec generation the generator reports on PayloadGenerated: 2 means it
	// processed the seeded spec, 1 means it has not.
	observedGeneration int64
	// generated is PayloadGenerated's status (True unless set to false via notGenerated).
	notGenerated bool
	// paused seeds the CR with spec.reconciliation=RolloutsPaused, as an interrupted write pass leaves it.
	paused bool
}

// seedConsumerCR seeds the steady state Reconcile converges to for (seedPool, in): the CR at
// metadata.generation 2 with the authored spec and NTO adoption state, every projected ConfigMap, a
// generator-published status.current (np-1-1) and its store entry. It returns a client that bumps
// metadata.generation on spec changes, as the API server does.
func seedConsumerCR(ctx context.Context, g *WithT, hc *hyperv1.HostedCluster, seedPool *hyperv1.NodePool, in Inputs, opts seedOpts) (client.Client, payloadstore.PayloadStore) {
	hcpNS := pkgmanifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name)
	spec, p, adoption := consumerProjection(g, seedPool, hc, in)
	if opts.paused {
		spec.Reconciliation = hyperv1.IgnitionPayloadReconciliationRolloutsPaused
	}
	seedCR := &hyperv1.IgnitionPayload{
		ObjectMeta: metav1.ObjectMeta{Name: "np-1", Namespace: hcpNS, Generation: 2, UID: "cr-uid"},
		Spec:       spec,
	}
	setIgnitionPayloadMetadata(seedCR, seedPool, adoption.annotations)
	c := generationTrackingClient{fake.NewClientBuilder().WithScheme(api.Scheme).
		WithStatusSubresource(&hyperv1.IgnitionPayload{}).
		WithObjects(seedCR, mirroredHCP(hc)).Build()}
	g.Expect(writeConfigMaps(ctx, c, hcpNS, seedCR, p.rolloutWrites, false)).To(Succeed())
	g.Expect(writeConfigMaps(ctx, c, hcpNS, seedCR, p.mgmtWrites, false)).To(Succeed())
	g.Expect(writeConfigMaps(ctx, c, hcpNS, seedCR, p.ntoWrites, true)).To(Succeed())

	status := metav1.ConditionTrue
	if opts.notGenerated {
		status = metav1.ConditionFalse
	}
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(seedCR), seedCR)).To(Succeed())
	seedCR.Status.Current = hyperv1.PayloadReference{ConfigHash: "cfg1", RolloutHash: "roll1", UserDataSecret: hyperv1.SecretReference{Name: "np-1-1"}, RolloutGeneration: 1}
	seedCR.Status.Conditions = []metav1.Condition{{
		Type: hyperv1.IgnitionPayloadPayloadGeneratedCondition, Status: status, Reason: "AsExpected",
		ObservedGeneration: opts.observedGeneration, LastTransitionTime: metav1.Now(),
	}}
	g.Expect(c.Status().Update(ctx, seedCR)).To(Succeed())

	store := payloadstore.NewMemStore()
	g.Expect(store.Put(ctx, payloadstore.OwnerRef{Namespace: hcpNS, Name: "np-1"}, 1, "cfg1", []byte("PAYLOAD"))).To(Succeed())
	return c, store
}

func getConsumerCR(ctx context.Context, g *WithT, c client.Client, hcpNS string) *hyperv1.IgnitionPayload {
	cr := &hyperv1.IgnitionPayload{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: hcpNS, Name: "np-1"}, cr)).To(Succeed())
	return cr
}

func configMapData(ctx context.Context, g *WithT, c client.Client, hcpNS, name string) map[string]string {
	cm := &corev1.ConfigMap{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: hcpNS, Name: name}, cm)).To(Succeed())
	return cm.Data
}

func TestReconcile(t *testing.T) {
	hc := &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "hc", Namespace: "clusters"},
		Spec:       hyperv1.HostedClusterSpec{PullSecret: corev1.LocalObjectReference{Name: "ps"}},
	}
	hcpNS := pkgmanifests.HostedControlPlaneNamespace("clusters", "hc")
	userConfigs := func(data string) []corev1.ConfigMap {
		return []corev1.ConfigMap{{ObjectMeta: metav1.ObjectMeta{Name: "user-mc", Namespace: "clusters"}, Data: map[string]string{configDataKey: data}}}
	}
	baseInputs := func() Inputs {
		return Inputs{
			ReleaseVersion:          "4.23.0",
			OSStream:                "rhel-9",
			AdditionalRolloutInputs: "private=false,port=6443",
			UserConfigs:             userConfigs("u"),
			SSHKey:                  "ssh-ed25519 AAAA",
			NTOConfigs:              []corev1.ConfigMap{{ObjectMeta: metav1.ObjectMeta{Name: "nto-mc", Namespace: hcpNS}, Data: map[string]string{configDataKey: "n"}}},
			TuningInputHash:         "tuning-1",
			HAProxyRaw:              "haproxy-raw",
			MachineSetName:          "np-1",
		}
	}

	t.Run("When the pool is converged and its machines are on status.current, it should return the userData Secret, write the InPlace compat Secret, and not write the CR", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		nodePool := testNodePool("np-1")
		nodePool.Spec.Management.UpgradeType = hyperv1.UpgradeTypeInPlace
		in := baseInputs()
		seeded, store := seedConsumerCR(ctx, g, hc, nodePool, in, seedOpts{observedGeneration: 2})
		c := &writeRecorder{Client: seeded}

		decision, err := Reconcile(ctx, c, store, nodePool, hc, in)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(decision.UserDataSecretName).To(Equal("np-1-1"))
		g.Expect(c.writes).ToNot(ContainElement("IgnitionPayload"), "a converged pass does not write the CR")
		g.Expect(c.writes).ToNot(ContainElement("ConfigMap"), "a converged pass does not write ConfigMaps")

		cr := getConsumerCR(ctx, g, c, hcpNS)
		g.Expect(refNames(cr.Spec.RolloutConfigMaps)).To(ConsistOf(userConfigCopyName("np-1", "user-mc"), coreConfigMapName("np-1"), ntoCopyName("np-1", in.NTOConfigs[0])))
		g.Expect(refNames(cr.Spec.ManagementConfigMaps)).To(Equal([]string{haproxyConfigMapName("np-1")}))
		g.Expect(cr.Spec.AdditionalRolloutInputs).To(MatchRegexp(`^private=false,port=6443,globalConfig=[0-9a-f]{64}$`))
		g.Expect(configMapData(ctx, g, c, hcpNS, coreConfigMapName("np-1"))[configDataKey]).To(ContainSubstring("ssh-ed25519 AAAA"), "core MachineConfigs are rendered by the consumer")

		legacy := &corev1.Secret{}
		g.Expect(c.Get(ctx, client.ObjectKey{Namespace: hcpNS, Name: "token-np-1-cfg1"}, legacy)).To(Succeed())
		g.Expect(string(legacy.Data["release-version"])).To(Equal("4.23.0"))
	})

	t.Run("When nothing changes across many passes, it should perform no writes", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		nodePool := testNodePool("np-1")
		in := baseInputs()
		seeded, store := seedConsumerCR(ctx, g, hc, nodePool, in, seedOpts{observedGeneration: 2})
		c := &writeRecorder{Client: seeded}
		for range 10 {
			_, err := Reconcile(ctx, c, store, nodePool, hc, in)
			g.Expect(err).ToNot(HaveOccurred())
		}
		g.Expect(c.writes).To(BeEmpty())
		g.Expect(getConsumerCR(ctx, g, c, hcpNS).Generation).To(Equal(int64(2)))
	})

	t.Run("When the trust-bundle reference swaps between identical-content ConfigMaps, it should roll the pool", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		// The CR references the fixed HCP-local copy of the bundle, so a source-reference swap changes
		// neither the CR's spec references nor any projected ConfigMap content. The reference term in
		// additionalRolloutInputs is the only signal — the same rule the legacy hash encoded by folding
		// the name in — so even a swap between two ConfigMaps holding identical bytes rolls.
		trustHC := hc.DeepCopy()
		trustHC.Spec.AdditionalTrustBundle = &corev1.LocalObjectReference{Name: "ca-a"}
		nodePool := testNodePool("np-1")
		in := baseInputs()
		seeded, store := seedConsumerCR(ctx, g, trustHC, nodePool, in, seedOpts{observedGeneration: 2})
		c := &writeRecorder{Client: seeded}

		_, err := Reconcile(ctx, c, store, nodePool, trustHC, in)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(c.writes).To(BeEmpty(), "the seeded state is converged")

		trustHC.Spec.AdditionalTrustBundle.Name = "ca-b"
		decision, err := Reconcile(ctx, c, store, nodePool, trustHC, in)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(decision).To(Equal(AdoptionDecision{}), "a write pass returns the zero decision")
		cr := getConsumerCR(ctx, g, c, hcpNS)
		g.Expect(cr.Spec.AdditionalRolloutInputs).To(ContainSubstring("trustBundleRef=ca-b"))
		g.Expect(c.writes).To(ContainElement("IgnitionPayload"), "the reference swap runs a write pass")
		// The write pass updates the CR spec twice (pause, then complete), and each spec change
		// bumps the generation — the fake client models the API server's behavior.
		g.Expect(cr.Generation).To(Equal(int64(4)), "the spec change bumps the generation")
	})

	t.Run("When a retried adoption copy refreshes stale content, it should re-anchor the sweep cutoff to the refresh", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		// A prior pass decided the adoption and persisted the baseline and the sweep marker, but the
		// userdata copy failed: the adopted Secret still carries (or lacks) the pre-refresh content,
		// and Machines created meanwhile baked it. The retry's copy changes the content, so the
		// cutoff must move to the moment of that refresh — Machines created before it are swept.
		nodePool := testNodePool("np-1")
		nodePool.Spec.Management.UpgradeType = hyperv1.UpgradeTypeReplace
		nodePool.Annotations = map[string]string{
			DeployedGenerationAnnotation: "1",
			pendingSweepAnnotation:       time.Now().Add(-time.Hour).Format(time.RFC3339Nano),
		}
		in := baseInputs()
		in.ExistingUserDataSecretName = "user-data-np-1-legacy"
		seeded, store := seedConsumerCR(ctx, g, hc, nodePool, in, seedOpts{observedGeneration: 2})

		canonical := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "np-1-1", Namespace: hcpNS},
			Data:       map[string][]byte{"value": []byte("jwt-pointer-ignition")},
		}
		g.Expect(seeded.Create(ctx, canonical)).To(Succeed())

		decision, err := Reconcile(ctx, seeded, store, nodePool, hc, in)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(decision.SweepInFlight).To(BeTrue())
		past, ok := pendingSweepCutoff(nodePool)
		g.Expect(ok).To(BeTrue())
		g.Expect(past.After(time.Now().Add(-time.Minute))).To(BeTrue(), "the cutoff must anchor to the copy that just refreshed the content, not the failed pass an hour ago")

		adopted := &corev1.Secret{}
		g.Expect(seeded.Get(ctx, client.ObjectKey{Namespace: hcpNS, Name: "user-data-np-1-legacy"}, adopted)).To(Succeed())
		g.Expect(adopted.Data).To(Equal(canonical.Data))
	})

	t.Run("When the adopted Secret already carries the content, it should keep the sweep cutoff stable", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		// The copy succeeded and the sweep failed: retries re-copy idempotently (no content change),
		// so the cutoff must stay anchored to the original refresh — Machines created after it are
		// never sweep candidates.
		nodePool := testNodePool("np-1")
		nodePool.Spec.Management.UpgradeType = hyperv1.UpgradeTypeReplace
		cutoff := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
		nodePool.Annotations = map[string]string{
			DeployedGenerationAnnotation: "1",
			pendingSweepAnnotation:       cutoff.Format(time.RFC3339Nano),
		}
		in := baseInputs()
		in.ExistingUserDataSecretName = "user-data-np-1-legacy"
		seeded, store := seedConsumerCR(ctx, g, hc, nodePool, in, seedOpts{observedGeneration: 2})

		cr := &hyperv1.IgnitionPayload{}
		g.Expect(seeded.Get(ctx, client.ObjectKey{Namespace: hcpNS, Name: "np-1"}, cr)).To(Succeed())
		canonical := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "np-1-1", Namespace: hcpNS},
			Data:       map[string][]byte{"value": []byte("jwt-pointer-ignition")},
		}
		adopted := canonical.DeepCopy()
		adopted.Name = "user-data-np-1-legacy"
		adopted.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(cr, hyperv1.GroupVersion.WithKind("IgnitionPayload"))}
		g.Expect(seeded.Create(ctx, canonical)).To(Succeed())
		g.Expect(seeded.Create(ctx, adopted)).To(Succeed())

		decision, err := Reconcile(ctx, seeded, store, nodePool, hc, in)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(decision.SweepInFlight).To(BeTrue())
		g.Expect(decision.SweepCutoff.Equal(cutoff)).To(BeTrue(), "a converged re-copy must not move the cutoff")
	})

	t.Run("When a rollout input changes and the gate is open, it should write it under a pause: pause, ConfigMaps, then spec and unpause", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		previous := testNodePool("np-1")
		previous.Spec.Release.Image = "quay.io/openshift/release:4.22"
		nodePool := testNodePool("np-1")
		nodePool.Spec.Management.UpgradeType = hyperv1.UpgradeTypeInPlace
		in := baseInputs()
		seeded, store := seedConsumerCR(ctx, g, hc, previous, in, seedOpts{observedGeneration: 2})
		c := &writeRecorder{Client: seeded}

		// A release change plus a user-config change in the same pass.
		in.UserConfigs = userConfigs("u-v2")
		decision, err := Reconcile(ctx, c, store, nodePool, hc, in)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(decision.UserDataSecretName).To(BeEmpty(), "machines are not re-pointed until the generator processes the new spec")

		g.Expect(c.writes).ToNot(BeEmpty())
		g.Expect(c.writes[0]).To(Equal("IgnitionPayload"), "the pause is written before any ConfigMap: %v", c.writes)
		g.Expect(c.writes[len(c.writes)-1]).To(Equal("IgnitionPayload"), "the spec and unpause are written after every ConfigMap: %v", c.writes)
		g.Expect(c.writes[1 : len(c.writes)-1]).To(HaveEach("ConfigMap"))
		g.Expect(c.crPaused).To(Equal([]bool{true, false}), "the pause is set before the ConfigMaps and cleared only by the completing write")

		cr := getConsumerCR(ctx, g, c, hcpNS)
		g.Expect(cr.Spec.Reconciliation).To(Equal(hyperv1.IgnitionPayloadReconciliationActive))
		g.Expect(cr.Spec.ReleaseImage).To(Equal(nodePool.Spec.Release.Image))
		g.Expect(cr.Generation).To(Equal(int64(4)), "pause and unpause-with-spec each bump the generation once")
		g.Expect(configMapData(ctx, g, c, hcpNS, userConfigCopyName("np-1", "user-mc"))[configDataKey]).To(Equal("u-v2"))
		err = c.Get(ctx, client.ObjectKey{Namespace: hcpNS, Name: "token-np-1-cfg1"}, &corev1.Secret{})
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "compat Secret must not pair the new release with the previous payload")
	})

	t.Run("When the generator has not processed the latest spec, it should not write rollout inputs or re-point", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		nodePool := testNodePool("np-1")
		nodePool.Spec.Management.UpgradeType = hyperv1.UpgradeTypeInPlace
		in := baseInputs()
		seeded, store := seedConsumerCR(ctx, g, hc, nodePool, in, seedOpts{observedGeneration: 1})
		c := &writeRecorder{Client: seeded}

		in.UserConfigs = userConfigs("u-v2")
		decision, err := Reconcile(ctx, c, store, nodePool, hc, in)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(decision.UserDataSecretName).To(BeEmpty())
		g.Expect(c.writes).To(BeEmpty())
		g.Expect(configMapData(ctx, g, c, hcpNS, userConfigCopyName("np-1", "user-mc"))[configDataKey]).To(Equal("u"))
		err = c.Get(ctx, client.ObjectKey{Namespace: hcpNS, Name: "token-np-1-cfg1"}, &corev1.Secret{})
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	// A user makes a mistaken edit, then corrects it a few seconds later while the generator is still
	// rendering the mistake. The pool must roll once, straight to the correction: the generation with
	// the mistake is never returned for re-pointing.
	t.Run("When an edit is corrected before the machines adopt it, it should write the correction instead of re-pointing at the mistake", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		nodePool := testNodePool("np-1")
		in := baseInputs()
		seeded, store := seedConsumerCR(ctx, g, hc, nodePool, in, seedOpts{observedGeneration: 2})
		c := &writeRecorder{Client: seeded}
		returned := []string{}
		reconcile := func(in Inputs) {
			t.Helper()
			decision, err := Reconcile(ctx, c, store, nodePool, hc, in)
			g.Expect(err).ToNot(HaveOccurred())
			if decision.UserDataSecretName != "" {
				returned = append(returned, decision.UserDataSecretName)
			}
		}
		// commit simulates the generator committing generation gen for the CR's latest spec.
		commit := func(gen int64) {
			t.Helper()
			cr := getConsumerCR(ctx, g, c, hcpNS)
			name := fmt.Sprintf("np-1-%d", gen)
			cr.Status.Current = hyperv1.PayloadReference{ConfigHash: fmt.Sprintf("cfg%d", gen), RolloutHash: fmt.Sprintf("roll%d", gen), UserDataSecret: hyperv1.SecretReference{Name: name}, RolloutGeneration: gen}
			cr.Status.Conditions[0].ObservedGeneration = cr.Generation
			g.Expect(c.Status().Update(ctx, cr)).To(Succeed())
			g.Expect(store.Put(ctx, payloadstore.OwnerRef{Namespace: hcpNS, Name: "np-1"}, gen, fmt.Sprintf("cfg%d", gen), []byte("PAYLOAD"))).To(Succeed())
		}
		userCopy := userConfigCopyName("np-1", "user-mc")

		// Edit 1 (the mistake) is written under a pause.
		mistake := baseInputs()
		mistake.UserConfigs = userConfigs("u-mistake")
		reconcile(mistake)
		g.Expect(configMapData(ctx, g, c, hcpNS, userCopy)[configDataKey]).To(Equal("u-mistake"))

		// Edit 2 (the correction) arrives while the generator is still rendering the mistake: the
		// gate is closed, so it waits.
		fixed := baseInputs()
		fixed.UserConfigs = userConfigs("u-fixed")
		reconcile(fixed)
		g.Expect(configMapData(ctx, g, c, hcpNS, userCopy)[configDataKey]).To(Equal("u-mistake"))

		// The generator commits generation 2 with the mistake. The correction supersedes it: it is
		// written, and generation 2 is not returned for re-pointing.
		commit(2)
		reconcile(fixed)
		g.Expect(configMapData(ctx, g, c, hcpNS, userCopy)[configDataKey]).To(Equal("u-fixed"))
		g.Expect(getConsumerCR(ctx, g, c, hcpNS).Spec.Reconciliation).To(Equal(hyperv1.IgnitionPayloadReconciliationActive))

		// The generator commits generation 3 with the correction: that is the first and only
		// generation the machines are pointed at.
		commit(3)
		reconcile(fixed)
		g.Expect(returned).To(Equal([]string{"np-1-3"}), "the machines go straight from np-1-1 to the correction")
	})

	t.Run("When the inputs match status.current, it should return it for re-pointing", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		nodePool := testNodePool("np-1")
		in := baseInputs()
		seeded, store := seedConsumerCR(ctx, g, hc, nodePool, in, seedOpts{observedGeneration: 2})
		c := &writeRecorder{Client: seeded}

		decision, err := Reconcile(ctx, c, store, nodePool, hc, in)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(decision.UserDataSecretName).To(Equal("np-1-1"))
		g.Expect(c.writes).To(BeEmpty())
	})

	t.Run("When the generator failed on the latest spec, it should still write the fix", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		nodePool := testNodePool("np-1")
		in := baseInputs()
		seeded, store := seedConsumerCR(ctx, g, hc, nodePool, in, seedOpts{observedGeneration: 2, notGenerated: true})
		c := &writeRecorder{Client: seeded}

		in.UserConfigs = userConfigs("u-fixed")
		decision, err := Reconcile(ctx, c, store, nodePool, hc, in)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(decision.UserDataSecretName).To(BeEmpty(), "no re-point at a payload not generated for the latest spec")
		g.Expect(configMapData(ctx, g, c, hcpNS, userConfigCopyName("np-1", "user-mc"))[configDataKey]).To(Equal("u-fixed"))
		g.Expect(getConsumerCR(ctx, g, c, hcpNS).Spec.Reconciliation).To(Equal(hyperv1.IgnitionPayloadReconciliationActive))
	})

	t.Run("When a write pass was interrupted, it should complete it and unpause even though the generator has not processed the spec", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		nodePool := testNodePool("np-1")
		in := baseInputs()
		seeded, store := seedConsumerCR(ctx, g, hc, nodePool, in, seedOpts{observedGeneration: 1, paused: true})
		c := &writeRecorder{Client: seeded}

		decision, err := Reconcile(ctx, c, store, nodePool, hc, in)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(decision.UserDataSecretName).To(BeEmpty())
		g.Expect(getConsumerCR(ctx, g, c, hcpNS).Spec.Reconciliation).To(Equal(hyperv1.IgnitionPayloadReconciliationActive))
		g.Expect(c.writes).To(Equal([]string{"IgnitionPayload", "IgnitionPayload"}), "the ConfigMaps already landed; only the pause fence and the unpause are written")
	})

	// CodeRabbit (#10515): a cached CR can still show an earlier pass's pause after the live CR was
	// unpaused. The pass must not write rollout ConfigMaps to the unpaused CR.
	t.Run("When the cached CR shows a pause the live CR no longer has, it should write no rollout ConfigMap", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		nodePool := testNodePool("np-1")
		in := baseInputs()
		seeded, store := seedConsumerCR(ctx, g, hc, nodePool, in, seedOpts{observedGeneration: 2, paused: true})
		stale := getConsumerCR(ctx, g, seeded, hcpNS) // paused, at the pass's resourceVersion
		live := stale.DeepCopy()
		live.Spec.Reconciliation = hyperv1.IgnitionPayloadReconciliationActive // the pass completed
		g.Expect(seeded.Update(ctx, live)).To(Succeed())
		cached := staleCRClient{Client: seeded, stale: stale}

		before := configMapData(ctx, g, seeded, hcpNS, userConfigCopyName("np-1", in.UserConfigs[0].Name))
		in.UserConfigs = userConfigs("u-v2")
		_, err := Reconcile(ctx, cached, store, nodePool, hc, in)
		g.Expect(apierrors.IsConflict(err)).To(BeTrue(), "got %v", err)
		g.Expect(configMapData(ctx, g, seeded, hcpNS, userConfigCopyName("np-1", in.UserConfigs[0].Name))).To(Equal(before), "no rollout ConfigMap is written to the unpaused CR")
		g.Expect(getConsumerCR(ctx, g, seeded, hcpNS).Spec.Reconciliation).To(Equal(hyperv1.IgnitionPayloadReconciliationActive))
	})

	t.Run("When only the management config changes and the gate is closed, it should write it without touching the CR", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		nodePool := testNodePool("np-1")
		in := baseInputs()
		seeded, store := seedConsumerCR(ctx, g, hc, nodePool, in, seedOpts{observedGeneration: 1})
		c := &writeRecorder{Client: seeded}

		in.HAProxyRaw = "haproxy-raw-v2"
		_, err := Reconcile(ctx, c, store, nodePool, hc, in)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(c.writes).To(Equal([]string{"ConfigMap"}))
		g.Expect(configMapData(ctx, g, c, hcpNS, haproxyConfigMapName("np-1"))[configDataKey]).To(Equal("haproxy-raw-v2"))
	})

	t.Run("When the CR does not exist, it should create it paused, write its ConfigMaps, then unpause", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		nodePool := testNodePool("np-1")
		base := generationTrackingClient{fake.NewClientBuilder().WithScheme(api.Scheme).WithStatusSubresource(&hyperv1.IgnitionPayload{}).WithObjects(mirroredHCP(hc)).Build()}
		c := &writeRecorder{Client: base}

		decision, err := Reconcile(ctx, c, payloadstore.NewMemStore(), nodePool, hc, baseInputs())
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(decision.UserDataSecretName).To(BeEmpty(), "no userData Secret until the generator publishes status.current")
		// Create (paused), the management ConfigMaps, the write pass's pause fence (a no-op here), the
		// rollout ConfigMaps, then the unpause.
		g.Expect(c.writes[0]).To(Equal("IgnitionPayload"))
		fence := 1 + slices.Index(c.writes[1:], "IgnitionPayload")
		g.Expect(fence).To(BeNumerically(">", 1), "the management ConfigMaps are written between the create and the fence: %v", c.writes)
		g.Expect(c.writes[1:fence]).To(HaveEach("ConfigMap"))
		g.Expect(c.writes[len(c.writes)-1]).To(Equal("IgnitionPayload"))
		g.Expect(c.writes[fence+1 : len(c.writes)-1]).To(HaveEach("ConfigMap"))
		g.Expect(c.crPaused).To(Equal([]bool{true, true, false}), "the create and the fence are paused; only the completing write clears it")

		cr := getConsumerCR(ctx, g, c, hcpNS)
		g.Expect(cr.Spec.Reconciliation).To(Equal(hyperv1.IgnitionPayloadReconciliationActive))
		g.Expect(sets.New(cr.Finalizers...).Has(consumerFinalizer)).To(BeTrue())
		g.Expect(cr.Annotations[ntoAdoptedTuningInputHashAnnotation]).To(Equal("tuning-1"))
		for _, ref := range append(cr.Spec.RolloutConfigMaps, cr.Spec.ManagementConfigMaps...) {
			g.Expect(c.Get(ctx, client.ObjectKey{Namespace: hcpNS, Name: ref.Name}, &corev1.ConfigMap{})).To(Succeed(), "referenced ConfigMap %s exists", ref.Name)
		}
	})

	// The payload's global configuration comes from what the control plane derives from the
	// HostedControlPlane, so a rollout signal for a HostedCluster configuration the HostedControlPlane
	// does not carry yet must not be published; nothing is written until the copy lands.
	t.Run("When the HostedControlPlane does not carry the global configuration yet, it should write nothing", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		nodePool := testNodePool("np-1")
		edited := hc.DeepCopy()
		edited.Spec.Configuration = &hyperv1.ClusterConfiguration{Proxy: &configv1.ProxySpec{HTTPProxy: "http://proxy.example.com"}}
		lagging := mirroredHCP(hc) // still the configuration before the edit
		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithStatusSubresource(&hyperv1.IgnitionPayload{}).WithObjects(lagging).Build()

		_, err := Reconcile(ctx, c, payloadstore.NewMemStore(), nodePool, edited, baseInputs())
		g.Expect(errors.Is(err, ErrHostedControlPlaneConfigurationPending)).To(BeTrue(), "got %v", err)
		g.Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKey{Namespace: hcpNS, Name: "np-1"}, &hyperv1.IgnitionPayload{}))).To(BeTrue())
	})

	t.Run("When the global configuration changes, it should change the rollout inputs", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		nodePool := testNodePool("np-1")
		in := Inputs{ReleaseVersion: "4.23.0", HAProxyRaw: "h", MachineSetName: "np-1"}
		rolloutInputsFor := func(h *hyperv1.HostedCluster) string {
			c := fake.NewClientBuilder().WithScheme(api.Scheme).WithStatusSubresource(&hyperv1.IgnitionPayload{}).WithObjects(mirroredHCP(h)).Build()
			_, err := Reconcile(ctx, c, payloadstore.NewMemStore(), nodePool, h, in)
			g.Expect(err).ToNot(HaveOccurred())
			return getConsumerCR(ctx, g, c, hcpNS).Spec.AdditionalRolloutInputs
		}
		edited := hc.DeepCopy()
		edited.Spec.Configuration = &hyperv1.ClusterConfiguration{Proxy: &configv1.ProxySpec{HTTPProxy: "http://proxy.example.com"}}

		before, after := rolloutInputsFor(hc), rolloutInputsFor(edited)
		g.Expect(before).To(MatchRegexp(`^globalConfig=[0-9a-f]{64}$`))
		g.Expect(after).ToNot(Equal(before))
	})

	// setControlPlaneRelease moves the HostedControlPlane's desired release, as a control-plane
	// upgrade does.
	setControlPlaneRelease := func(ctx context.Context, g *WithT, c client.Client, release string) {
		hcp := mirroredHCP(hc)
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(hcp), hcp)).To(Succeed())
		hcp.Spec.ReleaseImage = release
		g.Expect(c.Update(ctx, hcp)).To(Succeed())
	}
	ntoRefs := func(ctx context.Context, g *WithT, c client.Client) []string {
		return refNames(referencedNTOCopies(getConsumerCR(ctx, g, c, hcpNS)))
	}
	reRendered := func(in Inputs, data string) Inputs {
		in.NTOConfigs = []corev1.ConfigMap{{ObjectMeta: in.NTOConfigs[0].ObjectMeta, Data: map[string]string{configDataKey: data}}}
		return in
	}

	t.Run("When only the control-plane release moved, it should defer the NTO re-render until the pool changes", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		nodePool := testNodePool("np-1")
		in := baseInputs()
		seeded, store := seedConsumerCR(ctx, g, hc, nodePool, in, seedOpts{observedGeneration: 2})
		setControlPlaneRelease(ctx, g, seeded, "quay.io/openshift/release:4.24")
		c := &writeRecorder{Client: seeded}
		original := ntoCopyName("np-1", in.NTOConfigs[0])

		in = reRendered(in, "n-rendered-by-4.24")
		_, err := Reconcile(ctx, c, store, nodePool, hc, in)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(c.writes).To(BeEmpty(), "a control-plane-only NTO re-render is not a rollout input")
		g.Expect(ntoRefs(ctx, g, c)).To(Equal([]string{original}))

		// The pool's own tuning change adopts the current NTO output, and the superseded copy goes.
		in.TuningInputHash = "tuning-2"
		_, err = Reconcile(ctx, c, store, nodePool, hc, in)
		g.Expect(err).ToNot(HaveOccurred())
		adopted := ntoCopyName("np-1", in.NTOConfigs[0])
		g.Expect(ntoRefs(ctx, g, c)).To(Equal([]string{adopted}))
		g.Expect(configMapData(ctx, g, c, hcpNS, adopted)[configDataKey]).To(Equal("n-rendered-by-4.24"))
		g.Expect(getConsumerCR(ctx, g, c, hcpNS).Annotations[ntoAdoptedControlPlaneReleaseAnnotation]).To(Equal("quay.io/openshift/release:4.24"))
		g.Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKey{Namespace: hcpNS, Name: original}, &corev1.ConfigMap{}))).To(BeTrue(), "the superseded copy is pruned")
	})

	// CodeRabbit (#10515): a pool edit during a control-plane upgrade takes NTO's current output, which
	// may predate the new release. The new NTO's later re-render must not roll the pool again.
	t.Run("When the pool rolls for another reason during control-plane skew, it should take the current NTO output without re-recording the release", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		nodePool := testNodePool("np-1")
		in := baseInputs()
		seeded, store := seedConsumerCR(ctx, g, hc, nodePool, in, seedOpts{observedGeneration: 2})
		setControlPlaneRelease(ctx, g, seeded, "quay.io/openshift/release:4.24")

		// The pool edit lands before the new NTO has re-rendered: NTO's output is still the old one.
		in.UserConfigs = userConfigs("u-v2")
		_, err := Reconcile(ctx, seeded, store, nodePool, hc, in)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(ntoRefs(ctx, g, seeded)).To(Equal([]string{ntoCopyName("np-1", in.NTOConfigs[0])}))
		g.Expect(getConsumerCR(ctx, g, seeded, hcpNS).Annotations[ntoAdoptedControlPlaneReleaseAnnotation]).To(Equal("quay.io/openshift/release:4.23"),
			"the release is not re-recorded, so the new NTO's re-render stays deferred")

		// The generator processes the new spec; then the new NTO re-renders. That is control-plane-only:
		// no write, no second rollout.
		cr := getConsumerCR(ctx, g, seeded, hcpNS)
		cr.Status.Conditions[0].ObservedGeneration = cr.Generation
		g.Expect(seeded.Status().Update(ctx, cr)).To(Succeed())
		c := &writeRecorder{Client: seeded}
		_, err = Reconcile(ctx, c, store, nodePool, hc, reRendered(in, "n-rendered-by-4.24"))
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(c.writes).To(BeEmpty(), "the new NTO's re-render does not roll the pool again")
	})

	// CodeRabbit (#10515): a repair that does not roll the pool must not take NTO's deferred output with
	// it, or the pool would roll for a control-plane-only change.
	for name, breakCR := range map[string]func(cr *hyperv1.IgnitionPayload){
		"the consumer finalizer is missing": func(cr *hyperv1.IgnitionPayload) {
			cr.Finalizers = nil
		},
		"the management ConfigMap references drifted": func(cr *hyperv1.IgnitionPayload) {
			cr.Spec.ManagementConfigMaps = []hyperv1.ConfigMapReference{{Name: "drifted"}}
		},
	} {
		t.Run(fmt.Sprintf("When %s during control-plane skew, it should repair it and keep the NTO re-render deferred", name), func(t *testing.T) {
			g := NewWithT(t)
			ctx := context.Background()
			nodePool := testNodePool("np-1")
			in := baseInputs()
			seeded, store := seedConsumerCR(ctx, g, hc, nodePool, in, seedOpts{observedGeneration: 2})
			setControlPlaneRelease(ctx, g, seeded, "quay.io/openshift/release:4.24")
			original := ntoCopyName("np-1", in.NTOConfigs[0])
			cr := getConsumerCR(ctx, g, seeded, hcpNS)
			breakCR(cr)
			g.Expect(seeded.Update(ctx, cr)).To(Succeed())
			// The generator has processed whatever spec the drift left.
			cr = getConsumerCR(ctx, g, seeded, hcpNS)
			cr.Status.Conditions[0].ObservedGeneration = cr.Generation
			g.Expect(seeded.Status().Update(ctx, cr)).To(Succeed())

			_, err := Reconcile(ctx, seeded, store, nodePool, hc, reRendered(in, "n-rendered-by-4.24"))
			g.Expect(err).ToNot(HaveOccurred())
			repaired := getConsumerCR(ctx, g, seeded, hcpNS)
			g.Expect(repaired.Finalizers).To(ContainElement(consumerFinalizer))
			g.Expect(refNames(repaired.Spec.ManagementConfigMaps)).ToNot(ContainElement("drifted"))
			g.Expect(ntoRefs(ctx, g, seeded)).To(Equal([]string{original}), "the deferred NTO re-render is not adopted")
			g.Expect(repaired.Annotations[ntoAdoptedControlPlaneReleaseAnnotation]).To(Equal("quay.io/openshift/release:4.23"))
		})
	}

	t.Run("When the tuning input changes during control-plane skew, it should adopt and record the new release", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		nodePool := testNodePool("np-1")
		in := baseInputs()
		seeded, store := seedConsumerCR(ctx, g, hc, nodePool, in, seedOpts{observedGeneration: 2})
		setControlPlaneRelease(ctx, g, seeded, "quay.io/openshift/release:4.24")

		in.TuningInputHash = "tuning-2"
		_, err := Reconcile(ctx, seeded, store, nodePool, hc, in)
		g.Expect(err).ToNot(HaveOccurred())
		cr := getConsumerCR(ctx, g, seeded, hcpNS)
		g.Expect(cr.Annotations[ntoAdoptedControlPlaneReleaseAnnotation]).To(Equal("quay.io/openshift/release:4.24"),
			"a tuning change records the release, so NTO's output for it is tracked when it arrives")
		g.Expect(cr.Annotations[ntoAdoptedTuningInputHashAnnotation]).To(Equal("tuning-2"))
	})

	t.Run("When NTO output appears after the pool's nodes join, it should track it", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		nodePool := testNodePool("np-1")
		in := baseInputs()
		in.NTOConfigs = nil // no kernel arguments computed yet
		seeded, store := seedConsumerCR(ctx, g, hc, nodePool, in, seedOpts{observedGeneration: 2})
		g.Expect(ntoRefs(ctx, g, seeded)).To(BeEmpty())

		in.NTOConfigs = baseInputs().NTOConfigs
		_, err := Reconcile(ctx, seeded, store, nodePool, hc, in)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(ntoRefs(ctx, g, seeded)).To(Equal([]string{ntoCopyName("np-1", in.NTOConfigs[0])}))
	})

	// CodeRabbit (#10515): a pass that created references to NTO copies was interrupted before writing
	// them, and the control-plane release moved before the retry. The retry must not unpause over
	// missing copies.
	t.Run("When an interrupted pass left references to unwritten copies and the control-plane release moved, it should adopt and write them", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		nodePool := testNodePool("np-1")
		in := baseInputs()
		seeded, store := seedConsumerCR(ctx, g, hc, nodePool, in, seedOpts{observedGeneration: 1, paused: true})
		g.Expect(seeded.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: hcpNS, Name: ntoCopyName("np-1", in.NTOConfigs[0])}})).To(Succeed())
		setControlPlaneRelease(ctx, g, seeded, "quay.io/openshift/release:4.24")

		in = reRendered(in, "n-rendered-by-4.24")
		_, err := Reconcile(ctx, seeded, store, nodePool, hc, in)
		g.Expect(err).ToNot(HaveOccurred())
		cr := getConsumerCR(ctx, g, seeded, hcpNS)
		g.Expect(cr.Spec.Reconciliation).To(Equal(hyperv1.IgnitionPayloadReconciliationActive))
		for _, ref := range cr.Spec.RolloutConfigMaps {
			g.Expect(seeded.Get(ctx, client.ObjectKey{Namespace: hcpNS, Name: ref.Name}, &corev1.ConfigMap{})).To(Succeed(), "referenced ConfigMap %s exists", ref.Name)
		}
		g.Expect(ntoRefs(ctx, g, seeded)).To(Equal([]string{ntoCopyName("np-1", in.NTOConfigs[0])}))
	})

	// CodeRabbit (#10515): a tracking pass wrote some new NTO copies and was interrupted, and the
	// control-plane release moved before the retry. The retry must not unpause over a mixed set.
	t.Run("When an interrupted tracking pass wrote new copies and the control-plane release moved, it should keep the complete referenced set", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		nodePool := testNodePool("np-1")
		in := baseInputs()
		seeded, store := seedConsumerCR(ctx, g, hc, nodePool, in, seedOpts{observedGeneration: 1, paused: true})
		original := ntoCopyName("np-1", in.NTOConfigs[0])
		// The interrupted pass had created the copy of NTO's newer output, but never switched the spec.
		tracked := reRendered(in, "n2")
		cr := getConsumerCR(ctx, g, seeded, hcpNS)
		g.Expect(writeConfigMaps(ctx, seeded, hcpNS, cr, liveNTOCopies("np-1", tracked.NTOConfigs).writes, true)).To(Succeed())
		setControlPlaneRelease(ctx, g, seeded, "quay.io/openshift/release:4.24")

		_, err := Reconcile(ctx, seeded, store, nodePool, hc, reRendered(in, "n-rendered-by-4.24"))
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(getConsumerCR(ctx, g, seeded, hcpNS).Spec.Reconciliation).To(Equal(hyperv1.IgnitionPayloadReconciliationActive))
		g.Expect(ntoRefs(ctx, g, seeded)).To(Equal([]string{original}), "the complete, previously adopted set is kept")
		g.Expect(configMapData(ctx, g, seeded, hcpNS, original)[configDataKey]).To(Equal("n"))
		g.Expect(apierrors.IsNotFound(seeded.Get(ctx, client.ObjectKey{Namespace: hcpNS, Name: ntoCopyName("np-1", tracked.NTOConfigs[0])}, &corev1.ConfigMap{}))).To(BeTrue(), "the orphaned copy is pruned")
	})

	t.Run("When a superseded NTO copy is left behind, the next write pass should prune it", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		nodePool := testNodePool("np-1")
		in := baseInputs()
		seeded, store := seedConsumerCR(ctx, g, hc, nodePool, in, seedOpts{observedGeneration: 2})
		cr := getConsumerCR(ctx, g, seeded, hcpNS)
		leftover := liveNTOCopies("np-1", reRendered(in, "stale").NTOConfigs)
		g.Expect(writeConfigMaps(ctx, seeded, hcpNS, cr, leftover.writes, true)).To(Succeed())

		// A steady-state pass hands back the ready payload and leaves cleanup to a write pass.
		decision, err := Reconcile(ctx, seeded, store, nodePool, hc, in)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(decision.UserDataSecretName).To(Equal("np-1-1"))
		g.Expect(seeded.Get(ctx, client.ObjectKey{Namespace: hcpNS, Name: leftover.refs[0].Name}, &corev1.ConfigMap{})).To(Succeed())

		in.UserConfigs = userConfigs("u-v2")
		_, err = Reconcile(ctx, seeded, store, nodePool, hc, in)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(apierrors.IsNotFound(seeded.Get(ctx, client.ObjectKey{Namespace: hcpNS, Name: leftover.refs[0].Name}, &corev1.ConfigMap{}))).To(BeTrue())
		g.Expect(seeded.Get(ctx, client.ObjectKey{Namespace: hcpNS, Name: ntoCopyName("np-1", in.NTOConfigs[0])}, &corev1.ConfigMap{})).To(Succeed())
	})

	// CodeRabbit (#10515): cleanup of a copy nothing references must not hold back the pass.
	t.Run("When a superseded NTO copy cannot be deleted, the write pass should still complete", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		nodePool := testNodePool("np-1")
		in := baseInputs()
		seeded, store := seedConsumerCR(ctx, g, hc, nodePool, in, seedOpts{observedGeneration: 2})
		cr := getConsumerCR(ctx, g, seeded, hcpNS)
		leftover := liveNTOCopies("np-1", reRendered(in, "stale").NTOConfigs)
		g.Expect(writeConfigMaps(ctx, seeded, hcpNS, cr, leftover.writes, true)).To(Succeed())
		c := deleteFailingClient{Client: seeded}

		in.UserConfigs = userConfigs("u-v2")
		_, err := Reconcile(ctx, c, store, nodePool, hc, in)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(getConsumerCR(ctx, g, seeded, hcpNS).Spec.Reconciliation).To(Equal(hyperv1.IgnitionPayloadReconciliationActive), "the pass completed")
		g.Expect(seeded.Get(ctx, client.ObjectKey{Namespace: hcpNS, Name: leftover.refs[0].Name}, &corev1.ConfigMap{})).To(Succeed(), "the copy is left for a later pass")
	})

	// jparrill (#10515): a cached CR can lag the pass that switched the references from copy A to B.
	// If a control-plane upgrade then starts, a pass on the stale CR defers NTO output and keeps A
	// (still present because that pass's prune failed); it must not delete B, which the live spec
	// references.
	t.Run("When a stale cached CR references a superseded copy during control-plane skew, it should not delete the live copy", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()
		nodePool := testNodePool("np-1")
		in := baseInputs()
		seeded, store := seedConsumerCR(ctx, g, hc, nodePool, in, seedOpts{observedGeneration: 2})
		stale := getConsumerCR(ctx, g, seeded, hcpNS) // references copy A

		// A tracking pass switches the live spec to copy B of NTO's new output; its prune of copy A
		// fails, so A is still there.
		tracked := reRendered(in, "n-v2")
		_, err := Reconcile(ctx, deleteFailingClient{Client: seeded}, store, nodePool, hc, tracked)
		g.Expect(err).ToNot(HaveOccurred())
		copyB := ntoCopyName("np-1", tracked.NTOConfigs[0])
		g.Expect(ntoRefs(ctx, g, seeded)).To(Equal([]string{copyB}))

		// The control-plane upgrade starts before the cache sees that pass.
		setControlPlaneRelease(ctx, g, seeded, "quay.io/openshift/release:4.24")
		_, err = Reconcile(ctx, staleCRClient{Client: seeded, stale: stale}, store, nodePool, hc, tracked)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(seeded.Get(ctx, client.ObjectKey{Namespace: hcpNS, Name: copyB}, &corev1.ConfigMap{})).To(Succeed(), "the copy the live spec references survives")
	})
}

// deleteFailingClient fails every Delete.
type deleteFailingClient struct {
	client.Client
}

func (deleteFailingClient) Delete(context.Context, client.Object, ...client.DeleteOption) error {
	return errors.New("delete refused")
}

func TestRemoveConsumerFinalizer(t *testing.T) {
	ctx := context.Background()
	hcpNS := "clusters-hc"

	t.Run("removes only the consumer finalizer", func(t *testing.T) {
		g := NewWithT(t)
		cr := &hyperv1.IgnitionPayload{
			ObjectMeta: metav1.ObjectMeta{Name: "np-1", Namespace: hcpNS, Finalizers: []string{consumerFinalizer, "other/keep"}},
			Spec:       hyperv1.IgnitionPayloadSpec{ReleaseImage: "img", PullSecret: hyperv1.SecretReference{Name: "ps"}},
		}
		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(cr).Build()

		g.Expect(RemoveConsumerFinalizer(ctx, c, hcpNS, "np-1")).To(Succeed())

		// The consumer finalizer is removed; other controllers' finalizers are left intact so their own
		// cleanup can still run.
		fetched := &hyperv1.IgnitionPayload{}
		g.Expect(c.Get(ctx, client.ObjectKey{Namespace: hcpNS, Name: "np-1"}, fetched)).To(Succeed())
		g.Expect(sets.New(fetched.Finalizers...).Has(consumerFinalizer)).To(BeFalse())
		g.Expect(sets.New(fetched.Finalizers...).Has("other/keep")).To(BeTrue())

		// Absent CR is a no-op.
		g.Expect(RemoveConsumerFinalizer(ctx, c, hcpNS, "missing")).To(Succeed())
	})

	t.Run("a missing kind is a no-op", func(t *testing.T) {
		g := NewWithT(t)
		// The IgnitionPayload CRD ships gated by the TechPreviewNoUpgrade feature set, so a
		// Default installation never has the kind: the REST mapping fails with a no-match error
		// that IsNotFound does not match, and surfacing it would wedge NodePool deletion.
		c := fake.NewClientBuilder().WithScheme(api.Scheme).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					return &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "hypershift.openshift.io", Kind: "IgnitionPayload"}, SearchedVersions: []string{"v1beta1"}}
				},
			}).Build()

		g.Expect(RemoveConsumerFinalizer(ctx, c, hcpNS, "np-1")).To(Succeed())
	})

	// A finalizer another controller adds between the consumer's read and its patch must survive: the
	// patch conflicts instead of overwriting the list.
	t.Run("keeps a finalizer added concurrently", func(t *testing.T) {
		g := NewWithT(t)
		const generatorFinalizer = "hypershift.openshift.io/ignition-payload-store-cleanup"
		cr := &hyperv1.IgnitionPayload{
			ObjectMeta: metav1.ObjectMeta{Name: "np-1", Namespace: hcpNS, Finalizers: []string{consumerFinalizer}},
			Spec:       hyperv1.IgnitionPayloadSpec{ReleaseImage: "img", PullSecret: hyperv1.SecretReference{Name: "ps"}},
		}
		raced := false
		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(cr).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if !raced {
						raced = true
						concurrent := &hyperv1.IgnitionPayload{}
						if err := cl.Get(ctx, client.ObjectKeyFromObject(obj), concurrent); err != nil {
							return err
						}
						concurrent.Finalizers = append(concurrent.Finalizers, generatorFinalizer)
						if err := cl.Update(ctx, concurrent); err != nil {
							return err
						}
					}
					return cl.Patch(ctx, obj, patch, opts...)
				},
			}).Build()

		err := RemoveConsumerFinalizer(ctx, c, hcpNS, "np-1")
		g.Expect(apierrors.IsConflict(err)).To(BeTrue(), "expected a conflict, got %v", err)

		fetched := &hyperv1.IgnitionPayload{}
		g.Expect(c.Get(ctx, client.ObjectKey{Namespace: hcpNS, Name: "np-1"}, fetched)).To(Succeed())
		g.Expect(fetched.Finalizers).To(ContainElement(generatorFinalizer))

		// The retry re-reads and removes only the consumer finalizer.
		g.Expect(RemoveConsumerFinalizer(ctx, c, hcpNS, "np-1")).To(Succeed())
		g.Expect(c.Get(ctx, client.ObjectKey{Namespace: hcpNS, Name: "np-1"}, fetched)).To(Succeed())
		g.Expect(fetched.Finalizers).To(Equal([]string{generatorFinalizer}))
	})
}

func TestPreviousGenerationDrained(t *testing.T) {
	ctx := context.Background()
	const ns, np, current = "hcp", "np-1", "np-1-2"

	// md builds a Replace MachineDeployment pointed at dataSecret with the given rollout counts.
	// upToDateReplicas is always 0: CAPI >= 1.14 leaves the counter there for HyperShift pools (it
	// compares the kubelet version against the OCP release version), and the drain check must not
	// consult it. See https://github.com/kubernetes-sigs/cluster-api/issues/14086.
	md := func(dataSecret string, gen, observed int64, replicas, available int32) *capiv1.MachineDeployment {
		return &capiv1.MachineDeployment{
			ObjectMeta: metav1.ObjectMeta{Name: np, Namespace: ns, Generation: gen},
			Spec: capiv1.MachineDeploymentSpec{
				Replicas: ptr.To[int32](2),
				Template: capiv1.MachineTemplateSpec{Spec: capiv1.MachineSpec{
					Bootstrap: capiv1.Bootstrap{DataSecretName: ptr.To(dataSecret)},
				}},
			},
			Status: capiv1.MachineDeploymentStatus{
				ObservedGeneration: observed,
				Replicas:           ptr.To(replicas),
				UpToDateReplicas:   ptr.To[int32](0),
				AvailableReplicas:  ptr.To(available),
			},
		}
	}
	// ms builds a MachineSet of the NodePool's MachineDeployment running replicas Machines on
	// dataSecret's userdata.
	ms := func(name, dataSecret string, replicas, available int32) *capiv1.MachineSet {
		return &capiv1.MachineSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: ns,
				Labels:    map[string]string{capiv1.MachineDeploymentNameLabel: np},
			},
			Spec: capiv1.MachineSetSpec{
				Template: capiv1.MachineTemplateSpec{Spec: capiv1.MachineSpec{
					Bootstrap: capiv1.Bootstrap{DataSecretName: ptr.To(dataSecret)},
				}},
			},
			Status: capiv1.MachineSetStatus{
				Replicas:          ptr.To(replicas),
				AvailableReplicas: ptr.To(available),
			},
		}
	}
	check := func(objs []client.Object, upgradeType hyperv1.UpgradeType) (bool, error) {
		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objs...).Build()
		return previousGenerationDrained(ctx, c, ns, np, upgradeType, current)
	}

	t.Run("Replace fully rolled out onto current, it should be drained", func(t *testing.T) {
		g := NewWithT(t)
		drained, err := check([]client.Object{
			md(current, 1, 1, 2, 2),
			ms("np-current", current, 2, 2),
			ms("np-previous", "np-1-1", 0, 0),
		}, hyperv1.UpgradeTypeReplace)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(drained).To(BeTrue())
	})
	t.Run("Replace drained with an empty historical set on the current userdata (infrastructure roll), it should be drained", func(t *testing.T) {
		g := NewWithT(t)
		drained, err := check([]client.Object{
			md(current, 1, 1, 2, 2),
			ms("np-current", current, 2, 2),
			ms("np-current-old", current, 0, 0),
			ms("np-previous", "np-1-1", 0, 0),
		}, hyperv1.UpgradeTypeReplace)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(drained).To(BeTrue())
	})
	t.Run("Replace old MachineSet still running Machines, it should not be drained", func(t *testing.T) {
		g := NewWithT(t)
		drained, err := check([]client.Object{
			md(current, 1, 1, 2, 2),
			ms("np-current", current, 2, 2),
			ms("np-previous", "np-1-1", 1, 1),
		}, hyperv1.UpgradeTypeReplace)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(drained).To(BeFalse())
	})
	t.Run("Replace current MachineSet not fully rolled out, it should not be drained", func(t *testing.T) {
		g := NewWithT(t)
		drained, err := check([]client.Object{
			md(current, 1, 1, 2, 2),
			ms("np-current", current, 2, 1),
			ms("np-previous", "np-1-1", 0, 0),
		}, hyperv1.UpgradeTypeReplace)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(drained).To(BeFalse())
	})
	t.Run("Replace status lagging spec generation, it should not be drained", func(t *testing.T) {
		g := NewWithT(t)
		drained, err := check([]client.Object{
			md(current, 2, 1, 2, 2),
			ms("np-current", current, 2, 2),
		}, hyperv1.UpgradeTypeReplace)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(drained).To(BeFalse())
	})
	t.Run("Replace MD still on previous userdata, it should not be drained", func(t *testing.T) {
		g := NewWithT(t)
		drained, err := check([]client.Object{
			md("np-1-1", 1, 1, 2, 2),
			ms("np-previous", "np-1-1", 2, 2),
		}, hyperv1.UpgradeTypeReplace)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(drained).To(BeFalse())
	})
	t.Run("Replace MD absent, it should not be drained", func(t *testing.T) {
		g := NewWithT(t)
		drained, err := check(nil, hyperv1.UpgradeTypeReplace)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(drained).To(BeFalse())
	})
	t.Run("InPlace is out of scope, it should not be drained", func(t *testing.T) {
		g := NewWithT(t)
		drained, err := check([]client.Object{
			md(current, 1, 1, 2, 2),
			ms("np-current", current, 2, 2),
		}, hyperv1.UpgradeTypeInPlace)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(drained).To(BeFalse())
	})
}
