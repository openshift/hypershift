package kas

import (
	"context"
	"net"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/api/util/ipnet"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/infra"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/assets"
	"github.com/openshift/hypershift/control-plane-operator/featuregates"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/certs"
	"github.com/openshift/hypershift/support/config"
	controlplanecomponent "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/upsert"

	configv1 "github.com/openshift/api/config/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientcmd "k8s.io/client-go/tools/clientcmd"
	"k8s.io/component-base/featuregate"
	fgtesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func TestGenerateKubeConfigWithServingCerts(t *testing.T) {
	t.Parallel()

	const (
		namespace = "test-namespace"
		serverURL = "https://api.example.com:6443"
	)

	rootCAPEM := []byte("-----BEGIN CERTIFICATE-----\nROOTCA\n-----END CERTIFICATE-----\n")
	servingCertPEM := []byte("-----BEGIN CERTIFICATE-----\nSERVINGCERT\n-----END CERTIFICATE-----\n")
	clientCertPEM := []byte("-----BEGIN CERTIFICATE-----\nCLIENTCERT\n-----END CERTIFICATE-----\n")
	clientKeyPEM := []byte("-----BEGIN RSA PRIVATE KEY-----\nCLIENTKEY\n-----END RSA PRIVATE KEY-----\n")

	testCases := []struct {
		name             string
		namedCerts       []configv1.APIServerNamedServingCert
		servingSecrets   []*corev1.Secret
		expectCACombined bool
	}{
		{
			name:             "When no named certificates are configured, it should return a kubeconfig with only the root CA",
			namedCerts:       nil,
			expectCACombined: false,
		},
		{
			name: "When named certificates are configured, it should append the serving cert to the CA bundle",
			namedCerts: []configv1.APIServerNamedServingCert{
				{
					Names:              []string{"api.custom.example.com"},
					ServingCertificate: configv1.SecretNameReference{Name: "custom-serving-cert"},
				},
			},
			servingSecrets: []*corev1.Secret{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "custom-serving-cert", Namespace: namespace},
					Data:       map[string][]byte{"tls.crt": servingCertPEM, "tls.key": []byte("key")},
				},
			},
			expectCACombined: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			rootCASecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "root-ca", Namespace: namespace},
				Data: map[string][]byte{
					certs.CASignerCertMapKey: rootCAPEM,
				},
			}

			clientCertSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "admin-client-cert", Namespace: namespace},
				Data: map[string][]byte{
					corev1.TLSCertKey:       clientCertPEM,
					corev1.TLSPrivateKeyKey: clientKeyPEM,
				},
			}

			objects := []corev1.Secret{*rootCASecret, *clientCertSecret}
			for _, s := range tc.servingSecrets {
				objects = append(objects, *s)
			}

			clientBuilder := fake.NewClientBuilder().WithScheme(api.Scheme)
			for i := range objects {
				clientBuilder.WithObjects(&objects[i])
			}

			var apiServerConfig *configv1.APIServerSpec
			if len(tc.namedCerts) > 0 {
				apiServerConfig = &configv1.APIServerSpec{
					ServingCerts: configv1.APIServerServingCerts{
						NamedCertificates: tc.namedCerts,
					},
				}
			}

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: namespace,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						APIServer: apiServerConfig,
					},
				},
			}

			cpContext := controlplanecomponent.WorkloadContext{
				Context: t.Context(),
				HCP:     hcp,
				Client:  clientBuilder.Build(),
			}

			certSecretRef := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "admin-client-cert", Namespace: namespace},
			}

			kubeconfigBytes, err := generateKubeConfigWithServingCerts(cpContext, certSecretRef, serverURL)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(kubeconfigBytes).ToNot(BeEmpty())

			kubeconfig, err := clientcmd.Load(kubeconfigBytes)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(kubeconfig.Clusters).To(HaveKey("cluster"))

			caData := kubeconfig.Clusters["cluster"].CertificateAuthorityData
			g.Expect(caData).To(ContainSubstring("ROOTCA"))

			if tc.expectCACombined {
				g.Expect(caData).To(ContainSubstring("SERVINGCERT"))
			} else {
				g.Expect(caData).ToNot(ContainSubstring("SERVINGCERT"))
			}

			g.Expect(kubeconfig.Clusters["cluster"].Server).To(Equal(serverURL))
			g.Expect(kubeconfig.AuthInfos).To(HaveKey("admin"))
			g.Expect(kubeconfig.AuthInfos["admin"].ClientCertificateData).To(Equal(clientCertPEM))
			g.Expect(kubeconfig.AuthInfos["admin"].ClientKeyData).To(Equal(clientKeyPEM))
		})
	}
}

func TestGenerateAuthenticationTokenWebhookKubeconfig(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name             string
		crtBytes         []byte
		keyBytes         []byte
		expectedAuthInfo string
	}{
		{
			name:             "When client credentials are supplied, it should include them in the kubeconfig",
			crtBytes:         []byte("client-cert"),
			keyBytes:         []byte("client-key"),
			expectedAuthInfo: "openshift-authenticator",
		},
		{
			name: "When client credentials are not supplied, it should omit client authentication",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			kubeconfigBytes, err := generateAuthenticationTokenWebhookKubeconfig(
				"https://webhook.example.com:443/apis/oauth.openshift.io/v1/tokenreviews",
				tc.crtBytes,
				tc.keyBytes,
				[]byte("webhook-ca"),
			)
			g.Expect(err).ToNot(HaveOccurred())

			kubeconfig, err := clientcmd.Load(kubeconfigBytes)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(kubeconfig.Clusters["local-cluster"].Server).To(Equal("https://webhook.example.com:443/apis/oauth.openshift.io/v1/tokenreviews"))
			g.Expect(kubeconfig.Clusters["local-cluster"].CertificateAuthorityData).To(Equal([]byte("webhook-ca")))
			g.Expect(kubeconfig.Contexts["local-context"].AuthInfo).To(Equal(tc.expectedAuthInfo))

			if tc.expectedAuthInfo == "" {
				g.Expect(kubeconfig.AuthInfos).To(BeEmpty())
				return
			}

			authInfo := kubeconfig.AuthInfos[tc.expectedAuthInfo]
			g.Expect(authInfo.ClientCertificateData).To(Equal(tc.crtBytes))
			g.Expect(authInfo.ClientKeyData).To(Equal(tc.keyBytes))
		})
	}
}

func TestGenerateKubeConfigWithServingCerts_WhenRootCAIsMissing(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	cpContext := controlplanecomponent.WorkloadContext{
		Context: t.Context(),
		HCP: &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test-ns"},
		},
		Client: fake.NewClientBuilder().WithScheme(api.Scheme).Build(),
	}

	certSecretRef := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "some-cert", Namespace: "test-ns"},
	}

	_, err := generateKubeConfigWithServingCerts(cpContext, certSecretRef, "https://api:6443")
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("failed to include serving certificates"))
}

func TestGenerateKubeConfigWithServingCerts_WhenClientCertIsMissing(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	rootCASecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "root-ca", Namespace: "test-ns"},
		Data: map[string][]byte{
			certs.CASignerCertMapKey: []byte("-----BEGIN CERTIFICATE-----\nCA\n-----END CERTIFICATE-----\n"),
		},
	}

	cpContext := controlplanecomponent.WorkloadContext{
		Context: t.Context(),
		HCP: &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test-ns"},
		},
		Client: fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(rootCASecret).Build(),
	}

	certSecretRef := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "missing-cert", Namespace: "test-ns"},
	}

	_, err := generateKubeConfigWithServingCerts(cpContext, certSecretRef, "https://api:6443")
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("failed to get client cert secret"))
}

func TestBootstrapKubeconfigURL(t *testing.T) {
	ipv4ServiceCIDR := ipnet.IPNet(net.IPNet{IP: net.ParseIP("10.96.0.0"), Mask: net.CIDRMask(12, 32)})
	ipv6ServiceCIDR := ipnet.IPNet(net.IPNet{IP: net.ParseIP("fd02::"), Mask: net.CIDRMask(112, 128)})

	infraStatus := infra.InfrastructureStatus{
		APIHost: "1.2.3.4",
		APIPort: config.KASSVCPort,
	}

	testCases := []struct {
		name         string
		hcp          *hyperv1.HostedControlPlane
		featureGates []featuregate.Feature
		want         string
	}{
		{
			name: "When the platform is AWS public and gate is disabled, it should return the external LB URL",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS:  &hyperv1.AWSPlatformSpec{EndpointAccess: hyperv1.Public},
					},
					Networking: hyperv1.ClusterNetworking{
						ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: ipv4ServiceCIDR}},
					},
				},
			},
			want: "https://1.2.3.4:6443",
		},
		{
			name: "When the platform is AWS public and gate is enabled, it should return the HAProxy URL",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS:  &hyperv1.AWSPlatformSpec{EndpointAccess: hyperv1.Public},
					},
					Networking: hyperv1.ClusterNetworking{
						ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: ipv4ServiceCIDR}},
					},
				},
			},
			featureGates: []featuregate.Feature{featuregates.KubeletHAProxyRouting},
			want:         "https://172.20.0.1:6443",
		},
		{
			name: "When the platform is AWS private, it should return the internal URL regardless of gate",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS:  &hyperv1.AWSPlatformSpec{EndpointAccess: hyperv1.Private},
					},
					Networking: hyperv1.ClusterNetworking{
						ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: ipv4ServiceCIDR}},
					},
				},
			},
			featureGates: []featuregate.Feature{featuregates.KubeletHAProxyRouting},
			want:         "https://api.test.hypershift.local:6443",
		},
		{
			name: "When the platform is Agent and gate is enabled, it should return the HAProxy URL",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.AgentPlatform},
					Networking: hyperv1.ClusterNetworking{
						ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: ipv4ServiceCIDR}},
					},
				},
			},
			featureGates: []featuregate.Feature{featuregates.KubeletHAProxyRouting},
			want:         "https://172.20.0.1:6443",
		},
		{
			name: "When the platform is Agent and gate is disabled, it should return the external LB URL",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.AgentPlatform},
					Networking: hyperv1.ClusterNetworking{
						ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: ipv4ServiceCIDR}},
					},
				},
			},
			want: "https://1.2.3.4:6443",
		},
		{
			name: "When the platform is None and gate is enabled, it should return the HAProxy URL",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.NonePlatform},
					Networking: hyperv1.ClusterNetworking{
						ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: ipv4ServiceCIDR}},
					},
				},
			},
			featureGates: []featuregate.Feature{featuregates.KubeletHAProxyRouting},
			want:         "https://172.20.0.1:6443",
		},
		{
			name: "When the platform is KubeVirt and gate is enabled, it should return the HAProxy URL",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.KubevirtPlatform},
					Networking: hyperv1.ClusterNetworking{
						ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: ipv4ServiceCIDR}},
					},
				},
			},
			featureGates: []featuregate.Feature{featuregates.KubeletHAProxyRouting},
			want:         "https://172.20.0.1:6443",
		},
		{
			name: "When the platform is Agent with an IPv6 service network and gate is enabled, it should return the IPv6 HAProxy URL",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.AgentPlatform},
					Networking: hyperv1.ClusterNetworking{
						ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: ipv6ServiceCIDR}},
					},
				},
			},
			featureGates: []featuregate.Feature{featuregates.KubeletHAProxyRouting},
			want:         "https://[fd00::1]:6443",
		},
		{
			name: "When the platform is Agent with a custom advertise address and gate is enabled, it should use the custom address",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.AgentPlatform},
					Networking: hyperv1.ClusterNetworking{
						ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: ipv4ServiceCIDR}},
						APIServer: &hyperv1.APIServerNetworking{
							AdvertiseAddress: ptr.To("10.0.0.99"),
						},
					},
				},
			},
			featureGates: []featuregate.Feature{featuregates.KubeletHAProxyRouting},
			want:         "https://10.0.0.99:6443",
		},
		{
			name: "When the platform is GCP PublicAndPrivate and gate is enabled, it should return the internal URL",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.GCPPlatform,
						GCP:  &hyperv1.GCPPlatformSpec{EndpointAccess: hyperv1.GCPEndpointAccessPublicAndPrivate},
					},
					Networking: hyperv1.ClusterNetworking{
						ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: ipv4ServiceCIDR}},
					},
				},
			},
			featureGates: []featuregate.Feature{featuregates.KubeletHAProxyRouting},
			want:         "https://api.test.hypershift.local:6443",
		},
		{
			name: "When the platform is GCP Private, it should return the internal URL",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.GCPPlatform,
						GCP:  &hyperv1.GCPPlatformSpec{EndpointAccess: hyperv1.GCPEndpointAccessPrivate},
					},
					Networking: hyperv1.ClusterNetworking{
						ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: ipv4ServiceCIDR}},
					},
				},
			},
			featureGates: []featuregate.Feature{featuregates.KubeletHAProxyRouting},
			want:         "https://api.test.hypershift.local:6443",
		},
		{
			name: "When the platform is Azure public and gate is disabled, it should return the external LB URL",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AzurePlatform,
						Azure: &hyperv1.AzurePlatformSpec{
							Topology: hyperv1.AzureTopologyPublic,
						},
					},
					Networking: hyperv1.ClusterNetworking{
						ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: ipv4ServiceCIDR}},
					},
				},
			},
			want: "https://1.2.3.4:6443",
		},
		{
			name: "When the platform is Azure public and gate is enabled, it should return the HAProxy URL",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AzurePlatform,
						Azure: &hyperv1.AzurePlatformSpec{
							Topology: hyperv1.AzureTopologyPublic,
						},
					},
					Networking: hyperv1.ClusterNetworking{
						ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: ipv4ServiceCIDR}},
					},
				},
			},
			featureGates: []featuregate.Feature{featuregates.KubeletHAProxyRouting},
			want:         "https://172.20.0.1:6443",
		},
		{
			name: "When the platform is Azure Private, it should return the internal URL",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AzurePlatform,
						Azure: &hyperv1.AzurePlatformSpec{
							Topology: hyperv1.AzureTopologyPrivate,
						},
					},
					Networking: hyperv1.ClusterNetworking{
						ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: ipv4ServiceCIDR}},
					},
				},
			},
			featureGates: []featuregate.Feature{featuregates.KubeletHAProxyRouting},
			want:         "https://api.test.hypershift.local:6443",
		},
		{
			name: "When gate is enabled with custom apiServer port, it should use HAProxy frontend port not infraStatus port",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS:  &hyperv1.AWSPlatformSpec{EndpointAccess: hyperv1.Public},
					},
					Networking: hyperv1.ClusterNetworking{
						ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: ipv4ServiceCIDR}},
						APIServer: &hyperv1.APIServerNetworking{
							Port: ptr.To(int32(443)),
						},
					},
				},
			},
			featureGates: []featuregate.Feature{featuregates.KubeletHAProxyRouting},
			want:         "https://172.20.0.1:443",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			for _, fg := range tc.featureGates {
				fgtesting.SetFeatureGateDuringTest(t, featuregates.Gate(), fg, true)
			}
			g := NewWithT(t)
			g.Expect(bootstrapKubeconfigURL(tc.hcp, infraStatus)).To(Equal(tc.want))
		})
	}
}

func TestReconcileBootstrapKubeconfig(t *testing.T) {
	t.Parallel()

	const namespace = "test-ns"

	newHCP := func() *hyperv1.HostedControlPlane {
		return &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: namespace, UID: "hcp-uid"},
			Spec: hyperv1.HostedControlPlaneSpec{
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.AWSPlatform,
					AWS:  &hyperv1.AWSPlatformSpec{EndpointAccess: hyperv1.Public},
				},
			},
		}
	}

	rootCA := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "root-ca", Namespace: namespace},
		Data:       map[string][]byte{certs.CASignerCertMapKey: []byte("root-ca-pem")},
	}
	bootstrapCert := manifests.KASMachineBootstrapClientCertSecret(namespace)
	bootstrapCert.Data = map[string][]byte{
		corev1.TLSCertKey:       []byte("client-cert-pem"),
		corev1.TLSPrivateKeyKey: []byte("client-key-pem"),
	}

	t.Run("When bootstrap-kubeconfig does not exist, it should seed an identical secret to the KAS component manifest", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		hcp := newHCP()
		fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(rootCA.DeepCopy(), bootstrapCert.DeepCopy()).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				gvk := obj.GetObjectKind().GroupVersionKind()
				defer obj.GetObjectKind().SetGroupVersionKind(gvk)
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
		applyProvider := upsert.NewApplyProvider(true)
		infraStatus := infra.InfrastructureStatus{APIHost: "api.example.com", APIPort: 6443}
		cpContext := controlplanecomponent.ControlPlaneContext{
			Context:       t.Context(),
			Client:        fakeClient,
			HCP:           hcp,
			ApplyProvider: applyProvider,
			InfraStatus:   infraStatus,
		}

		g.Expect(ReconcileBootstrapKubeconfig(cpContext)).To(Succeed())

		seeded := &corev1.Secret{}
		g.Expect(fakeClient.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: "bootstrap-kubeconfig"}, seeded)).To(Succeed())
		g.Expect(seeded.Labels).To(HaveKeyWithValue("hypershift.openshift.io/kubeconfig", "bootstrap"))
		g.Expect(seeded.Annotations).To(HaveKey(upsert.DesiredStateHashAnnotation))
		g.Expect(seeded.Data[KubeconfigKey]).NotTo(BeEmpty())

		// Verify a subsequent KAS component ApplyManifest is a no-op (no drift or update loop).
		kasSecret := &corev1.Secret{}
		_, _, err := assets.LoadManifestInto(ComponentName, "bootstrap-kubeconfig.yaml", kasSecret)
		g.Expect(err).NotTo(HaveOccurred())
		kasSecret.SetNamespace(namespace)
		config.OwnerRefFrom(hcp).ApplyTo(kasSecret)
		g.Expect(adaptBootstrapKubeconfigSecret(controlplanecomponent.WorkloadContext{
			Context:     t.Context(),
			Client:      fakeClient,
			HCP:         hcp,
			InfraStatus: infraStatus,
		}, kasSecret)).To(Succeed())

		res, err := applyProvider.ApplyManifest(t.Context(), fakeClient, kasSecret)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res).To(Equal(controllerutil.OperationResultNone))
		g.Expect(applyProvider.ValidateUpdateEvents(0)).To(Succeed())
	})

	t.Run("When bootstrap-kubeconfig already exists, it should leave it untouched for the KAS component", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		existing := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "bootstrap-kubeconfig", Namespace: namespace},
			Data:       map[string][]byte{KubeconfigKey: []byte("existing-kubeconfig")},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(existing).Build()
		cpContext := controlplanecomponent.ControlPlaneContext{
			Context:       t.Context(),
			Client:        fakeClient,
			HCP:           newHCP(),
			ApplyProvider: upsert.NewApplyProvider(false),
			InfraStatus:   infra.InfrastructureStatus{APIHost: "api.example.com", APIPort: 6443},
		}

		g.Expect(ReconcileBootstrapKubeconfig(cpContext)).To(Succeed())

		got := &corev1.Secret{}
		g.Expect(fakeClient.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: "bootstrap-kubeconfig"}, got)).To(Succeed())
		g.Expect(got.Data[KubeconfigKey]).To(Equal([]byte("existing-kubeconfig")))
	})
}
