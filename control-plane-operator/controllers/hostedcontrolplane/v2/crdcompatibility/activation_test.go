package crdcompatibility

import (
	"encoding/json"
	"testing"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/testutil"

	configv1 "github.com/openshift/api/config/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/stretchr/testify/require"
)

const compatibleImage = "registry.example/checker@sha256:hosted"

func TestSelectImage(t *testing.T) {
	for _, tt := range []struct {
		name, guest, control, controlImage string
		gate, disableCapability, want      bool
	}{
		{name: "When the guest release is too old, it should keep the legacy backend", guest: "4.22.0", control: "5.1.0", controlImage: compatibleImage, gate: true},
		{name: "When the control-plane release is too old, it should keep the legacy backend", guest: "5.1.0", control: "4.22.0", controlImage: "legacy", gate: true},
		{name: "When the control-plane release omits the checker image, it should keep the legacy backend", guest: "5.1.0", control: "5.1.0", gate: true},
		{name: "When the control-plane release is a 5.1 prerelease, it should select its checker image", guest: "5.1.0", control: "5.1.0-0.nightly", controlImage: compatibleImage, gate: true, want: true},
		{name: "When the control-plane release is newer than the guest, it should select the control-plane checker image", guest: "5.1.0", control: "5.2.0", controlImage: compatibleImage, gate: true, want: true},
		{name: "When the guest payload layout is newer than supported, it should keep the legacy backend", guest: "5.2.0", control: "5.2.0", controlImage: compatibleImage, gate: true},
		{name: "When the feature gate is disabled, it should keep the legacy backend", guest: "5.1.0", control: "5.1.0", controlImage: compatibleImage},
		{name: "When the capability is disabled, it should keep the legacy backend", guest: "5.1.0", control: "5.1.0", controlImage: compatibleImage, gate: true, disableCapability: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hcp := &hyperv1.HostedControlPlane{ObjectMeta: metav1.ObjectMeta{Namespace: "hcp"}}
			if tt.disableCapability {
				hcp.Spec.Capabilities = &hyperv1.Capabilities{Disabled: []hyperv1.OptionalCapability{hyperv1.OptionalCapability(configv1.ClusterVersionCapabilityCompatibilityRequirements)}}
			}
			fg := &configv1.FeatureGate{
				TypeMeta: metav1.TypeMeta{APIVersion: "config.openshift.io/v1", Kind: "FeatureGate"},
				Status:   configv1.FeatureGateStatus{FeatureGates: []configv1.FeatureGateDetails{{Version: tt.guest}}},
			}
			if tt.gate {
				fg.Status.FeatureGates[0].Enabled = []configv1.FeatureGateAttributes{{Name: featureGate}}
			}
			data, err := json.Marshal(fg)
			require.NoError(t, err)
			cp := component.ControlPlaneContext{
				Context: t.Context(), HCP: hcp,
				Client: fake.NewClientBuilder().WithObjects(
					&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: config.FeatureGateConfigMapName, Namespace: hcp.Namespace}, Data: map[string]string{config.FeatureGateConfigKey: string(data)}},
				).Build(),
				UserReleaseImageProvider: testutil.FakeImageProvider(testutil.WithVersion(tt.guest), testutil.WithImages(map[string]string{imageName: "legacy"})),
				ReleaseImageProvider:     testutil.FakeImageProvider(testutil.WithVersion(tt.control), testutil.WithImages(map[string]string{imageName: tt.controlImage})),
			}
			image, err := SelectImage(cp)
			require.NoError(t, err)
			if tt.want {
				require.Equal(t, compatibleImage, image)
			} else {
				require.Empty(t, image)
			}
		})
	}
}
