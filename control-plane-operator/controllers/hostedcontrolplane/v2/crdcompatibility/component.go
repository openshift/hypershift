package crdcompatibility

import (
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/podspec"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	// ComponentName is the hosted workload and its private webhook Service.
	ComponentName = "crd-compatibility-checker"
)

// WorkloadMode controls whether checker Pods may start.
type WorkloadMode int

const (
	// Staged records the image without starting checker Pods.
	Staged WorkloadMode = iota + 1
	// Active runs the checker with the standard component replica count.
	Active
)

// WorkloadOptions describe the checker workload selected by the coordinator.
type WorkloadOptions struct {
	Image string
	Mode  WorkloadMode
}

func (*WorkloadOptions) IsRequestServing() bool         { return true }
func (*WorkloadOptions) MultiZoneSpread() bool          { return true }
func (*WorkloadOptions) NeedsManagementKASAccess() bool { return false }

func webhookOrigin(namespace string) string {
	return "https://" + serviceDNS(namespace)
}

func serviceDNS(namespace string) string {
	return ComponentName + "." + namespace + ".svc"
}

// NewComponent builds the hosted checker workload.
func NewComponent(options WorkloadOptions) component.ControlPlaneComponent {
	return component.NewDeploymentComponent(ComponentName, &options).
		WithAdaptFunction(options.adaptDeployment).
		WithManifestAdapter("pdb.yaml", component.AdaptPodDisruptionBudget()).
		InjectAvailabilityProberContainer(podspec.AvailabilityProberOpts{
			KubeconfigVolumeName: component.ServiceAccountKubeconfigVolumeName,
			RequiredAPIs: []schema.GroupVersionKind{
				{Group: "apiextensions.openshift.io", Version: "v1", Kind: "CompatibilityRequirement"},
				{Group: "config.openshift.io", Version: "v1", Kind: "APIServer"},
			},
		}).Build()
}
