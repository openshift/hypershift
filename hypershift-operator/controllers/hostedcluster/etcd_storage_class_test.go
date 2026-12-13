package hostedcluster

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/api/util/ipnet"
	"github.com/openshift/hypershift/support/api"
	fakecapabilities "github.com/openshift/hypershift/support/capabilities/fake"
	"github.com/openshift/hypershift/support/releaseinfo"
	"github.com/openshift/hypershift/support/releaseinfo/testutils"
	"github.com/openshift/hypershift/support/thirdparty/library-go/pkg/image/dockerv1client"
	"github.com/openshift/hypershift/support/upsert"
	"github.com/openshift/hypershift/support/util/fakeimagemetadataprovider"

	configv1 "github.com/openshift/api/config/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"

	ctrl "sigs.k8s.io/controller-runtime"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"go.uber.org/mock/gomock"
)

// etcdStorageSpec returns a managed etcd spec with the given main StorageClass ("" for none) and
// PersistentVolume shards whose StorageClass overrides are given as name=class pairs.
func etcdStorageSpec(class string, shardClasses ...string) *hyperv1.ManagedEtcdSpec {
	managed := &hyperv1.ManagedEtcdSpec{Storage: hyperv1.ManagedEtcdStorageSpec{
		Type:             hyperv1.PersistentVolumeEtcdStorage,
		PersistentVolume: &hyperv1.PersistentVolumeEtcdStorageSpec{Size: ptr.To(hyperv1.DefaultPersistentVolumeEtcdStorageSize.DeepCopy())},
	}}
	if class != "" {
		managed.Storage.PersistentVolume.StorageClassName = ptr.To(class)
	}
	for i := 0; i+1 < len(shardClasses); i += 2 {
		managed.Shards = append(managed.Shards, hyperv1.ManagedEtcdShardSpec{
			Name:     shardClasses[i],
			Replicas: 3,
			Storage: hyperv1.ManagedEtcdShardStorageSpec{
				Type:             hyperv1.PersistentVolumeEtcdShardStorage,
				PersistentVolume: hyperv1.ManagedEtcdShardPersistentVolumeSpec{StorageClassName: shardClasses[i+1]},
			},
		})
	}
	return managed
}

func etcdStorageClassHostedCluster(managed *hyperv1.ManagedEtcdSpec) *hyperv1.HostedCluster {
	return &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: "clusters", Name: "example", Generation: 2},
		Spec:       hyperv1.HostedClusterSpec{Etcd: hyperv1.EtcdSpec{ManagementType: hyperv1.Managed, Managed: managed}},
	}
}

func etcdStorageClassHostedControlPlane(managed *hyperv1.ManagedEtcdSpec) *hyperv1.HostedControlPlane {
	return &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{Namespace: "clusters-example", Name: "example", Generation: 4},
		Spec:       hyperv1.HostedControlPlaneSpec{Etcd: hyperv1.EtcdSpec{ManagementType: hyperv1.Managed, Managed: managed}},
	}
}

func TestEtcdStorageClasses(t *testing.T) {
	t.Parallel()
	emptyDir := etcdStorageSpec("fast")
	emptyDir.Shards = []hyperv1.ManagedEtcdShardSpec{{Name: "events", Storage: hyperv1.ManagedEtcdShardStorageSpec{Type: hyperv1.EmptyDirEtcdShardStorage}}}
	noPV := etcdStorageSpec("")
	noPV.Storage.PersistentVolume = nil
	testCases := []struct {
		name     string
		managed  *hyperv1.ManagedEtcdSpec
		expected map[string]string
	}{
		{name: "When no StorageClass is set, it should report the default one", managed: etcdStorageSpec(""), expected: map[string]string{"": ""}},
		{name: "When persistentVolume is not set, it should report the default one", managed: noPV, expected: map[string]string{"": ""}},
		{name: "When shards override the StorageClass, it should report each override", managed: etcdStorageSpec("fast", "leases", "faster", "events", ""),
			expected: map[string]string{"": "fast", "leases": "faster", "events": ""}},
		{name: "When a shard uses EmptyDir, it should leave it out", managed: emptyDir, expected: map[string]string{"": "fast"}},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(etcdStorageClasses(tc.managed)).To(Equal(tc.expected))
		})
	}
}

func TestPendingEtcdStorageClasses(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name      string
		requested *hyperv1.ManagedEtcdSpec
		effective *hyperv1.ManagedEtcdSpec
		noHCP     bool
		expected  []string
	}{
		{name: "When the StorageClasses match, it should report nothing", requested: etcdStorageSpec("fast", "leases", "faster"), effective: etcdStorageSpec("fast", "leases", "faster")},
		{name: "When the main StorageClass changes, it should report the new one", requested: etcdStorageSpec("faster"), effective: etcdStorageSpec("fast"), expected: []string{"faster"}},
		{name: "When a StorageClass is added, it should report it", requested: etcdStorageSpec("fast"), effective: etcdStorageSpec(""), expected: []string{"fast"}},
		{name: "When a StorageClass is removed, it should report nothing", requested: etcdStorageSpec(""), effective: etcdStorageSpec("fast")},
		{name: "When several StorageClasses change, it should report each once, sorted", requested: etcdStorageSpec("zeta", "leases", "alpha", "events", "zeta"),
			effective: etcdStorageSpec("fast", "leases", "fast", "events", ""), expected: []string{"alpha", "zeta"}},
		{name: "When a shard is new, it should report nothing", requested: etcdStorageSpec("fast", "leases", "faster"), effective: etcdStorageSpec("fast")},
		{name: "When there is no HostedControlPlane yet, it should report nothing", requested: etcdStorageSpec("faster"), noHCP: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			var hcp *hyperv1.HostedControlPlane
			if !tc.noHCP {
				hcp = etcdStorageClassHostedControlPlane(tc.effective)
			}
			g.Expect(pendingEtcdStorageClasses(etcdStorageClassHostedCluster(tc.requested), hcp)).To(Equal(tc.expected))
		})
	}
}

func TestPreserveEtcdStorageClass(t *testing.T) {
	t.Parallel()
	noPV := etcdStorageSpec("")
	noPV.Storage.PersistentVolume = nil
	testCases := []struct {
		name     string
		existing *hyperv1.ManagedEtcdSpec
		desired  *hyperv1.ManagedEtcdSpec
		allowed  bool
		expected *hyperv1.ManagedEtcdSpec
	}{
		{name: "When the HostedControlPlane is new, it should keep the requested StorageClass", desired: etcdStorageSpec("faster"), expected: etcdStorageSpec("faster")},
		{name: "When a change is allowed, it should apply it", existing: etcdStorageSpec("fast", "leases", "fast"), desired: etcdStorageSpec("faster", "leases", "faster"),
			allowed: true, expected: etcdStorageSpec("faster", "leases", "faster")},
		{name: "When a change is not allowed, it should keep the current StorageClasses", existing: etcdStorageSpec("fast", "leases", "fast"), desired: etcdStorageSpec("faster", "leases", "faster"),
			expected: etcdStorageSpec("fast", "leases", "fast")},
		{name: "When adding a StorageClass is not allowed, it should keep none", existing: etcdStorageSpec(""), desired: etcdStorageSpec("fast"), expected: etcdStorageSpec("")},
		{name: "When persistentVolume is added with a StorageClass that is not allowed, it should drop the StorageClass", existing: noPV, desired: etcdStorageSpec("fast"), expected: etcdStorageSpec("")},
		{name: "When a StorageClass is removed, it should keep the current one even if changes are allowed", existing: etcdStorageSpec("fast", "leases", "fast"), desired: etcdStorageSpec("", "leases", ""),
			allowed: true, expected: etcdStorageSpec("fast", "leases", "fast")},
		{name: "When a shard is new, it should keep its requested StorageClass", existing: etcdStorageSpec("fast"), desired: etcdStorageSpec("fast", "leases", "faster"),
			expected: etcdStorageSpec("fast", "leases", "faster")},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			preserveEtcdStorageClass(tc.existing, tc.desired, tc.allowed)
			g.Expect(tc.desired).To(Equal(tc.expected))
		})
	}
}

func TestHostedClusterReconciler_MissingStorageClasses(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name      string
		getError  error
		expected  []string
		expectErr bool
	}{
		{name: "When some StorageClasses do not exist, it should return them", expected: []string{"missing"}},
		{name: "When a StorageClass cannot be read, it should return the error", getError: fmt.Errorf("injected"), expectErr: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "fast"}}).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c crclient.WithWatch, key crclient.ObjectKey, obj crclient.Object, opts ...crclient.GetOption) error {
						if tc.getError != nil {
							return tc.getError
						}
						return c.Get(ctx, key, obj, opts...)
					},
				}).Build()
			r := &HostedClusterReconciler{Client: c, APIReader: c}
			missing, err := r.missingStorageClasses(t.Context(), []string{"fast", "missing"})
			if tc.expectErr {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(missing).To(Equal(tc.expected))
		})
	}
}

func TestHostedClusterReconciler_EtcdStorageClassChangeAllowed(t *testing.T) {
	t.Parallel()
	const (
		namespace = "clusters-example"
		image     = "quay.io/hypershift/control-plane-operator:4.21"
	)
	testCases := []struct {
		name            string
		requested       string
		gateDisabled    bool
		cpoUnsupported  bool
		noDeployment    bool
		noStorageClass  bool
		readError       error
		rolloutError    error
		expectErr       bool
		expectedAllowed bool
		expectedRecheck *time.Duration
		expectedStatus  metav1.ConditionStatus
		expectedReason  string
	}{
		{name: "When nothing is pending, it should not allow a change or set the condition", requested: "fast"},
		{name: "When everything is ready, it should allow the change and report Migrating over the earlier condition", requested: "faster", expectedAllowed: true,
			expectedReason: hyperv1.EtcdStorageClassMigratingReason},
		{name: "When the feature gate is disabled, it should hold the StorageClass", requested: "faster", gateDisabled: true,
			expectedReason: hyperv1.EtcdStorageClassMigrationDisabledReason},
		{name: "When the control plane operator does not support migration, it should hold the StorageClass", requested: "faster", cpoUnsupported: true,
			expectedReason: hyperv1.UnsupportedControlPlaneOperatorReason},
		{name: "When the control plane operator has not rolled out, it should hold the StorageClass and recheck", requested: "faster", noDeployment: true,
			expectedRecheck: ptr.To(controlPlaneOperatorRolloutRecheck), expectedReason: hyperv1.EtcdStorageClassMigratingReason},
		{name: "When the StorageClass does not exist, it should hold it and recheck", requested: "faster", noStorageClass: true,
			expectedRecheck: ptr.To(etcdStorageClassRecheck), expectedReason: hyperv1.EtcdStorageClassMigrationBlockedReason},
		{name: "When the StorageClass cannot be read, it should hold it, report Unknown over the earlier True, return the error and recheck", requested: "faster",
			readError: fmt.Errorf("injected"), expectErr: true, expectedRecheck: ptr.To(etcdStorageClassRecheck),
			expectedStatus: metav1.ConditionUnknown, expectedReason: hyperv1.StatusUnknownReason},
		{name: "When the control plane operator rollout cannot be read, it should hold the StorageClass, report Unknown over the earlier True, return the error and recheck", requested: "faster",
			rolloutError: fmt.Errorf("injected"), expectErr: true, expectedRecheck: ptr.To(etcdStorageClassRecheck),
			expectedStatus: metav1.ConditionUnknown, expectedReason: hyperv1.StatusUnknownReason},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			hc := etcdStorageClassHostedCluster(etcdStorageSpec(tc.requested))
			// The previous request finished.
			hc.Status.Conditions = []metav1.Condition{{Type: string(hyperv1.EtcdStorageClassUpToDate), Status: metav1.ConditionTrue,
				Reason: hyperv1.AsExpectedReason, Message: hyperv1.AllIsWellMessage, LastTransitionTime: metav1.Now()}}
			hcp := etcdStorageClassHostedControlPlane(etcdStorageSpec("fast"))
			objects := []crclient.Object{hc.DeepCopy()}
			if !tc.noDeployment {
				objects = append(objects, rolledOutCPODeployment(namespace, image))
			}
			if !tc.noStorageClass {
				objects = append(objects, &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: tc.requested}})
			}
			c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objects...).WithStatusSubresource(&hyperv1.HostedCluster{}).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c crclient.WithWatch, key crclient.ObjectKey, obj crclient.Object, opts ...crclient.GetOption) error {
						if _, ok := obj.(*storagev1.StorageClass); ok && tc.readError != nil {
							return tc.readError
						}
						if _, ok := obj.(*appsv1.Deployment); ok && tc.rolloutError != nil {
							return tc.rolloutError
						}
						return c.Get(ctx, key, obj, opts...)
					},
				}).Build()
			r := &HostedClusterReconciler{Client: c, APIReader: c, EnableEtcdStorageClassMigration: !tc.gateDisabled}
			// The optimistic lock needs the resource version the client assigned.
			g.Expect(c.Get(t.Context(), crclient.ObjectKeyFromObject(hc), hc)).To(Succeed())

			allowed, recheck, err := r.etcdStorageClassChangeAllowed(t.Context(), hc, hcp, namespace, image, !tc.cpoUnsupported)
			g.Expect(err != nil).To(Equal(tc.expectErr))
			g.Expect(allowed).To(Equal(tc.expectedAllowed))
			g.Expect(recheck).To(Equal(tc.expectedRecheck))

			persisted := &hyperv1.HostedCluster{}
			g.Expect(c.Get(t.Context(), crclient.ObjectKeyFromObject(hc), persisted)).To(Succeed())
			condition := meta.FindStatusCondition(persisted.Status.Conditions, string(hyperv1.EtcdStorageClassUpToDate))
			g.Expect(condition).ToNot(BeNil())
			if tc.expectedReason == "" {
				// Left alone: nothing is pending.
				g.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
				return
			}
			expectedStatus := tc.expectedStatus
			if expectedStatus == "" {
				expectedStatus = metav1.ConditionFalse
			}
			g.Expect(condition.Status).To(Equal(expectedStatus))
			g.Expect(condition.Reason).To(Equal(tc.expectedReason))
			g.Expect(condition.Message).To(ContainSubstring("faster"))
		})
	}
}

func TestEtcdStorageClassHoldState_Condition(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name            string
		state           etcdStorageClassHoldState
		expectedReason  string
		expectedMessage string
	}{
		{name: "When the gate is disabled, it should report FeatureGateDisabled first", state: etcdStorageClassHoldState{missing: []string{"faster"}},
			expectedReason: hyperv1.EtcdStorageClassMigrationDisabledReason, expectedMessage: "feature gate is not enabled"},
		{name: "When the control plane operator does not support migration, it should report UnsupportedControlPlaneOperator", state: etcdStorageClassHoldState{gateEnabled: true},
			expectedReason: hyperv1.UnsupportedControlPlaneOperatorReason, expectedMessage: "does not support etcd StorageClass migration"},
		{name: "When the StorageClass is missing, it should report MigrationBlocked", state: etcdStorageClassHoldState{gateEnabled: true, cpoSupports: true, cpoRolledOut: true, missing: []string{"faster"}},
			expectedReason: hyperv1.EtcdStorageClassMigrationBlockedReason, expectedMessage: "StorageClass faster does not exist"},
		{name: "When the control plane operator is rolling out, it should report Migrating", state: etcdStorageClassHoldState{gateEnabled: true, cpoSupports: true},
			expectedReason: hyperv1.EtcdStorageClassMigratingReason, expectedMessage: "waits for the control plane operator rollout"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			hc := etcdStorageClassHostedCluster(etcdStorageSpec("faster"))
			condition := tc.state.condition(hc, []string{"faster"})
			g.Expect(condition.Type).To(Equal(string(hyperv1.EtcdStorageClassUpToDate)))
			g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(condition.ObservedGeneration).To(Equal(hc.Generation))
			g.Expect(condition.Reason).To(Equal(tc.expectedReason))
			g.Expect(condition.Message).To(ContainSubstring(tc.expectedMessage))
		})
	}
}

func TestHostedClusterReconciler_SetHostedClusterCondition(t *testing.T) {
	t.Parallel()
	condition := metav1.Condition{Type: string(hyperv1.EtcdStorageClassUpToDate), Status: metav1.ConditionFalse, Reason: hyperv1.EtcdStorageClassMigratingReason, Message: "m"}
	testCases := []struct {
		name          string
		existing      []metav1.Condition
		patchError    error
		expectErr     bool
		expectPatched bool
	}{
		{name: "When the condition changes, it should patch the status", expectPatched: true},
		{name: "When the condition is unchanged, it should not patch the status", existing: []metav1.Condition{condition}},
		{name: "When the patch fails, it should return the error", patchError: fmt.Errorf("injected"), expectErr: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			hc := etcdStorageClassHostedCluster(etcdStorageSpec("fast"))
			hc.Status.Conditions = tc.existing
			patched := false
			c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hc.DeepCopy()).WithStatusSubresource(&hyperv1.HostedCluster{}).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, c crclient.Client, subResourceName string, obj crclient.Object, patch crclient.Patch, opts ...crclient.SubResourcePatchOption) error {
						if tc.patchError != nil {
							return tc.patchError
						}
						patched = true
						return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
					},
				}).Build()
			r := &HostedClusterReconciler{Client: c}
			// The optimistic lock needs the resource version the client assigned.
			g.Expect(c.Get(t.Context(), crclient.ObjectKeyFromObject(hc), hc)).To(Succeed())
			err := r.setHostedClusterCondition(t.Context(), hc, condition)
			if tc.expectErr {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(patched).To(Equal(tc.expectPatched))
			g.Expect(meta.FindStatusCondition(hc.Status.Conditions, condition.Type)).ToNot(BeNil())
		})
	}
}

func TestPropagateEtcdStorageClassCondition(t *testing.T) {
	t.Parallel()
	hcpCondition := metav1.Condition{Type: string(hyperv1.EtcdStorageClassUpToDate), Status: metav1.ConditionTrue, Reason: hyperv1.AsExpectedReason, ObservedGeneration: 4}
	hcCondition := metav1.Condition{Type: string(hyperv1.EtcdStorageClassUpToDate), Status: metav1.ConditionFalse, Reason: hyperv1.EtcdStorageClassMigratingReason, ObservedGeneration: 2}
	testCases := []struct {
		name          string
		requested     string
		hcpConditions []metav1.Condition
		noHCP         bool
		expected      *metav1.Condition
	}{
		{name: "When the HCP reports the condition, it should copy it with the HostedCluster generation", requested: "fast", hcpConditions: []metav1.Condition{hcpCondition},
			expected: &metav1.Condition{Type: hcpCondition.Type, Status: metav1.ConditionTrue, Reason: hyperv1.AsExpectedReason, ObservedGeneration: 2}},
		{name: "When a change is pending, it should keep the HostedCluster condition", requested: "faster", hcpConditions: []metav1.Condition{hcpCondition}, expected: &hcCondition},
		{name: "When the HCP condition predates its spec, it should keep the HostedCluster condition", requested: "fast",
			hcpConditions: []metav1.Condition{{Type: hcpCondition.Type, Status: metav1.ConditionTrue, Reason: hyperv1.AsExpectedReason, ObservedGeneration: 3}}, expected: &hcCondition},
		{name: "When the HCP does not report the condition, it should remove it", requested: "fast"},
		{name: "When there is no HCP, it should remove the condition", requested: "fast", noHCP: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			hc := etcdStorageClassHostedCluster(etcdStorageSpec(tc.requested))
			hc.Status.Conditions = []metav1.Condition{hcCondition}
			var hcp *hyperv1.HostedControlPlane
			if !tc.noHCP {
				hcp = etcdStorageClassHostedControlPlane(etcdStorageSpec("fast"))
				hcp.Status.Conditions = tc.hcpConditions
			}
			propagateEtcdStorageClassCondition(hc, hcp)
			condition := meta.FindStatusCondition(hc.Status.Conditions, string(hyperv1.EtcdStorageClassUpToDate))
			if tc.expected == nil {
				g.Expect(condition).To(BeNil())
				return
			}
			g.Expect(condition).ToNot(BeNil())
			g.Expect(condition.Status).To(Equal(tc.expected.Status))
			g.Expect(condition.Reason).To(Equal(tc.expected.Reason))
			g.Expect(condition.ObservedGeneration).To(Equal(tc.expected.ObservedGeneration))
		})
	}
}

//nolint:hypershiftlinter // testfuncstructure: checks the image files, not a production function
func TestControlPlaneOperatorImageAdvertisesEtcdStorageClassMigration(t *testing.T) {
	t.Parallel()
	for _, file := range []string{"Containerfile.control-plane", "Containerfile.operator", "Dockerfile", "Dockerfile.control-plane", "Dockerfile.dev"} {
		t.Run("When "+file+" builds an image, it should carry the etcd StorageClass migration label", func(t *testing.T) {
			g := NewWithT(t)
			content, err := os.ReadFile(filepath.Join("..", "..", "..", file))
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(strings.Split(string(content), "\n")).To(ContainElement("LABEL " + controlPlaneOperatorSupportsEtcdStorageClassMigrationLabel + "=true"))
		})
	}
}

//nolint:hypershiftlinter // testfuncstructure: drives the full Reconcile on both reconcile paths to prove the image label, rollout, feature gate and StorageClass existence gate the HostedControlPlane etcd StorageClass
func TestReconcileGatesEtcdStorageClassMigration(t *testing.T) {
	t.Parallel()
	supported := controlPlaneOperatorSupportsEtcdStorageClassMigrationLabel + "=true"
	type testCase struct {
		name           string
		labels         string
		runningImage   string
		gateDisabled   bool
		noStorageClass bool
		expectedClass  string
		expectedReason string
	}
	var tests []testCase
	for _, tc := range []testCase{
		{name: "When the image lacks the label, it should hold the StorageClass and report it", labels: "fake-label=true", expectedClass: "fast", expectedReason: hyperv1.UnsupportedControlPlaneOperatorReason},
		{name: "When everything is ready, it should apply the new StorageClass and report Migrating", labels: supported, expectedClass: "faster",
			expectedReason: hyperv1.EtcdStorageClassMigratingReason},
		{name: "When the old operator is still running, it should hold the StorageClass", labels: supported, runningImage: "quay.io/hypershift/control-plane-operator:old",
			expectedClass: "fast", expectedReason: hyperv1.EtcdStorageClassMigratingReason},
		{name: "When the feature gate is disabled, it should hold the StorageClass", labels: supported, gateDisabled: true, expectedClass: "fast",
			expectedReason: hyperv1.EtcdStorageClassMigrationDisabledReason},
		{name: "When the StorageClass does not exist, it should hold it", labels: supported, noStorageClass: true, expectedClass: "fast",
			expectedReason: hyperv1.EtcdStorageClassMigrationBlockedReason},
	} {
		tests = append(tests, tc)
		legacy := tc
		legacy.name = strings.Replace(tc.name, ", it should", " on the legacy path, it should", 1)
		tests = append(tests, legacy)
	}
	for i, tc := range tests {
		legacyPath := i%2 == 1
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcluster := etcdSizeHostedCluster("8Gi")
			hcluster.Spec.Etcd.Managed.Storage.PersistentVolume.StorageClassName = ptr.To("faster")
			hcluster.Annotations = map[string]string{
				hyperv1.ControlPlaneOperatorImageAnnotation:       "quay.io/hypershift/control-plane-operator:test",
				hyperv1.ControlPlaneOperatorImageLabelsAnnotation: tc.labels,
				hyperv1.SkipReleaseImageValidation:                "true",
			}
			hcluster.Spec.ClusterID = "12345678-1234-1234-1234-123456789abc"
			hcluster.Spec.InfraID = "example-infra"
			hcluster.Spec.PullSecret = corev1.LocalObjectReference{Name: "pull-secret"}
			hcluster.Spec.Release = hyperv1.Release{Image: "quay.io/openshift-release-dev/ocp-release:4.21.10-x86_64"}
			hcluster.Spec.Networking = hyperv1.ClusterNetworking{
				ClusterNetwork: []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.132.0.0/14")}},
				ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.31.0.0/16")}},
			}
			hcluster.Spec.Services = []hyperv1.ServicePublishingStrategyMapping{
				{Service: hyperv1.APIServer, ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route, Route: &hyperv1.RoutePublishingStrategy{Hostname: "api.example.com"}}},
				{Service: hyperv1.Ignition, ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route}},
				{Service: hyperv1.Konnectivity, ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route}},
				{Service: hyperv1.OAuthServer, ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route}},
			}
			hcp := etcdSizeHostedControlPlane("8Gi")
			hcp.Spec.Etcd.Managed.Storage.PersistentVolume.StorageClassName = ptr.To("fast")
			runningImage := tc.runningImage
			if runningImage == "" {
				runningImage = "quay.io/hypershift/control-plane-operator:test"
			}
			objects := []crclient.Object{
				hcluster,
				hcp,
				rolledOutCPODeployment(hcp.Namespace, runningImage),
				&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hcluster.Namespace, Name: "pull-secret"}, Data: map[string][]byte{".dockerconfigjson": []byte(`{"auths":{}}`)}},
				&configv1.Ingress{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}, Spec: configv1.IngressSpec{Domain: "apps.example.com"}},
				&configv1.Network{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}, Spec: configv1.NetworkSpec{NetworkType: "OVNKubernetes"}},
			}
			if !tc.noStorageClass {
				objects = append(objects, &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "faster"}})
			}
			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objects...).WithStatusSubresource(hcluster).Build()

			mockCtrl := gomock.NewController(t)
			mockedProvider := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(mockCtrl)
			mockedProvider.EXPECT().Lookup(gomock.Any(), gomock.Any(), gomock.Any()).Return(testutils.InitReleaseImageOrDie("4.21.10"), nil).AnyTimes()
			mockedProvider.EXPECT().GetRegistryOverrides().Return(nil).AnyTimes()
			mockedProvider.EXPECT().GetOpenShiftImageRegistryOverrides().Return(nil).AnyTimes()
			mockedProvider.EXPECT().GetMirroredReleaseImage().Return("").AnyTimes()

			r := &HostedClusterReconciler{
				Client:                          fakeClient,
				APIReader:                       fakeClient,
				Clock:                           clock.RealClock{},
				CertRotationScale:               24 * time.Hour,
				HypershiftOperatorImage:         "quay.io/hypershift/hypershift-operator:test",
				ReconcileLegacy:                 legacyPath,
				EnableEtcdStorageClassMigration: !tc.gateDisabled,
				createOrUpdate:                  func(reconcile.Request) upsert.CreateOrUpdateFN { return upsert.New(false).CreateOrUpdate },
				ManagementClusterCapabilities:   &fakecapabilities.FakeSupportAllCapabilities{},
				RegistryProvider: fakeReleaseProvider{
					releaseProvider: mockedProvider,
					metadataProvider: fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
						Result: &dockerv1client.DockerImageConfig{Architecture: "amd64"},
					},
				},
				now: metav1.Now,
			}

			// Later steps may fail or conflict in this minimal environment; only
			// the HostedControlPlane StorageClass and the condition matter here.
			_, reconcileErr := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: crclient.ObjectKeyFromObject(hcluster)})

			g.Expect(fakeClient.Get(t.Context(), crclient.ObjectKeyFromObject(hcp), hcp)).To(Succeed())
			g.Expect(ptr.Deref(hcp.Spec.Etcd.Managed.Storage.PersistentVolume.StorageClassName, "")).To(Equal(tc.expectedClass), "reconcile error: %v", reconcileErr)

			g.Expect(fakeClient.Get(t.Context(), crclient.ObjectKeyFromObject(hcluster), hcluster)).To(Succeed())
			condition := meta.FindStatusCondition(hcluster.Status.Conditions, string(hyperv1.EtcdStorageClassUpToDate))
			if tc.expectedReason == "" {
				g.Expect(condition).To(BeNil())
				return
			}
			g.Expect(condition).ToNot(BeNil(), "reconcile error: %v", reconcileErr)
			g.Expect(condition.Reason).To(Equal(tc.expectedReason))
		})
	}
}
