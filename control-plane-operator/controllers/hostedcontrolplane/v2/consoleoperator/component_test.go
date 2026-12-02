package consoleoperator

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	component "github.com/openshift/hypershift/support/controlplane-component"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestIsConsoleCapabilityEnabled(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name         string
		capabilities *hyperv1.Capabilities
		expected     bool
	}{
		{
			name:         "When capabilities is nil, it should return true",
			capabilities: nil,
			expected:     true,
		},
		{
			name: "When Console capability is not disabled, it should return true",
			capabilities: &hyperv1.Capabilities{
				Disabled: []hyperv1.OptionalCapability{
					hyperv1.NodeTuningCapability,
				},
			},
			expected: true,
		},
		{
			name: "When Console capability is disabled, it should return false",
			capabilities: &hyperv1.Capabilities{
				Disabled: []hyperv1.OptionalCapability{
					hyperv1.ConsoleCapability,
				},
			},
			expected: false,
		},
		{
			name: "When Console capability is disabled with other capabilities, it should return false",
			capabilities: &hyperv1.Capabilities{
				Disabled: []hyperv1.OptionalCapability{
					hyperv1.IngressCapability,
					hyperv1.ConsoleCapability,
					hyperv1.ImageRegistryCapability,
				},
			},
			expected: false,
		},
		{
			name: "When capabilities has empty disabled list, it should return true",
			capabilities: &hyperv1.Capabilities{
				Disabled: []hyperv1.OptionalCapability{},
			},
			expected: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			g := NewWithT(t)

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Capabilities: tc.capabilities,
				},
			}

			cpContext := component.WorkloadContext{
				Context: t.Context(),
				HCP:     hcp,
			}

			result, err := isConsoleCapabilityEnabled(cpContext)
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
