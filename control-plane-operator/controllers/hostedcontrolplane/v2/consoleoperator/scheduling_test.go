package consoleoperator

import (
	"testing"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/testutil"

	configv1 "github.com/openshift/api/config/v1"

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
			name: "When the HCP is HighlyAvailable, it should still render a single replica",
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
		{
			name: "When an OIDC provider is configured, it should render the OIDC issuer URL",
			mutate: func(hcp *hyperv1.HostedControlPlane) {
				hcp.Spec.Configuration = &hyperv1.ClusterConfiguration{
					Authentication: &configv1.AuthenticationSpec{
						Type: configv1.AuthenticationTypeOIDC,
						OIDCProviders: []configv1.OIDCProvider{{
							Name: "test-provider",
							Issuer: configv1.TokenIssuer{
								URL:       "https://accounts.example.com",
								Audiences: []configv1.TokenAudience{"test-audience"},
							},
						}},
					},
				}
			},
		},
		{
			// The custom-route labels are rendered per mode: on a public HCP
			// whose KAS uses a LoadBalancer (no dedicated DNS, so the
			// management cluster's router serves the routes) the admission
			// labels are absent and only the external-dns exclusion remains,
			// while the private-only base HCP renders the internal and
			// HCP-router labels too.
			name: "When the HCP is public with a LoadBalancer KAS, it should render the custom-route labels without the admission labels",
			mutate: func(hcp *hyperv1.HostedControlPlane) {
				hcp.Spec.Platform.GCP = &hyperv1.GCPPlatformSpec{EndpointAccess: hyperv1.GCPEndpointAccessPublicAndPrivate}
				hcp.Spec.Services = []hyperv1.ServicePublishingStrategyMapping{{
					Service:                   hyperv1.APIServer,
					ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.LoadBalancer},
				}}
			},
		},
		{
			// The SA-token issuer (hcp.Spec.IssuerURL, set on the base HCP) must
			// never leak into oidcIssuerURL: it is a different thing, and a
			// user-auth provider is what the operator trusts for egress.
			name: "When no OIDC provider is configured, it should omit the OIDC issuer URL",
			mutate: func(hcp *hyperv1.HostedControlPlane) {
				hcp.Spec.Configuration = &hyperv1.ClusterConfiguration{
					Authentication: &configv1.AuthenticationSpec{
						Type: configv1.AuthenticationTypeIntegratedOAuth,
					},
				}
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
