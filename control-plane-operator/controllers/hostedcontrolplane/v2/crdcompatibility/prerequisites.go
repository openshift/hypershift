package crdcompatibility

import (
	"fmt"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/assets"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Prepare sets up the hosted backend without starting any checker Pods.
// An error here must not cause an interruption to the legacy backend.
func Prepare(cp component.ControlPlaneContext, guest client.Client) error {
	if err := reconcileGuestRBAC(cp, guest); err != nil {
		return fmt.Errorf("reconcile hosted checker guest RBAC: %w", err)
	}
	if _, externalPKI := cp.HCP.Annotations[hyperv1.DisablePKIReconciliationAnnotation]; !externalPKI && !cp.SkipCertificateSigning {
		if err := reconcileServingPKI(cp, guest); err != nil {
			return fmt.Errorf("reconcile hosted checker serving PKI: %w", err)
		}
		if err := reconcileGuestKubeconfig(cp); err != nil {
			return fmt.Errorf("reconcile hosted checker guest kubeconfig: %w", err)
		}
	}
	if err := validatePKI(cp); err != nil {
		return err
	}

	// Apply the Service even before the Deployment exists. The normal component
	// reconciliation keeps it in place after takeover.
	service, _, err := assets.LoadManifest(ComponentName, "service.yaml")
	if err != nil {
		return err
	}
	service.SetNamespace(cp.HCP.Namespace)
	if !cp.OmitOwnerReference {
		config.OwnerRefFrom(cp.HCP).ApplyTo(service)
	}
	_, err = cp.ApplyManifest(cp, cp.Client, service)
	return err
}
