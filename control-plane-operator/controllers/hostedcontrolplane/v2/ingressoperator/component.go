package ingressoperator

import (
	kasv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/kas"
	oapiv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/oapi"
	"github.com/openshift/hypershift/support/azureutil"
	"github.com/openshift/hypershift/support/capabilities"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/podspec"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
)

const (
	ComponentName = "ingress-operator"

	serviceAccountName      = "ingress-operator"
	serviceAccountNamespace = "openshift-ingress-operator"
)

var _ component.ComponentOptions = &ingressOperator{}

type ingressOperator struct {
}

// IsRequestServing implements controlplanecomponent.ComponentOptions.
func (r *ingressOperator) IsRequestServing() bool {
	return false
}

// MultiZoneSpread implements controlplanecomponent.ComponentOptions.
func (r *ingressOperator) MultiZoneSpread() bool {
	return false
}

// NeedsManagementKASAccess implements controlplanecomponent.ComponentOptions.
func (r *ingressOperator) NeedsManagementKASAccess() bool {
	return false
}

func NewComponent() component.ControlPlaneComponent {
	return component.NewDeploymentComponent(ComponentName, &ingressOperator{}).
		WithAdaptFunction(adaptDeployment).
		WithPredicate(isIngressCapabilityEnabled).
		WithManifestAdapter(
			"podmonitor.yaml",
			component.WithAdaptFunction(adaptPodMonitor),
		).
		WithManifestAdapter(
			"azure-secretprovider.yaml",
			component.WithAdaptFunction(adaptAzureSecretProvider),
			component.WithPredicate(isAroHCP),
		).
		WithUpgradeOnlyDependencies(kasv2.ComponentName, oapiv2.ComponentName).
		WithPrePullContainerImages(ComponentName).
		InjectKonnectivityContainer(component.KonnectivityContainerOptions{
			Mode: component.HTTPS,
			HTTPSOptions: component.HTTPSOptions{
				ConnectDirectlyToCloudAPIs: ptr.To(true),
			},
			KubeconfingVolumeName: "admin-kubeconfig",
		}).
		InjectAvailabilityProberContainer(podspec.AvailabilityProberOpts{
			KubeconfigVolumeName: component.ServiceAccountKubeconfigVolumeName,
			RequiredAPIs: []schema.GroupVersionKind{
				{Group: "route.openshift.io", Version: "v1", Kind: "Route"},
			},
		}).
		InjectServiceAccountKubeConfig(component.ServiceAccountKubeConfigOpts{
			Name:          serviceAccountName,
			Namespace:     serviceAccountNamespace,
			MountPath:     "/etc/kubernetes",
			ContainerName: ComponentName,
		}).
		InjectTokenMinterContainer(component.TokenMinterContainerOptions{
			TokenType:               component.CloudToken,
			ServiceAccountName:      serviceAccountName,
			ServiceAccountNameSpace: serviceAccountNamespace,
			KubeconfingVolumeName:   "admin-kubeconfig",
		}).
		Build()
}

func isIngressCapabilityEnabled(cpContext component.WorkloadContext) (bool, error) {
	return capabilities.IsIngressCapabilityEnabled(
		cpContext.HCP.Spec.Capabilities,
	), nil
}

func isAroHCP(cpContext component.WorkloadContext) bool {
	return azureutil.IsAroHCPByHCP(cpContext.HCP)
}
