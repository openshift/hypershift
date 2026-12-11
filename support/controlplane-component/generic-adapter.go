package controlplanecomponent

import (
	"fmt"

	"github.com/openshift/hypershift/support/config"
	"github.com/openshift/hypershift/support/k8sutil"
	"github.com/openshift/hypershift/support/upsert"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"

	capiutil "sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/blang/semver"
)

type Predicate func(cpContext WorkloadContext) bool

type genericAdapter struct {
	adapt             func(cpContext WorkloadContext, resource client.Object) error
	predicate         Predicate
	reconcileExisting bool // if true, causes the existing resource to be fetched before adapting
	skip              bool // if true, the manifest is neither created nor deleted
	// deleteOnlyIfApplied restricts the predicate-false cleanup to objects
	// the apply machinery owns (stamped with the desired-state hash
	// annotation), so an object that merely shares the manifest's name is
	// never deleted.
	deleteOnlyIfApplied bool
}

type option func(*genericAdapter)

func WithAdaptFunction[T client.Object](adapt func(cpContext WorkloadContext, resource T) error) option {
	return func(ga *genericAdapter) {
		ga.adapt = func(cpContext WorkloadContext, resource client.Object) error {
			return adapt(cpContext, resource.(T))
		}
	}
}

func WithPredicate(predicate Predicate) option {
	return func(ga *genericAdapter) {
		ga.predicate = predicate
	}
}

// SkipManifest causes the adapter to neither create nor delete the manifest.
// Use this when multiple components share an asset directory and a manifest is
// owned by one component but must be ignored (not cleaned up) by the others.
func SkipManifest() option {
	return func(ga *genericAdapter) {
		ga.skip = true
	}
}

// DeleteOnlyIfApplied restricts the predicate-false cleanup path to objects
// the hypershift apply machinery owns: every object it creates or updates is
// stamped with the desired-state hash annotation (upsert.DesiredStateHashAnnotation).
// Use this for manifests whose name a user can legitimately own under (e.g.
// a secret provided through a spec field), so cleanup never deletes an
// object that merely shares the manifest's name. The HCP owner reference
// check still applies on top of this.
func DeleteOnlyIfApplied() option {
	return func(ga *genericAdapter) {
		ga.deleteOnlyIfApplied = true
	}
}

// deleteOwnedObject is the component-wide delete counterpart of the
// DeleteOnlyIfApplied option: the component's own delete path (its predicate
// turning false, which tears down every manifest in the asset dir) must not
// delete by name an object the apply machinery never wrote. Only the
// desired-state hash annotation is checked (not the HCP owner reference):
// it is stamped on every apply, including under OmitOwnerReference, and only
// the apply machinery stamps it.
func (ga *genericAdapter) deleteOwnedObject(cpContext ControlPlaneContext, obj client.Object) error {
	existing := obj.DeepCopyObject().(client.Object)
	err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(obj), existing)
	if err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil
		}
		return err
	}
	if existing.GetAnnotations()[upsert.DesiredStateHashAnnotation] == "" {
		// Never written by the apply machinery: it merely shares the
		// manifest's name, so leave it alone.
		return nil
	}
	_, err = k8sutil.DeleteIfNeeded(cpContext, cpContext.Client, obj)
	return err
}

// ReconcileExisting can be used as an option when the existing resource should be fetched
// and passed to the adapt function. This is necessary for resources such as certificates that
// can result in a change every time we reconcile if we don't load the existing one first.
func ReconcileExisting() option {
	return func(ga *genericAdapter) {
		ga.reconcileExisting = true
	}
}

func (ga *genericAdapter) reconcile(cpContext ControlPlaneContext, obj client.Object) error {
	if ga.skip {
		return nil
	}

	workloadContext := cpContext.workloadContext()

	if ga.predicate != nil && !ga.predicate(workloadContext) {
		if cpContext.GVKAccessChecker != nil {
			accessible, err := cpContext.GVKAccessChecker.GetOrProbe(cpContext, obj)
			if err != nil {
				return err
			}
			if !accessible {
				return nil
			}
		}

		// get the existing object to read its ownerRefs
		existing := obj.DeepCopyObject().(client.Object)
		err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(obj), existing)

		if err == nil {
			objOwnerRefs := existing.GetOwnerReferences()
			ownerRefHCP := config.OwnerRefFrom(cpContext.HCP)
			if !capiutil.HasOwnerRef(objOwnerRefs, *ownerRefHCP.Reference) {
				// delete the object only if it has HCP ownerRef
				return nil
			}
			if ga.deleteOnlyIfApplied && existing.GetAnnotations()[upsert.DesiredStateHashAnnotation] == "" {
				// The object carries the HCP owner reference but was never
				// written by the apply machinery (no desired-state hash
				// annotation): it merely shares the manifest's name, so
				// leave it alone.
				return nil
			}
			// delete the object only if it has HCP ownerRef and, when
			// requested, was written by the apply machinery
			_, err := k8sutil.DeleteIfNeeded(cpContext, cpContext.Client, obj)
			return err
		} else if !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
			return err
		}
		return nil
	}

	if ga.reconcileExisting {
		existing := obj.DeepCopyObject().(client.Object)
		if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(existing), existing); err == nil {
			obj = existing
		}
	}

	if ga.adapt != nil {
		if err := ga.adapt(workloadContext, obj); err != nil {
			return err
		}
	}
	if _, err := cpContext.ApplyManifest(cpContext, cpContext.Client, obj); err != nil {
		return err
	}

	return nil
}

// NewGenericControllerConfigAdapter returns an adapter function that configures
// a GenericControllerConfig ConfigMap with the given bind address and network.
// The adapter function reads the TLS security profile from the HostedControlPlane
// and generates the appropriate config.yaml data.
func NewGenericControllerConfigAdapter(bindAddress, bindNetwork string) func(WorkloadContext, *corev1.ConfigMap) error {
	return func(cpContext WorkloadContext, cm *corev1.ConfigMap) error {
		payloadVersion, err := semver.Parse(cpContext.ReleaseImageProvider.Version())
		if err != nil {
			return fmt.Errorf("failed to parse release image version: %w", err)
		}

		applyTLSGroups := false
		if config.VersionSupportsTLSGroups(payloadVersion) {
			applyTLSGroups, err = config.TLSGroupsFeatureGateEnabled(
				cpContext.Context, cpContext.Client, cpContext.HCP.Namespace,
			)
			if err != nil {
				return fmt.Errorf("failed to check TLS groups feature gate: %w", err)
			}
		}

		return config.SetGenericControllerConfig(
			cpContext.Context,
			bindAddress,
			bindNetwork,
			cpContext.HCP.Spec.Configuration.GetTLSSecurityProfile(),
			cm,
			applyTLSGroups,
		)
	}
}
