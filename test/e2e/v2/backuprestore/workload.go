//go:build e2ev2 && backuprestore

package backuprestore

import (
	"context"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/utils/ptr"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// UserWorkloadNamespace is the hosted cluster namespace holding the user workload.
	UserWorkloadNamespace = "e2e-backup-restore-workload"
	// UserWorkloadTimeout bounds how long the workload may take to become ready.
	UserWorkloadTimeout = 10 * time.Minute
	// userWorkloadImage must provide a POSIX shell, cat, sync and sleep.
	userWorkloadImage = "registry.access.redhat.com/ubi9/ubi-minimal:latest"

	userWorkloadConfigMapName = "payload"
	userWorkloadPayloadKey    = "payload"
	userWorkloadStateless     = "stateless"
	userWorkloadStateful      = "stateful"
	userWorkloadReplicas      = int32(2)
)

// UserWorkload is a stateless and a PVC-backed workload running in the hosted cluster.
// It is created before the backup and validated again after the control plane is restored.
//
// Data integrity is checked at two levels. The payload ConfigMap lives in the guest etcd,
// which the backup restores. The StatefulSet writes the same payload to its PVC on first
// start, and its readiness probe only passes while the PVC file equals the ConfigMap, so a
// Ready pod proves the PVC data and the restored etcd state agree.
type UserWorkload struct {
	Payload string
}

// NewUserWorkload returns a workload with a random payload. The PVC uses the hosted cluster default StorageClass.
func NewUserWorkload() *UserWorkload {
	return &UserWorkload{Payload: "backup-restore-" + rand.String(32)}
}

// Create creates the namespace, payload ConfigMap, stateless Deployment and stateful StatefulSet
// in the hosted cluster.
func (w *UserWorkload) Create(ctx context.Context, c crclient.Client) error {
	objs := []crclient.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: UserWorkloadNamespace}},
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: userWorkloadConfigMapName, Namespace: UserWorkloadNamespace},
			Data:       map[string]string{userWorkloadPayloadKey: w.Payload},
		},
		w.statelessDeployment(),
		w.statefulSet(),
	}
	for _, obj := range objs {
		if err := c.Create(ctx, obj); err != nil {
			return fmt.Errorf("failed to create %T %s: %w", obj, obj.GetName(), err)
		}
	}
	return nil
}

// Check returns an error unless the workload is fully available and its data matches the payload.
func (w *UserWorkload) Check(ctx context.Context, c crclient.Client) error {
	configMap := &corev1.ConfigMap{}
	if err := c.Get(ctx, crclient.ObjectKey{Namespace: UserWorkloadNamespace, Name: userWorkloadConfigMapName}, configMap); err != nil {
		return fmt.Errorf("failed to get payload ConfigMap: %w", err)
	}
	if got := configMap.Data[userWorkloadPayloadKey]; got != w.Payload {
		return fmt.Errorf("payload ConfigMap data changed: expected %q, got %q", w.Payload, got)
	}

	deployment := &appsv1.Deployment{}
	if err := c.Get(ctx, crclient.ObjectKey{Namespace: UserWorkloadNamespace, Name: userWorkloadStateless}, deployment); err != nil {
		return fmt.Errorf("failed to get stateless Deployment: %w", err)
	}
	if deployment.Status.AvailableReplicas != userWorkloadReplicas {
		return fmt.Errorf("stateless Deployment not available: %d/%d available",
			deployment.Status.AvailableReplicas, userWorkloadReplicas)
	}

	statefulSet := &appsv1.StatefulSet{}
	if err := c.Get(ctx, crclient.ObjectKey{Namespace: UserWorkloadNamespace, Name: userWorkloadStateful}, statefulSet); err != nil {
		return fmt.Errorf("failed to get stateful StatefulSet: %w", err)
	}
	if statefulSet.Status.ReadyReplicas != 1 {
		return fmt.Errorf("stateful StatefulSet not ready (readiness proves the PVC payload matches): %d/1 ready", statefulSet.Status.ReadyReplicas)
	}

	return nil
}

// Delete removes the workload namespace and everything in it. A missing namespace is not an error.
func (w *UserWorkload) Delete(ctx context.Context, c crclient.Client) error {
	err := c.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: UserWorkloadNamespace}})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete namespace %s: %w", UserWorkloadNamespace, err)
	}
	return nil
}

func (w *UserWorkload) statelessDeployment() *appsv1.Deployment {
	labels := map[string]string{"app": userWorkloadStateless}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: userWorkloadStateless, Namespace: UserWorkloadNamespace},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(userWorkloadReplicas),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:    "app",
						Image:   userWorkloadImage,
						Command: []string{"sleep", "infinity"},
					}},
				},
			},
		},
	}
}

func (w *UserWorkload) statefulSet() *appsv1.StatefulSet {
	labels := map[string]string{"app": userWorkloadStateful}
	const startScript = `f=/data/payload
if [ ! -f "$f" ]; then
  cat /config/payload > "$f.tmp" && sync && mv "$f.tmp" "$f" && sync
fi
exec sleep infinity`
	const readyScript = `[ "$(cat /data/payload)" = "$(cat /config/payload)" ]`

	claim := corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "data"},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			},
		},
	}

	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: userWorkloadStateful, Namespace: UserWorkloadNamespace},
		Spec: appsv1.StatefulSetSpec{
			Replicas:    ptr.To(int32(1)),
			ServiceName: userWorkloadStateful,
			Selector:    &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:    "app",
						Image:   userWorkloadImage,
						Command: []string{"sh", "-c", startScript},
						ReadinessProbe: &corev1.Probe{
							ProbeHandler:     corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"sh", "-c", readyScript}}},
							PeriodSeconds:    5,
							FailureThreshold: 3,
						},

						VolumeMounts: []corev1.VolumeMount{
							{Name: "data", MountPath: "/data"},
							{Name: "config", MountPath: "/config", ReadOnly: true},
						},
					}},
					Volumes: []corev1.Volume{{
						Name: "config",
						VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
							LocalObjectReference: corev1.LocalObjectReference{Name: userWorkloadConfigMapName},
						}},
					}},
				},
			},
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{claim},
		},
	}
}

const dataSentinelConfigMapName = "pre-backup-sentinel"

// DataSentinel is a ConfigMap with a unique value, written through the hosted cluster API before
// the backup. Reading back the same UID and value after the restore shows the hosted API serves
// the pre-backup etcd data; a cluster recreated from scratch would have a different UID.
type DataSentinel struct {
	Value string
	UID   types.UID
}

// NewDataSentinel returns a sentinel with a random value.
func NewDataSentinel() *DataSentinel {
	return &DataSentinel{Value: "sentinel-" + rand.String(32)}
}

// Create writes the ConfigMap into the user workload namespace, which must already exist, and
// records its UID.
func (s *DataSentinel) Create(ctx context.Context, c crclient.Client) error {
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: dataSentinelConfigMapName, Namespace: UserWorkloadNamespace},
		Data:       map[string]string{"value": s.Value},
	}
	if err := c.Create(ctx, configMap); err != nil {
		return fmt.Errorf("failed to create sentinel ConfigMap: %w", err)
	}
	s.UID = configMap.UID
	return nil
}

// Check returns an error unless the ConfigMap still has the recorded UID and value.
func (s *DataSentinel) Check(ctx context.Context, c crclient.Client) error {
	if s.UID == "" {
		return fmt.Errorf("sentinel ConfigMap was never created")
	}
	configMap := &corev1.ConfigMap{}
	if err := c.Get(ctx, crclient.ObjectKey{Namespace: UserWorkloadNamespace, Name: dataSentinelConfigMapName}, configMap); err != nil {
		return fmt.Errorf("failed to get sentinel ConfigMap: %w", err)
	}
	if configMap.UID != s.UID {
		return fmt.Errorf("sentinel ConfigMap was recreated: expected UID %s, got %s", s.UID, configMap.UID)
	}
	if got := configMap.Data["value"]; got != s.Value {
		return fmt.Errorf("sentinel ConfigMap data changed: expected %q, got %q", s.Value, got)
	}
	return nil
}
