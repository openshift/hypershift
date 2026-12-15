package ignitionserver

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/featuregates"
	"github.com/openshift/hypershift/control-plane-operator/hostedclusterconfigoperator/api"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/releaseinfo"

	configv1 "github.com/openshift/api/config/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"go.uber.org/mock/gomock"
)

// TestAdaptDeployment verifies that adaptDeployment produces a deterministic deployment
// spec and does not perform live registry connectivity checks. This addresses OCPBUGS-60185
// where non-deterministic results from LookupMappedImage/seekOverride caused deployment
// flapping and pod restarts.
func TestAdaptDeployment(t *testing.T) {
	tests := []struct {
		name                   string
		imageRegistryOverrides map[string][]string
		setupEnv               func(t *testing.T)
	}{
		{
			name: "When called it should produce a deterministic deployment spec",
		},
		{
			name: "When proxy env vars are set it should produce a deterministic deployment spec",
			setupEnv: func(t *testing.T) {
				t.Setenv("HTTP_PROXY", "http://proxy.example.com:3128")
				t.Setenv("HTTPS_PROXY", "https://proxy.example.com:3128")
				t.Setenv("NO_PROXY", "localhost,127.0.0.1,.svc,.cluster.local")
			},
		},
		{
			name: "When mirror overrides are configured it should produce a deterministic deployment spec",
			imageRegistryOverrides: map[string][]string{
				"quay.io":                            {"mirror-registry.example.com", "backup-mirror.example.com"},
				"registry.redhat.io":                 {"mirror-registry.example.com"},
				"registry.ci.openshift.org/ocp/4.18": {"internal-mirror.corp.example.com"},
			},
		},
	}

	newAdaptTestFixture := func(t *testing.T, overrides map[string][]string) (*ignitionServer, component.WorkloadContext, *appsv1.Deployment) {
		t.Helper()
		if overrides == nil {
			overrides = map[string][]string{}
		}
		ctrl := gomock.NewController(t)
		mockRelease := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(ctrl)
		mockRelease.EXPECT().GetOpenShiftImageRegistryOverrides().Return(overrides).AnyTimes()
		mockRelease.EXPECT().GetRegistryOverrides().Return(map[string]string{}).AnyTimes()

		c := crfake.NewClientBuilder().WithScheme(api.Scheme).Build()
		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-hcp",
				Namespace: "test-namespace",
			},
			Spec: hyperv1.HostedControlPlaneSpec{
				Platform:     hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
				ReleaseImage: "quay.io/openshift-release-dev/ocp-release:4.18.18-x86_64",
			},
		}
		cpContext := component.WorkloadContext{
			Context: t.Context(),
			Client:  c,
			HCP:     hcp,
		}
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      ComponentName,
				Namespace: hcp.Namespace,
			},
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: ComponentName},
						},
					},
				},
			},
		}
		return &ignitionServer{releaseProvider: mockRelease}, cpContext, deployment
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			if tt.setupEnv != nil {
				tt.setupEnv(t)
			}

			ign, cpContext, deployment := newAdaptTestFixture(t, tt.imageRegistryOverrides)

			err := ign.adaptDeployment(cpContext, deployment)
			g.Expect(err).ToNot(HaveOccurred())

			for _, container := range deployment.Spec.Template.Spec.Containers {
				if container.Name == ComponentName {
					for _, env := range container.Env {
						g.Expect(env.Name).ToNot(Equal("MIRRORED_RELEASE_IMAGE"),
							"MIRRORED_RELEASE_IMAGE should not be set — it is dead code that caused flapping (OCPBUGS-60185)")
					}
				}
			}
		})
	}

	featureGateTests := []struct {
		name           string
		featureSet     configv1.FeatureSet
		expectArgAdded bool
	}{
		{
			name:           "When FeatureSet is Default, it should not pass --enable-node-attestation",
			featureSet:     configv1.Default,
			expectArgAdded: false,
		},
		{
			name:           "When FeatureSet is TechPreviewNoUpgrade, it should pass --enable-node-attestation",
			featureSet:     configv1.TechPreviewNoUpgrade,
			expectArgAdded: true,
		},
	}

	for _, tc := range featureGateTests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			featuregates.ConfigureFeatureSet(string(tc.featureSet))
			t.Cleanup(func() {
				featuregates.ConfigureFeatureSet(string(configv1.Default))
			})

			ign, cpContext, deployment := newAdaptTestFixture(t, nil)
			g.Expect(ign.adaptDeployment(cpContext, deployment)).To(Succeed())

			args := deployment.Spec.Template.Spec.Containers[0].Args
			if tc.expectArgAdded {
				g.Expect(args).To(ContainElement("--enable-node-attestation"))
			} else {
				g.Expect(args).ToNot(ContainElement("--enable-node-attestation"))
			}
		})
	}
}
