package featuregate_test

import (
	"testing"

	"github.com/openshift/hypershift/hypershift-operator/featuregate"

	configv1 "github.com/openshift/api/config/v1"

	"github.com/stretchr/testify/assert"
)

func TestHCPEtcdBackupFeatureGate(t *testing.T) {
	testcases := []struct {
		name                  string
		featureSet            configv1.FeatureSet
		expectedHCPEtcdBackup bool
	}{
		{
			name:                  "Default feature set should disable HCPEtcdBackup",
			featureSet:            configv1.Default,
			expectedHCPEtcdBackup: false,
		},
		{
			name:                  "TechPreviewNoUpgrade feature set should enable HCPEtcdBackup",
			featureSet:            configv1.TechPreviewNoUpgrade,
			expectedHCPEtcdBackup: true,
		},
		{
			name:                  "DevPreviewNoUpgrade feature set should disable HCPEtcdBackup",
			featureSet:            configv1.DevPreviewNoUpgrade,
			expectedHCPEtcdBackup: false,
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			featuregate.ConfigureFeatureSet(string(tc.featureSet))

			actualHCPEtcdBackup := featuregate.Gate().Enabled(featuregate.HCPEtcdBackup)
			assert.Equal(t, tc.expectedHCPEtcdBackup, actualHCPEtcdBackup,
				"HCPEtcdBackup feature gate enabled state should match expected value for feature set %s", tc.featureSet)

			assert.Equal(t, tc.featureSet, featuregate.FeatureSet(),
				"Feature set should be correctly configured")
		})
	}
}

//nolint:hypershiftlinter // testfuncstructure: behavioral test of the ConfigurablePKI gate wiring across ConfigureFeatureSet/Gate, not one production function
func TestConfigurablePKIFeatureGate(t *testing.T) {
	testCases := []struct {
		name       string
		featureSet configv1.FeatureSet
		expected   bool
	}{
		{
			name:       "When the feature set is Default, it should disable ConfigurablePKI",
			featureSet: configv1.Default,
			expected:   false,
		},
		{
			name:       "When the feature set is TechPreviewNoUpgrade, it should enable ConfigurablePKI",
			featureSet: configv1.TechPreviewNoUpgrade,
			expected:   true,
		},
		{
			name:       "When the feature set is DevPreviewNoUpgrade, it should disable ConfigurablePKI",
			featureSet: configv1.DevPreviewNoUpgrade,
			expected:   false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			featuregate.ConfigureFeatureSet(string(tc.featureSet))
			actual := featuregate.Gate().Enabled(featuregate.ConfigurablePKI)
			assert.Equal(t, tc.expected, actual,
				"ConfigurablePKI feature gate enabled state should match expected value for feature set %s", tc.featureSet)
		})
	}
}

//nolint:hypershiftlinter // testfuncstructure: behavioral test of the ClusterWideCertRotation gate wiring across ConfigureFeatureSet/Gate, not one production function
func TestClusterWideCertRotationFeatureGate(t *testing.T) {
	testCases := []struct {
		name       string
		featureSet configv1.FeatureSet
		expected   bool
	}{
		{
			name:       "When the feature set is Default, it should disable ClusterWideCertRotation",
			featureSet: configv1.Default,
			expected:   false,
		},
		{
			name:       "When the feature set is TechPreviewNoUpgrade, it should enable ClusterWideCertRotation",
			featureSet: configv1.TechPreviewNoUpgrade,
			expected:   true,
		},
		{
			name:       "When the feature set is DevPreviewNoUpgrade, it should disable ClusterWideCertRotation",
			featureSet: configv1.DevPreviewNoUpgrade,
			expected:   false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			featuregate.ConfigureFeatureSet(string(tc.featureSet))
			actual := featuregate.Gate().Enabled(featuregate.ClusterWideCertRotation)
			assert.Equal(t, tc.expected, actual,
				"ClusterWideCertRotation feature gate enabled state should match expected value for feature set %s", tc.featureSet)
		})
	}
}

//nolint:hypershiftlinter // testfuncstructure: behavioral test of the IgnitionPayloadSystem gate wiring across ConfigureFeatureSet/Gate, not one production function
func TestIgnitionPayloadSystemFeatureGate(t *testing.T) {
	testcases := []struct {
		name       string
		featureSet configv1.FeatureSet
		expected   bool
	}{
		{name: "When the feature set is Default, it should disable IgnitionPayloadSystem", featureSet: configv1.Default, expected: false},
		{name: "When the feature set is TechPreviewNoUpgrade, it should disable IgnitionPayloadSystem", featureSet: configv1.TechPreviewNoUpgrade, expected: false},
		{name: "When the feature set is DevPreviewNoUpgrade, it should disable IgnitionPayloadSystem", featureSet: configv1.DevPreviewNoUpgrade, expected: false},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			featuregate.ConfigureFeatureSet(string(tc.featureSet))
			actual := featuregate.Gate().Enabled(featuregate.IgnitionPayloadSystem)
			assert.Equal(t, tc.expected, actual,
				"IgnitionPayloadSystem feature gate enabled state should match expected value for feature set %s", tc.featureSet)
		})
	}
}

func TestGCPPlatformFeatureGate(t *testing.T) {
	testcases := []struct {
		name                string
		featureSet          configv1.FeatureSet
		expectedGCPPlatform bool
	}{
		{
			name:                "Default feature set should disable GCPPlatform",
			featureSet:          configv1.Default,
			expectedGCPPlatform: false,
		},
		{
			name:                "TechPreviewNoUpgrade feature set should enable GCPPlatform",
			featureSet:          configv1.TechPreviewNoUpgrade,
			expectedGCPPlatform: true,
		},
		{
			name:                "DevPreviewNoUpgrade feature set should disable GCPPlatform",
			featureSet:          configv1.DevPreviewNoUpgrade,
			expectedGCPPlatform: false,
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			// Configure the feature set
			featuregate.ConfigureFeatureSet(string(tc.featureSet))

			// Check if GCPPlatform feature gate is enabled/disabled as expected
			actualGCPPlatform := featuregate.Gate().Enabled(featuregate.GCPPlatform)
			assert.Equal(t, tc.expectedGCPPlatform, actualGCPPlatform,
				"GCPPlatform feature gate enabled state should match expected value for feature set %s", tc.featureSet)

			// Verify the feature set is correctly configured
			assert.Equal(t, tc.featureSet, featuregate.FeatureSet(),
				"Feature set should be correctly configured")
		})
	}
}

func TestAllHypershiftOperatorFeatureGates(t *testing.T) {
	testcases := []struct {
		name       string
		featureSet configv1.FeatureSet
		expected   map[string]bool
	}{
		{
			name:       "When using Default feature set, it should enable only graduated feature gates",
			featureSet: configv1.Default,
			expected: map[string]bool{
				"AROHCPManagedIdentities": false,
				"OpenStack":               false,
				"GCPPlatform":             false,
				"HCPEtcdBackup":           false,
				"KarpenterOperator":       true,
				"OSStreams":               true,
				"DeterministicLBIP":       false,
				"KubeletHAProxyRouting":   false,
				"AWSEFA":                  false,
			},
		},
		{
			name:       "When using TechPreviewNoUpgrade feature set, it should enable all feature gates",
			featureSet: configv1.TechPreviewNoUpgrade,
			expected: map[string]bool{
				"AROHCPManagedIdentities": true,
				"OpenStack":               true,
				"GCPPlatform":             true,
				"HCPEtcdBackup":           true,
				"KarpenterOperator":       true,
				"OSStreams":               true,
				"DeterministicLBIP":       true,
				"KubeletHAProxyRouting":   true,
				"AWSEFA":                  true,
			},
		},
		{
			name:       "When using DevPreviewNoUpgrade feature set, it should disable all feature gates",
			featureSet: configv1.DevPreviewNoUpgrade,
			expected: map[string]bool{
				"AROHCPManagedIdentities": false,
				"OpenStack":               false,
				"GCPPlatform":             false,
				"HCPEtcdBackup":           false,
				"KarpenterOperator":       false,
				"OSStreams":               false,
				"DeterministicLBIP":       false,
				"KubeletHAProxyRouting":   false,
				"AWSEFA":                  false,
			},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			// Configure the feature set
			featuregate.ConfigureFeatureSet(string(tc.featureSet))

			// Test AROHCPManagedIdentities
			actualAROHCP := featuregate.Gate().Enabled(featuregate.AROHCPManagedIdentities)
			assert.Equal(t, tc.expected["AROHCPManagedIdentities"], actualAROHCP,
				"AROHCPManagedIdentities should be %v for feature set %s",
				tc.expected["AROHCPManagedIdentities"], tc.featureSet)

			// Test OpenStack
			actualOpenStack := featuregate.Gate().Enabled(featuregate.OpenStack)
			assert.Equal(t, tc.expected["OpenStack"], actualOpenStack,
				"OpenStack should be %v for feature set %s",
				tc.expected["OpenStack"], tc.featureSet)

			// Test GCPPlatform
			actualGCPPlatform := featuregate.Gate().Enabled(featuregate.GCPPlatform)
			assert.Equal(t, tc.expected["GCPPlatform"], actualGCPPlatform,
				"GCPPlatform should be %v for feature set %s",
				tc.expected["GCPPlatform"], tc.featureSet)

			// Test HCPEtcdBackup
			actualHCPEtcdBackup := featuregate.Gate().Enabled(featuregate.HCPEtcdBackup)
			assert.Equal(t, tc.expected["HCPEtcdBackup"], actualHCPEtcdBackup,
				"HCPEtcdBackup should be %v for feature set %s",
				tc.expected["HCPEtcdBackup"], tc.featureSet)

			// Test KarpenterOperator
			actualKarpenterOperator := featuregate.Gate().Enabled(featuregate.KarpenterOperator)
			assert.Equal(t, tc.expected["KarpenterOperator"], actualKarpenterOperator,
				"KarpenterOperator should be %v for feature set %s",
				tc.expected["KarpenterOperator"], tc.featureSet)

			// Test OSStreams
			actualOSStreams := featuregate.Gate().Enabled(featuregate.OSStreams)
			assert.Equal(t, tc.expected["OSStreams"], actualOSStreams,
				"OSStreams should be %v for feature set %s",
				tc.expected["OSStreams"], tc.featureSet)

			// Test DeterministicLBIP
			actualDeterministicLBIP := featuregate.Gate().Enabled(featuregate.DeterministicLBIP)
			assert.Equal(t, tc.expected["DeterministicLBIP"], actualDeterministicLBIP,
				"DeterministicLBIP should be %v for feature set %s",
				tc.expected["DeterministicLBIP"], tc.featureSet)

			// Test KubeletHAProxyRouting
			actualKubeletHAProxyRouting := featuregate.Gate().Enabled(featuregate.KubeletHAProxyRouting)
			assert.Equal(t, tc.expected["KubeletHAProxyRouting"], actualKubeletHAProxyRouting,
				"KubeletHAProxyRouting should be %v for feature set %s",
				tc.expected["KubeletHAProxyRouting"], tc.featureSet)

			// Test AWSEFA
			actualAWSEFA := featuregate.Gate().Enabled(featuregate.AWSEFA)
			assert.Equal(t, tc.expected["AWSEFA"], actualAWSEFA,
				"AWSEFA should be %v for feature set %s",
				tc.expected["AWSEFA"], tc.featureSet)
		})
	}
}

func TestFeatureGateConstants(t *testing.T) {
	// Test that our feature gate constants are properly defined
	assert.Equal(t, "AROHCPManagedIdentities", string(featuregate.AROHCPManagedIdentities))
	assert.Equal(t, "OpenStack", string(featuregate.OpenStack))
	assert.Equal(t, "GCPPlatform", string(featuregate.GCPPlatform))
	assert.Equal(t, "HCPEtcdBackup", string(featuregate.HCPEtcdBackup))
	assert.Equal(t, "KarpenterOperator", string(featuregate.KarpenterOperator))
	assert.Equal(t, "OSStreams", string(featuregate.OSStreams))
	assert.Equal(t, "DeterministicLBIP", string(featuregate.DeterministicLBIP))
	assert.Equal(t, "KubeletHAProxyRouting", string(featuregate.KubeletHAProxyRouting))
	assert.Equal(t, "AWSEFA", string(featuregate.AWSEFA))
}
