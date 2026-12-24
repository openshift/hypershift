package oapi

import (
	"testing"

	"github.com/openshift/hypershift/support/globalconfig"

	configv1 "github.com/openshift/api/config/v1"
	openshiftcpv1 "github.com/openshift/api/openshiftcontrolplane/v1"
	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
)

func TestAdaptConfigImageStreamImportMode(t *testing.T) {
	tests := []struct {
		name         string
		imageConfig  *configv1.Image
		featureGates []string
		initialMode  openshiftcpv1.ImportModeType
		expected     openshiftcpv1.ImportModeType
	}{
		{
			name:         "sets the observed mode when the feature gate is enabled",
			imageConfig:  observedImageConfig(configv1.ImportModePreserveOriginal),
			featureGates: []string{"ImageStreamImportMode=true"},
			initialMode:  openshiftcpv1.ImportModeLegacy,
			expected:     openshiftcpv1.ImportModePreserveOriginal,
		},
		{
			name:         "does not set the observed mode when the feature gate is disabled",
			imageConfig:  observedImageConfig(configv1.ImportModePreserveOriginal),
			featureGates: []string{"ImageStreamImportMode=false"},
			initialMode:  openshiftcpv1.ImportModePreserveOriginal,
			expected:     "",
		},
		{
			name:         "handles a missing observed image config",
			imageConfig:  nil,
			featureGates: []string{"ImageStreamImportMode=true"},
			initialMode:  openshiftcpv1.ImportModePreserveOriginal,
			expected:     "",
		},
		{
			name:         "handles an observed image config without a mode",
			imageConfig:  observedImageConfig(""),
			featureGates: []string{"ImageStreamImportMode=true"},
			initialMode:  openshiftcpv1.ImportModeLegacy,
			expected:     "",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := &openshiftcpv1.OpenShiftAPIServerConfig{APIServerArguments: map[string][]string{}}
			cfg.ImagePolicyConfig.ImageStreamImportMode = test.initialMode
			hcp := &hyperv1.HostedControlPlane{}
			if err := adaptConfig(cfg, hcp, globalconfig.ProjectConfig(), test.imageConfig, test.featureGates); err != nil {
				t.Fatal(err)
			}
			if cfg.ImagePolicyConfig.ImageStreamImportMode != test.expected {
				t.Fatalf("image stream import mode = %q, want %q", cfg.ImagePolicyConfig.ImageStreamImportMode, test.expected)
			}
		})
	}
}

func observedImageConfig(mode configv1.ImportModeType) *configv1.Image {
	imageConfig := globalconfig.ImageConfig()
	imageConfig.Status.ImageStreamImportMode = mode
	return imageConfig
}
