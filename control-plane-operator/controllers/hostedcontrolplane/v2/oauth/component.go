package oauth

import (
	oapiv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/oapi"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/podspec"
	"github.com/openshift/hypershift/support/reconcilerpolicy"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
)

const (
	ComponentName = "oauth-openshift"

	httpKonnectivityProxyPort = 8092
)

var _ component.ComponentOptions = &oauthServer{}

type oauthServer struct {
}

// IsRequestServing implements controlplanecomponent.ComponentOptions.
func (k *oauthServer) IsRequestServing() bool {
	return true
}

// MultiZoneSpread implements controlplanecomponent.ComponentOptions.
func (k *oauthServer) MultiZoneSpread() bool {
	return true
}

// NeedsManagementKASAccess implements controlplanecomponent.ComponentOptions.
func (k *oauthServer) NeedsManagementKASAccess() bool {
	return false
}

func NewComponent() component.ControlPlaneComponent {
	return component.NewDeploymentComponent(ComponentName, &oauthServer{}).
		WithAdaptFunction(adaptDeployment).
		WithPredicate(isOAuthEnabled).
		WithManifestAdapter(
			"config.yaml",
			component.WithAdaptFunction(adaptConfigMap),
		).
		WithManifestAdapter(
			"audit-config.yaml",
			component.WithAdaptFunction(adaptAuditConfig),
		).
		WithManifestAdapter(
			"pdb.yaml",
			component.AdaptPodDisruptionBudget(),
		).
		WithManifestAdapter(
			"service-session-secret.yaml",
			component.WithAdaptFunction(adaptSessionSecret),
		).
		WithManifestAdapter(
			"default-login-template-secret.yaml",
			component.WithAdaptFunction(adaptLoginTemplateSecret),
		).
		WithManifestAdapter(
			"default-provider-selection-template-secret.yaml",
			component.WithAdaptFunction(adaptProviderSelectionTemplateSecret),
		).
		WithManifestAdapter(
			"default-error-template-secret.yaml",
			component.WithAdaptFunction(adaptErrorTemplateSecret),
		).
		WithUpgradeOnlyDependencies(oapiv2.ComponentName).
		WithPrePullContainerImages(ComponentName).
		InjectKonnectivityContainer(component.KonnectivityContainerOptions{
			Mode: component.Dual,
			Socks5Options: component.Socks5Options{
				ResolveFromGuestClusterDNS:      ptr.To(true),
				ResolveFromManagementClusterDNS: ptr.To(true),
			},
			HTTPSOptions: component.HTTPSOptions{
				ServingPort:                httpKonnectivityProxyPort,
				ConnectDirectlyToCloudAPIs: ptr.To(true),
			},
		}).
		InjectAvailabilityProberContainer(podspec.AvailabilityProberOpts{
			KubeconfigVolumeName: "kubeconfig",
			RequiredAPIs: []schema.GroupVersionKind{
				{Group: "oauth.openshift.io", Version: "v1", Kind: "OAuthClient"},
			},
		}).
		Build()
}

func isOAuthEnabled(cpContext component.WorkloadContext) (bool, error) {
	return reconcilerpolicy.HCPOAuthEnabled(cpContext.HCP), nil
}
