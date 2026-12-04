package consoleoperator

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
)

func TestConsolePlacementRequested(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		console  hyperv1.ConsoleConfig
		expected bool
	}{
		{
			name:     "When spec.console is not set, it should not request placement",
			expected: false,
		},
		{
			name:     "When placement is not set, it should not request placement",
			console:  hyperv1.ConsoleConfig{Hostname: "console.example.com"},
			expected: false,
		},
		{
			name:     "When placement is guest, it should not request placement",
			console:  hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementGuest},
			expected: false,
		},
		{
			name:     "When placement is control-plane, it should request placement",
			console:  hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane},
			expected: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			g := NewWithT(t)

			hcp := &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{Console: tc.console},
			}
			g.Expect(ConsolePlacementRequested(hcp)).To(Equal(tc.expected))
		})
	}
}

func TestEvaluateConsolePlacement(t *testing.T) {
	t.Parallel()

	// requestConsole opts into console placement without an explicit
	// hostname, so the console hostname is derived from the API endpoint.
	requestConsole := hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane}

	testCases := []struct {
		name             string
		console          hyperv1.ConsoleConfig
		capabilities     *hyperv1.Capabilities
		platform         hyperv1.PlatformType
		apiHost          string
		userVersion      string
		featureGateOn    bool
		imageOverrides   sets.Set[string]
		annotations      map[string]string
		expectedEnabled  bool
		expectedHostname string
		expectedReason   string
	}{
		{
			name:            "When spec.console is not set, it should stay disabled with no reason",
			platform:        hyperv1.GCPPlatform,
			apiHost:         "api.example.com",
			userVersion:     "5.1.0-ec.3",
			featureGateOn:   true,
			expectedEnabled: false,
		},
		{
			name:            "When the feature gate is disabled, it should report the feature gate reason",
			console:         hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane, Hostname: "console.example.com"},
			platform:        hyperv1.GCPPlatform,
			userVersion:     "5.1.0-ec.3",
			expectedEnabled: false,
			expectedReason:  "ConsoleFeatureGateDisabled",
		},
		{
			name:            "When the platform is not GCP, it should report the platform reason",
			console:         hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane, Hostname: "console.example.com"},
			platform:        hyperv1.AWSPlatform,
			userVersion:     "5.1.0-ec.3",
			featureGateOn:   true,
			expectedEnabled: false,
			expectedReason:  "ConsolePlatformUnsupported",
		},
		{
			name:            "When the Console capability is disabled, it should report the capability reason",
			console:         hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane, Hostname: "console.example.com"},
			capabilities:    &hyperv1.Capabilities{Disabled: []hyperv1.OptionalCapability{hyperv1.ConsoleCapability}},
			platform:        hyperv1.GCPPlatform,
			userVersion:     "5.1.0-ec.3",
			featureGateOn:   true,
			expectedEnabled: false,
			expectedReason:  "ConsoleCapabilityDisabled",
		},
		{
			name:            "When the user release is below the floor, it should report the release reason",
			console:         hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane, Hostname: "console.example.com"},
			platform:        hyperv1.GCPPlatform,
			userVersion:     "5.1.0-ec.2",
			featureGateOn:   true,
			expectedEnabled: false,
			expectedReason:  "ConsoleReleaseUnsupported",
		},
		{
			name:            "When the user release is a 5.0.x payload, it should report the release reason",
			console:         hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane, Hostname: "console.example.com"},
			platform:        hyperv1.GCPPlatform,
			userVersion:     "5.0.3",
			featureGateOn:   true,
			expectedEnabled: false,
			expectedReason:  "ConsoleReleaseUnsupported",
		},
		{
			name:             "When the console image is overridden, it should skip the release floor",
			console:          hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane, Hostname: "console.example.com"},
			platform:         hyperv1.GCPPlatform,
			userVersion:      "5.0.3",
			featureGateOn:    true,
			imageOverrides:   sets.New("console"),
			expectedEnabled:  true,
			expectedHostname: "console.example.com",
		},
		{
			name:            "When only a different image is overridden, it should still report the release reason",
			console:         hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane, Hostname: "console.example.com"},
			platform:        hyperv1.GCPPlatform,
			userVersion:     "5.0.3",
			featureGateOn:   true,
			imageOverrides:  sets.New("cli-artifacts"),
			expectedEnabled: false,
			expectedReason:  "ConsoleReleaseUnsupported",
		},
		{
			name:            "When the user release version cannot be parsed, it should report the release reason",
			console:         hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane, Hostname: "console.example.com"},
			platform:        hyperv1.GCPPlatform,
			userVersion:     "not-a-version",
			featureGateOn:   true,
			expectedEnabled: false,
			expectedReason:  "ConsoleReleaseUnsupported",
		},
		{
			name:            "When the endpoint hostname cannot be mapped, it should disable with the derivation reason",
			console:         requestConsole,
			platform:        hyperv1.GCPPlatform,
			apiHost:         "k8s-123.elb.amazonaws.com",
			userVersion:     "5.1.0-ec.3",
			featureGateOn:   true,
			expectedEnabled: false,
			expectedReason:  "ConsoleHostnameNotDerivable",
		},
		{
			name:            "When the API endpoint is not known yet, it should disable with the pending reason",
			console:         requestConsole,
			platform:        hyperv1.GCPPlatform,
			userVersion:     "5.1.0-ec.3",
			featureGateOn:   true,
			expectedEnabled: false,
			expectedReason:  "ConsoleHostnamePending",
		},
		{
			name:             "When an explicit hostname is set, it should enable with that hostname",
			console:          hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane, Hostname: "console.explicit.example.com"},
			platform:         hyperv1.GCPPlatform,
			apiHost:          "api.example.com",
			userVersion:      "5.1.0-ec.3",
			featureGateOn:    true,
			expectedEnabled:  true,
			expectedHostname: "console.explicit.example.com",
		},
		{
			name:             "When no hostname is set, it should enable with the derived hostname",
			console:          requestConsole,
			platform:         hyperv1.GCPPlatform,
			apiHost:          "api.example.com",
			userVersion:      "5.1.0-ec.3",
			featureGateOn:    true,
			expectedEnabled:  true,
			expectedHostname: "console.example.com",
		},
		{
			name:            "When the DisablePKIReconciliation annotation is set without certificate secrets, it should report the certificate reason",
			console:         hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane, Hostname: "console.example.com"},
			platform:        hyperv1.GCPPlatform,
			userVersion:     "5.1.0-ec.3",
			featureGateOn:   true,
			annotations:     map[string]string{hyperv1.DisablePKIReconciliationAnnotation: ""},
			expectedReason:  "ConsoleCertificatesRequired",
		},
		{
			name: "When the DisablePKIReconciliation annotation is set with only the console certificate secret, it should report the certificate reason",
			console: hyperv1.ConsoleConfig{
				Placement:             hyperv1.ConsolePlacementControlPlane,
				Hostname:              "console.example.com",
				ServingCertSecretName: "my-console-cert",
			},
			platform:       hyperv1.GCPPlatform,
			userVersion:    "5.1.0-ec.3",
			featureGateOn:  true,
			annotations:    map[string]string{hyperv1.DisablePKIReconciliationAnnotation: ""},
			expectedReason: "ConsoleCertificatesRequired",
		},
		{
			name: "When the DisablePKIReconciliation annotation is set with both certificate secrets, it should enable",
			console: hyperv1.ConsoleConfig{
				Placement:              hyperv1.ConsolePlacementControlPlane,
				Hostname:               "console.example.com",
				ServingCertSecretName:   "my-console-cert",
				DownloadsCertSecretName: "my-downloads-cert",
			},
			platform:         hyperv1.GCPPlatform,
			userVersion:      "5.1.0-ec.3",
			featureGateOn:    true,
			annotations:      map[string]string{hyperv1.DisablePKIReconciliationAnnotation: ""},
			expectedEnabled:  true,
			expectedHostname: "console.example.com",
		},
		{
			name:            "When the console hostname equals the downloads hostname, it should report the collision reason",
			console:         hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane, Hostname: "downloads.example.com"},
			platform:        hyperv1.GCPPlatform,
			userVersion:     "5.1.0-ec.3",
			featureGateOn:   true,
			expectedReason:  "ConsoleHostnameCollision",
		},
		{
			name:            "When the console hostname derives to the downloads hostname, it should report the collision reason",
			console:         hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane, DownloadsHostname: "console.example.com"},
			platform:        hyperv1.GCPPlatform,
			apiHost:         "api.example.com",
			userVersion:     "5.1.0-ec.3",
			featureGateOn:   true,
			expectedReason:  "ConsoleHostnameCollision",
		},
		{
			name:           "When the API endpoint is a single-label hostname, it should report the derivation reason",
			console:        requestConsole,
			platform:       hyperv1.GCPPlatform,
			apiHost:        "api",
			userVersion:    "5.1.0-ec.3",
			featureGateOn:  true,
			expectedReason: "ConsoleHostnameNotDerivable",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			g := NewWithT(t)

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Annotations: tc.annotations},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform:     hyperv1.PlatformSpec{Type: tc.platform},
					Capabilities: tc.capabilities,
					Console:      tc.console,
				},
				Status: hyperv1.HostedControlPlaneStatus{
					ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: tc.apiHost},
				},
			}

			placement := EvaluateConsolePlacement(hcp, tc.userVersion, tc.featureGateOn, tc.imageOverrides)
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
