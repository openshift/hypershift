//go:build hcpsim

package nodepool

import (
	"github.com/openshift/hypershift/support/k8sutil"

	ctrl "sigs.k8s.io/controller-runtime"
)

// SetupSimulatorAWSWithManager registers the normal watches with only the AWS
// infrastructure CRDs, without changing the process environment.
func (r *NodePoolReconciler) SetupSimulatorAWSWithManager(mgr ctrl.Manager) error {
	return r.setupWithManager(mgr, k8sutil.AWSNodePoolResources)
}
