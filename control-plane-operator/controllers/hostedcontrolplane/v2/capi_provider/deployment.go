package capiprovider

import (
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/k8sutil"
	"github.com/openshift/hypershift/support/proxy"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TODO: create a separate component for each platform?
func (capi *CAPIProviderOptions) adaptDeployment(cpContext component.WorkloadContext, deployment *appsv1.Deployment) error {
	// Deep copy so that defaulting and sidecar injection never mutate the platform spec held by this component, which
	// would otherwise accumulate injected volume mounts across reconciles.
	deployment.Spec = *capi.deploymentSpec.DeepCopy()
	deployment.Spec.Selector = &metav1.LabelSelector{
		MatchLabels: labels(),
	}
	deployment.Spec.Template.Labels = labels()
	deployment.Spec.Template.Spec.ServiceAccountName = "capi-provider"

	proxy.SetEnvVars(&deployment.Spec.Template.Spec.Containers[0].Env)

	if cpContext.TokenMinterOfflineBootstrapEnabled {
		if bootstrapArgs := component.TokenMinterOfflineBootstrapArgs(cpContext.HCP); len(bootstrapArgs) > 0 {
			for _, containers := range [][]corev1.Container{
				deployment.Spec.Template.Spec.Containers,
				deployment.Spec.Template.Spec.InitContainers,
			} {
				for i := range containers {
					c := &containers[i]
					if len(c.Command) >= 2 && c.Command[1] == "token-minter" {
						c.Args = append(c.Args, bootstrapArgs...)
					}
				}
			}
		}
	}

	if deployment.Annotations == nil {
		deployment.Annotations = make(map[string]string)
	}
	deployment.Annotations[k8sutil.HostedClusterAnnotation] = cpContext.HCP.Annotations[k8sutil.HostedClusterAnnotation]

	return nil
}

func labels() map[string]string {
	return map[string]string{
		"control-plane": "capi-provider-controller-manager",
		"app":           "capi-provider-controller-manager",
	}
}
