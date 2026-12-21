package crdcompatibility

import (
	"fmt"

	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/common"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/podspec"
	"github.com/openshift/hypershift/support/pullsecret"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (o *WorkloadOptions) adaptDeployment(cp component.WorkloadContext, deployment *appsv1.Deployment) error {
	if o.Mode != Staged && o.Mode != Active {
		return fmt.Errorf("invalid hosted checker workload mode %d", o.Mode)
	}
	if o.Image == "" {
		return fmt.Errorf("hosted checker image is empty")
	}
	if o.Mode == Staged {
		// Record the image without starting Pods that could acquire the guest Lease.
		deployment.Spec.Replicas = ptr.To[int32](0)
	}
	podspec.UpdateContainer(ComponentName, deployment.Spec.Template.Spec.Containers, func(c *corev1.Container) {
		c.Image = o.Image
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
}
