package consoleoperator

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/api"
	component "github.com/openshift/hypershift/support/controlplane-component"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestIsConsoleComponentEnabled(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name         string
		capabilities *hyperv1.Capabilities
		apiHost      string
		expected     bool
		expectedErr  bool
	}{
		{
			name:         "When the capability is disabled, it should return false",
			capabilities: &hyperv1.Capabilities{Disabled: []hyperv1.OptionalCapability{hyperv1.ConsoleCapability}},
			apiHost:      "api.example.com",
			expected:     false,
		},
		{
			name:         "When the console hostname cannot be derived yet, it should return false",
			capabilities: nil,
			apiHost:      "",
			expected:     false,
		},
		{
			name:        "When the API endpoint hostname cannot be mapped, it should return the error",
			apiHost:     "k8s-123.elb.amazonaws.com",
			expected:    false,
			expectedErr: true,
		},
		{
			name:     "When the console configuration resolves, it should return true",
			apiHost:  "api.example.com",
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
				Status: hyperv1.HostedControlPlaneStatus{
					ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: tc.apiHost},
				},
			}

			cpContext := component.WorkloadContext{
				Context: t.Context(),
				Client:  fake.NewClientBuilder().WithScheme(api.Scheme).Build(),
				HCP:     hcp,
			}

			result, err := isConsoleComponentEnabled(cpContext)
			if tc.expectedErr {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}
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
