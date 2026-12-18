package hostedcontrolplane

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/api"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const etcdResizeTestNamespace = "clusters-example"

func etcdResizeTestSTS(name string, replicas int32) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: etcdResizeTestNamespace},
		Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To(replicas)},
	}
}

func etcdResizeTestPVC(name, request, capacity string, mutate ...func(*corev1.PersistentVolumeClaim)) *corev1.PersistentVolumeClaim {
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: etcdResizeTestNamespace},
		Spec: corev1.PersistentVolumeClaimSpec{
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(request)}},
		},
		Status: corev1.PersistentVolumeClaimStatus{
			Phase:    corev1.ClaimBound,
			Capacity: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(capacity)},
		},
	}
	for _, m := range mutate {
		m(pvc)
	}
	return pvc
}

func etcdResizeTestEmptyDirSTS(name, sizeLimit string) *appsv1.StatefulSet {
	sts := etcdResizeTestSTS(name, 1)
	sts.Spec.Template.Spec.Volumes = []corev1.Volume{{
		Name:         "data",
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptr.To(resource.MustParse(sizeLimit))}},
	}}
	return sts
}

func TestHostedControlPlaneReconciler_ReconcileEtcdVolumeSize(t *testing.T) {
	t.Parallel()

	pending := func(pvc *corev1.PersistentVolumeClaim) {
		pvc.Status.Phase = corev1.ClaimPending
		pvc.Status.Capacity = nil
	}
	deleting := func(pvc *corev1.PersistentVolumeClaim) {
		pvc.DeletionTimestamp = ptr.To(metav1.Now())
		pvc.Finalizers = []string{"kubernetes.io/pvc-protection"}
	}
	withCondition := func(conditionType corev1.PersistentVolumeClaimConditionType, message string) func(*corev1.PersistentVolumeClaim) {
		return func(pvc *corev1.PersistentVolumeClaim) {
			pvc.Status.Conditions = append(pvc.Status.Conditions, corev1.PersistentVolumeClaimCondition{Type: conditionType, Status: corev1.ConditionTrue, Message: message})
		}
	}
	infeasible := func(pvc *corev1.PersistentVolumeClaim) {
		pvc.Status.AllocatedResourceStatuses = map[corev1.ResourceName]corev1.ClaimResourceStatus{corev1.ResourceStorage: corev1.PersistentVolumeClaimControllerResizeInfeasible}
	}
	shards := func(s ...hyperv1.ManagedEtcdShardSpec) func(*hyperv1.HostedControlPlane) {
		return func(hcp *hyperv1.HostedControlPlane) { hcp.Spec.Etcd.Managed.Shards = s }
	}
	shard := func(name string, storageType hyperv1.ManagedEtcdShardStorageType) hyperv1.ManagedEtcdShardSpec {
		return hyperv1.ManagedEtcdShardSpec{Name: name, Replicas: 1, Storage: hyperv1.ManagedEtcdShardStorageSpec{Type: storageType}}
	}

	testCases := []struct {
		name            string
		mutateHCP       func(*hyperv1.HostedControlPlane)
		objects         []client.Object
		patchErrors     map[string]error
		listError       error
		getError        error
		expectedStatus  metav1.ConditionStatus // empty means the condition is absent
		expectedReason  string
		expectedMessage []string
		expectedSuffix  string
		absentMessage   []string
		expectedSizes   map[string]string
		expectUntouched bool // the pre-existing condition is left as is
		expectError     bool
	}{
		{
			name:           "When all volumes have the desired capacity, it should report True",
			objects:        []client.Object{etcdResizeTestSTS("etcd", 1), etcdResizeTestPVC("data-etcd-0", "16Gi", "16Gi")},
			expectedStatus: metav1.ConditionTrue,
			expectedReason: hyperv1.AsExpectedReason,
			expectedSizes:  map[string]string{"data-etcd-0": "16Gi"},
		},
		{
			name:           "When a pre-provisioned volume is larger than its request, it should report True without patching",
			objects:        []client.Object{etcdResizeTestSTS("etcd", 1), etcdResizeTestPVC("data-etcd-0", "8Gi", "100Gi")},
			expectedStatus: metav1.ConditionTrue,
			expectedReason: hyperv1.AsExpectedReason,
			expectedSizes:  map[string]string{"data-etcd-0": "8Gi"},
		},
		{
			name: "When one HA member has no volume and the others are done, it should report Resizing naming only that volume",
			objects: []client.Object{etcdResizeTestSTS("etcd", 3),
				etcdResizeTestPVC("data-etcd-0", "16Gi", "16Gi"), etcdResizeTestPVC("data-etcd-2", "16Gi", "16Gi")},
			expectedStatus:  metav1.ConditionFalse,
			expectedReason:  hyperv1.EtcdVolumeResizingReason,
			expectedMessage: []string{"data-etcd-1: not found"},
			absentMessage:   []string{"data-etcd-0", "data-etcd-2"},
		},
		{
			name:            "When a manual expansion above the spec is still in progress, it should not patch and report Resizing",
			objects:         []client.Object{etcdResizeTestSTS("etcd", 1), etcdResizeTestPVC("data-etcd-0", "32Gi", "8Gi")},
			expectedStatus:  metav1.ConditionFalse,
			expectedReason:  hyperv1.EtcdVolumeResizingReason,
			expectedMessage: []string{"capacity 8Gi, waiting for 16Gi"},
			expectedSizes:   map[string]string{"data-etcd-0": "32Gi"},
		},
		{
			name: "When a resize error condition is False, it should ignore it",
			objects: []client.Object{etcdResizeTestSTS("etcd", 1), etcdResizeTestPVC("data-etcd-0", "16Gi", "8Gi", func(pvc *corev1.PersistentVolumeClaim) {
				pvc.Status.Conditions = []corev1.PersistentVolumeClaimCondition{{Type: corev1.PersistentVolumeClaimControllerResizeError, Status: corev1.ConditionFalse, Message: "old failure"}}
			})},
			expectedStatus: metav1.ConditionFalse,
			expectedReason: hyperv1.EtcdVolumeResizingReason,
			absentMessage:  []string{"old failure"},
		},
		{
			name: "When the node resize is infeasible, it should report ResizeFailed",
			objects: []client.Object{etcdResizeTestSTS("etcd", 1), etcdResizeTestPVC("data-etcd-0", "16Gi", "8Gi", func(pvc *corev1.PersistentVolumeClaim) {
				pvc.Status.AllocatedResourceStatuses = map[corev1.ResourceName]corev1.ClaimResourceStatus{corev1.ResourceStorage: corev1.PersistentVolumeClaimNodeResizeInfeasible}
			})},
			expectedStatus:  metav1.ConditionFalse,
			expectedReason:  hyperv1.EtcdVolumeResizeFailedReason,
			expectedMessage: []string{"NodeResizeInfeasible"},
		},
		{
			name:           "When the capacity is reached despite a stale infeasible status, it should report True",
			objects:        []client.Object{etcdResizeTestSTS("etcd", 1), etcdResizeTestPVC("data-etcd-0", "16Gi", "16Gi", infeasible)},
			expectedStatus: metav1.ConditionTrue,
			expectedReason: hyperv1.AsExpectedReason,
		},
		{
			name:            "When the patch conflicts, it should report Resizing rather than ResizeFailed",
			objects:         []client.Object{etcdResizeTestSTS("etcd", 1), etcdResizeTestPVC("data-etcd-0", "8Gi", "8Gi")},
			patchErrors:     map[string]error{"data-etcd-0": apierrors.NewConflict(corev1.Resource("persistentvolumeclaims"), "data-etcd-0", errors.New("modified"))},
			expectedStatus:  metav1.ConditionFalse,
			expectedReason:  hyperv1.EtcdVolumeResizingReason,
			expectedMessage: []string{"data-etcd-0: changed concurrently, retrying"},
			expectedSizes:   map[string]string{"data-etcd-0": "8Gi"},
		},
		{
			name:      "When an emptyDir shard is held below the desired size, it should name it and stay True",
			mutateHCP: shards(shard("memory", hyperv1.EmptyDirEtcdShardStorage)),
			objects: []client.Object{etcdResizeTestSTS("etcd", 1), etcdResizeTestPVC("data-etcd-0", "16Gi", "16Gi"),
				etcdResizeTestEmptyDirSTS("etcd-memory", "8Gi")},
			expectedStatus:  metav1.ConditionTrue,
			expectedReason:  hyperv1.AsExpectedReason,
			expectedMessage: []string{"etcd-memory: emptyDir volume is not resized and stays at 8Gi"},
		},
		{
			name:      "When an emptyDir shard already has the desired size, it should not mention it",
			mutateHCP: shards(shard("memory", hyperv1.EmptyDirEtcdShardStorage)),
			objects: []client.Object{etcdResizeTestSTS("etcd", 1), etcdResizeTestPVC("data-etcd-0", "16Gi", "16Gi"),
				etcdResizeTestEmptyDirSTS("etcd-memory", "16Gi")},
			expectedStatus: metav1.ConditionTrue,
			expectedReason: hyperv1.AsExpectedReason,
			absentMessage:  []string{"etcd-memory"},
		},
		{
			name:      "When an emptyDir shard is held and volumes are resizing, it should name both",
			mutateHCP: shards(shard("memory", hyperv1.EmptyDirEtcdShardStorage)),
			objects: []client.Object{etcdResizeTestSTS("etcd", 1), etcdResizeTestPVC("data-etcd-0", "8Gi", "8Gi"),
				etcdResizeTestEmptyDirSTS("etcd-memory", "8Gi")},
			expectedStatus:  metav1.ConditionFalse,
			expectedReason:  hyperv1.EtcdVolumeResizingReason,
			expectedMessage: []string{"etcd-memory", "data-etcd-0"},
		},
		{
			name:           "When a volume was manually expanded above the spec, it should not shrink it",
			objects:        []client.Object{etcdResizeTestSTS("etcd", 1), etcdResizeTestPVC("data-etcd-0", "32Gi", "32Gi")},
			expectedStatus: metav1.ConditionTrue,
			expectedReason: hyperv1.AsExpectedReason,
			expectedSizes:  map[string]string{"data-etcd-0": "32Gi"},
		},
		{
			name:            "When volumes are smaller than the spec, it should grow them and report Resizing",
			objects:         []client.Object{etcdResizeTestSTS("etcd", 3), etcdResizeTestPVC("data-etcd-0", "8Gi", "8Gi"), etcdResizeTestPVC("data-etcd-1", "8Gi", "8Gi"), etcdResizeTestPVC("data-etcd-2", "8Gi", "8Gi")},
			expectedStatus:  metav1.ConditionFalse,
			expectedReason:  hyperv1.EtcdVolumeResizingReason,
			expectedMessage: []string{"data-etcd-0", "data-etcd-1", "data-etcd-2"},
			expectedSizes:   map[string]string{"data-etcd-0": "16Gi", "data-etcd-1": "16Gi", "data-etcd-2": "16Gi"},
		},
		{
			name: "When the file system resize is pending, it should report Resizing with the PVC messages",
			objects: []client.Object{etcdResizeTestSTS("etcd", 1), etcdResizeTestPVC("data-etcd-0", "16Gi", "8Gi",
				withCondition(corev1.PersistentVolumeClaimResizing, "controller is resizing"),
				withCondition(corev1.PersistentVolumeClaimFileSystemResizePending, "waiting for node"))},
			expectedStatus:  metav1.ConditionFalse,
			expectedReason:  hyperv1.EtcdVolumeResizingReason,
			expectedMessage: []string{"data-etcd-0", "Resizing controller is resizing", "FileSystemResizePending waiting for node"},
		},
		{
			name:            "When one HA patch is rejected, it should resize the others and report ResizeFailed",
			objects:         []client.Object{etcdResizeTestSTS("etcd", 3), etcdResizeTestPVC("data-etcd-0", "8Gi", "8Gi"), etcdResizeTestPVC("data-etcd-1", "8Gi", "8Gi"), etcdResizeTestPVC("data-etcd-2", "8Gi", "8Gi")},
			patchErrors:     map[string]error{"data-etcd-1": apierrors.NewForbidden(corev1.Resource("persistentvolumeclaims"), "data-etcd-1", errors.New("exceeded quota"))},
			expectedStatus:  metav1.ConditionFalse,
			expectedReason:  hyperv1.EtcdVolumeResizeFailedReason,
			expectedMessage: []string{"data-etcd-1: failed to request 16Gi: the API server rejected it (Forbidden)", "data-etcd-2"},
			expectedSizes:   map[string]string{"data-etcd-0": "16Gi", "data-etcd-1": "8Gi", "data-etcd-2": "16Gi"},
		},
		{
			name:            "When a PVC reports an infeasible resize, it should report ResizeFailed",
			objects:         []client.Object{etcdResizeTestSTS("etcd", 1), etcdResizeTestPVC("data-etcd-0", "16Gi", "8Gi", infeasible)},
			expectedStatus:  metav1.ConditionFalse,
			expectedReason:  hyperv1.EtcdVolumeResizeFailedReason,
			expectedMessage: []string{"data-etcd-0", "ControllerResizeInfeasible"},
		},
		{
			name:            "When a PVC reports a resize error condition, it should report ResizeFailed",
			objects:         []client.Object{etcdResizeTestSTS("etcd", 1), etcdResizeTestPVC("data-etcd-0", "16Gi", "8Gi", withCondition(corev1.PersistentVolumeClaimNodeResizeError, "resize2fs failed"))},
			expectedStatus:  metav1.ConditionFalse,
			expectedReason:  hyperv1.EtcdVolumeResizeFailedReason,
			expectedMessage: []string{"NodeResizeError (see the PVC conditions)"},
			absentMessage:   []string{"resize2fs failed"},
		},
		{
			name:            "When a PVC is pending, it should not patch it and report Resizing",
			objects:         []client.Object{etcdResizeTestSTS("etcd", 1), etcdResizeTestPVC("data-etcd-0", "8Gi", "8Gi", pending)},
			expectedStatus:  metav1.ConditionFalse,
			expectedReason:  hyperv1.EtcdVolumeResizingReason,
			expectedMessage: []string{"data-etcd-0", "Pending"},
			expectedSizes:   map[string]string{"data-etcd-0": "8Gi"},
		},
		{
			name:            "When a PVC is being deleted, it should not patch it and report Resizing",
			objects:         []client.Object{etcdResizeTestSTS("etcd", 1), etcdResizeTestPVC("data-etcd-0", "8Gi", "8Gi", deleting)},
			expectedStatus:  metav1.ConditionFalse,
			expectedReason:  hyperv1.EtcdVolumeResizingReason,
			expectedMessage: []string{"data-etcd-0: being deleted"},
			expectedSizes:   map[string]string{"data-etcd-0": "8Gi"},
		},
		{
			name:            "When no PVCs exist yet, it should not report True",
			objects:         []client.Object{etcdResizeTestSTS("etcd", 3)},
			expectedStatus:  metav1.ConditionFalse,
			expectedReason:  hyperv1.EtcdVolumeResizingReason,
			expectedMessage: []string{"data-etcd-0: not found", "data-etcd-1: not found", "data-etcd-2: not found"},
		},
		{
			name:            "When the StatefulSet is scaled to zero and has no PVCs, it should not report True",
			objects:         []client.Object{etcdResizeTestSTS("etcd", 0)},
			expectedStatus:  metav1.ConditionFalse,
			expectedReason:  hyperv1.EtcdVolumeResizingReason,
			expectedMessage: []string{"data-etcd-0: not found"},
		},
		{
			name:            "When the StatefulSet is missing, it should still grow its PVCs and not report True",
			objects:         []client.Object{etcdResizeTestPVC("data-etcd-0", "8Gi", "8Gi")},
			expectedStatus:  metav1.ConditionFalse,
			expectedReason:  hyperv1.EtcdVolumeResizingReason,
			expectedMessage: []string{"StatefulSet etcd not found"},
			expectedSizes:   map[string]string{"data-etcd-0": "16Gi"},
		},
		{
			name: "When shards mix PersistentVolume and EmptyDir storage, it should only grow volumes of PersistentVolume shards",
			mutateHCP: func(hcp *hyperv1.HostedControlPlane) {
				ownClass := shard("leases", hyperv1.PersistentVolumeEtcdShardStorage)
				ownClass.Storage.PersistentVolume.StorageClassName = "fast"
				shards(shard("events", ""), ownClass, shard("memory", hyperv1.EmptyDirEtcdShardStorage))(hcp)
			},
			objects: []client.Object{
				etcdResizeTestSTS("etcd", 1), etcdResizeTestSTS("etcd-events", 1), etcdResizeTestSTS("etcd-leases", 1), etcdResizeTestSTS("etcd-memory", 1),
				etcdResizeTestPVC("data-etcd-0", "16Gi", "16Gi"),
				etcdResizeTestPVC("data-etcd-events-0", "8Gi", "8Gi"),
				etcdResizeTestPVC("data-etcd-leases-0", "8Gi", "8Gi"),
				etcdResizeTestPVC("data-etcd-memory-0", "8Gi", "8Gi"),
				etcdResizeTestPVC("data-other-0", "8Gi", "8Gi"),
			},
			expectedStatus:  metav1.ConditionFalse,
			expectedReason:  hyperv1.EtcdVolumeResizingReason,
			expectedMessage: []string{"data-etcd-events-0", "data-etcd-leases-0"},
			expectedSizes: map[string]string{
				"data-etcd-0": "16Gi", "data-etcd-events-0": "16Gi", "data-etcd-leases-0": "16Gi",
				"data-etcd-memory-0": "8Gi", "data-other-0": "8Gi",
			},
		},
		{
			name:      "When there is no size, it should remove the condition",
			mutateHCP: func(hcp *hyperv1.HostedControlPlane) { hcp.Spec.Etcd.Managed.Storage.PersistentVolume.Size = nil },
		},
		{
			name:      "When there is no persistentVolume, it should remove the condition",
			mutateHCP: func(hcp *hyperv1.HostedControlPlane) { hcp.Spec.Etcd.Managed.Storage.PersistentVolume = nil },
		},
		{
			name:      "When managed is nil, it should remove the condition",
			mutateHCP: func(hcp *hyperv1.HostedControlPlane) { hcp.Spec.Etcd.Managed = nil },
		},
		{
			name:      "When etcd is unmanaged, it should remove the condition",
			mutateHCP: func(hcp *hyperv1.HostedControlPlane) { hcp.Spec.Etcd.ManagementType = hyperv1.Unmanaged },
		},
		{
			name:            "When the HostedControlPlane is paused, it should not touch volumes or the condition",
			mutateHCP:       func(hcp *hyperv1.HostedControlPlane) { hcp.Spec.PausedUntil = ptr.To("true") },
			objects:         []client.Object{etcdResizeTestSTS("etcd", 1), etcdResizeTestPVC("data-etcd-0", "8Gi", "8Gi")},
			expectUntouched: true,
			expectedSizes:   map[string]string{"data-etcd-0": "8Gi"},
		},
		{
			name:            "When the HostedControlPlane is being deleted, it should not touch volumes or the condition",
			mutateHCP:       func(hcp *hyperv1.HostedControlPlane) { hcp.DeletionTimestamp = ptr.To(metav1.Now()) },
			objects:         []client.Object{etcdResizeTestSTS("etcd", 1), etcdResizeTestPVC("data-etcd-0", "8Gi", "8Gi")},
			expectUntouched: true,
			expectedSizes:   map[string]string{"data-etcd-0": "8Gi"},
		},
		{
			name:            "When listing PVCs fails, it should return an error and report Unknown",
			listError:       errors.New("boom"),
			expectError:     true,
			expectedStatus:  metav1.ConditionUnknown,
			expectedReason:  hyperv1.StatusUnknownReason,
			expectedMessage: []string{"failed to read the etcd StatefulSets or PVCs, see the control plane operator logs"},
			absentMessage:   []string{"boom"},
		},
		{
			name:            "When reading the StatefulSet fails, it should return an error and report Unknown",
			getError:        errors.New("boom"),
			expectError:     true,
			expectedStatus:  metav1.ConditionUnknown,
			expectedReason:  hyperv1.StatusUnknownReason,
			expectedMessage: []string{"failed to read the etcd StatefulSets or PVCs, see the control plane operator logs"},
			absentMessage:   []string{"boom"},
		},
		{
			name:            "When reading an emptyDir shard fails, it should return an error and report Unknown",
			mutateHCP:       shards(shard("memory", hyperv1.EmptyDirEtcdShardStorage)),
			getError:        errors.New("boom"),
			expectError:     true,
			expectedStatus:  metav1.ConditionUnknown,
			expectedReason:  hyperv1.StatusUnknownReason,
			expectedMessage: []string{"failed to read the etcd StatefulSets or PVCs, see the control plane operator logs"},
			absentMessage:   []string{"boom"},
		},
		{
			name: "When the configuration is invalid, it should not touch volumes or the condition",
			mutateHCP: func(hcp *hyperv1.HostedControlPlane) {
				meta.SetStatusCondition(&hcp.Status.Conditions, metav1.Condition{Type: string(hyperv1.ValidHostedControlPlaneConfiguration), Status: metav1.ConditionFalse, Reason: hyperv1.InsufficientClusterCapabilitiesReason})
			},
			objects:         []client.Object{etcdResizeTestSTS("etcd", 1), etcdResizeTestPVC("data-etcd-0", "8Gi", "8Gi")},
			expectUntouched: true,
			expectedSizes:   map[string]string{"data-etcd-0": "8Gi"},
		},
		{
			name: "When the configuration has not been validated, it should not touch volumes or the condition",
			mutateHCP: func(hcp *hyperv1.HostedControlPlane) {
				meta.RemoveStatusCondition(&hcp.Status.Conditions, string(hyperv1.ValidHostedControlPlaneConfiguration))
			},
			objects:         []client.Object{etcdResizeTestSTS("etcd", 1), etcdResizeTestPVC("data-etcd-0", "8Gi", "8Gi")},
			expectUntouched: true,
			expectedSizes:   map[string]string{"data-etcd-0": "8Gi"},
		},
		{
			name:           "When an error is huge, it should bound the condition message",
			listError:      errors.New(strings.Repeat("x", 40000)),
			expectError:    true,
			expectedStatus: metav1.ConditionUnknown,
			expectedReason: hyperv1.StatusUnknownReason,
		},
		{
			name: "When the resize progress is huge, it should truncate the condition message",
			objects: []client.Object{etcdResizeTestSTS("etcd", 1), etcdResizeTestPVC("data-etcd-0", "16Gi", "8Gi", func(pvc *corev1.PersistentVolumeClaim) {
				pvc.Status.Conditions = []corev1.PersistentVolumeClaimCondition{
					{Type: corev1.PersistentVolumeClaimResizing, Status: corev1.ConditionTrue, Message: strings.Repeat("y", 40000)},
				}
			})},
			expectedStatus:  metav1.ConditionFalse,
			expectedReason:  hyperv1.EtcdVolumeResizingReason,
			expectedMessage: []string{"data-etcd-0: capacity 8Gi, waiting for 16Gi"},
			expectedSuffix:  "...",
			expectedSizes:   map[string]string{"data-etcd-0": "16Gi"},
		},
		{
			name: "When a claim ordinal is not in canonical form, it should leave the claim alone",
			objects: []client.Object{etcdResizeTestSTS("etcd", 1), etcdResizeTestPVC("data-etcd-0", "16Gi", "16Gi"),
				etcdResizeTestPVC("data-etcd-007", "8Gi", "8Gi"), etcdResizeTestPVC("data-etcd-+1", "8Gi", "8Gi")},
			expectedStatus: metav1.ConditionTrue,
			expectedReason: hyperv1.AsExpectedReason,
			expectedSizes:  map[string]string{"data-etcd-007": "8Gi", "data-etcd-+1": "8Gi"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			previous := metav1.Condition{Type: string(hyperv1.EtcdVolumeSizeUpToDate), Status: metav1.ConditionTrue, Reason: hyperv1.AsExpectedReason}
			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: etcdResizeTestNamespace, Generation: 2},
				Spec: hyperv1.HostedControlPlaneSpec{Etcd: hyperv1.EtcdSpec{
					ManagementType: hyperv1.Managed,
					Managed: &hyperv1.ManagedEtcdSpec{Storage: hyperv1.ManagedEtcdStorageSpec{
						Type:             hyperv1.PersistentVolumeEtcdStorage,
						PersistentVolume: &hyperv1.PersistentVolumeEtcdStorageSpec{Size: ptr.To(resource.MustParse("16Gi"))},
					}},
				}},
				Status: hyperv1.HostedControlPlaneStatus{Conditions: []metav1.Condition{
					{Type: string(hyperv1.ValidHostedControlPlaneConfiguration), Status: metav1.ConditionTrue, Reason: hyperv1.AsExpectedReason},
					previous,
				}},
			}
			if tc.mutateHCP != nil {
				tc.mutateHCP(hcp)
			}

			c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tc.objects...).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if tc.getError != nil {
						return tc.getError
					}
					return c.Get(ctx, key, obj, opts...)
				},
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if tc.listError != nil {
						return tc.listError
					}
					return c.List(ctx, list, opts...)
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if err := tc.patchErrors[obj.GetName()]; err != nil {
						return err
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}).Build()
			r := &HostedControlPlaneReconciler{Client: c}

			err := r.reconcileEtcdVolumeSize(t.Context(), hcp)
			g.Expect(err != nil).To(Equal(tc.expectError), "error: %v", err)

			condition := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.EtcdVolumeSizeUpToDate))
			switch {
			case tc.expectUntouched:
				g.Expect(condition).To(HaveValue(Equal(previous)))
			case tc.expectedStatus == "":
				g.Expect(condition).To(BeNil())
			default:
				g.Expect(condition).ToNot(BeNil())
				g.Expect(condition.Status).To(Equal(tc.expectedStatus), condition.Message)
				g.Expect(condition.Reason).To(Equal(tc.expectedReason))
				g.Expect(condition.ObservedGeneration).To(Equal(int64(2)))
				g.Expect(len(condition.Message)).To(BeNumerically("<=", 32768))
				g.Expect(condition.Message).To(HaveSuffix(tc.expectedSuffix))
				for _, message := range tc.expectedMessage {
					g.Expect(condition.Message).To(ContainSubstring(message))
				}
				for _, message := range tc.absentMessage {
					g.Expect(condition.Message).ToNot(ContainSubstring(message))
				}
			}

			for name, size := range tc.expectedSizes {
				pvc := &corev1.PersistentVolumeClaim{}
				g.Expect(c.Get(t.Context(), client.ObjectKey{Namespace: etcdResizeTestNamespace, Name: name}, pvc)).To(Succeed())
				g.Expect(pvc.Spec.Resources.Requests.Storage().String()).To(Equal(size), name)
			}
		})
	}
}

func TestHostedControlPlaneReconciler_GrowPVC(t *testing.T) {
	t.Parallel()

	t.Run("When the claim has no requests, it should patch it rather than panic", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		pvc := etcdResizeTestPVC("data-etcd-0", "8Gi", "8Gi")
		pvc.Spec.Resources.Requests = nil
		r := &HostedControlPlaneReconciler{Client: fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(pvc.DeepCopy()).Build()}
		g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(pvc), pvc)).To(Succeed())

		pending, failure := r.growPVC(t.Context(), pvc, resource.MustParse("16Gi"))

		g.Expect(failure).To(BeEmpty())
		g.Expect(pending).To(Equal("resize to 16Gi requested"))
		g.Expect(pvc.Spec.Resources.Requests.Storage().String()).To(Equal("16Gi"))
	})

	t.Run("When a larger size was requested concurrently, it should not overwrite it", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(etcdResizeTestPVC("data-etcd-0", "8Gi", "8Gi")).Build()
		r := &HostedControlPlaneReconciler{Client: c}
		key := client.ObjectKey{Namespace: etcdResizeTestNamespace, Name: "data-etcd-0"}
		stale := &corev1.PersistentVolumeClaim{}
		g.Expect(c.Get(t.Context(), key, stale)).To(Succeed())
		concurrent := stale.DeepCopy()
		concurrent.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("32Gi")
		g.Expect(c.Update(t.Context(), concurrent)).To(Succeed())

		pending, failure := r.growPVC(t.Context(), stale, resource.MustParse("16Gi"))

		g.Expect(failure).To(BeEmpty())
		g.Expect(pending).To(Equal("changed concurrently, retrying"))
		live := &corev1.PersistentVolumeClaim{}
		g.Expect(c.Get(t.Context(), key, live)).To(Succeed())
		g.Expect(live.Spec.Resources.Requests.Storage().String()).To(Equal("32Gi"))
	})

	t.Run("When a patch fails with text that changes per attempt, it should report the same message", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		attempt := 0
		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(etcdResizeTestPVC("data-etcd-0", "8Gi", "8Gi")).
			WithInterceptorFuncs(interceptor.Funcs{Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				attempt++
				return fmt.Errorf("read tcp 10.0.0.1:%d: connection reset by peer", 50000+attempt)
			}}).Build()
		r := &HostedControlPlaneReconciler{Client: c}
		grow := func() string {
			pvc := &corev1.PersistentVolumeClaim{}
			g.Expect(c.Get(t.Context(), client.ObjectKey{Namespace: etcdResizeTestNamespace, Name: "data-etcd-0"}, pvc)).To(Succeed())
			_, failure := r.growPVC(t.Context(), pvc, resource.MustParse("16Gi"))
			return failure
		}

		first, second := grow(), grow()

		g.Expect(first).To(Equal("failed to request 16Gi, see the control plane operator logs"))
		g.Expect(second).To(Equal(first))
	})

	t.Run("When a rejection carries text that changes per attempt, it should report the same message", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		attempt := 0
		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(etcdResizeTestPVC("data-etcd-0", "8Gi", "8Gi")).
			WithInterceptorFuncs(interceptor.Funcs{Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				attempt++
				return apierrors.NewBadRequest(fmt.Sprintf(`admission webhook "resize.example.com" denied the request: request id %d`, attempt))
			}}).Build()
		r := &HostedControlPlaneReconciler{Client: c}
		grow := func() string {
			pvc := &corev1.PersistentVolumeClaim{}
			g.Expect(c.Get(t.Context(), client.ObjectKey{Namespace: etcdResizeTestNamespace, Name: "data-etcd-0"}, pvc)).To(Succeed())
			_, failure := r.growPVC(t.Context(), pvc, resource.MustParse("16Gi"))
			return failure
		}

		first, second := grow(), grow()

		g.Expect(first).To(ContainSubstring("the API server rejected it (BadRequest)"))
		g.Expect(first).ToNot(ContainSubstring("request id"))
		g.Expect(second).To(Equal(first))
	})

	t.Run("When a resize error message changes per attempt, it should report the same message", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		r := &HostedControlPlaneReconciler{}
		report := func(attempt int) string {
			pvc := etcdResizeTestPVC("data-etcd-0", "16Gi", "8Gi")
			pvc.Status.Conditions = []corev1.PersistentVolumeClaimCondition{
				{Type: corev1.PersistentVolumeClaimNodeResizeError, Status: corev1.ConditionTrue, Message: fmt.Sprintf("resize2fs failed, attempt %d", attempt)},
			}
			_, failure := r.growPVC(t.Context(), pvc, resource.MustParse("16Gi"))
			return failure
		}

		first := report(1)

		g.Expect(first).To(ContainSubstring("NodeResizeError"))
		g.Expect(first).ToNot(ContainSubstring("attempt"))
		g.Expect(report(2)).To(Equal(first))
	})

	t.Run("When the claim conditions are stored in a different order, it should report the same message", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		conditions := []corev1.PersistentVolumeClaimCondition{
			{Type: corev1.PersistentVolumeClaimResizing, Status: corev1.ConditionTrue},
			{Type: corev1.PersistentVolumeClaimControllerResizeError, Status: corev1.ConditionTrue},
		}
		r := &HostedControlPlaneReconciler{}
		report := func() string {
			pvc := etcdResizeTestPVC("data-etcd-0", "16Gi", "8Gi")
			pvc.Status.Conditions = conditions
			_, failure := r.growPVC(t.Context(), pvc, resource.MustParse("16Gi"))
			return failure
		}

		first := report()
		slices.Reverse(conditions)

		g.Expect(first).To(ContainSubstring("ControllerResizeError"))
		g.Expect(report()).To(Equal(first))
	})
}

func TestTruncateConditionMessage(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		message  string
		expected string
	}{
		{name: "When the message is within the limit, it should keep it", message: strings.Repeat("a", 32768), expected: strings.Repeat("a", 32768)},
		{name: "When the message exceeds the limit, it should cut it and add a suffix", message: strings.Repeat("a", 32769), expected: strings.Repeat("a", 32765) + "..."},
		{name: "When the cut splits a character, it should drop the partial character", message: strings.Repeat("a", 32764) + strings.Repeat("\u00e9", 10), expected: strings.Repeat("a", 32764) + "..."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			NewWithT(t).Expect(truncateConditionMessage(tc.message)).To(Equal(tc.expected))
		})
	}
}

func TestHostedControlPlaneReconciler_EtcdVolumeSizeCondition(t *testing.T) {
	t.Parallel()

	t.Run("When a volume must grow, it should return the status without setting it on the HostedControlPlane", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(etcdResizeTestSTS("etcd", 1), etcdResizeTestPVC("data-etcd-0", "8Gi", "8Gi")).Build()
		r := &HostedControlPlaneReconciler{Client: c}
		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Namespace: etcdResizeTestNamespace},
			Spec:       hyperv1.HostedControlPlaneSpec{Etcd: hyperv1.EtcdSpec{Managed: &hyperv1.ManagedEtcdSpec{}}},
		}

		condition, err := r.etcdVolumeSizeCondition(t.Context(), hcp, resource.MustParse("16Gi"))

		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(condition.Reason).To(Equal(hyperv1.EtcdVolumeResizingReason))
		g.Expect(hcp.Status.Conditions).To(BeEmpty())
	})

	t.Run("When volumes are listed in a different order, it should return the same message", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		pending := func(pvc *corev1.PersistentVolumeClaim) { pvc.Status.Phase = corev1.ClaimPending }
		reverse := false
		// The cache the controller reads from returns items in no particular order.
		c := fake.NewClientBuilder().WithScheme(api.Scheme).
			WithObjects(etcdResizeTestSTS("etcd", 3), etcdResizeTestPVC("data-etcd-0", "8Gi", "8Gi", pending), etcdResizeTestPVC("data-etcd-1", "8Gi", "8Gi", pending), etcdResizeTestPVC("data-etcd-2", "8Gi", "8Gi", pending)).
			WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if err := c.List(ctx, list, opts...); err != nil {
					return err
				}
				if pvcs, ok := list.(*corev1.PersistentVolumeClaimList); ok && reverse {
					slices.Reverse(pvcs.Items)
				}
				return nil
			}}).Build()
		r := &HostedControlPlaneReconciler{Client: c}
		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Namespace: etcdResizeTestNamespace},
			Spec:       hyperv1.HostedControlPlaneSpec{Etcd: hyperv1.EtcdSpec{Managed: &hyperv1.ManagedEtcdSpec{}}},
		}

		first, err := r.etcdVolumeSizeCondition(t.Context(), hcp, resource.MustParse("16Gi"))
		g.Expect(err).ToNot(HaveOccurred())
		reverse = true
		second, err := r.etcdVolumeSizeCondition(t.Context(), hcp, resource.MustParse("16Gi"))
		g.Expect(err).ToNot(HaveOccurred())

		g.Expect(first.Message).To(ContainSubstring("data-etcd-2: waiting to be bound"))
		g.Expect(second.Message).To(Equal(first.Message))
	})
}
