package consoleoperator

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
)

func TestEvaluateConsolePlacement(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name             string
		console          hyperv1.ConsoleConfig
		capabilities     *hyperv1.Capabilities
		apiHost          string
		userVersion      string
		expectedEnabled  bool
		expectedHostname string
		expectedReason   string
	}{
		{
			name:            "When spec.console is not set, it should stay disabled with no reason",
			apiHost:         "api.example.com",
			userVersion:     "9.9.9",
			expectedEnabled: false,
		},
		{
			name:            "When the Console capability is disabled, it should report the capability reason",
			console:         hyperv1.ConsoleConfig{Hostname: "console.example.com"},
			capabilities:    &hyperv1.Capabilities{Disabled: []hyperv1.OptionalCapability{hyperv1.ConsoleCapability}},
			userVersion:     "9.9.9",
			expectedEnabled: false,
			expectedReason:  "ConsoleCapabilityDisabled",
		},
		{
			name:            "When the user release is below the floor, it should report the release reason",
			console:         hyperv1.ConsoleConfig{Hostname: "console.example.com"},
			userVersion:     "4.21.0",
			expectedEnabled: false,
			expectedReason:  "ConsoleReleaseUnsupported",
		},
		{
			name:            "When the user release version cannot be parsed, it should report the release reason",
			console:         hyperv1.ConsoleConfig{Hostname: "console.example.com"},
			userVersion:     "not-a-version",
			expectedEnabled: false,
			expectedReason:  "ConsoleReleaseUnsupported",
		},
		{
			name: "When the endpoint hostname cannot be mapped, it should disable with the derivation reason",
			console: hyperv1.ConsoleConfig{
				// Console placement is requested without an explicit hostname,
				// so the console hostname must be derived from the endpoint.
				ServingCertSecretName: "my-console-cert",
			},
			apiHost:         "k8s-123.elb.amazonaws.com",
			userVersion:     "9.9.9",
			expectedEnabled: false,
			expectedReason:  "ConsoleHostnameNotDerivable",
		},
		{
			name: "When the API endpoint is not known yet, it should disable with the pending reason",
			console: hyperv1.ConsoleConfig{
				ServingCertSecretName: "my-console-cert",
			},
			userVersion:     "9.9.9",
			expectedEnabled: false,
			expectedReason:  "ConsoleHostnamePending",
		},
		{
			name:             "When an explicit hostname is set, it should enable with that hostname",
			console:          hyperv1.ConsoleConfig{Hostname: "console.explicit.example.com"},
			apiHost:          "api.example.com",
			userVersion:      "9.9.9",
			expectedEnabled:  true,
			expectedHostname: "console.explicit.example.com",
		},
		{
			name: "When no hostname is set, it should enable with the derived hostname",
			console: hyperv1.ConsoleConfig{
				ServingCertSecretName: "my-console-cert",
			},
			apiHost:          "api.example.com",
			userVersion:      "9.9.9",
			expectedEnabled:  true,
			expectedHostname: "console.example.com",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			g := NewWithT(t)

			hcp := &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Capabilities: tc.capabilities,
					Console:      tc.console,
				},
				Status: hyperv1.HostedControlPlaneStatus{
					ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: tc.apiHost},
				},
			}

			placement := EvaluateConsolePlacement(hcp, tc.userVersion)
			g.Expect(placement.Enabled).To(Equal(tc.expectedEnabled))
			g.Expect(placement.ConsoleHostname).To(Equal(tc.expectedHostname))
			g.Expect(placement.DisabledReason).To(Equal(tc.expectedReason))
			if tc.expectedReason != "" {
				g.Expect(placement.DisabledMessage).NotTo(BeEmpty())
			} else {
				g.Expect(placement.DisabledMessage).To(BeEmpty())
			}
		})
	}
}
