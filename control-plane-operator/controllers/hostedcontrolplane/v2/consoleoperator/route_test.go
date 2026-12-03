package consoleoperator

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/netutil"

	routev1 "github.com/openshift/api/route/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func gcpHCP(endpointAccess hyperv1.GCPEndpointAccessType, services ...hyperv1.ServicePublishingStrategyMapping) *hyperv1.HostedControlPlane {
	return &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test-ns"},
		Spec: hyperv1.HostedControlPlaneSpec{
			Platform: hyperv1.PlatformSpec{
				Type: hyperv1.GCPPlatform,
				GCP:  &hyperv1.GCPPlatformSpec{EndpointAccess: endpointAccess},
			},
			Services: services,
		},
		Status: hyperv1.HostedControlPlaneStatus{
			ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: "api.example.com"},
		},
	}
}

func TestAdaptConsoleRoute(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name                string
		hcp                 *hyperv1.HostedControlPlane
		console             hyperv1.ConsoleConfig
		expectedHost        string
		expectHCPRouteLabel bool
		expectPrivateLabel  bool
		expectInternalLabel bool
	}{
		{
			name: "When the HCP is private it should label the route private and internal",
			hcp:  gcpHCP(hyperv1.GCPEndpointAccessPrivate),
			console: hyperv1.ConsoleConfig{
				// Console placement is requested without an explicit hostname,
				// so the console hostname is derived from the endpoint.
				ServingCertSecretName: "my-console-cert",
			},
			expectedHost:        "console.example.com",
			expectHCPRouteLabel: true,
			expectPrivateLabel:  true,
			expectInternalLabel: true,
		},
		{
			name: "When the HCP is PublicAndPrivate with a Route strategy it should label the route for the HCP router",
			hcp: gcpHCP(hyperv1.GCPEndpointAccessPublicAndPrivate, hyperv1.ServicePublishingStrategyMapping{
				Service: hyperv1.APIServer,
				ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
					Type:  hyperv1.Route,
					Route: &hyperv1.RoutePublishingStrategy{Hostname: "api.example.com"},
				},
			}),
			console:             hyperv1.ConsoleConfig{Hostname: "console.explicit.example.com"},
			expectedHost:        "console.explicit.example.com",
			expectHCPRouteLabel: true,
		},
		{
			name: "When the HCP is PublicAndPrivate with a LoadBalancer strategy it should leave the route to the management cluster router",
			hcp: gcpHCP(hyperv1.GCPEndpointAccessPublicAndPrivate, hyperv1.ServicePublishingStrategyMapping{
				Service: hyperv1.APIServer,
				ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
					Type: hyperv1.LoadBalancer,
				},
			}),
			console:      hyperv1.ConsoleConfig{Hostname: "console.explicit.example.com"},
			expectedHost: "console.explicit.example.com",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			g := NewWithT(t)

			tc.hcp.Spec.Console = tc.console
			route := &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{Name: ConsoleRouteName, Namespace: "test-ns"},
			}

			g.Expect(adaptConsoleRoute(component.WorkloadContext{HCP: tc.hcp}, route)).To(Succeed())

			g.Expect(route.Spec.Host).To(Equal(tc.expectedHost))
			g.Expect(route.Spec.To.Kind).To(Equal("Service"))
			g.Expect(route.Spec.To.Name).To(Equal(ConsoleServiceName))
			g.Expect(route.Spec.Port.TargetPort.IntValue()).To(Equal(int(ConsoleServicePort)))
			g.Expect(route.Spec.TLS.Termination).To(Equal(routev1.TLSTerminationPassthrough))

			if tc.expectHCPRouteLabel {
				g.Expect(route.Labels).To(HaveKeyWithValue(netutil.HCPRouteLabel, route.Namespace))
			} else {
				// ApplyManifest merges labels, so an unwanted HCP route label
				// is marked for removal rather than absent from the manifest.
				g.Expect(route.Labels).To(HaveKeyWithValue(netutil.HCPRouteLabel, netutil.RemoveLabelMarker))
			}
			if tc.expectPrivateLabel {
				g.Expect(route.Labels).To(HaveKeyWithValue(hyperv1.RouteVisibilityLabel, hyperv1.RouteVisibilityPrivate))
			} else {
				g.Expect(route.Labels).ToNot(HaveKey(hyperv1.RouteVisibilityLabel))
			}
			if tc.expectInternalLabel {
				g.Expect(route.Labels).To(HaveKeyWithValue(netutil.InternalRouteLabel, "true"))
			} else {
				g.Expect(route.Labels).ToNot(HaveKey(netutil.InternalRouteLabel))
			}
		})
	}
}

func TestConsolePlacementResourcePredicate(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		hcp      *hyperv1.HostedControlPlane
		expected bool
	}{
		{
			name: "When the console hostname resolves, it should create the route",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Console: hyperv1.ConsoleConfig{Hostname: "console.example.com"},
				},
			},
			expected: true,
		},
		{
			name: "When the API endpoint is not known yet, it should not create the route",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Console: hyperv1.ConsoleConfig{ServingCertSecretName: "my-console-cert"},
				},
			},
			expected: false,
		},
		{
			name: "When the endpoint hostname cannot be mapped, it should not create the route",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Console: hyperv1.ConsoleConfig{ServingCertSecretName: "my-console-cert"},
				},
				Status: hyperv1.HostedControlPlaneStatus{
					ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: "k8s-123.elb.amazonaws.com"},
				},
			},
			expected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			g := NewWithT(t)

			g.Expect(consolePlacementResourcePredicate(component.WorkloadContext{HCP: tc.hcp})).To(Equal(tc.expected))
		})
	}
}
