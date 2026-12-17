package catalogs

import (
	"errors"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	oapiv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/oapi"
	component "github.com/openshift/hypershift/support/controlplane-component"
)

const (
	redhatOperatorsCatalogComponentName    = "redhat-operators-catalog"
	communityOperatorsCatalogComponentName = "community-operators-catalog"
	certifiedOperatorsCatalogComponentName = "certified-operators-catalog"
)

var _ component.ComponentOptions = &catalogOptions{}

type catalogOptions struct {
	capabilityImageStream bool
}

// IsRequestServing implements controlplanecomponent.ComponentOptions.
func (r *catalogOptions) IsRequestServing() bool {
	return false
}

// MultiZoneSpread implements controlplanecomponent.ComponentOptions.
func (r *catalogOptions) MultiZoneSpread() bool {
	return false
}

// NeedsManagementKASAccess implements controlplanecomponent.ComponentOptions.
func (r *catalogOptions) NeedsManagementKASAccess() bool {
	return false
}

func NewCatalogComponents(capabilityImageStream bool) []component.ControlPlaneComponent {
	catalog := &catalogOptions{
		capabilityImageStream: capabilityImageStream,
	}

	return []component.ControlPlaneComponent{
		// Only the redhat-operators catalog manages the catalogs ImageStream, so only it bounds the
		// ImageStream tag history.
		&catalogImageStreamHistoryComponent{
			ControlPlaneComponent: component.NewDeploymentComponent(redhatOperatorsCatalogComponentName, catalog).
				WithAdaptFunction(catalog.adaptCatalogDeployment).
				WithPredicate(catalogsPredicate).
				WithManifestAdapter(
					"imagestream.yaml",
					component.WithAdaptFunction(adaptImageStream),
					component.WithPredicate(catalog.imageStreamPredicate),
				).
				WithDependencies(oapiv2.ComponentName).
				Build(),
			options: catalog,
		},
		component.NewDeploymentComponent(communityOperatorsCatalogComponentName, catalog).
			WithAdaptFunction(catalog.adaptCatalogDeployment).
			WithPredicate(catalogsPredicate).
			WithDependencies(oapiv2.ComponentName).
			Build(),
		component.NewDeploymentComponent(certifiedOperatorsCatalogComponentName, catalog).
			WithAdaptFunction(catalog.adaptCatalogDeployment).
			WithPredicate(catalogsPredicate).
			WithDependencies(oapiv2.ComponentName).
			Build(),
	}
}

var _ component.ControlPlaneComponent = &catalogImageStreamHistoryComponent{}

// catalogImageStreamHistoryComponent wraps the catalog component that manages the catalogs ImageStream
// and bounds the ImageStream tag history after every reconcile. The bound runs whatever the wrapped
// reconcile returns: the framework applies manifests only once all dependencies are available and
// stops at the first manifest error, and neither should prevent the history from being bounded. Its
// errors are returned alongside the wrapped reconcile's error and do not affect the
// ControlPlaneComponent status, which the wrapped reconcile has already written.
//
// This deliberately writes outside the framework, which only hands components a read-only client.
// The write is limited to the ImageStream status subresource, uses an optimistic lock, and is gated
// by the same predicates as the managed manifest. If another component needs a similar step, it
// should become a framework hook instead of another wrapper.
type catalogImageStreamHistoryComponent struct {
	component.ControlPlaneComponent
	options *catalogOptions
}

// Reconcile implements controlplanecomponent.ControlPlaneComponent.
func (c *catalogImageStreamHistoryComponent) Reconcile(cpContext component.ControlPlaneContext) error {
	reconcileErr := c.ControlPlaneComponent.Reconcile(cpContext)
	historyErr := c.options.reconcileImageStreamTagHistory(cpContext)
	return errors.Join(reconcileErr, historyErr)
}

func catalogsPredicate(cpContext component.WorkloadContext) (bool, error) {
	hcp := cpContext.HCP
	if hcp.Spec.Configuration != nil && hcp.Spec.Configuration.OperatorHub != nil &&
		hcp.Spec.Configuration.OperatorHub.DisableAllDefaultSources {
		return false, nil
	}

	return hcp.Spec.OLMCatalogPlacement == hyperv1.ManagementOLMCatalogPlacement, nil
}
