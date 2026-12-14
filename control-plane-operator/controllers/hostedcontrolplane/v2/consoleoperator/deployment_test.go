package consoleoperator

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	assets "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/assets"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/podspec"
	"github.com/openshift/hypershift/support/testutil"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestAdaptDeployment(t *testing.T) {
	t.Parallel()

	// The two payloads deliberately differ: the shared fixtures wire the same fake
	// provider into both, so they cannot tell which release an image came from.
	controlPlaneRelease := testutil.FakeImageProvider(
		testutil.WithVersion("4.21.11"),
		testutil.WithImages(map[string]string{
			"console-operator": "quay.io/openshift-release-dev/ocp-release-private@sha256:1111111111111111111111111111111111111111111111111111111111111111",
			"token-minter":     "quay.io/openshift-release-dev/ocp-release-private@sha256:2222222222222222222222222222222222222222222222222222222222222222",
			"cli":              "quay.io/openshift-release-dev/ocp-release-private@sha256:3333333333333333333333333333333333333333333333333333333333333333",
		}),
	)
	userRelease := testutil.FakeImageProvider(
		testutil.WithVersion("4.21.10"),
		testutil.WithImages(map[string]string{
			"console":       "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			"cli-artifacts": "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			"oauth-proxy":   "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
		}),
	)

	testCases := []struct {
		name     string
		envVar   string
		expected string
	}{
		{
			// The console bridge is a data plane workload serving the guest
			// cluster's users, so its image must track the user release even
			// when the control plane release is skewed.
			name:     "When the releases differ, it should set CONSOLE_IMAGE from the user release",
			envVar:   "CONSOLE_IMAGE",
			expected: userRelease.GetImage("console"),
		},
		{
			name:     "When the releases differ, it should set DOWNLOADS_IMAGE from the user release",
			envVar:   "DOWNLOADS_IMAGE",
			expected: userRelease.GetImage("cli-artifacts"),
		},
		{
			// The oauth-proxy TLS sidecar fronts the cli-artifacts downloads
			// server, which is already user-release-versioned.
			name:     "When the releases differ, it should set OAUTH_PROXY_IMAGE from the user release",
			envVar:   "OAUTH_PROXY_IMAGE",
			expected: userRelease.GetImage("oauth-proxy"),
		},
		{
			name:     "When the releases differ, it should set RELEASE_VERSION from the user release",
			envVar:   "RELEASE_VERSION",
			expected: "4.21.10",
		},
		{
			// The operator reports this version to the guest FeatureGate
			// detection, which only knows the user release's versions.
			name:     "When the releases differ, it should set OPERATOR_IMAGE_VERSION from the user release",
			envVar:   "OPERATOR_IMAGE_VERSION",
			expected: "4.21.10",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			cpContext := component.WorkloadContext{
				HCP: &hyperv1.HostedControlPlane{
					ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters-example"},
					Spec: hyperv1.HostedControlPlaneSpec{
						Platform:  hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
						IssuerURL: "https://example.com/oidc",
					},
				},
				ReleaseImageProvider:     controlPlaneRelease,
				UserReleaseImageProvider: userRelease,
			}

			deployment, err := assets.LoadDeploymentManifest(ComponentName)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(adaptDeployment(cpContext, deployment)).To(Succeed())

			container := podspec.FindContainer(ComponentName, deployment.Spec.Template.Spec.Containers)
			g.Expect(container).ToNot(BeNil())

			var env *corev1.EnvVar
			for i := range container.Env {
				if container.Env[i].Name == tc.envVar {
					env = &container.Env[i]
				}
			}
			g.Expect(env).ToNot(BeNil(), "expected %s to be set", tc.envVar)
			g.Expect(env.Value).To(Equal(tc.expected))
		})
	}

	t.Run("When the console configuration resolves, it should append the control-plane placement flags", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		cpContext := component.WorkloadContext{
			Context: t.Context(),
			Client:  newFakeClient(),
			HCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters-example"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform:  hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
					IssuerURL: "https://example.com/oidc",
					Console:   hyperv1.ConsoleConfig{},
				},
				Status: hyperv1.HostedControlPlaneStatus{
					ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: "api.example.com", Port: 6443},
				},
			},
			ReleaseImageProvider:     controlPlaneRelease,
			UserReleaseImageProvider: userRelease,
		}

		deployment, err := assets.LoadDeploymentManifest(ComponentName)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(adaptDeployment(cpContext, deployment)).To(Succeed())

		container := podspec.FindContainer(ComponentName, deployment.Spec.Template.Spec.Containers)
		g.Expect(container).ToNot(BeNil())
		g.Expect(container.Args).To(ContainElement("--placement=control-plane"))
		g.Expect(container.Args).To(ContainElement("--serving-cert-secret=" + ConsoleServingCertSecretName))
		g.Expect(container.Args).To(ContainElement("--downloads-serving-cert-secret=" + DownloadsServingCertSecretName))
		g.Expect(container.Args).To(ContainElement("--console-url=https://console.example.com"))
		g.Expect(container.Args).NotTo(ContainElement(ContainSubstring("--console-route-hostname")))
		g.Expect(container.Args).To(ContainElement("--downloads-url=https://downloads.example.com"))
	})

	t.Run("When the console and downloads certs are user-provided, it should pass both resolved names", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		cpContext := component.WorkloadContext{
			Context: t.Context(),
			Client:  newFakeClient(),
			HCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters-example"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform:  hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
					IssuerURL: "https://example.com/oidc",
					Console: hyperv1.ConsoleConfig{
						Placement:               hyperv1.ConsolePlacementControlPlane,
						Hostname:                "console.example.com",
						ServingCertSecretName:   "user-console-cert",
						DownloadsCertSecretName: "user-downloads-cert",
					},
				},
				Status: hyperv1.HostedControlPlaneStatus{
					ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: "api.example.com", Port: 6443},
				},
			},
			ReleaseImageProvider:     controlPlaneRelease,
			UserReleaseImageProvider: userRelease,
		}

		deployment, err := assets.LoadDeploymentManifest(ComponentName)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(adaptDeployment(cpContext, deployment)).To(Succeed())

		container := podspec.FindContainer(ComponentName, deployment.Spec.Template.Spec.Containers)
		g.Expect(container).ToNot(BeNil())
		g.Expect(container.Args).To(ContainElement("--serving-cert-secret=user-console-cert"))
		g.Expect(container.Args).To(ContainElement("--downloads-serving-cert-secret=user-downloads-cert"))
	})

	t.Run("When the console hostname cannot be derived yet, it should not append the placement flags", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		cpContext := component.WorkloadContext{
			Context: t.Context(),
			Client:  newFakeClient(),
			HCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters-example"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform:  hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
					IssuerURL: "https://example.com/oidc",
				},
			},
			ReleaseImageProvider:     controlPlaneRelease,
			UserReleaseImageProvider: userRelease,
		}

		deployment, err := assets.LoadDeploymentManifest(ComponentName)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(adaptDeployment(cpContext, deployment)).To(Succeed())

		container := podspec.FindContainer(ComponentName, deployment.Spec.Template.Spec.Containers)
		g.Expect(container).ToNot(BeNil())
		g.Expect(container.Args).NotTo(ContainElement(ContainSubstring("--placement")))
		g.Expect(container.Args).NotTo(ContainElement(ContainSubstring("--serving-cert-secret")))
		g.Expect(container.Args).NotTo(ContainElement(ContainSubstring("--downloads-serving-cert-secret")))
		g.Expect(container.Args).NotTo(ContainElement(ContainSubstring("--console-url")))
	})

	t.Run("When the HCP has an issuer URL, it should set the token-minter audience on both minters", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		cpContext := component.WorkloadContext{
			HCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters-example"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform:  hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
					IssuerURL: "https://example.com/oidc",
				},
			},
			ReleaseImageProvider:     controlPlaneRelease,
			UserReleaseImageProvider: userRelease,
		}

		deployment, err := assets.LoadDeploymentManifest(ComponentName)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(adaptDeployment(cpContext, deployment)).To(Succeed())

		// The minted token authorizes the operator against the guest cluster,
		// so it must be bound to the guest's OIDC issuer audience.
		minters := []struct {
			name       string
			containers []corev1.Container
		}{
			{name: "client-token-minter", containers: deployment.Spec.Template.Spec.Containers},
			{name: "init-client-token-minter", containers: deployment.Spec.Template.Spec.InitContainers},
		}
		for _, m := range minters {
			container := podspec.FindContainer(m.name, m.containers)
			g.Expect(container).ToNot(BeNil(), "expected %s to exist", m.name)
			g.Expect(container.Args).To(ContainElement("--token-audience"))
			audienceIndex := -1
			for i, arg := range container.Args {
				if arg == "--token-audience" {
					audienceIndex = i
					break
				}
			}
			g.Expect(container.Args[audienceIndex+1]).To(Equal("https://example.com/oidc"))
			g.Expect(container.Args).To(ContainElement("openshift-console-operator"))
			g.Expect(container.Args).To(ContainElement("console-operator"))
		}
	})
}

// TestConsoleOperatorDeploymentAsset pins the asset shape the console-operator
// placement handshake depends on: the dual-API kubeconfig wiring, the
// downward-API operand namespace, the placement flags and the guest-access
// volumes. It is a package-level behavioral test over the static asset.
func TestConsoleOperatorDeploymentAsset(t *testing.T) {
	t.Parallel()

	g := NewWithT(t)

	deployment, err := assets.LoadDeploymentManifest(ComponentName)
	g.Expect(err).ToNot(HaveOccurred())

	container := podspec.FindContainer(ComponentName, deployment.Spec.Template.Spec.Containers)
	g.Expect(container).ToNot(BeNil())

	t.Run("When the asset is loaded, it should run the operator in dual-API mode against the guest config API", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(container.Command).To(Equal([]string{"console", "operator"}))
		// The guest cluster serves CRs and cluster config; leader election
		// happens over this client too.
		g.Expect(container.Args).To(ContainElement("--kubeconfig=/configs/hosted"))
		g.Expect(container.Args).To(ContainElement("--config-kubeconfig=/configs/hosted"))
		// The management cluster receives the console operand workloads.
		g.Expect(container.Args).To(ContainElement("--deployment-kubeconfig=/configs/management"))
		// The operator config comes from the console-operator-config
		// ConfigMap, and the operator restarts when it changes.
		g.Expect(container.Args).To(ContainElement("--config=/var/run/configmaps/config/controller-config.yaml"))
		g.Expect(container.Args).To(ContainElement("--terminate-on-files=/var/run/configmaps/config/controller-config.yaml"))
		// The control-plane placement flags are appended by adaptDeployment
		// once the console configuration resolves; the static asset carries
		// none of them so the operator never starts half-configured.
		g.Expect(container.Args).NotTo(ContainElement(ContainSubstring("--placement")))
		g.Expect(container.Args).NotTo(ContainElement(ContainSubstring("--serving-cert-secret")))
		g.Expect(container.Args).NotTo(ContainElement(ContainSubstring("--downloads-serving-cert-secret")))
		g.Expect(container.Args).NotTo(ContainElement(ContainSubstring("--console-url")))
		g.Expect(container.Args).NotTo(ContainElement(ContainSubstring("--console-route-hostname")))
		g.Expect(container.Args).NotTo(ContainElement(ContainSubstring("--downloads-url")))
	})

	t.Run("When the asset is loaded, it should resolve the operand namespace from the pod namespace", func(t *testing.T) {
		g := NewWithT(t)
		var env *corev1.EnvVar
		for i := range container.Env {
			if container.Env[i].Name == "OPERAND_NAMESPACE" {
				env = &container.Env[i]
			}
		}
		g.Expect(env).ToNot(BeNil(), "expected OPERAND_NAMESPACE to be set")
		g.Expect(env.ValueFrom).ToNot(BeNil())
		g.Expect(env.ValueFrom.FieldRef).ToNot(BeNil())
		g.Expect(env.ValueFrom.FieldRef.FieldPath).To(Equal("metadata.namespace"))
	})

	t.Run("When the asset is loaded, it should mount the admin kubeconfig and guest CA", func(t *testing.T) {
		g := NewWithT(t)
		volumes := deployment.Spec.Template.Spec.Volumes
		findVolume := func(name string) *corev1.Volume {
			for i := range volumes {
				if volumes[i].Name == name {
					return &volumes[i]
				}
			}
			return nil
		}
		hostedKubeconfig := findVolume("hosted-etc-kube")
		g.Expect(hostedKubeconfig).ToNot(BeNil())
		g.Expect(hostedKubeconfig.Secret.SecretName).To(Equal("service-network-admin-kubeconfig"))
		caBundle := findVolume("ca-bundle")
		g.Expect(caBundle).ToNot(BeNil())
		g.Expect(caBundle.Secret.SecretName).To(Equal("root-ca"))
		config := findVolume("config")
		g.Expect(config).ToNot(BeNil())
		g.Expect(config.ConfigMap.Name).To(Equal("console-operator-config"))
	})
}
