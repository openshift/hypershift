package consoleoperator

import (
	"os"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/featuregates"
	"github.com/openshift/hypershift/support/api"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/testutil"

	configv1 "github.com/openshift/api/config/v1"

	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// The component predicate reads the process-wide ConsolePlacement feature
// gate, so enable it for the whole package like the operator does at
// startup when running the TechPreviewNoUpgrade feature set. Gate-off
// behavior is covered by TestEvaluateConsolePlacement.
func TestMain(m *testing.M) {
	featuregates.ConfigureFeatureSet(string(configv1.TechPreviewNoUpgrade))
	os.Exit(m.Run())
}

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
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform},
				},
				Status: hyperv1.HostedControlPlaneStatus{
					ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: "api.example.com"},
				},
			},
			userVersion: "5.0.3",
			expected:    false,
		},
		{
			name: "When the platform is not GCP, it should return false",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
					Console:  hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane, Hostname: "console.example.com"},
				},
			},
			userVersion: "5.0.3",
			expected:    false,
		},
		{
			name: "When the capability is disabled, it should return false",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform:     hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform},
					Capabilities: &hyperv1.Capabilities{Disabled: []hyperv1.OptionalCapability{hyperv1.ConsoleCapability}},
					Console:      hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane, Hostname: "console.example.com"},
				},
			},
			userVersion: "5.0.3",
			expected:    false,
		},
		{
			name: "When the user release is below the version floor, it should return false",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform},
					Console:  hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane, Hostname: "console.example.com"},
				},
			},
			userVersion: "4.21.0",
			expected:    false,
		},
		{
			name: "When the API endpoint hostname cannot be mapped, it should return false without an error",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform},
					// Console placement is requested without an explicit
					// hostname, so the console hostname must be derived from
					// the endpoint.
					Console: hyperv1.ConsoleConfig{ServingCertSecretName: "my-console-cert"},
				},
				Status: hyperv1.HostedControlPlaneStatus{
					ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: "k8s-123.elb.amazonaws.com"},
				},
			},
			userVersion: "5.0.3",
			expected:    false,
		},
		{
			name: "When the console hostname cannot be derived yet, it should return false",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform},
					Console:  hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane},
				},
			},
			userVersion: "5.0.3",
			expected:    false,
		},
		{
			name: "When the console placement resolves, it should return true",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform},
					Console:  hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane},
				},
				Status: hyperv1.HostedControlPlaneStatus{
					ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: "api.example.com"},
				},
			},
			userVersion: "5.0.3",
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
