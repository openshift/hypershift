package hostedcontrolplane

import (
	"context"
	"fmt"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	etcdrecoverymanifests "github.com/openshift/hypershift/pkg/manifests/etcdrecovery"
	"github.com/openshift/hypershift/support/api"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const etcdSCTestNamespace = "clusters-example"

func etcdSCTestSTS(name string, replicas int32, class string) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: etcdSCTestNamespace, UID: types.UID("sts-uid")},
		Spec: appsv1.StatefulSetSpec{
			Replicas: ptr.To(replicas),
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{
				ObjectMeta: metav1.ObjectMeta{Name: "data"},
				Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: ptr.To(class)},
			}},
		},
	}
}

func etcdSCTestPVC(member, class string, deleting bool) *corev1.PersistentVolumeClaim {
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "data-" + member, Namespace: etcdSCTestNamespace, UID: types.UID("pvc-uid-" + member)},
		Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: ptr.To(class)},
	}
	if deleting {
		pvc.DeletionTimestamp = &metav1.Time{Time: time.Now()}
		pvc.Finalizers = []string{"kubernetes.io/pvc-protection"}
	}
	return pvc
}

func etcdSCTestPod(member string, ready bool, age time.Duration) *corev1.Pod {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: member, Namespace: etcdSCTestNamespace, UID: types.UID("pod-uid-" + member),
			CreationTimestamp: metav1.Time{Time: time.Now().Add(-age)}},
		Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}},
	}
}

// etcdSCTestMembers returns the PVC and a ready pod of each member of statefulSet, with the given StorageClasses.
func etcdSCTestMembers(statefulSet string, classes ...string) []client.Object {
	var objects []client.Object
	for i, class := range classes {
		member := fmt.Sprintf("%s-%d", statefulSet, i)
		objects = append(objects, etcdSCTestPVC(member, class, false), etcdSCTestPod(member, true, time.Hour))
	}
	return objects
}

// replaceObject returns objects with the one of the same kind and name as replacement swapped for it.
func replaceObject(objects []client.Object, replacement client.Object) []client.Object {
	out := make([]client.Object, 0, len(objects))
	for _, o := range objects {
		if o.GetName() == replacement.GetName() && fmt.Sprintf("%T", o) == fmt.Sprintf("%T", replacement) {
			continue
		}
		out = append(out, o)
	}
	return append(out, replacement)
}

func TestEtcdStorageClassTargets(t *testing.T) {
	t.Parallel()
	pvShard := func(name, class string) hyperv1.ManagedEtcdShardSpec {
		return hyperv1.ManagedEtcdShardSpec{Name: name, Storage: hyperv1.ManagedEtcdShardStorageSpec{
			Type: hyperv1.PersistentVolumeEtcdShardStorage, PersistentVolume: hyperv1.ManagedEtcdShardPersistentVolumeSpec{StorageClassName: class}}}
	}
	managed := func(class string, shards ...hyperv1.ManagedEtcdShardSpec) *hyperv1.ManagedEtcdSpec {
		m := &hyperv1.ManagedEtcdSpec{Storage: hyperv1.ManagedEtcdStorageSpec{Type: hyperv1.PersistentVolumeEtcdStorage,
			PersistentVolume: &hyperv1.PersistentVolumeEtcdStorageSpec{}}, Shards: shards}
		if class != "" {
			m.Storage.PersistentVolume.StorageClassName = ptr.To(class)
		}
		return m
	}
	testCases := []struct {
		name     string
		managed  *hyperv1.ManagedEtcdSpec
		expected []etcdStorageClassTarget
	}{
		{name: "When no StorageClass is requested, it should return no targets", managed: managed("")},
		{name: "When the main StorageClass is requested, it should target the etcd StatefulSet", managed: managed("fast"),
			expected: []etcdStorageClassTarget{{statefulSet: "etcd", storageClass: "fast"}}},
		{name: "When shards inherit or override the StorageClass, it should target each PersistentVolume shard after the main one",
			managed: managed("fast", pvShard("leases", ""), pvShard("pods", "faster"),
				hyperv1.ManagedEtcdShardSpec{Name: "events", Storage: hyperv1.ManagedEtcdShardStorageSpec{Type: hyperv1.EmptyDirEtcdShardStorage}}),
			expected: []etcdStorageClassTarget{{statefulSet: "etcd", storageClass: "fast"}, {statefulSet: "etcd-leases", storageClass: "fast"},
				{statefulSet: "etcd-pods", storageClass: "faster"}}},
		{name: "When only a shard overrides the StorageClass, it should target only that shard", managed: managed("", pvShard("leases", ""), pvShard("pods", "faster")),
			expected: []etcdStorageClassTarget{{statefulSet: "etcd-pods", storageClass: "faster"}}},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(etcdStorageClassTargets(tc.managed)).To(Equal(tc.expected))
		})
	}
}

func TestHostedControlPlaneReconciler_MigrateEtcdStatefulSet(t *testing.T) {
	t.Parallel()
	target := etcdStorageClassTarget{statefulSet: "etcd", storageClass: "fast"}
	// A function, so that each case appends to its own slice.
	oldMembers := func() []client.Object { return etcdSCTestMembers("etcd", "slow", "slow", "slow") }
	deletingSTS := etcdSCTestSTS("etcd", 3, "slow")
	deletingSTS.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	deletingSTS.Finalizers = []string{"orphan"}

	testCases := []struct {
		name            string
		objects         []client.Object
		act             bool
		settling        bool
		getError        error
		expectedDone    bool
		expectedReason  string
		expectedMessage string
		expectErr       bool
		expectSTS       bool
		expectDeleted   []string
	}{
		{name: "When every member and the template use the StorageClass, it should report done", act: true, expectedDone: true, expectSTS: true,
			objects: append(etcdSCTestMembers("etcd", "fast", "fast", "fast"), etcdSCTestSTS("etcd", 3, "fast"))},
		{name: "When every member is moved but the last one is syncing, it should wait for it while settling", act: true, settling: true, expectSTS: true,
			objects: replaceObject(append(etcdSCTestMembers("etcd", "fast", "fast", "fast"), etcdSCTestSTS("etcd", 3, "fast")),
				etcdSCTestPod("etcd-0", false, time.Minute)),
			expectedReason: hyperv1.EtcdStorageClassMigratingReason, expectedMessage: "3 of 3 members on StorageClass fast, waiting for member etcd-0 to become ready"},
		{name: "When every member is moved and one is not ready outside a migration, it should report done", act: true, expectedDone: true, expectSTS: true,
			objects: replaceObject(append(etcdSCTestMembers("etcd", "fast", "fast", "fast"), etcdSCTestSTS("etcd", 3, "fast")),
				etcdSCTestPod("etcd-0", false, time.Minute))},
		{name: "When every member is moved and ready while settling, it should report done", act: true, settling: true, expectedDone: true, expectSTS: true,
			objects: append(etcdSCTestMembers("etcd", "fast", "fast", "fast"), etcdSCTestSTS("etcd", 3, "fast"))},
		{name: "When etcd has a single member, it should report SingleMemberUnsupported and change nothing", act: true, expectSTS: true,
			objects:        append(etcdSCTestMembers("etcd", "slow"), etcdSCTestSTS("etcd", 1, "slow")),
			expectedReason: hyperv1.EtcdStorageClassSingleMemberReason, expectedMessage: "single member"},
		{name: "When another StatefulSet is migrating, it should wait and change nothing", expectSTS: true,
			objects:        append(oldMembers(), etcdSCTestSTS("etcd", 3, "slow")),
			expectedReason: hyperv1.EtcdStorageClassMigratingReason, expectedMessage: "waiting for another etcd StatefulSet"},
		{name: "When the StatefulSet does not exist, it should report Migrating", act: true, objects: oldMembers(),
			expectedReason: hyperv1.EtcdStorageClassMigratingReason, expectedMessage: "StatefulSet not found"},
		{name: "When the StatefulSet is being deleted, it should wait for it to be recreated", act: true, expectSTS: true,
			objects:        append(oldMembers(), deletingSTS),
			expectedReason: hyperv1.EtcdStorageClassMigratingReason, expectedMessage: "waiting for the StatefulSet to be recreated"},
		{name: "When the template uses the old StorageClass, it should report the recreation and leave it to the components step", act: true, expectSTS: true,
			objects:        append(oldMembers(), etcdSCTestSTS("etcd", 3, "slow")),
			expectedReason: hyperv1.EtcdStorageClassMigratingReason, expectedMessage: "recreating the StatefulSet"},
		{name: "When the template is new and every member is ready, it should replace the highest ordinal", act: true, expectSTS: true,
			objects:        append(oldMembers(), etcdSCTestSTS("etcd", 3, "fast")),
			expectedReason: hyperv1.EtcdStorageClassMigratingReason, expectedMessage: "0 of 3 members on StorageClass fast, replacing member etcd-2",
			expectDeleted: []string{"data-etcd-2", "etcd-2"}},
		{name: "When the member to replace is not ready, it should still replace it", act: true, expectSTS: true,
			objects:        replaceObject(append(oldMembers(), etcdSCTestSTS("etcd", 3, "fast")), etcdSCTestPod("etcd-2", false, time.Hour)),
			expectedReason: hyperv1.EtcdStorageClassMigratingReason, expectedMessage: "replacing member etcd-2",
			expectDeleted: []string{"data-etcd-2", "etcd-2"}},
		{name: "When a replaced member is syncing, it should wait for it", act: true, expectSTS: true,
			objects: replaceObject(append(etcdSCTestMembers("etcd", "slow", "slow", "fast"), etcdSCTestSTS("etcd", 3, "fast")),
				etcdSCTestPod("etcd-2", false, time.Minute)),
			expectedReason: hyperv1.EtcdStorageClassMigratingReason, expectedMessage: "1 of 3 members on StorageClass fast, waiting for member etcd-2 to become ready"},
		{name: "When a replaced member is not ready in time, it should report MigrationStalled", act: true, expectSTS: true,
			objects: replaceObject(append(etcdSCTestMembers("etcd", "slow", "slow", "fast"), etcdSCTestSTS("etcd", 3, "fast")),
				etcdSCTestPod("etcd-2", false, time.Hour)),
			expectedReason: hyperv1.EtcdStorageClassMigrationStalledReason, expectedMessage: "member etcd-2 did not become ready"},
		{name: "When a replaced member has no PVC or pod yet, it should wait for the StatefulSet to create them", act: true, expectSTS: true,
			objects:        append(etcdSCTestMembers("etcd", "slow", "slow"), etcdSCTestSTS("etcd", 3, "fast")),
			expectedReason: hyperv1.EtcdStorageClassMigratingReason, expectedMessage: "0 of 3 members on StorageClass fast, waiting for member etcd-2 to become ready"},
		{name: "When a replaced member's pod waits for its PVC too long, it should report MigrationStalled", act: true, expectSTS: true,
			objects:        append(append(etcdSCTestMembers("etcd", "slow", "slow"), etcdSCTestSTS("etcd", 3, "fast")), etcdSCTestPod("etcd-2", false, time.Hour)),
			expectedReason: hyperv1.EtcdStorageClassMigrationStalledReason, expectedMessage: "member etcd-2 did not become ready"},
		{name: "When the volume of the member being replaced is still being deleted and its pod is gone, it should wait", act: true, expectSTS: true,
			objects: replaceObject(replaceObject(append(etcdSCTestMembers("etcd", "slow", "slow", "slow"), etcdSCTestSTS("etcd", 3, "fast")),
				etcdSCTestPVC("etcd-2", "slow", true)), deletingPod(etcdSCTestPod("etcd-2", false, time.Hour))),
			expectedReason: hyperv1.EtcdStorageClassMigratingReason, expectedMessage: "waiting for the volume of member etcd-2 to be deleted"},
		{name: "When a replacement deleted the volume but not the pod, it should delete the pod", act: true, expectSTS: true,
			objects: replaceObject(append(etcdSCTestMembers("etcd", "slow", "slow", "slow"), etcdSCTestSTS("etcd", 3, "fast")),
				etcdSCTestPVC("etcd-2", "slow", true)),
			expectedReason: hyperv1.EtcdStorageClassMigratingReason, expectedMessage: "replacing member etcd-2",
			expectDeleted: []string{"etcd-2"}},
		{name: "When the StorageClass is set back while a replacement has deleted the volume but not the pod, it should delete the pod", act: true, expectSTS: true,
			objects: replaceObject(append(etcdSCTestMembers("etcd", "fast", "fast", "fast"), etcdSCTestSTS("etcd", 3, "fast")),
				etcdSCTestPVC("etcd-2", "fast", true)),
			expectedReason: hyperv1.EtcdStorageClassMigratingReason, expectedMessage: "2 of 3 members on StorageClass fast, replacing member etcd-2",
			expectDeleted: []string{"etcd-2"}},
		{name: "When a member that is not moved is not ready, it should replace it first", act: true, expectSTS: true,
			objects: replaceObject(append(etcdSCTestMembers("etcd", "slow", "slow", "fast"), etcdSCTestSTS("etcd", 3, "fast")),
				etcdSCTestPod("etcd-0", false, time.Hour)),
			expectedReason: hyperv1.EtcdStorageClassMigratingReason, expectedMessage: "replacing member etcd-0",
			expectDeleted: []string{"data-etcd-0", "etcd-0"}},
		{name: "When two members are not ready, it should report MigrationBlocked and change nothing", act: true, expectSTS: true,
			objects: replaceObject(replaceObject(append(etcdSCTestMembers("etcd", "slow", "slow", "fast"), etcdSCTestSTS("etcd", 3, "fast")),
				etcdSCTestPod("etcd-0", false, time.Hour)), etcdSCTestPod("etcd-1", false, time.Hour)),
			expectedReason: hyperv1.EtcdStorageClassMigrationBlockedReason, expectedMessage: "member etcd-0 is not ready"},
		{name: "When etcd recovery is running, it should report MigrationBlocked and change nothing", act: true, expectSTS: true,
			objects:        append(append(oldMembers(), etcdSCTestSTS("etcd", 3, "fast")), etcdrecoverymanifests.EtcdRecoveryJob(etcdSCTestNamespace)),
			expectedReason: hyperv1.EtcdStorageClassMigrationBlockedReason, expectedMessage: "waiting for etcd recovery to finish"},
		{name: "When the StatefulSet cannot be read, it should return the error", act: true, getError: fmt.Errorf("injected"), expectErr: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tc.objects...).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if tc.getError != nil {
							return tc.getError
						}
						return c.Get(ctx, key, obj, opts...)
					},
				}).Build()
			r := &HostedControlPlaneReconciler{Client: c}

			step, done, err := r.migrateEtcdStatefulSet(t.Context(), etcdSCTestNamespace, target, tc.act, tc.settling)
			if tc.expectErr {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(done).To(Equal(tc.expectedDone))
			g.Expect(step.reason).To(Equal(tc.expectedReason))
			g.Expect(step.message).To(ContainSubstring(tc.expectedMessage))

			err = c.Get(t.Context(), client.ObjectKey{Namespace: etcdSCTestNamespace, Name: "etcd"}, &appsv1.StatefulSet{})
			if tc.expectSTS {
				g.Expect(err).ToNot(HaveOccurred())
			} else {
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}
			for _, o := range tc.objects {
				switch o.(type) {
				case *corev1.PersistentVolumeClaim, *corev1.Pod:
				default:
					continue
				}
				err := c.Get(t.Context(), client.ObjectKeyFromObject(o), o.DeepCopyObject().(client.Object))
				if slicesContains(tc.expectDeleted, o.GetName()) && o.GetDeletionTimestamp() == nil {
					g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "%s should be deleted", o.GetName())
				} else {
					g.Expect(err).ToNot(HaveOccurred(), "%s should be kept", o.GetName())
				}
			}
		})
	}
}

func slicesContains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func TestHostedControlPlaneReconciler_EtcdStorageClassCondition(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name            string
		objects         []client.Object
		targets         []etcdStorageClassTarget
		expectedStatus  metav1.ConditionStatus
		expectedReason  string
		expectedMessage string
		expectDeleted   string
	}{
		{name: "When every StatefulSet is migrated, it should report AsExpected",
			targets:        []etcdStorageClassTarget{{statefulSet: "etcd", storageClass: "fast"}},
			objects:        append(etcdSCTestMembers("etcd", "fast", "fast", "fast"), etcdSCTestSTS("etcd", 3, "fast")),
			expectedStatus: metav1.ConditionTrue, expectedReason: hyperv1.AsExpectedReason, expectedMessage: hyperv1.AllIsWellMessage},
		{name: "When two StatefulSets need migration, it should act on the first and report both",
			targets: []etcdStorageClassTarget{{statefulSet: "etcd", storageClass: "fast"}, {statefulSet: "etcd-leases", storageClass: "fast"}},
			objects: append(append(etcdSCTestMembers("etcd", "slow", "slow", "slow"), etcdSCTestSTS("etcd", 3, "fast")),
				append(etcdSCTestMembers("etcd-leases", "slow", "slow", "slow"), etcdSCTestSTS("etcd-leases", 3, "fast"))...),
			expectedStatus: metav1.ConditionFalse, expectedReason: hyperv1.EtcdStorageClassMigratingReason,
			expectedMessage: "etcd: 0 of 3 members on StorageClass fast, replacing member etcd-2; etcd-leases: 0 of 3 members on StorageClass fast, waiting for another etcd StatefulSet to finish",
			expectDeleted:   "etcd-2"},
		{name: "When a single-member shard cannot migrate, it should still migrate the next StatefulSet and report SingleMemberUnsupported",
			targets: []etcdStorageClassTarget{{statefulSet: "etcd-events", storageClass: "fast"}, {statefulSet: "etcd", storageClass: "fast"}},
			objects: append(append(etcdSCTestMembers("etcd-events", "slow"), etcdSCTestSTS("etcd-events", 1, "slow")),
				append(etcdSCTestMembers("etcd", "slow", "slow", "slow"), etcdSCTestSTS("etcd", 3, "fast"))...),
			expectedStatus: metav1.ConditionFalse, expectedReason: hyperv1.EtcdStorageClassSingleMemberReason, expectedMessage: "replacing member etcd-2",
			expectDeleted: "etcd-2"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tc.objects...).Build()
			r := &HostedControlPlaneReconciler{Client: c}
			condition, err := r.etcdStorageClassCondition(t.Context(), etcdSCTestNamespace, tc.targets, false)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(condition.Status).To(Equal(tc.expectedStatus))
			g.Expect(condition.Reason).To(Equal(tc.expectedReason))
			g.Expect(condition.Message).To(ContainSubstring(tc.expectedMessage))
			if tc.expectDeleted != "" {
				err := c.Get(t.Context(), client.ObjectKey{Namespace: etcdSCTestNamespace, Name: tc.expectDeleted}, &corev1.Pod{})
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}
			// Every other member, including those of a StatefulSet that waits, keeps its pod and PVC.
			for _, o := range tc.objects {
				switch o.(type) {
				case *corev1.Pod, *corev1.PersistentVolumeClaim:
				default:
					continue
				}
				if o.GetName() == tc.expectDeleted || o.GetName() == "data-"+tc.expectDeleted {
					continue
				}
				live := o.DeepCopyObject().(client.Object)
				g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(o), live)).To(Succeed(), "%s should still exist", o.GetName())
				g.Expect(live.GetDeletionTimestamp()).To(BeNil(), "%s should not be deleted", o.GetName())
			}
		})
	}
}

func TestContainsReason(t *testing.T) {
	t.Parallel()
	steps := []etcdStorageClassStep{{reason: hyperv1.EtcdStorageClassMigratingReason}, {reason: hyperv1.EtcdStorageClassMigrationBlockedReason}}
	t.Run("When a step has the reason, it should report true", func(t *testing.T) {
		NewWithT(t).Expect(containsReason(steps, hyperv1.EtcdStorageClassMigrationBlockedReason)).To(BeTrue())
	})
	t.Run("When no step has the reason, it should report false", func(t *testing.T) {
		NewWithT(t).Expect(containsReason(steps, hyperv1.EtcdStorageClassMigrationStalledReason)).To(BeFalse())
	})
}

func TestEtcdMember_StorageClass(t *testing.T) {
	t.Parallel()
	t.Run("When the member has a PVC, it should return its StorageClass", func(t *testing.T) {
		NewWithT(t).Expect(etcdMember{pvc: etcdSCTestPVC("etcd-0", "fast", false)}.storageClass()).To(Equal("fast"))
	})
	t.Run("When the member has no PVC, it should return an empty StorageClass", func(t *testing.T) {
		NewWithT(t).Expect(etcdMember{}.storageClass()).To(BeEmpty())
	})
}

func TestEtcdMember_Ready(t *testing.T) {
	t.Parallel()
	deletingPod := etcdSCTestPod("etcd-0", true, time.Hour)
	deletingPod.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	testCases := []struct {
		name     string
		member   etcdMember
		expected bool
	}{
		{name: "When the PVC and pod exist and the pod is ready, it should be ready", expected: true,
			member: etcdMember{pvc: etcdSCTestPVC("etcd-0", "fast", false), pod: etcdSCTestPod("etcd-0", true, time.Hour)}},
		{name: "When the pod is not ready, it should not be ready", member: etcdMember{pvc: etcdSCTestPVC("etcd-0", "fast", false), pod: etcdSCTestPod("etcd-0", false, time.Hour)}},
		{name: "When the pod is missing, it should not be ready", member: etcdMember{pvc: etcdSCTestPVC("etcd-0", "fast", false)}},
		{name: "When the PVC is missing, it should not be ready", member: etcdMember{pod: etcdSCTestPod("etcd-0", true, time.Hour)}},
		{name: "When the PVC is being deleted, it should not be ready", member: etcdMember{pvc: etcdSCTestPVC("etcd-0", "fast", true), pod: etcdSCTestPod("etcd-0", true, time.Hour)}},
		{name: "When the pod is being deleted, it should not be ready", member: etcdMember{pvc: etcdSCTestPVC("etcd-0", "fast", false), pod: deletingPod}},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			NewWithT(t).Expect(tc.member.ready()).To(Equal(tc.expected))
		})
	}
}

func TestHostedControlPlaneReconciler_EtcdMembers(t *testing.T) {
	t.Parallel()
	t.Run("When some PVCs and pods are missing, it should return every ordinal with what exists", func(t *testing.T) {
		g := NewWithT(t)
		objects := []client.Object{etcdSCTestPVC("etcd-0", "fast", false), etcdSCTestPod("etcd-0", true, time.Hour), etcdSCTestPod("etcd-1", true, time.Hour)}
		r := &HostedControlPlaneReconciler{Client: fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objects...).Build()}
		members, err := r.etcdMembers(t.Context(), etcdSCTestSTS("etcd", 3, "fast"))
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(members).To(HaveLen(3))
		g.Expect(members[0].name).To(Equal("etcd-0"))
		g.Expect(members[0].pvc).ToNot(BeNil())
		g.Expect(members[1].pvc).To(BeNil())
		g.Expect(members[1].pod).ToNot(BeNil())
		g.Expect(members[2].pvc).To(BeNil())
		g.Expect(members[2].pod).To(BeNil())
	})
	t.Run("When a PVC cannot be read, it should return the error", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				return fmt.Errorf("injected")
			},
		}).Build()
		r := &HostedControlPlaneReconciler{Client: c}
		_, err := r.etcdMembers(t.Context(), etcdSCTestSTS("etcd", 3, "fast"))
		g.Expect(err).To(HaveOccurred())
	})
}

func TestHostedControlPlaneReconciler_ReconcileEtcdStorageClass(t *testing.T) {
	t.Parallel()
	hcp := func(class string, mutate ...func(*hyperv1.HostedControlPlane)) *hyperv1.HostedControlPlane {
		h := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Namespace: etcdSCTestNamespace, Name: "example", Generation: 3},
			Spec: hyperv1.HostedControlPlaneSpec{Etcd: hyperv1.EtcdSpec{ManagementType: hyperv1.Managed, Managed: &hyperv1.ManagedEtcdSpec{
				Storage: hyperv1.ManagedEtcdStorageSpec{Type: hyperv1.PersistentVolumeEtcdStorage, PersistentVolume: &hyperv1.PersistentVolumeEtcdStorageSpec{}}}}},
			Status: hyperv1.HostedControlPlaneStatus{Conditions: []metav1.Condition{
				{Type: string(hyperv1.ValidHostedControlPlaneConfiguration), Status: metav1.ConditionTrue, Reason: hyperv1.AsExpectedReason},
				{Type: string(hyperv1.EtcdStorageClassUpToDate), Status: metav1.ConditionTrue, Reason: hyperv1.AsExpectedReason},
			}},
		}
		if class != "" {
			h.Spec.Etcd.Managed.Storage.PersistentVolume.StorageClassName = ptr.To(class)
		}
		for _, m := range mutate {
			m(h)
		}
		return h
	}
	testCases := []struct {
		name           string
		hcp            *hyperv1.HostedControlPlane
		objects        []client.Object
		getError       error
		expectErr      bool
		expectedStatus metav1.ConditionStatus
		expectedReason string
		expectRemoved  bool
		expectKept     bool
	}{
		{name: "When no StorageClass is requested, it should remove the condition", hcp: hcp(""), expectRemoved: true},
		{name: "When etcd is unmanaged, it should remove the condition", expectRemoved: true,
			hcp: hcp("fast", func(h *hyperv1.HostedControlPlane) { h.Spec.Etcd = hyperv1.EtcdSpec{ManagementType: hyperv1.Unmanaged} })},
		{name: "When reconciliation is paused, it should leave the condition alone", expectKept: true,
			hcp: hcp("faster", func(h *hyperv1.HostedControlPlane) { h.Spec.PausedUntil = ptr.To("true") })},
		{name: "When the configuration is not valid, it should leave the condition alone", expectKept: true,
			hcp: hcp("faster", func(h *hyperv1.HostedControlPlane) {
				meta.SetStatusCondition(&h.Status.Conditions, metav1.Condition{Type: string(hyperv1.ValidHostedControlPlaneConfiguration), Status: metav1.ConditionFalse, Reason: "Invalid"})
			})},
		{name: "When the last replaced member is syncing after a migration, it should keep reporting Migrating", expectedStatus: metav1.ConditionFalse, expectedReason: hyperv1.EtcdStorageClassMigratingReason,
			hcp: hcp("fast", func(h *hyperv1.HostedControlPlane) {
				meta.SetStatusCondition(&h.Status.Conditions, metav1.Condition{Type: string(hyperv1.EtcdStorageClassUpToDate), Status: metav1.ConditionFalse, Reason: hyperv1.EtcdStorageClassMigratingReason})
			}),
			objects: replaceObject(append(etcdSCTestMembers("etcd", "fast", "fast", "fast"), etcdSCTestSTS("etcd", 3, "fast")), etcdSCTestPod("etcd-0", false, time.Minute))},
		{name: "When a member is not ready after the migration finished, it should keep reporting AsExpected", expectedStatus: metav1.ConditionTrue, expectedReason: hyperv1.AsExpectedReason,
			hcp:     hcp("fast"),
			objects: replaceObject(append(etcdSCTestMembers("etcd", "fast", "fast", "fast"), etcdSCTestSTS("etcd", 3, "fast")), etcdSCTestPod("etcd-0", false, time.Minute))},
		{name: "When a migration is in progress, it should report Migrating", hcp: hcp("fast"),
			objects:        append(etcdSCTestMembers("etcd", "slow", "slow", "slow"), etcdSCTestSTS("etcd", 3, "fast")),
			expectedStatus: metav1.ConditionFalse, expectedReason: hyperv1.EtcdStorageClassMigratingReason},
		{name: "When the state cannot be read, it should report StatusUnknown and return the error", hcp: hcp("fast"), getError: fmt.Errorf("injected"),
			expectErr: true, expectedStatus: metav1.ConditionUnknown, expectedReason: hyperv1.StatusUnknownReason},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tc.objects...).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if tc.getError != nil {
							return tc.getError
						}
						return c.Get(ctx, key, obj, opts...)
					},
				}).Build()
			r := &HostedControlPlaneReconciler{Client: c}
			err := r.reconcileEtcdStorageClass(t.Context(), tc.hcp)
			if tc.expectErr {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}
			condition := meta.FindStatusCondition(tc.hcp.Status.Conditions, string(hyperv1.EtcdStorageClassUpToDate))
			switch {
			case tc.expectRemoved:
				g.Expect(condition).To(BeNil())
			case tc.expectKept:
				g.Expect(condition).ToNot(BeNil())
				g.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
			default:
				g.Expect(condition).ToNot(BeNil())
				g.Expect(condition.Status).To(Equal(tc.expectedStatus))
				g.Expect(condition.Reason).To(Equal(tc.expectedReason))
				g.Expect(condition.ObservedGeneration).To(Equal(tc.hcp.Generation))
			}
		})
	}
}

func TestEtcdStorageClassTarget_Step(t *testing.T) {
	t.Parallel()
	t.Run("When a step is built, it should prefix the message with the StatefulSet", func(t *testing.T) {
		g := NewWithT(t)
		step := etcdStorageClassTarget{statefulSet: "etcd-leases", storageClass: "fast"}.step(hyperv1.EtcdStorageClassMigratingReason, "%d of %d", 1, 3)
		g.Expect(step).To(Equal(etcdStorageClassStep{reason: hyperv1.EtcdStorageClassMigratingReason, message: "etcd-leases: 1 of 3"}))
	})
}

func TestEtcdMigrationProgress(t *testing.T) {
	t.Parallel()
	members := []etcdMember{
		{name: "etcd-0", pvc: etcdSCTestPVC("etcd-0", "fast", false)},
		{name: "etcd-1", pvc: etcdSCTestPVC("etcd-1", "fast", true)},
		{name: "etcd-2", pvc: etcdSCTestPVC("etcd-2", "slow", false)},
		{name: "etcd-3"},
	}
	testCases := []struct {
		name             string
		sts              *appsv1.StatefulSet
		expectedMoved    int
		expectedTemplate string
	}{
		{name: "When some PVCs are moved, it should count only those not being deleted", sts: etcdSCTestSTS("etcd", 4, "fast"), expectedMoved: 1, expectedTemplate: "fast"},
		{name: "When the StatefulSet has no data template, it should report an empty template StorageClass", sts: &appsv1.StatefulSet{}, expectedMoved: 1},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			moved, template := etcdMigrationProgress(tc.sts, members, "fast")
			g.Expect(moved).To(Equal(tc.expectedMoved))
			g.Expect(template).To(Equal(tc.expectedTemplate))
		})
	}
}

// deletingPod returns pod marked as being deleted.
func deletingPod(pod *corev1.Pod) *corev1.Pod {
	pod.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	pod.Finalizers = []string{"test/keep"}
	return pod
}

func TestNextEtcdMember(t *testing.T) {
	t.Parallel()
	target := etcdStorageClassTarget{statefulSet: "etcd", storageClass: "fast"}
	member := func(name, class string, ready bool, podAge time.Duration) etcdMember {
		return etcdMember{name: name, pvc: etcdSCTestPVC(name, class, false), pod: etcdSCTestPod(name, ready, podAge)}
	}
	testCases := []struct {
		name              string
		members           []etcdMember
		expectedCandidate string
		expectedReason    string
		expectedMessage   string
	}{
		{name: "When every member is ready, it should pick the highest ordinal that is not moved", expectedCandidate: "etcd-1",
			members: []etcdMember{member("etcd-0", "slow", true, time.Hour), member("etcd-1", "slow", true, time.Hour), member("etcd-2", "fast", true, time.Hour)}},
		{name: "When the candidate is not ready, it should still pick it", expectedCandidate: "etcd-2",
			members: []etcdMember{member("etcd-0", "slow", true, time.Hour), member("etcd-1", "slow", true, time.Hour), member("etcd-2", "slow", false, time.Hour)}},
		{name: "When a moved member is syncing, it should wait for it",
			members:        []etcdMember{member("etcd-0", "slow", true, time.Hour), member("etcd-1", "slow", true, time.Hour), member("etcd-2", "fast", false, time.Minute)},
			expectedReason: hyperv1.EtcdStorageClassMigratingReason, expectedMessage: "waiting for member etcd-2 to become ready"},
		{name: "When a moved member is not ready in time, it should report MigrationStalled",
			members:        []etcdMember{member("etcd-0", "slow", true, time.Hour), member("etcd-1", "slow", true, time.Hour), member("etcd-2", "fast", false, time.Hour)},
			expectedReason: hyperv1.EtcdStorageClassMigrationStalledReason, expectedMessage: "member etcd-2 did not become ready within 20m0s"},
		{name: "When a member has no PVC yet, it should wait for it",
			members:        []etcdMember{member("etcd-0", "slow", true, time.Hour), member("etcd-1", "slow", true, time.Hour), {name: "etcd-2"}},
			expectedReason: hyperv1.EtcdStorageClassMigratingReason, expectedMessage: "waiting for member etcd-2 to become ready"},
		{name: "When a member that is not moved is not ready, it should pick it before a higher ordinal", expectedCandidate: "etcd-0",
			members: []etcdMember{member("etcd-0", "slow", false, time.Hour), member("etcd-1", "slow", true, time.Hour), member("etcd-2", "slow", true, time.Hour)}},
		{name: "When a migration is undone and a stalled member is not the highest ordinal, it should pick the stalled member", expectedCandidate: "etcd-1",
			members: []etcdMember{member("etcd-0", "fast", true, time.Hour), member("etcd-1", "slow", false, time.Hour), member("etcd-2", "slow", true, time.Hour)}},
		{name: "When two members are not ready, it should report MigrationBlocked",
			members:        []etcdMember{member("etcd-0", "slow", false, time.Hour), member("etcd-1", "slow", false, time.Hour), member("etcd-2", "slow", true, time.Hour)},
			expectedReason: hyperv1.EtcdStorageClassMigrationBlockedReason, expectedMessage: "member etcd-0 is not ready"},
		{name: "When the candidate's PVC is being deleted and its pod still runs, it should pick it to delete the pod", expectedCandidate: "etcd-2",
			members: []etcdMember{member("etcd-0", "slow", true, time.Hour), member("etcd-1", "slow", true, time.Hour),
				{name: "etcd-2", pvc: etcdSCTestPVC("etcd-2", "slow", true), pod: etcdSCTestPod("etcd-2", true, time.Hour)}}},
		{name: "When the StorageClass is set back while a member's PVC is being deleted and its pod still runs, it should pick it to delete the pod", expectedCandidate: "etcd-2",
			members: []etcdMember{member("etcd-0", "fast", true, time.Hour), member("etcd-1", "fast", true, time.Hour),
				{name: "etcd-2", pvc: etcdSCTestPVC("etcd-2", "fast", true), pod: etcdSCTestPod("etcd-2", true, time.Hour)}}},
		{name: "When the StorageClass is set back while a member's PVC is being deleted and another member is syncing, it should wait for it",
			members: []etcdMember{member("etcd-0", "fast", false, time.Minute), member("etcd-1", "fast", true, time.Hour),
				{name: "etcd-2", pvc: etcdSCTestPVC("etcd-2", "fast", true), pod: etcdSCTestPod("etcd-2", true, time.Hour)}},
			expectedReason: hyperv1.EtcdStorageClassMigratingReason, expectedMessage: "waiting for member etcd-0 to become ready"},
		{name: "When the StorageClass is set back while a member's PVC is being deleted and its pod is gone, it should wait for the PVC",
			members: []etcdMember{member("etcd-0", "fast", true, time.Hour), member("etcd-1", "fast", true, time.Hour),
				{name: "etcd-2", pvc: etcdSCTestPVC("etcd-2", "fast", true)}},
			expectedReason: hyperv1.EtcdStorageClassMigratingReason, expectedMessage: "waiting for the volume of member etcd-2 to be deleted"},
		{name: "When the candidate's PVC is being deleted and its pod is gone, it should wait for the PVC",
			members: []etcdMember{member("etcd-0", "slow", true, time.Hour), member("etcd-1", "slow", true, time.Hour),
				{name: "etcd-2", pvc: etcdSCTestPVC("etcd-2", "slow", true)}},
			expectedReason: hyperv1.EtcdStorageClassMigratingReason, expectedMessage: "waiting for the volume of member etcd-2 to be deleted"},
		{name: "When the candidate's PVC and pod are both being deleted, it should wait for the PVC",
			members: []etcdMember{member("etcd-0", "slow", true, time.Hour), member("etcd-1", "slow", true, time.Hour),
				{name: "etcd-2", pvc: etcdSCTestPVC("etcd-2", "slow", true), pod: deletingPod(etcdSCTestPod("etcd-2", true, time.Hour))}},
			expectedReason: hyperv1.EtcdStorageClassMigratingReason, expectedMessage: "waiting for the volume of member etcd-2 to be deleted"},
		{name: "When every member is moved, it should wait for the members to settle",
			members:        []etcdMember{member("etcd-0", "fast", true, time.Hour), member("etcd-1", "fast", true, time.Hour)},
			expectedReason: hyperv1.EtcdStorageClassMigratingReason, expectedMessage: "waiting for the members to settle"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			step, candidate := nextEtcdMember(tc.members, target, "progress")
			if tc.expectedCandidate != "" {
				g.Expect(candidate).ToNot(BeNil())
				g.Expect(candidate.name).To(Equal(tc.expectedCandidate))
				return
			}
			g.Expect(candidate).To(BeNil())
			g.Expect(step.reason).To(Equal(tc.expectedReason))
			g.Expect(step.message).To(ContainSubstring(tc.expectedMessage))
		})
	}
}

func TestHostedControlPlaneReconciler_RecreateEtcdStatefulSet(t *testing.T) {
	t.Parallel()
	target := etcdStorageClassTarget{statefulSet: "etcd", storageClass: "fast"}
	deletingSTS := etcdSCTestSTS("etcd", 3, "slow")
	deletingSTS.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	deletingSTS.Finalizers = []string{"orphan"}
	testCases := []struct {
		name          string
		sts           *appsv1.StatefulSet
		getError      error
		deleteError   error
		expectErr     bool
		expectDeleted bool
	}{
		{name: "When the template uses another StorageClass, it should delete the StatefulSet with orphan propagation",
			sts: etcdSCTestSTS("etcd", 3, "slow"), expectDeleted: true},
		{name: "When the template uses the StorageClass, it should keep the StatefulSet", sts: etcdSCTestSTS("etcd", 3, "fast")},
		{name: "When etcd has a single member, it should keep the StatefulSet", sts: etcdSCTestSTS("etcd", 1, "slow")},
		{name: "When the StatefulSet is being deleted, it should not delete it again", sts: deletingSTS},
		{name: "When the StatefulSet does not exist, it should do nothing"},
		{name: "When the StatefulSet changed since it was read, it should leave it for the next reconcile", sts: etcdSCTestSTS("etcd", 3, "slow"),
			deleteError: apierrors.NewConflict(appsv1.Resource("statefulsets"), "etcd", fmt.Errorf("precondition"))},
		{name: "When the StatefulSet cannot be read, it should return the error", sts: etcdSCTestSTS("etcd", 3, "slow"),
			getError: fmt.Errorf("injected"), expectErr: true},
		{name: "When the deletion fails, it should return the error", sts: etcdSCTestSTS("etcd", 3, "slow"),
			deleteError: fmt.Errorf("injected"), expectErr: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			var options client.DeleteOptions
			deleted := false
			builder := fake.NewClientBuilder().WithScheme(api.Scheme)
			if tc.sts != nil {
				builder = builder.WithObjects(tc.sts)
			}
			c := builder.WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if tc.getError != nil {
						return tc.getError
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					options.ApplyOptions(opts)
					if tc.deleteError != nil {
						return tc.deleteError
					}
					deleted = true
					return c.Delete(ctx, obj, opts...)
				},
			}).Build()
			r := &HostedControlPlaneReconciler{Client: c}

			err := r.recreateEtcdStatefulSet(t.Context(), etcdSCTestNamespace, target)
			if tc.expectErr {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(deleted).To(Equal(tc.expectDeleted))
			if tc.expectDeleted {
				g.Expect(ptr.Deref(options.PropagationPolicy, "")).To(Equal(metav1.DeletePropagationOrphan))
				g.Expect(options.Preconditions).ToNot(BeNil())
				g.Expect(ptr.Deref(options.Preconditions.UID, "")).To(Equal(tc.sts.UID))
				g.Expect(options.Preconditions.ResourceVersion).ToNot(BeNil())
			}
		})
	}
}

func TestHostedControlPlaneReconciler_RecreateEtcdStatefulSets(t *testing.T) {
	t.Parallel()
	hcp := func(mutate ...func(*hyperv1.HostedControlPlane)) *hyperv1.HostedControlPlane {
		h := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Namespace: etcdSCTestNamespace, Name: "example"},
			Spec: hyperv1.HostedControlPlaneSpec{Etcd: hyperv1.EtcdSpec{ManagementType: hyperv1.Managed, Managed: &hyperv1.ManagedEtcdSpec{
				Storage: hyperv1.ManagedEtcdStorageSpec{Type: hyperv1.PersistentVolumeEtcdStorage,
					PersistentVolume: &hyperv1.PersistentVolumeEtcdStorageSpec{StorageClassName: ptr.To("fast")}},
				Shards: []hyperv1.ManagedEtcdShardSpec{{Name: "events", Replicas: 3, Storage: hyperv1.ManagedEtcdShardStorageSpec{
					Type: hyperv1.PersistentVolumeEtcdShardStorage, PersistentVolume: hyperv1.ManagedEtcdShardPersistentVolumeSpec{}}}},
			}}},
		}
		for _, m := range mutate {
			m(h)
		}
		return h
	}
	testCases := []struct {
		name          string
		hcp           *hyperv1.HostedControlPlane
		applied       []string
		expectDeleted []string
	}{
		{name: "When the components of both StatefulSets were applied, it should recreate both", hcp: hcp(),
			applied: []string{"etcd", "etcd-events"}, expectDeleted: []string{"etcd", "etcd-events"}},
		{name: "When only the main component was applied, it should recreate only the main StatefulSet", hcp: hcp(),
			applied: []string{"etcd"}, expectDeleted: []string{"etcd"}},
		{name: "When no component was applied, it should keep both StatefulSets", hcp: hcp()},
		{name: "When etcd is unmanaged, it should keep both StatefulSets", applied: []string{"etcd", "etcd-events"},
			hcp: hcp(func(h *hyperv1.HostedControlPlane) { h.Spec.Etcd.ManagementType = hyperv1.Unmanaged })},
		{name: "When the HostedControlPlane is being deleted, it should keep both StatefulSets", applied: []string{"etcd", "etcd-events"},
			hcp: hcp(func(h *hyperv1.HostedControlPlane) { h.DeletionTimestamp = &metav1.Time{Time: time.Now()} })},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			c := fake.NewClientBuilder().WithScheme(api.Scheme).
				WithObjects(etcdSCTestSTS("etcd", 3, "slow"), etcdSCTestSTS("etcd-events", 3, "slow")).Build()
			r := &HostedControlPlaneReconciler{Client: c}

			r.recreateEtcdStatefulSets(t.Context(), tc.hcp, sets.New(tc.applied...))
			for _, name := range []string{"etcd", "etcd-events"} {
				err := c.Get(t.Context(), client.ObjectKey{Namespace: etcdSCTestNamespace, Name: name}, &appsv1.StatefulSet{})
				if slicesContains(tc.expectDeleted, name) {
					g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "%s should be deleted", name)
				} else {
					g.Expect(err).ToNot(HaveOccurred(), "%s should be kept", name)
				}
			}
		})
	}
}

func TestHostedControlPlaneReconciler_ReplaceEtcdMember(t *testing.T) {
	t.Parallel()
	target := etcdStorageClassTarget{statefulSet: "etcd", storageClass: "fast"}
	testCases := []struct {
		name            string
		recoveryJob     bool
		noPod           bool
		pvcDeleting     bool
		deleteError     error
		expectErr       bool
		expectDeleted   bool
		expectedReason  string
		expectedMessage string
	}{
		{name: "When no recovery runs, it should delete the PVC and the pod", expectDeleted: true,
			expectedReason: hyperv1.EtcdStorageClassMigratingReason, expectedMessage: "replacing member etcd-2"},
		{name: "When the member has no pod, it should delete only the PVC", noPod: true, expectDeleted: true,
			expectedReason: hyperv1.EtcdStorageClassMigratingReason, expectedMessage: "replacing member etcd-2"},
		{name: "When etcd recovery runs, it should report MigrationBlocked and delete nothing", recoveryJob: true,
			expectedReason: hyperv1.EtcdStorageClassMigrationBlockedReason, expectedMessage: "waiting for etcd recovery to finish"},
		{name: "When a deletion fails, it should return the error", deleteError: fmt.Errorf("injected"), expectErr: true},
		{name: "When the PVC is already being deleted, it should delete only the pod", pvcDeleting: true, expectDeleted: true,
			expectedReason: hyperv1.EtcdStorageClassMigratingReason, expectedMessage: "replacing member etcd-2"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			pvc, pod := etcdSCTestPVC("etcd-2", "slow", tc.pvcDeleting), etcdSCTestPod("etcd-2", true, time.Hour)
			objects := []client.Object{pvc.DeepCopy(), pod.DeepCopy()}
			if tc.recoveryJob {
				objects = append(objects, etcdrecoverymanifests.EtcdRecoveryJob(etcdSCTestNamespace))
			}
			var deletedPVC bool
			c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objects...).
				WithInterceptorFuncs(interceptor.Funcs{
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						if tc.deleteError != nil {
							return tc.deleteError
						}
						if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
							deletedPVC = true
						}
						return c.Delete(ctx, obj, opts...)
					},
				}).Build()
			r := &HostedControlPlaneReconciler{Client: c}
			member := etcdMember{name: "etcd-2", pvc: pvc, pod: pod}
			if tc.noPod {
				member.pod = nil
			}
			step, err := r.replaceEtcdMember(t.Context(), etcdSCTestNamespace, member, target, "progress")
			if tc.expectErr {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(step.reason).To(Equal(tc.expectedReason))
			g.Expect(step.message).To(ContainSubstring(tc.expectedMessage))
			podErr := c.Get(t.Context(), client.ObjectKeyFromObject(pod), &corev1.Pod{})
			g.Expect(apierrors.IsNotFound(podErr)).To(Equal(tc.expectDeleted && !tc.noPod))
			if tc.pvcDeleting {
				// The PVC keeps its finalizer, so it stays, and it is not deleted again.
				g.Expect(deletedPVC).To(BeFalse())
				return
			}
			pvcErr := c.Get(t.Context(), client.ObjectKeyFromObject(pvc), &corev1.PersistentVolumeClaim{})
			g.Expect(apierrors.IsNotFound(pvcErr)).To(Equal(tc.expectDeleted))
		})
	}
}

func TestEtcdMember_Created(t *testing.T) {
	t.Parallel()
	older, newer := time.Now().Add(-time.Hour), time.Now().Add(-time.Minute)
	pvc := etcdSCTestPVC("etcd-0", "fast", false)
	pvc.CreationTimestamp = metav1.NewTime(older)
	pod := etcdSCTestPod("etcd-0", true, time.Minute)
	pod.CreationTimestamp = metav1.NewTime(newer)
	t.Run("When the member has a PVC and a pod, it should return the later creation", func(t *testing.T) {
		NewWithT(t).Expect(etcdMember{pvc: pvc, pod: pod}.created()).To(BeTemporally("==", newer))
	})
	t.Run("When the member has only a PVC, it should return its creation", func(t *testing.T) {
		NewWithT(t).Expect(etcdMember{pvc: pvc}.created()).To(BeTemporally("==", older))
	})
	t.Run("When the member has neither, it should return zero", func(t *testing.T) {
		NewWithT(t).Expect(etcdMember{}.created().IsZero()).To(BeTrue())
	})
}

func TestHostedControlPlaneReconciler_MarkEtcdVolumesUnknown(t *testing.T) {
	t.Parallel()
	condition := func(conditionType hyperv1.ConditionType, status metav1.ConditionStatus, reason string) metav1.Condition {
		return metav1.Condition{Type: string(conditionType), Status: status, Reason: reason, LastTransitionTime: metav1.Now()}
	}
	for _, tc := range []struct {
		name       string
		conditions []metav1.Condition
		patchError error
		expected   map[hyperv1.ConditionType]string // condition type to reason, empty means absent
	}{
		{
			name: "When both etcd volume conditions are True, it should persist Unknown for both",
			conditions: []metav1.Condition{
				condition(hyperv1.EtcdVolumeSizeUpToDate, metav1.ConditionTrue, hyperv1.AsExpectedReason),
				condition(hyperv1.EtcdStorageClassUpToDate, metav1.ConditionTrue, hyperv1.AsExpectedReason),
			},
			expected: map[hyperv1.ConditionType]string{
				hyperv1.EtcdVolumeSizeUpToDate:   hyperv1.StatusUnknownReason,
				hyperv1.EtcdStorageClassUpToDate: hyperv1.StatusUnknownReason,
			},
		},
		{
			name:       "When only the StorageClass condition is True, it should persist Unknown for it alone",
			conditions: []metav1.Condition{condition(hyperv1.EtcdStorageClassUpToDate, metav1.ConditionTrue, hyperv1.AsExpectedReason)},
			expected: map[hyperv1.ConditionType]string{
				hyperv1.EtcdVolumeSizeUpToDate:   "",
				hyperv1.EtcdStorageClassUpToDate: hyperv1.StatusUnknownReason,
			},
		},
		{
			name:       "When the StorageClass condition is not True, it should leave it as is",
			conditions: []metav1.Condition{condition(hyperv1.EtcdStorageClassUpToDate, metav1.ConditionFalse, hyperv1.EtcdStorageClassMigratingReason)},
			expected:   map[hyperv1.ConditionType]string{hyperv1.EtcdStorageClassUpToDate: hyperv1.EtcdStorageClassMigratingReason},
		},
		{
			name:       "When the status patch fails, it should keep the earlier condition and not panic",
			conditions: []metav1.Condition{condition(hyperv1.EtcdStorageClassUpToDate, metav1.ConditionTrue, hyperv1.AsExpectedReason)},
			patchError: fmt.Errorf("boom"),
			expected:   map[hyperv1.ConditionType]string{hyperv1.EtcdStorageClassUpToDate: hyperv1.AsExpectedReason},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "hcp", Namespace: etcdSCTestNamespace, Generation: 2},
				Status:     hyperv1.HostedControlPlaneStatus{Conditions: tc.conditions},
			}
			c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hcp.DeepCopy()).
				WithStatusSubresource(&hyperv1.HostedControlPlane{}).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						if tc.patchError != nil {
							return tc.patchError
						}
						return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
					},
				}).Build()
			r := &HostedControlPlaneReconciler{Client: c}
			r.markEtcdVolumesUnknown(t.Context(), hcp)

			updated := &hyperv1.HostedControlPlane{}
			g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(hcp), updated)).To(Succeed())
			for conditionType, reason := range tc.expected {
				found := meta.FindStatusCondition(updated.Status.Conditions, string(conditionType))
				if reason == "" {
					g.Expect(found).To(BeNil(), "condition %s", conditionType)
					continue
				}
				g.Expect(found).ToNot(BeNil(), "condition %s", conditionType)
				g.Expect(found.Reason).To(Equal(reason), "condition %s", conditionType)
				if reason == hyperv1.StatusUnknownReason {
					g.Expect(found.Status).To(Equal(metav1.ConditionUnknown))
					g.Expect(found.ObservedGeneration).To(Equal(int64(2)))
				}
			}
		})
	}
}
