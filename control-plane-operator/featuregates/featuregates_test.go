package featuregates

import (
	"testing"

	. "github.com/onsi/gomega"

	configv1 "github.com/openshift/api/config/v1"
)

func TestGate(t *testing.T) {
	tests := []struct {
		name       string
		featureSet configv1.FeatureSet
		expected   bool
	}{
		{
			name:       "When FeatureSet is Default, it should disable NodeAttestation",
			featureSet: configv1.Default,
			expected:   false,
		},
		{
			name:       "When FeatureSet is TechPreviewNoUpgrade, it should enable NodeAttestation",
			featureSet: configv1.TechPreviewNoUpgrade,
			expected:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			ConfigureFeatureSet(string(tc.featureSet))
			t.Cleanup(func() {
				ConfigureFeatureSet(string(configv1.Default))
			})
			g.Expect(Gate().Enabled(NodeAttestation)).To(Equal(tc.expected))
		})
	}
}
