package crdcompatibility

import (
	"testing"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	component "github.com/openshift/hypershift/support/controlplane-component"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/stretchr/testify/require"
)

func TestWorkloadOptions_AdaptDeployment(t *testing.T) {
	for _, tt := range []struct {
		name         string
		options      WorkloadOptions
		wantReplicas int32
		wantErr      string
	}{
		{name: "When staging, it should persist the image without running pods", options: WorkloadOptions{Image: "checker", Mode: Staged}},
		{name: "When active, it should keep the workload replica count", options: WorkloadOptions{Image: "checker", Mode: Active}, wantReplicas: 2},
		{name: "When the mode is unset, it should reject the workload", options: WorkloadOptions{Image: "checker"}, wantErr: "invalid hosted checker workload mode"},
		{name: "When the image is empty, it should reject the workload", options: WorkloadOptions{Mode: Active}, wantErr: "hosted checker image is empty"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			deployment := &appsv1.Deployment{Spec: appsv1.DeploymentSpec{
				Replicas: ptr.To[int32](2),
				Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: ComponentName}}}},
			}}
			cp := component.WorkloadContext{Context: t.Context(), HCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: "hcp"},
			}}
			err := tt.options.adaptDeployment(cp, deployment)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, ptr.To(tt.wantReplicas), deployment.Spec.Replicas)
			container := deployment.Spec.Template.Spec.Containers[0]
			require.Equal(t, "checker", container.Image)
			require.Contains(t, container.Env, corev1.EnvVar{Name: "WEBHOOK_BASE_URL", Value: "https://crd-compatibility-checker.hcp.svc"})
		})
	}
}
