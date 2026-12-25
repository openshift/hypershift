package oapi

import (
	"testing"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	configv1 "github.com/openshift/api/config/v1"
	openshiftcpv1 "github.com/openshift/api/openshiftcontrolplane/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/google/go-cmp/cmp"
)

func TestAdaptConfig(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		specHostnames     []string
		nilSpecImage      bool
		statusHostnames   []string
		expectedHostnames []string
	}{
		{
			name:              "When only spec hostnames are configured, it should use them as external registry hostnames",
			specHostnames:     []string{"spec.registry.example.com"},
			expectedHostnames: []string{"spec.registry.example.com"},
		},
		{
			name:              "When only status hostnames are set by the registry operator, it should use them as external registry hostnames",
			statusHostnames:   []string{"default-route-openshift-image-registry.apps.example.com"},
			expectedHostnames: []string{"default-route-openshift-image-registry.apps.example.com"},
		},
		{
			name:              "When both spec and status hostnames are set, it should list spec hostnames first then status hostnames",
			specHostnames:     []string{"spec.registry.example.com"},
			statusHostnames:   []string{"default-route-openshift-image-registry.apps.example.com"},
			expectedHostnames: []string{"spec.registry.example.com", "default-route-openshift-image-registry.apps.example.com"},
		},
		{
			name:              "When spec and status share a hostname, it should deduplicate the list",
			specHostnames:     []string{"shared.registry.example.com"},
			statusHostnames:   []string{"shared.registry.example.com"},
			expectedHostnames: []string{"shared.registry.example.com"},
		},
		{
			name:              "When no hostnames are configured, it should return nil",
			expectedHostnames: nil,
		},
		{
			name:              "When spec image is nil but status hostnames are set, it should apply the status hostnames",
			nilSpecImage:      true,
			statusHostnames:   []string{"default-route-openshift-image-registry.apps.example.com"},
			expectedHostnames: []string{"default-route-openshift-image-registry.apps.example.com"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var imageSpec *configv1.ImageSpec
			if !tt.nilSpecImage {
				imageSpec = &configv1.ImageSpec{ExternalRegistryHostnames: tt.specHostnames}
			}
			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "test-ns"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						Image: imageSpec,
					},
					Etcd: hyperv1.EtcdSpec{ManagementType: hyperv1.Managed},
				},
			}

			var imageConfig *configv1.Image
			if len(tt.statusHostnames) > 0 {
				imageConfig = &configv1.Image{
					Status: configv1.ImageStatus{
						ExternalRegistryHostnames: tt.statusHostnames,
					},
				}
			}

			cfg := &openshiftcpv1.OpenShiftAPIServerConfig{
				APIServerArguments: map[string][]string{},
			}

			err := adaptConfig(cfg, hcp, &configv1.Project{}, nil, imageConfig)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if diff := cmp.Diff(tt.expectedHostnames, cfg.ImagePolicyConfig.ExternalRegistryHostnames); diff != "" {
				t.Errorf("ExternalRegistryHostnames mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
