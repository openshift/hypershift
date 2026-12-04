package crdcompatibility

import (
	"context"
	"fmt"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/common"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/podspec"
	"github.com/openshift/hypershift/support/pullsecret"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// ComponentName is the hosted workload and its private webhook Service.
	ComponentName = "crd-compatibility-checker"
	kubeconfigDir = "/etc/guest-kubeconfig"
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

// reconcileChecker prepares the guest identity and the hosted webhook workload.
// Call only after fencing legacy CVO, not when CVO is merely updated or Available.
func reconcileChecker(cp component.ControlPlaneContext, image string) error {
	ctx, cancel := context.WithTimeout(cp.Context, 20*time.Second)
	defer cancel()
	cp.Context = ctx
	guest, err := guestClient(cp)
	if err != nil {
		return fmt.Errorf("connect to guest API for hosted checker: %w", err)
	}
	registrations, err := readRegistrations(ctx, guest)
	if err != nil {
		return fmt.Errorf("read guest webhook registrations: %w", err)
	}
	if err := reconcileGuestRBAC(cp, guest, registrations); err != nil {
		return fmt.Errorf("reconcile hosted checker guest RBAC: %w", err)
	}
	if _, externalPKI := cp.HCP.Annotations[hyperv1.DisablePKIReconciliationAnnotation]; !externalPKI {
		if err := reconcileServingPKI(cp, registrations); err != nil {
			return fmt.Errorf("reconcile hosted checker serving PKI: %w", err)
		}
	}
	return newComponent(image).Reconcile(cp)
}

func newComponent(image string) component.ControlPlaneComponent {
	return component.NewDeploymentComponent(ComponentName, &options{}).
		WithAdaptFunction(func(cp component.WorkloadContext, deployment *appsv1.Deployment) error {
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
		InjectServiceAccountKubeConfig(component.ServiceAccountKubeConfigOpts{
			Name: hostedAccount, Namespace: guestNamespace, MountPath: kubeconfigDir, ContainerName: ComponentName,
		}).
		InjectAvailabilityProberContainer(podspec.AvailabilityProberOpts{
			KubeconfigVolumeName: component.ServiceAccountKubeconfigVolumeName,
			RequiredAPIs: []schema.GroupVersionKind{
				{Group: "apiextensions.openshift.io", Version: "v1", Kind: "CompatibilityRequirement"},
				{Group: "config.openshift.io", Version: "v1", Kind: "APIServer"},
			},
		}).Build()
}
