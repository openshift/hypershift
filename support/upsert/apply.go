package upsert

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"

	"github.com/openshift/hypershift/support/k8sutil"
	"github.com/openshift/hypershift/support/netutil"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	// DesiredStateHashAnnotation stores a SHA-256 hash of the desired manifest
	// state. Used to detect changes that DeepDerivative cannot detect, such as
	// removal of spec fields (nodeSelector, tolerations, trailing container args).
	DesiredStateHashAnnotation = "hypershift.openshift.io/desired-state-hash"
)

type ApplyProvider interface {
	ApplyManifest(ctx context.Context, c crclient.Client, obj crclient.Object) (controllerutil.OperationResult, error)
	ValidateUpdateEvents(threshold int) error
}

var _ ApplyProvider = &applyProvider{}

type applyProvider struct {
	loopDetector *updateLoopDetector
}

func NewApplyProvider(enableUpdateLoopDetector bool) ApplyProvider {
	p := &applyProvider{}
	if enableUpdateLoopDetector {
		p.loopDetector = newUpdateLoopDetector()
	}
	return p
}

// ValidateUpdateEvents implements ApplyProvider.
func (p *applyProvider) ValidateUpdateEvents(threshold int) error {
	if p.loopDetector == nil {
		return nil
	}

	var errs []error
	for key, count := range p.loopDetector.updateEventCount {
		if count > threshold {
			errs = append(errs, fmt.Errorf("%s object has %d updates", key, count))
		}
	}
	return errors.NewAggregate(errs)
}

// ApplyManifest updates a resource from a yaml manifest configuration. The resource will be created if it doesn't exist yet.
// This doesn't update status, use 'controllerutil.CreateOrPatch()' instead.
func (p *applyProvider) ApplyManifest(ctx context.Context, c crclient.Client, obj crclient.Object) (controllerutil.OperationResult, error) {
	existing := obj.DeepCopyObject().(crclient.Object) //nolint

	if err := c.Get(ctx, crclient.ObjectKeyFromObject(obj), existing); err != nil {
		if !apierrors.IsNotFound(err) {
			return controllerutil.OperationResultNone, err
		}
		if hash := computeDesiredHash(obj); hash != "" {
			setDesiredStateHash(obj, hash)
		}
		// Clean up removal markers before creating the object, as Kubernetes validates
		// labels during creation and the removal marker value is not a valid label value.
		cleanupRemovalMarkers(obj)
		if err := c.Create(ctx, obj); err != nil {
			return controllerutil.OperationResultNone, err
		}

		return controllerutil.OperationResultCreated, nil
	}

	// Jobs cannot be updated. If there is an existing one, and its spec is different, then it needs to be recreated.
	if existing != nil {
		switch typedObj := obj.(type) {
		case *batchv1.Job:
			existingTyped := existing.(*batchv1.Job)
			failed := k8sutil.FindJobCondition(existingTyped, batchv1.JobFailed)
			if failed == nil || failed.Status == corev1.ConditionFalse {
				if equality.Semantic.DeepDerivative(typedObj.Spec, existingTyped.Spec) {
					return controllerutil.OperationResultNone, nil
				}
			}
			// Delete the job if it has failed or it needs to be updated
			_, err := k8sutil.DeleteIfNeededWithOptions(ctx, c, obj, crclient.PropagationPolicy(metav1.DeletePropagationForeground))
			return controllerutil.OperationResultNone, err
		}
	}

	result, err := p.update(ctx, c, obj, existing)
	if err != nil || result == controllerutil.OperationResultNone {
		return result, err
	}

	return controllerutil.OperationResultUpdated, nil
}

func (p *applyProvider) update(ctx context.Context, c crclient.Client, obj crclient.Object, existing crclient.Object) (controllerutil.OperationResult, error) {
	key := crclient.ObjectKeyFromObject(obj)

	// Save original labels before preserveOriginalMetadata modifies them
	originalLabels := existing.GetLabels()
	originalLabelCount := len(originalLabels)

	switch existingTyped := existing.(type) {
	case *corev1.ServiceAccount:
		preserveServiceAccountPullSecrets(existingTyped, obj.(*corev1.ServiceAccount))
	case *appsv1.Deployment:
		// Selector field is immutable, always preserve original Selector to avoid hot error loops.
		if existingTyped.Spec.Selector != nil {
			obj.(*appsv1.Deployment).Spec.Selector = existingTyped.Spec.Selector
		}
	case *appsv1.StatefulSet:
		// volumeClaimTemplates are immutable. This happens before hashing so that a size
		// change alone does not trigger an update.
		preserveVolumeClaimResources(existingTyped, obj.(*appsv1.StatefulSet))
		// The same for a StorageClass change. The etcd StorageClass migration deletes the
		// StatefulSet, so that it is created again with the new StorageClass.
		preserveVolumeClaimStorageClass(existingTyped, obj.(*appsv1.StatefulSet))
	}

	// Compute desired hash BEFORE preserveOriginalMetadata merges existing
	// metadata into obj. This captures our pure desired state.
	desiredHash := computeDesiredHash(obj)

	storedHash := ""
	if existingAnnotations := existing.GetAnnotations(); existingAnnotations != nil {
		storedHash = existingAnnotations[DesiredStateHashAnnotation]
	}

	var original runtime.Object
	if p.loopDetector != nil {
		original = existing.DeepCopyObject()
	}
	preserveOriginalMetadata(existing, obj)

	needsUpdate := false
	if desiredHash != "" && storedHash != "" {
		needsUpdate = desiredHash != storedHash
	} else if desiredHash != "" && storedHash == "" {
		// Migration: object was created before the hash annotation was added.
		needsUpdate = true
	}

	// Special handling for label removal: DeepDerivative ignores empty maps, but we need
	// to update when labels have been explicitly removed. Check if label count decreased
	// (either partial or complete removal).
	mutatedLabels := obj.GetLabels()
	if len(mutatedLabels) < originalLabelCount {
		needsUpdate = true
	}

	// Fall back to DeepDerivative for drift detection (external modifications
	// to the cluster object) and when hash comparison is unavailable.
	if !needsUpdate {
		current, err := toUnstructured(existing)
		if err != nil {
			return controllerutil.OperationResultNone, err
		}
		modified, err := toUnstructured(obj)
		if err != nil {
			return controllerutil.OperationResultNone, err
		}
		if equality.Semantic.DeepDerivative(modified, current) {
			if p.loopDetector != nil {
				p.loopDetector.recordNoOpUpdate(obj, key)
			}
			return controllerutil.OperationResultNone, nil
		}
	}

	// Stamp the hash annotation before update, overwriting the old value
	// that was merged in by preserveOriginalMetadata.
	if desiredHash != "" {
		setDesiredStateHash(obj, desiredHash)
	}

	// In the case a job, if an update is needed, the previous job must be deleted
	switch existingTyped := existing.(type) {
	case *batchv1.Job:
		if existingTyped.DeletionTimestamp.IsZero() {
			if err := c.Delete(ctx, existing); err != nil {
				return controllerutil.OperationResultNone, err
			}
		}
	}

	var requested runtime.Object
	if p.loopDetector != nil {
		requested = obj.DeepCopyObject()
	}
	if err := c.Update(ctx, obj); err != nil {
		return controllerutil.OperationResultNone, err
	}
	if p.loopDetector != nil {
		p.loopDetector.recordActualUpdate(original, requested, key)
	}

	return controllerutil.OperationResultUpdated, nil
}

// cleanupRemovalMarkers removes labels marked with RemoveLabelMarker from the object.
// This is needed before creating objects, as Kubernetes validates label values and
// the removal marker is not a valid label value.
func cleanupRemovalMarkers(obj crclient.Object) {
	labels := obj.GetLabels()
	if labels == nil {
		return
	}
	filteredLabels := make(map[string]string)
	for k, v := range labels {
		if v != netutil.RemoveLabelMarker {
			filteredLabels[k] = v
		}
	}
	if len(filteredLabels) == 0 {
		obj.SetLabels(nil)
	} else {
		obj.SetLabels(filteredLabels)
	}
}

func preserveOriginalMetadata(original, mutated crclient.Object) {
	labels := original.GetLabels()
	if labels == nil {
		labels = make(map[string]string)
	}

	// Process mutated labels: add/update new labels, remove labels marked with RemoveLabelMarker
	for k, v := range mutated.GetLabels() {
		if v == netutil.RemoveLabelMarker {
			delete(labels, k)
		} else {
			labels[k] = v
		}
	}
	mutated.SetLabels(labels)

	annotations := original.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	maps.Copy(annotations, mutated.GetAnnotations())
	mutated.SetAnnotations(annotations)

	finalizers := sets.New(original.GetFinalizers()...).Insert(mutated.GetFinalizers()...)
	mutated.SetFinalizers(sets.List(finalizers))

	mutated.SetResourceVersion(original.GetResourceVersion())
}

func preserveVolumeClaimResources(original, mutated *appsv1.StatefulSet) {
	for i := range mutated.Spec.VolumeClaimTemplates {
		claim := &mutated.Spec.VolumeClaimTemplates[i]
		for _, existing := range original.Spec.VolumeClaimTemplates {
			if existing.Name == claim.Name {
				claim.Spec.Resources = *existing.Spec.Resources.DeepCopy()
			}
		}
	}
}

func preserveVolumeClaimStorageClass(original, mutated *appsv1.StatefulSet) {
	for i := range mutated.Spec.VolumeClaimTemplates {
		claim := &mutated.Spec.VolumeClaimTemplates[i]
		for _, existing := range original.Spec.VolumeClaimTemplates {
			if existing.Name == claim.Name {
				claim.Spec.StorageClassName = existing.Spec.StorageClassName
			}
		}
	}
}

func preserveServiceAccountPullSecrets(original, mutated *corev1.ServiceAccount) {
	// keep original pull secrets, as those will be injected after the serviceAccount is created.
	// this is necessary to avoid infinite update loop.
	imagePullSecretsSet := sets.New(mutated.ImagePullSecrets...)
	for _, pullSecret := range original.ImagePullSecrets {
		if !imagePullSecretsSet.Has(pullSecret) {
			mutated.ImagePullSecrets = append(mutated.ImagePullSecrets, pullSecret)
		}
	}

	mutated.Secrets = original.Secrets
}

var (
	ignoreMetadataFields = []string{
		"uid",
		"generation",
		"creationTimestamp",
		"resourceVersion",
		"managedFields",
	}
)

func toUnstructured(obj crclient.Object) (map[string]any, error) {
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil, err
	}

	for _, field := range ignoreMetadataFields {
		unstructured.RemoveNestedField(u, "metadata", field)
	}

	unstructured.RemoveNestedField(u, "status")

	// Remove the hash annotation to avoid self-referential comparison.
	if annotations, ok, _ := unstructured.NestedMap(u, "metadata", "annotations"); ok {
		delete(annotations, DesiredStateHashAnnotation)
		if len(annotations) == 0 {
			unstructured.RemoveNestedField(u, "metadata", "annotations")
		} else {
			_ = unstructured.SetNestedField(u, annotations, "metadata", "annotations")
		}
	}

	return u, nil
}

func computeDesiredHash(obj crclient.Object) string {
	u, err := toUnstructured(obj)
	if err != nil {
		return ""
	}
	data, err := json.Marshal(u)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func setDesiredStateHash(obj crclient.Object, hash string) {
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	annotations[DesiredStateHashAnnotation] = hash
	obj.SetAnnotations(annotations)
}
