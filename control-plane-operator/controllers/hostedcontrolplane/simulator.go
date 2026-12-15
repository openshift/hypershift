//go:build hcpsim

package hostedcontrolplane

import (
	"context"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/awsapi"
	"github.com/openshift/hypershift/support/upsert"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ReconcileSimulatorIgnitionConfig exposes the CPO core config step without
// starting the control plane workloads that read its output.
func ReconcileSimulatorIgnitionConfig(ctx context.Context, c client.Client, hcp *hyperv1.HostedControlPlane) error {
	r := &HostedControlPlaneReconciler{Client: c, Log: ctrl.LoggerFrom(ctx)}
	return r.reconcileCoreIgnitionConfig(ctx, hcp, upsert.New(false).CreateOrUpdate)
}

// ReconcileSimulatorDefaultSecurityGroup runs the production worker security
// group reconciliation step against the supplied EC2 endpoint.
func ReconcileSimulatorDefaultSecurityGroup(ctx context.Context, c client.Client, hcp *hyperv1.HostedControlPlane, ec2Client awsapi.EC2API) error {
	r := &HostedControlPlaneReconciler{Client: c, ec2Client: ec2Client}
	return r.reconcileDefaultSecurityGroup(ctx, hcp)
}
