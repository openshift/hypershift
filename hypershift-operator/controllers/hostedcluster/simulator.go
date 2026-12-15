//go:build hcpsim

package hostedcluster

import (
	"context"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/controllers/hostedcluster/internal/platform/none"
	"github.com/openshift/hypershift/support/upsert"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ReconcileSimulatorHCP exposes the core HostedCluster-to-HostedControlPlane step
// for the simulator, which provides the control plane namespace itself.
func ReconcileSimulatorHCP(ctx context.Context, c client.Client, hc *hyperv1.HostedCluster, namespace string) error {
	r := &HostedClusterReconciler{Client: c}
	hcp := &hyperv1.HostedControlPlane{}
	_, err := r.reconcileCoreHCPChain(ctx, ctrl.LoggerFrom(ctx), hc, hcp,
		upsert.New(false).CreateOrUpdate, namespace, false, none.None{})
	return err
}
