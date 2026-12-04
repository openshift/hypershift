package crdcompatibility

import (
	"fmt"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/common"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/assets"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/podspec"
	"github.com/openshift/hypershift/support/pullsecret"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// ComponentName is the hosted workload and its private webhook Service.
	ComponentName = "crd-compatibility-checker"
)

type options struct{}

func (*options) IsRequestServing() bool         { return true }
func (*options) MultiZoneSpread() bool          { return true }
func (*options) NeedsManagementKASAccess() bool { return false }

func webhookOrigin(namespace string) string {
	return "https://" + serviceDNS(namespace)
}

func serviceDNS(namespace string) string {
	return ComponentName + "." + namespace + ".svc"
}

// prepareChecker sets up the hosted backend without starting any checker Pods.
// An error here must not cause an interruption to the legacy backend.
func prepareChecker(cp component.ControlPlaneContext, guest client.Client) error {
	if err := reconcileGuestRBAC(cp, guest); err != nil {
		return fmt.Errorf("reconcile hosted checker guest RBAC: %w", err)
	}
	if _, externalPKI := cp.HCP.Annotations[hyperv1.DisablePKIReconciliationAnnotation]; !externalPKI && !cp.SkipCertificateSigning {
		registrations, err := readRegistrations(cp, guest)
		if err != nil {
			return fmt.Errorf("read guest webhook registrations: %w", err)
		}
		if err := reconcileServingPKI(cp, registrations); err != nil {
			return fmt.Errorf("reconcile hosted checker serving PKI: %w", err)
		}
		if err := reconcileGuestKubeconfig(cp); err != nil {
			return fmt.Errorf("reconcile hosted checker guest kubeconfig: %w", err)
		}
	}
	if err := checkCheckerPKI(cp); err != nil {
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

func newComponent(image string, staged bool) component.ControlPlaneComponent {
	return component.NewDeploymentComponent(ComponentName, &options{}).
		WithAdaptFunction(func(cp component.WorkloadContext, deployment *appsv1.Deployment) error {
			if staged {
				// Record the image without starting Pods that could acquire the guest Lease.
				deployment.Spec.Replicas = ptr.To[int32](0)
			}
			podspec.UpdateContainer(ComponentName, deployment.Spec.Template.Spec.Containers, func(c *corev1.Container) {
				c.Image = image
				podspec.UpsertEnvVar(c, corev1.EnvVar{Name: "WEBHOOK_BASE_URL", Value: webhookOrigin(cp.HCP.Namespace)})
			})
			if cp.HCP.Spec.ControlPlaneReleaseImage != nil {
				// The checker can come from a provider registry that is not in
				// the guest pull secret. Do not mount either credential.
				var providerSecret corev1.Secret
				err := cp.Client.Get(cp, client.ObjectKey{Namespace: cp.HCP.Namespace, Name: pullsecret.SyncedControlPlaneReleaseSecretName}, &providerSecret)
				if client.IgnoreNotFound(err) != nil {
					return err
				}
				if err == nil && pullsecret.IsManagedCopy(&providerSecret) {
					deployment.Spec.Template.Spec.ImagePullSecrets = []corev1.LocalObjectReference{
						{Name: providerSecret.Name}, {Name: common.PullSecret(cp.HCP.Namespace).Name},
					}
				}
			}
			return nil
		}).
		WithManifestAdapter("pdb.yaml", component.AdaptPodDisruptionBudget()).
		InjectAvailabilityProberContainer(podspec.AvailabilityProberOpts{
			KubeconfigVolumeName: component.ServiceAccountKubeconfigVolumeName,
			RequiredAPIs: []schema.GroupVersionKind{
				{Group: "apiextensions.openshift.io", Version: "v1", Kind: "CompatibilityRequirement"},
				{Group: "config.openshift.io", Version: "v1", Kind: "APIServer"},
			},
		}).Build()
}
