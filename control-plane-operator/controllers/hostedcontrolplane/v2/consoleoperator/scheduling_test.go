package consoleoperator

import (
	"testing"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/testutil"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestAdaptConsoleSchedulingConfigMap(t *testing.T) {
	t.Parallel()

	releaseImageProvider := testutil.FakeImageProvider(testutil.WithImages(map[string]string{
		"controlplane-operator": "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"token-minter":          "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	}))

	baseHCP := func() *hyperv1.HostedControlPlane {
		return &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters-example"},
			Spec: hyperv1.HostedControlPlaneSpec{
				Platform:  hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform},
				IssuerURL: "https://example.com/oidc",
			},
			Status: hyperv1.HostedControlPlaneStatus{
				ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: "api.example.com", Port: 6443},
			},
		}
	}

	testCases := []struct {
		name   string
		mutate func(hcp *hyperv1.HostedControlPlane)
	}{
		{
			name: "When the HCP is HighlyAvailable, it should render the full scheduling template",
			mutate: func(hcp *hyperv1.HostedControlPlane) {
				hcp.Spec.NodeSelector = map[string]string{"foo": "bar"}
				hcp.Spec.Labels = map[string]string{"custom.label/example": "value"}
			},
		},
		{
			name: "When the HCP is SingleReplica, it should render a single replica",
			mutate: func(hcp *hyperv1.HostedControlPlane) {
				hcp.Spec.ControllerAvailabilityPolicy = hyperv1.SingleReplica
			},
		},
		{
			name: "When the topology is dedicated request-serving, it should render the request-serving toleration",
			mutate: func(hcp *hyperv1.HostedControlPlane) {
				hcp.Annotations = map[string]string{hyperv1.TopologyAnnotation: hyperv1.DedicatedRequestServingComponentsTopology}
			},
		},
		{
			name: "When the API endpoint is not known yet, it should render an empty kubeAPIServerEndpoint",
			mutate: func(hcp *hyperv1.HostedControlPlane) {
				hcp.Status.ControlPlaneEndpoint = hyperv1.APIEndpoint{}
				hcp.Spec.Console = hyperv1.ConsoleConfig{Hostname: "console.example.com"}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			hcp := baseHCP()
			tc.mutate(hcp)

			cm := &corev1.ConfigMap{}
			cpContext := component.WorkloadContext{
				Context:              t.Context(),
				Client:               newFakeClient(),
				HCP:                  hcp,
				ReleaseImageProvider: releaseImageProvider,
			}

			if err := adaptConsoleSchedulingConfigMap(cpContext, cm); err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if _, ok := cm.Data[schedulingConfigMapKey]; !ok {
				t.Fatalf("expected the %s key in the ConfigMap", schedulingConfigMapKey)
			}
			testutil.CompareWithFixture(t, cm.Data[schedulingConfigMapKey])
		})
	}
}
