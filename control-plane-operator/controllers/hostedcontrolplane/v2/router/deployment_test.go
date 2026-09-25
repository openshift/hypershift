package router

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	component "github.com/openshift/hypershift/support/controlplane-component"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestAdaptDeployment(t *testing.T) {
	tests := []struct {
		name           string
		hcp            *hyperv1.HostedControlPlane
		expectedLabels map[string]string
	}{
		{
			name: "When the HCP carries the Swift pod network instance annotation, it should label the router pod template",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{hyperv1.SwiftPodNetworkInstanceAnnotation: "operator-selected-instance"}},
				Spec:       hyperv1.HostedControlPlaneSpec{Platform: hyperv1.PlatformSpec{Type: hyperv1.AzurePlatform}},
			},
			expectedLabels: map[string]string{"kubernetes.azure.com/pod-network-instance": "operator-selected-instance"},
		},
		{
			name: "When the platform is not Azure, it should leave the pod template labels untouched",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{hyperv1.SwiftPodNetworkInstanceAnnotation: "operator-selected-instance"}},
				Spec:       hyperv1.HostedControlPlaneSpec{Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform}},
			},
			expectedLabels: map[string]string{"team": "platform"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			deployment := &appsv1.Deployment{
				Spec: appsv1.DeploymentSpec{
					Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"team": "platform"}}},
				},
			}

			g.Expect(adaptDeployment(component.WorkloadContext{HCP: tt.hcp}, deployment)).To(Succeed())
			for key, value := range tt.expectedLabels {
				g.Expect(deployment.Spec.Template.Labels).To(HaveKeyWithValue(key, value))
			}
			if tt.hcp.Spec.Platform.Type != hyperv1.AzurePlatform {
				g.Expect(deployment.Spec.Template.Labels).NotTo(HaveKey("kubernetes.azure.com/pod-network-instance"))
			}
		})
	}

	t.Run("When a user supplies the pod network instance label, it should be filtered before labels are merged", func(t *testing.T) {
		g := NewWithT(t)

		filtered, warnings := component.FilterUserLabels(map[string]string{
			"kubernetes.azure.com/pod-network-instance": "attacker",
			"team": "platform",
		})

		g.Expect(filtered).To(Equal(map[string]string{"team": "platform"}))
		g.Expect(warnings).To(HaveLen(1))
		g.Expect(warnings[0]).To(ContainSubstring("kubernetes.azure.com/pod-network-instance"))
		g.Expect(warnings[0]).To(ContainSubstring("reserved"))
	})
}
