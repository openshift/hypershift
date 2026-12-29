package oauth

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/imageprovider"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/infra"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/assets"
	"github.com/openshift/hypershift/support/api"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/k8sutil"
	"github.com/openshift/hypershift/support/podspec"
	"github.com/openshift/hypershift/support/releaseinfo"
	"github.com/openshift/hypershift/support/testutil"

	configv1 "github.com/openshift/api/config/v1"
	imageapi "github.com/openshift/api/image/v1"
	osinv1 "github.com/openshift/api/osin/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	openshiftProductName = "Red Hat OpenShift Container Platform"
	okdProductName       = "OKD"
)

func TestAdaptTemplateSecretsBranding(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		releaseVersion  string
		expectedProduct string
	}{
		{
			name:            "When the hosted cluster release is OKD, it should serve OKD branded templates",
			releaseVersion:  "4.22.0-okd-scos.8",
			expectedProduct: okdProductName,
		},
		{
			name:            "When the hosted cluster release is an OKD nightly, it should serve OKD branded templates",
			releaseVersion:  "4.12.0-0.okd-scos-2022-10-22-232744",
			expectedProduct: okdProductName,
		},
		{
			name:            "When the hosted cluster release is OpenShift, it should serve OpenShift branded templates",
			releaseVersion:  "4.18.0",
			expectedProduct: openshiftProductName,
		},
		{
			name:            "When the release version is unknown, it should fall back to OpenShift branded templates",
			releaseVersion:  "",
			expectedProduct: openshiftProductName,
		},
		{
			name:            "When the release version does not identify a product, it should fall back to OpenShift branded templates",
			releaseVersion:  "4.18.0-0.nightly-2025-01-01-000000",
			expectedProduct: openshiftProductName,
		},
	}

	adapters := []struct {
		name    string
		adapt   func(component.WorkloadContext, *corev1.Secret) error
		dataKey string
	}{
		{name: "login template", adapt: adaptLoginTemplateSecret, dataKey: loginTemplateKey},
		{name: "provider selection template", adapt: adaptProviderSelectionTemplateSecret, dataKey: providerSelectionTemplateKey},
		{name: "error template", adapt: adaptErrorTemplateSecret, dataKey: errorsTemplateKey},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			cpContext := component.WorkloadContext{
				HCP: &hyperv1.HostedControlPlane{},
			}
			if tt.releaseVersion != "" {
				cpContext.UserReleaseImageProvider = testutil.FakeImageProvider(testutil.WithVersion(tt.releaseVersion))
			}

			for _, adapter := range adapters {
				secret := &corev1.Secret{Data: map[string][]byte{}}
				g.Expect(adapter.adapt(cpContext, secret)).To(Succeed())

				content := string(secret.Data[adapter.dataKey])
				g.Expect(content).To(ContainSubstring("· " + tt.expectedProduct))
			}
		})
	}
}

func TestAdaptTemplateSecretsBrandingWithControlPlaneReleaseOverride(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                string
		userReleaseVersion  string
		controlPlaneVersion string
		expectedProduct     string
	}{
		{
			name:                "When hosted release is OKD and control-plane release is OpenShift, it should serve OKD branded templates",
			userReleaseVersion:  "4.22.0-okd-scos.8",
			controlPlaneVersion: "4.18.0",
			expectedProduct:     okdProductName,
		},
		{
			name:                "When hosted release is OpenShift and control-plane release is OKD, it should serve OpenShift branded templates",
			userReleaseVersion:  "4.18.0",
			controlPlaneVersion: "4.22.0-okd-scos.8",
			expectedProduct:     openshiftProductName,
		},
		{
			name:                "When both releases are OKD, it should serve OKD branded templates",
			userReleaseVersion:  "4.22.0-okd-scos.8",
			controlPlaneVersion: "4.22.0-okd-scos.8",
			expectedProduct:     okdProductName,
		},
		{
			name:                "When both releases are OpenShift, it should serve OpenShift branded templates",
			userReleaseVersion:  "4.18.0",
			controlPlaneVersion: "4.18.0",
			expectedProduct:     openshiftProductName,
		},
		{
			name:                "When user release metadata is missing, it should fall back to OpenShift branded templates",
			userReleaseVersion:  "",
			controlPlaneVersion: "4.22.0-okd-scos.8",
			expectedProduct:     openshiftProductName,
		},
	}

	adapters := []struct {
		name    string
		adapt   func(component.WorkloadContext, *corev1.Secret) error
		dataKey string
	}{
		{name: "login template", adapt: adaptLoginTemplateSecret, dataKey: loginTemplateKey},
		{name: "provider selection template", adapt: adaptProviderSelectionTemplateSecret, dataKey: providerSelectionTemplateKey},
		{name: "error template", adapt: adaptErrorTemplateSecret, dataKey: errorsTemplateKey},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			cpContext := component.WorkloadContext{
				HCP: &hyperv1.HostedControlPlane{},
			}
			if tt.userReleaseVersion != "" {
				cpContext.UserReleaseImageProvider = testutil.FakeImageProvider(testutil.WithVersion(tt.userReleaseVersion))
			}
			cpContext.ReleaseImageProvider = testutil.FakeImageProvider(testutil.WithVersion(tt.controlPlaneVersion))

			for _, adapter := range adapters {
				secret := &corev1.Secret{Data: map[string][]byte{}}
				g.Expect(adapter.adapt(cpContext, secret)).To(Succeed())

				content := string(secret.Data[adapter.dataKey])
				g.Expect(content).To(ContainSubstring("· " + tt.expectedProduct))
			}
		})
	}
}

func TestTemplateBrandingConsistency(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	cpContext := component.WorkloadContext{
		HCP:                      &hyperv1.HostedControlPlane{},
		UserReleaseImageProvider: testutil.FakeImageProvider(testutil.WithVersion("4.22.0-okd-scos.8")),
	}

	secrets := map[string]*corev1.Secret{
		loginTemplateKey:             {Data: map[string][]byte{}},
		providerSelectionTemplateKey: {Data: map[string][]byte{}},
		errorsTemplateKey:            {Data: map[string][]byte{}},
	}

	g.Expect(adaptLoginTemplateSecret(cpContext, secrets[loginTemplateKey])).To(Succeed())
	g.Expect(adaptProviderSelectionTemplateSecret(cpContext, secrets[providerSelectionTemplateKey])).To(Succeed())
	g.Expect(adaptErrorTemplateSecret(cpContext, secrets[errorsTemplateKey])).To(Succeed())

	for name, secret := range secrets {
		g.Expect(secret.Data).To(HaveLen(1))
		g.Expect(string(secret.Data[name])).To(ContainSubstring("· " + okdProductName))
		g.Expect(string(secret.Data[name])).ToNot(ContainSubstring(openshiftProductName))
	}
}

func TestIsOKDPayload(t *testing.T) {
	t.Parallel()

	releaseImageProvider := func(version string) imageprovider.ReleaseImageProvider {
		return imageprovider.New(&releaseinfo.ReleaseImage{
			ImageStream: &imageapi.ImageStream{
				ObjectMeta: metav1.ObjectMeta{Name: version},
			},
		})
	}

	tests := []struct {
		name     string
		provider imageprovider.ReleaseImageProvider
		expected bool
	}{
		{
			name:     "When provider is nil, it should report false",
			provider: nil,
			expected: false,
		},
		{
			name:     "When release is an OKD version, it should report true",
			provider: releaseImageProvider("4.22.0-okd-scos.8"),
			expected: true,
		},
		{
			name:     "When release is an OKD nightly version, it should report true",
			provider: releaseImageProvider("4.12.0-0.okd-scos-2022-10-22-232744"),
			expected: true,
		},
		{
			name:     "When release is an OpenShift version, it should report false",
			provider: releaseImageProvider("4.18.0"),
			expected: false,
		},
		{
			name:     "When provider carries no release image, it should report false",
			provider: imageprovider.NewFromImages(map[string]string{"oauth-server": "registry.example.com/oauth-server:latest"}),
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			g.Expect(isOKDPayload(tt.provider)).To(Equal(tt.expected))
		})
	}
}

func TestCustomOAuthTemplatesPrecedence(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	const (
		testNamespace = "clusters-test"
		customSecret  = "my-custom-login-template"
	)

	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-hcp",
			Namespace: testNamespace,
		},
		Spec: hyperv1.HostedControlPlaneSpec{
			Configuration: &hyperv1.ClusterConfiguration{
				OAuth: &configv1.OAuthSpec{
					Templates: configv1.OAuthTemplates{
						Login: configv1.SecretNameReference{Name: customSecret},
					},
				},
			},
		},
	}

	deployment, err := assets.LoadDeploymentManifest(ComponentName)
	g.Expect(err).ToNot(HaveOccurred())

	cpContext := component.WorkloadContext{
		Client:                   fake.NewClientBuilder().WithScheme(api.Scheme).Build(),
		HCP:                      hcp,
		UserReleaseImageProvider: testutil.FakeImageProvider(testutil.WithVersion("4.22.0-okd-scos.8")),
	}

	g.Expect(adaptDeployment(cpContext, deployment)).To(Succeed())

	volume := podspec.FindVolume(oauthLoginTemplateVolumeName, deployment.Spec.Template.Spec.Volumes)
	g.Expect(volume).ToNot(BeNil())
	g.Expect(volume.Secret.SecretName).To(Equal(customSecret))
}

func TestBrandingDoesNotChangeAuthenticationConfiguration(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	newConfigMap := func() *corev1.ConfigMap {
		cfg := &osinv1.OsinServerConfig{}
		cfg.OAuthConfig.LoginURL = "https://api.example.com:6443"
		cfg.OAuthConfig.MasterPublicURL = "https://oauth.example.com:443"
		cfg.OAuthConfig.MasterURL = "https://oauth-openshift.test.svc.cluster.local:6443"
		serialized, err := k8sutil.SerializeResource(cfg, api.Scheme)
		g.Expect(err).ToNot(HaveOccurred())
		return &corev1.ConfigMap{
			Data: map[string]string{
				oauthServerConfigKey: serialized,
			},
		}
	}

	contexts := map[string]component.WorkloadContext{
		"openshift": {
			HCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test"},
			},
			UserReleaseImageProvider: testutil.FakeImageProvider(testutil.WithVersion("4.18.0")),
		},
		"okd": {
			HCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test"},
			},
			UserReleaseImageProvider: testutil.FakeImageProvider(testutil.WithVersion("4.22.0-okd-scos.8")),
		},
	}

	results := map[string]string{}
	for name, cpContext := range contexts {
		cpContext.InfraStatus = infraStatusForTest()
		cpContext.HCP.Status.ControlPlaneEndpoint = hyperv1.APIEndpoint{Host: "api.example.com", Port: 6443}
		cm := newConfigMap()
		g.Expect(adaptConfigMap(cpContext, cm)).To(Succeed())
		results[name] = cm.Data[oauthServerConfigKey]
	}

	g.Expect(results["okd"]).To(Equal(results["openshift"]))
}

func infraStatusForTest() infra.InfrastructureStatus {
	return infra.InfrastructureStatus{
		OAuthHost: "oauth.example.com",
		OAuthPort: 443,
	}
}
