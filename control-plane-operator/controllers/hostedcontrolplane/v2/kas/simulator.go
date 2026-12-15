//go:build hcpsim

package kas

import (
	"context"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	cpomanifests "github.com/openshift/hypershift/pkg/manifests/cpo"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/imageprovider"
	"github.com/openshift/hypershift/support/upsert"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ReconcileSimulatorConfig runs the production KAS ConfigMap adapter without
// deploying a KAS workload. The scenario supplies its feature gate input.
func ReconcileSimulatorConfig(ctx context.Context, c client.Client, hcp *hyperv1.HostedControlPlane, releaseImages imageprovider.ReleaseImageProvider) error {
	config := cpomanifests.KubeAPIServerConfigMap(hcp.Namespace)
	_, err := upsert.New(false).CreateOrUpdate(ctx, c, config, func() error {
		return adaptKubeAPIServerConfig(component.WorkloadContext{Context: ctx, Client: c, HCP: hcp, ReleaseImageProvider: releaseImages}, config)
	})
	return err
}
