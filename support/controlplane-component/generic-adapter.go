package controlplanecomponent

import (
	"fmt"

	"github.com/openshift/hypershift/support/config"
	"github.com/openshift/hypershift/support/k8sutil"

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
	ready             func(WorkloadContext) (bool, error)
	reconcileExisting bool // if true, causes the existing resource to be fetched before adapting
	skip              bool // if true, the manifest is neither created nor deleted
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

// WithManifestReadiness defers writes without deleting an existing resource. A failed
// check requests a retry after the workload reconciles; missing inputs rely on watches.
func WithManifestReadiness(ready func(WorkloadContext) (bool, error)) option {
	return func(ga *genericAdapter) {
		ga.ready = ready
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
			if capiutil.HasOwnerRef(objOwnerRefs, *ownerRefHCP.Reference) {
				// delete the object only if it has HCP ownerRef
				_, err := k8sutil.DeleteIfNeeded(cpContext, cpContext.Client, obj)
				return err
			}
			return nil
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
