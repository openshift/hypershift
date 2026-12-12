package util

import (
	"strings"
	"testing"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
)

func TestValidateDisabledClusterCapabilities(t *testing.T) {
	tests := []struct {
		name          string
		disabled      []string
		expectError   bool
		errorContains string
	}{
		{
			name:        "When no capabilities are disabled, it should pass validation",
			disabled:    nil,
			expectError: false,
		},
		{
			name:        "When all supported capabilities are disabled, it should pass validation",
			disabled:    append([]string(nil), SupportedDisabledClusterCapabilities...),
			expectError: false,
		},
		{
			name:        "When a single supported capability is disabled, it should pass validation",
			disabled:    []string{string(hyperv1.ImageRegistryCapability)},
			expectError: false,
		},
		{
			name:          "When an unknown capability is disabled, it should return an error",
			disabled:      []string{"ImageRegstry"},
			expectError:   true,
			errorContains: "unknown disabled capability: ImageRegstry, accepted values are:",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateDisabledClusterCapabilities(tc.disabled)
			if tc.expectError {
				if err == nil {
					t.Fatalf("expected an error, got nil")
				}
				if !strings.Contains(err.Error(), tc.errorContains) {
					t.Errorf("error %q does not contain %q", err.Error(), tc.errorContains)
				}
				return
			}
			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}

	// Guard the shared accepted-values list so the cluster and infra create commands keep
	// rejecting the same inputs.
	t.Run("When the supported list is inspected, it should equal the canonical capability set", func(t *testing.T) {
		want := []string{
			string(hyperv1.ImageRegistryCapability),
			string(hyperv1.OpenShiftSamplesCapability),
			string(hyperv1.InsightsCapability),
			string(hyperv1.BaremetalCapability),
			string(hyperv1.ConsoleCapability),
			string(hyperv1.NodeTuningCapability),
			string(hyperv1.IngressCapability),
		}
		if len(SupportedDisabledClusterCapabilities) != len(want) {
			t.Fatalf("got %d capabilities, want %d: %v", len(SupportedDisabledClusterCapabilities), len(want), SupportedDisabledClusterCapabilities)
		}
		for i, c := range want {
			if SupportedDisabledClusterCapabilities[i] != c {
				t.Errorf("capability[%d] = %q, want %q", i, SupportedDisabledClusterCapabilities[i], c)
			}
		}
	})
}
