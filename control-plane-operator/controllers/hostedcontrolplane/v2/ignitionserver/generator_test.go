package ignitionserver

import (
	"context"
	"fmt"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/assets"
	"github.com/openshift/hypershift/control-plane-operator/hostedclusterconfigoperator/api"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/k8sutil"
	"github.com/openshift/hypershift/support/releaseinfo"

	routev1 "github.com/openshift/api/route/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/golang-jwt/jwt/v5"
	"go.uber.org/mock/gomock"
)

const testHOImage = "registry.example.com/hypershift-operator:latest"

func ignitionRouteHCP() *hyperv1.HostedControlPlane {
	return &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-hcp",
			Namespace: "test-namespace",
			Annotations: map[string]string{
				k8sutil.HostedClusterAnnotation: "clusters/test-hcp",
			},
		},
		Spec: hyperv1.HostedControlPlaneSpec{
			Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
			Services: []hyperv1.ServicePublishingStrategyMapping{
				{
					Service: hyperv1.Ignition,
					ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
						Type: hyperv1.Route,
					},
				},
			},
		},
	}
}

func admittedIgnitionRoute(namespace, host string) *routev1.Route {
	return &routev1.Route{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      ComponentName,
		},
		Status: routev1.RouteStatus{
			Ingress: []routev1.RouteIngress{{Host: host}},
		},
	}
}

func TestResolveIgnitionServerHost(t *testing.T) {
	t.Run("returns the admitted route host", func(t *testing.T) {
		g := NewWithT(t)
		hcp := ignitionRouteHCP()
		client := crfake.NewClientBuilder().WithScheme(api.Scheme).
			WithObjects(admittedIgnitionRoute(hcp.Namespace, "ignition.example.com")).Build()

		addr, err := resolveIgnitionServerHost(component.WorkloadContext{Context: t.Context(), Client: client, HCP: hcp})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(addr).To(Equal("ignition.example.com"))
	})

	t.Run("returns empty when the route is not yet admitted", func(t *testing.T) {
		g := NewWithT(t)
		hcp := ignitionRouteHCP()
		client := crfake.NewClientBuilder().WithScheme(api.Scheme).
			WithObjects(&routev1.Route{ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: ComponentName}}).Build()

		addr, err := resolveIgnitionServerHost(component.WorkloadContext{Context: t.Context(), Client: client, HCP: hcp})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(addr).To(BeEmpty())
	})

	t.Run("returns empty when the route does not exist", func(t *testing.T) {
		g := NewWithT(t)
		hcp := ignitionRouteHCP()
		client := crfake.NewClientBuilder().WithScheme(api.Scheme).Build()

		addr, err := resolveIgnitionServerHost(component.WorkloadContext{Context: t.Context(), Client: client, HCP: hcp})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(addr).To(BeEmpty())
	})

	t.Run("returns the nodeport address", func(t *testing.T) {
		g := NewWithT(t)
		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test-namespace"},
			Spec: hyperv1.HostedControlPlaneSpec{
				Services: []hyperv1.ServicePublishingStrategyMapping{
					{
						Service: hyperv1.Ignition,
						ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
							Type:     hyperv1.NodePort,
							NodePort: &hyperv1.NodePortPublishingStrategy{Address: "10.0.0.5"},
						},
					},
				},
			},
		}
		client := crfake.NewClientBuilder().WithScheme(api.Scheme).Build()

		addr, err := resolveIgnitionServerHost(component.WorkloadContext{Context: t.Context(), Client: client, HCP: hcp})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(addr).To(Equal("10.0.0.5"))
	})

	t.Run("errors when no ignition service strategy is configured", func(t *testing.T) {
		g := NewWithT(t)
		hcp := &hyperv1.HostedControlPlane{ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test-namespace"}}
		client := crfake.NewClientBuilder().WithScheme(api.Scheme).Build()

		_, err := resolveIgnitionServerHost(component.WorkloadContext{Context: t.Context(), Client: client, HCP: hcp})
		g.Expect(err).To(HaveOccurred())
	})
}

func TestAdaptGeneratorDeployment(t *testing.T) {
	newGenerator := func(t *testing.T) *ignitionServerGenerator {
		ctrl := gomock.NewController(t)
		mockRelease := releaseinfo.NewMockProviderWithOpenShiftImageRegistryOverrides(ctrl)
		mockRelease.EXPECT().GetOpenShiftImageRegistryOverrides().Return(map[string][]string{}).AnyTimes()
		mockRelease.EXPECT().GetRegistryOverrides().Return(map[string]string{}).AnyTimes()
		return &ignitionServerGenerator{hypershiftOperatorImage: testHOImage, releaseProvider: mockRelease}
	}

	t.Run("requeues until the serving route is admitted", func(t *testing.T) {
		g := NewWithT(t)
		hcp := ignitionRouteHCP()
		client := crfake.NewClientBuilder().WithScheme(api.Scheme).Build()

		deployment, err := assets.LoadDeploymentManifest(GeneratorComponentName)
		g.Expect(err).ToNot(HaveOccurred())

		err = newGenerator(t).adaptGeneratorDeployment(component.WorkloadContext{Context: t.Context(), Client: client, HCP: hcp}, deployment)
		g.Expect(err).To(HaveOccurred())
	})

	t.Run("configures the container once the endpoint is available", func(t *testing.T) {
		g := NewWithT(t)
		hcp := ignitionRouteHCP()
		client := crfake.NewClientBuilder().WithScheme(api.Scheme).
			WithObjects(admittedIgnitionRoute(hcp.Namespace, "ignition.example.com")).Build()

		deployment, err := assets.LoadDeploymentManifest(GeneratorComponentName)
		g.Expect(err).ToNot(HaveOccurred())

		err = newGenerator(t).adaptGeneratorDeployment(component.WorkloadContext{Context: t.Context(), Client: client, HCP: hcp}, deployment)
		g.Expect(err).ToNot(HaveOccurred())

		var container *corev1.Container
		for i := range deployment.Spec.Template.Spec.Containers {
			if deployment.Spec.Template.Spec.Containers[i].Name == GeneratorComponentName {
				container = &deployment.Spec.Template.Spec.Containers[i]
			}
		}
		g.Expect(container).ToNot(BeNil())
		g.Expect(container.Image).To(Equal(testHOImage))
		g.Expect(container.Args).To(ContainElements("--ignition-server-endpoint", "ignition.example.com"))
		g.Expect(container.LivenessProbe).ToNot(BeNil(), "the generator must self-heal when it hangs")
		g.Expect(container.ReadinessProbe).ToNot(BeNil())
		g.Expect(container.SecurityContext.AllowPrivilegeEscalation).To(HaveValue(BeFalse()))
		g.Expect(container.SecurityContext.Capabilities.Drop).To(ConsistOf(corev1.Capability("ALL")))
		g.Expect(container.Args).To(ContainElements("--platform", string(hyperv1.AWSPlatform)))

		var initContainer *corev1.Container
		for i := range deployment.Spec.Template.Spec.InitContainers {
			if deployment.Spec.Template.Spec.InitContainers[i].Name == "fetch-feature-gate" {
				initContainer = &deployment.Spec.Template.Spec.InitContainers[i]
			}
		}
		g.Expect(initContainer).ToNot(BeNil())
		g.Expect(initContainer.SecurityContext.AllowPrivilegeEscalation).To(HaveValue(BeFalse()))
		g.Expect(initContainer.SecurityContext.Capabilities.Drop).To(ConsistOf(corev1.Capability("ALL")))

		var hasImgOverrides bool
		for _, env := range container.Env {
			if env.Name == "OPENSHIFT_IMG_OVERRIDES" {
				hasImgOverrides = true
			}
		}
		g.Expect(hasImgOverrides).To(BeTrue())
		g.Expect(deployment.Annotations).To(HaveKeyWithValue(k8sutil.HostedClusterAnnotation, "clusters/test-hcp"),
			"the workload connects to the HostedCluster watch")
	})

	t.Run("configures the endpoint with the allocated nodeport", func(t *testing.T) {
		nodePortHCP := func() *hyperv1.HostedControlPlane {
			return &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test-namespace"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
					Services: []hyperv1.ServicePublishingStrategyMapping{
						{
							Service: hyperv1.Ignition,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
								Type:     hyperv1.NodePort,
								NodePort: &hyperv1.NodePortPublishingStrategy{Address: "10.0.0.5"},
							},
						},
					},
				},
			}
		}
		service := func(name string, serviceType corev1.ServiceType, nodePort int32) *corev1.Service {
			return &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Namespace: "test-namespace", Name: name},
				Spec: corev1.ServiceSpec{
					Type:  serviceType,
					Ports: []corev1.ServicePort{{Name: "https", Port: 443, NodePort: nodePort}},
				},
			}
		}
		adapt := func(t *testing.T, objs ...client.Object) (*appsv1.Deployment, error) {
			g := NewWithT(t)
			deployment, err := assets.LoadDeploymentManifest(GeneratorComponentName)
			g.Expect(err).ToNot(HaveOccurred())
			client := crfake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objs...).Build()
			return deployment, newGenerator(t).adaptGeneratorDeployment(
				component.WorkloadContext{Context: t.Context(), Client: client, HCP: nodePortHCP()}, deployment)
		}
		containerArg := func(t *testing.T, deployment *appsv1.Deployment) string {
			g := NewWithT(t)
			var container *corev1.Container
			for i := range deployment.Spec.Template.Spec.Containers {
				if deployment.Spec.Template.Spec.Containers[i].Name == GeneratorComponentName {
					container = &deployment.Spec.Template.Spec.Containers[i]
				}
			}
			g.Expect(container).ToNot(BeNil())
			for i, arg := range container.Args {
				if arg == "--ignition-server-endpoint" && i+1 < len(container.Args) {
					return container.Args[i+1]
				}
			}
			g.Fail("no --ignition-server-endpoint arg")
			return ""
		}

		t.Run("reads the nodeport from the proxy service", func(t *testing.T) {
			g := NewWithT(t)
			// The realistic non-IBM shape: ignition-server stays ClusterIP and the NodePort is
			// allocated on ignition-server-proxy.
			deployment, err := adapt(t,
				service("ignition-server-proxy", corev1.ServiceTypeNodePort, 31443),
				service(ComponentName, corev1.ServiceTypeClusterIP, 0))
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(containerArg(t, deployment)).To(Equal("10.0.0.5:31443"))
		})

		t.Run("falls back to the direct service on IBM Cloud", func(t *testing.T) {
			g := NewWithT(t)
			// On IBM Cloud the proxy component is skipped and the direct Service carries the NodePort.
			deployment, err := adapt(t, service(ComponentName, corev1.ServiceTypeNodePort, 31234))
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(containerArg(t, deployment)).To(Equal("10.0.0.5:31234"))
		})

		t.Run("prefers the proxy nodeport when both carry one", func(t *testing.T) {
			g := NewWithT(t)
			deployment, err := adapt(t,
				service("ignition-server-proxy", corev1.ServiceTypeNodePort, 31443),
				service(ComponentName, corev1.ServiceTypeNodePort, 31234))
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(containerArg(t, deployment)).To(Equal("10.0.0.5:31443"))
		})

		t.Run("requeues while no nodeport is allocated", func(t *testing.T) {
			g := NewWithT(t)
			_, err := adapt(t, service(ComponentName, corev1.ServiceTypeClusterIP, 0))
			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).To(ContainSubstring("ignition server address not yet available"))
		})
	})
}

func TestAdaptTokenSigningKeySecret(t *testing.T) {
	signingKeySecret := func() *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "hcp-ns", Name: TokenSigningKeySecretName}}
	}
	fakeWorkloadContext := func(objs ...client.Object) component.WorkloadContext {
		return component.WorkloadContext{Context: t.Context(), Client: crfake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objs...).Build()}
	}

	t.Run("mints a keypair both halves can parse", func(t *testing.T) {
		g := NewWithT(t)
		secret := signingKeySecret()

		g.Expect(adaptTokenSigningKeySecret(fakeWorkloadContext(), secret)).To(Succeed())
		g.Expect(secret.Type).To(Equal(corev1.SecretTypeTLS))
		// The apiserver rejects data changes on an immutable Secret, so a reconcile racing a stale
		// informer cache cannot rotate an established key — it fails its write and requeues.
		g.Expect(secret.Immutable).To(HaveValue(BeTrue()), "the signing key must be pinned immutable")

		// The generator parses the SEC1 private key under tls.key; the serving tier parses the public
		// key from the certificate under tls.crt. Both must succeed on the same minted Secret.
		priv, err := jwt.ParseECPrivateKeyFromPEM(secret.Data[corev1.TLSPrivateKeyKey])
		g.Expect(err).ToNot(HaveOccurred())
		pub, err := jwt.ParseECPublicKeyFromPEM(secret.Data[corev1.TLSCertKey])
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(priv.PublicKey.Equal(pub)).To(BeTrue())
	})

	t.Run("is create-only once populated", func(t *testing.T) {
		g := NewWithT(t)
		secret := signingKeySecret()
		g.Expect(adaptTokenSigningKeySecret(fakeWorkloadContext(), secret)).To(Succeed())

		existingKey := secret.Data[corev1.TLSPrivateKeyKey]
		existingCert := secret.Data[corev1.TLSCertKey]

		g.Expect(adaptTokenSigningKeySecret(fakeWorkloadContext(), secret)).To(Succeed())
		g.Expect(secret.Data[corev1.TLSPrivateKeyKey]).To(Equal(existingKey))
		g.Expect(secret.Data[corev1.TLSCertKey]).To(Equal(existingCert))
	})

	t.Run("keeps the established key when the framework's best-effort fetch missed it", func(t *testing.T) {
		g := NewWithT(t)
		// The adapter receives the empty manifest (the ReconcileExisting fetch failed), but the
		// established key still exists: the authoritative read must keep it, not rotate it.
		established := signingKeySecret()
		established.Type = corev1.SecretTypeTLS
		established.Data = map[string][]byte{
			corev1.TLSPrivateKeyKey: []byte("established-key"),
			corev1.TLSCertKey:       []byte("established-cert"),
		}

		secret := signingKeySecret()
		g.Expect(adaptTokenSigningKeySecret(fakeWorkloadContext(established.DeepCopy()), secret)).To(Succeed())
		g.Expect(secret.Data[corev1.TLSPrivateKeyKey]).To(Equal([]byte("established-key")))
		g.Expect(secret.Data[corev1.TLSCertKey]).To(Equal([]byte("established-cert")))
		g.Expect(secret.Immutable).To(HaveValue(BeTrue()), "an established key is pinned immutable on adoption")
	})

	t.Run("fails closed when the existing Secret cannot be read", func(t *testing.T) {
		g := NewWithT(t)
		secret := signingKeySecret()
		readErr := fmt.Errorf("transient apiserver error")
		c := crfake.NewClientBuilder().WithScheme(api.Scheme).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
				return readErr
			},
		}).Build()

		err := adaptTokenSigningKeySecret(component.WorkloadContext{Context: t.Context(), Client: c}, secret)
		g.Expect(err).To(MatchError(ContainSubstring("failed to read the existing token-signing key Secret")))
		g.Expect(secret.Data).To(BeEmpty(), "no key is generated when the read fails")
	})

	t.Run("fails closed when the Secret kind cannot be resolved", func(t *testing.T) {
		g := NewWithT(t)
		secret := signingKeySecret()
		// A NoMatch error is not proof of absence: the REST mapper may simply be unresolved, and
		// proceeding to generate could rotate an established key if the apply-time read succeeds.
		c := crfake.NewClientBuilder().WithScheme(api.Scheme).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
				return &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "", Kind: "Secret"}, SearchedVersions: []string{"v1"}}
			},
		}).Build()

		err := adaptTokenSigningKeySecret(component.WorkloadContext{Context: t.Context(), Client: c}, secret)
		g.Expect(err).To(MatchError(ContainSubstring("failed to read the existing token-signing key Secret")))
		g.Expect(secret.Data).To(BeEmpty(), "no key is generated when the read fails")
	})

	t.Run("is a no-op when certificate signing is skipped", func(t *testing.T) {
		g := NewWithT(t)
		secret := signingKeySecret()
		g.Expect(adaptTokenSigningKeySecret(component.WorkloadContext{Context: t.Context(), SkipCertificateSigning: true}, secret)).To(Succeed())
		g.Expect(secret.Data).To(BeEmpty())
	})
}

func TestResolveIgnitionServerEndpoint(t *testing.T) {
	ignitionNodePortHCP := func() *hyperv1.HostedControlPlane {
		return &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test-namespace"},
			Spec: hyperv1.HostedControlPlaneSpec{
				Services: []hyperv1.ServicePublishingStrategyMapping{
					{
						Service: hyperv1.Ignition,
						ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
							Type:     hyperv1.NodePort,
							NodePort: &hyperv1.NodePortPublishingStrategy{Address: "10.0.0.5"},
						},
					},
				},
			},
		}
	}
	ignitionService := func(nodePort int32) *corev1.Service {
		return &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Namespace: "test-namespace", Name: ComponentName},
			Spec: corev1.ServiceSpec{
				Type:  corev1.ServiceTypeNodePort,
				Ports: []corev1.ServicePort{{Name: "https", Port: 443, NodePort: nodePort}},
			},
		}
	}

	t.Run("returns the route host without a port", func(t *testing.T) {
		g := NewWithT(t)
		hcp := ignitionRouteHCP()
		client := crfake.NewClientBuilder().WithScheme(api.Scheme).
			WithObjects(admittedIgnitionRoute(hcp.Namespace, "ignition.example.com")).Build()

		endpoint, err := resolveIgnitionServerEndpoint(component.WorkloadContext{Context: t.Context(), Client: client, HCP: hcp})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(endpoint).To(Equal("ignition.example.com"))
	})

	t.Run("appends the allocated nodeport", func(t *testing.T) {
		g := NewWithT(t)
		client := crfake.NewClientBuilder().WithScheme(api.Scheme).
			WithObjects(ignitionService(31234)).Build()

		endpoint, err := resolveIgnitionServerEndpoint(component.WorkloadContext{Context: t.Context(), Client: client, HCP: ignitionNodePortHCP()})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(endpoint).To(Equal("10.0.0.5:31234"))
	})

	t.Run("returns empty while the Service does not exist", func(t *testing.T) {
		g := NewWithT(t)
		client := crfake.NewClientBuilder().WithScheme(api.Scheme).Build()

		endpoint, err := resolveIgnitionServerEndpoint(component.WorkloadContext{Context: t.Context(), Client: client, HCP: ignitionNodePortHCP()})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(endpoint).To(BeEmpty())
	})

	t.Run("returns empty while the nodeport is not allocated", func(t *testing.T) {
		g := NewWithT(t)
		client := crfake.NewClientBuilder().WithScheme(api.Scheme).
			WithObjects(ignitionService(0)).Build()

		endpoint, err := resolveIgnitionServerEndpoint(component.WorkloadContext{Context: t.Context(), Client: client, HCP: ignitionNodePortHCP()})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(endpoint).To(BeEmpty())
	})
}
