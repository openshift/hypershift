package consoleoperator

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/api"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/testutil"

	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestIsConsoleComponentEnabled(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		hcp         *hyperv1.HostedControlPlane
		userVersion string
		expected    bool
	}{
		{
			name: "When console placement is not requested, it should return false",
			hcp: &hyperv1.HostedControlPlane{
				Status: hyperv1.HostedControlPlaneStatus{
					ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: "api.example.com"},
				},
			},
			userVersion: "9.9.9",
			expected:    false,
		},
		{
			name: "When the capability is disabled, it should return false",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Capabilities: &hyperv1.Capabilities{Disabled: []hyperv1.OptionalCapability{hyperv1.ConsoleCapability}},
					Console:      hyperv1.ConsoleConfig{Hostname: "console.example.com"},
				},
			},
			userVersion: "9.9.9",
			expected:    false,
		},
		{
			name: "When the user release is below the version floor, it should return false",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Console: hyperv1.ConsoleConfig{Hostname: "console.example.com"},
				},
			},
			userVersion: "4.21.0",
			expected:    false,
		},
		{
			name: "When the API endpoint hostname cannot be mapped, it should return false without an error",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					// Console placement is requested without an explicit hostname,
					// so the console hostname must be derived from the endpoint.
					Console: hyperv1.ConsoleConfig{ServingCertSecretName: "my-console-cert"},
				},
				Status: hyperv1.HostedControlPlaneStatus{
					ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: "k8s-123.elb.amazonaws.com"},
				},
			},
			userVersion: "9.9.9",
			expected:    false,
		},
		{
			name: "When the console hostname cannot be derived yet, it should return false",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Console: hyperv1.ConsoleConfig{ServingCertSecretName: "my-console-cert"},
				},
			},
			userVersion: "9.9.9",
			expected:    false,
		},
		{
			name: "When the console placement resolves, it should return true",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Console: hyperv1.ConsoleConfig{ServingCertSecretName: "my-console-cert"},
				},
				Status: hyperv1.HostedControlPlaneStatus{
					ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: "api.example.com"},
				},
			},
			userVersion: "9.9.9",
			expected:    true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			g := NewWithT(t)

			cpContext := component.WorkloadContext{
				Context:                  t.Context(),
				Client:                   fake.NewClientBuilder().WithScheme(api.Scheme).Build(),
				HCP:                      tc.hcp,
				UserReleaseImageProvider: testutil.FakeImageProvider(testutil.WithVersion(tc.userVersion)),
			}

			result, err := isConsoleComponentEnabled(cpContext)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(result).To(Equal(tc.expected))
		})
	}
}

//nolint:hypershiftlinter // testfuncstructure: one behavioral test for the three ComponentOptions methods, following the nto component pattern
func TestConsoleOperatorOptions(t *testing.T) {
	t.Parallel()

	g := NewWithT(t)

	operator := &consoleOperator{}

	// The operator's deployment-side client and the rewrite-config init
	// container use the pod's service account token against the management
	// cluster kube-apiserver, so the token must be automounted.
	g.Expect(operator.IsRequestServing()).To(BeFalse())
	g.Expect(operator.MultiZoneSpread()).To(BeFalse())
	g.Expect(operator.NeedsManagementKASAccess()).To(BeTrue())
}
