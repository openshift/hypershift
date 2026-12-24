package capimanager

import (
	"context"
	"fmt"
	"slices"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/certs"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/k8sutil"
	"github.com/openshift/hypershift/support/podspec"
	"github.com/openshift/hypershift/support/testutil"
	"github.com/openshift/hypershift/support/upsert"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	prometheusoperatorv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
)

// TestNewComponent checks the CAPI manager workload and its supporting resources.
func TestNewComponent(t *testing.T) {
	t.Parallel()
	t.Run("When metrics PKI changes, it should keep PodMonitor status consistent", testPodMonitorReadiness)

	testCases := []struct {
		name                        string
		version                     string
		imageOverride               string
		usesBackwardCompatibleImage bool
		expectedImage               string
		expectedArgs                []string
	}{
		{
			name:                        "When version is 4.18.0 and the backward-compatible CAPI image is used, it should render the client rate limit args once",
			version:                     "4.18.0",
			imageOverride:               pinnedCAPIImage,
			usesBackwardCompatibleImage: true,
			expectedImage:               pinnedCAPIImage,
			expectedArgs:                slices.Concat(staticManagerArgs, expectedDiagnosticsArgs, expectedClientRateLimitArgs),
		},
		{
			name:          "When version is 4.22.0 and the payload CAPI image is used, it should render the client rate limit args once",
			version:       "4.22.0",
			expectedImage: "cluster-capi-controllers",
			expectedArgs: slices.Concat(staticManagerArgs, expectedDiagnosticsArgs, []string{
				"--feature-gates=MachineSetPreflightChecks=false",
				"--skip-crd-migration-phases=StorageVersionMigration",
				"--skip-crd-migration-phases=CleanupManagedFields",
			}, expectedClientRateLimitArgs),
		},
		{
			name:          "When version is 4.18.0 and a user-provided image override is set, it should render only the existing args",
			version:       "4.18.0",
			imageOverride: "quay.io/custom/capi:v1.0.0",
			expectedImage: "quay.io/custom/capi:v1.0.0",
			expectedArgs:  slices.Concat(staticManagerArgs, expectedDiagnosticsArgs),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hcp",
					Namespace: "hcp-namespace",
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS:  &hyperv1.AWSPlatformSpec{},
					},
					ReleaseImage: fmt.Sprintf("quay.io/openshift-release-dev/ocp-release:%s-x86_64", tc.version),
				},
			}

			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c crclient.WithWatch, key crclient.ObjectKey, obj crclient.Object, opts ...crclient.GetOption) error {
					// Match the real client's preservation of a typed object's GVK on Get.
					gvk := obj.GetObjectKind().GroupVersionKind()
					defer obj.GetObjectKind().SetGroupVersionKind(gvk)
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()
			cpContext := component.ControlPlaneContext{
				Context:                t.Context(),
				Client:                 fakeClient,
				ReleaseImageProvider:   testutil.FakeImageProvider(testutil.WithVersion(tc.version)),
				HCP:                    hcp,
				ApplyProvider:          upsert.NewApplyProvider(true),
				OmitOwnerReference:     true,
				SkipPredicate:          true,
				SkipCertificateSigning: true,
			}

			capi := NewComponent(tc.imageOverride, tc.usesBackwardCompatibleImage)
			// Reconcile twice: the second reconcile must neither duplicate args nor update any object.
			for range 2 {
				g.Expect(capi.Reconcile(cpContext)).To(Succeed())
			}
			g.Expect(cpContext.ApplyProvider.ValidateUpdateEvents(0)).To(Succeed())

			deployment := &appsv1.Deployment{}
			err := fakeClient.Get(t.Context(), crclient.ObjectKey{Namespace: hcp.Namespace, Name: ComponentName}, deployment)
			g.Expect(err).ToNot(HaveOccurred())

			managerContainer := podspec.FindContainer("manager", deployment.Spec.Template.Spec.Containers)
			g.Expect(managerContainer).ToNot(BeNil())
			g.Expect(managerContainer.Args).To(Equal(tc.expectedArgs))
			g.Expect(managerContainer.Image).To(Equal(tc.expectedImage))
		})
	}

	// The cluster-api PodMonitor scenarios evaluate the component predicate, so they cover
	// machine management being enabled and disabled.
	const (
		hcpNamespace  = "clusters-example"
		clusterID     = "6f1d2a4e-3c5b-4f7a-9e8d-1b2c3d4e5f60"
		hostedCluster = "clusters/example"
	)
	servingCert, metricsClientCA := metricsProxyTestSecrets(hcpNamespace)
	metricsClientCert := metricsClientTestSecret(hcpNamespace)
	rootCAConfigMap := rootCATestConfigMap(hcpNamespace)

	existingPodMonitor := func() *prometheusoperatorv1.PodMonitor {
		return &prometheusoperatorv1.PodMonitor{
			ObjectMeta: metav1.ObjectMeta{
				Name:      ComponentName,
				Namespace: hcpNamespace,
			},
			Spec: prometheusoperatorv1.PodMonitorSpec{
				Selector: metav1.LabelSelector{MatchLabels: map[string]string{"app": ComponentName}},
				PodMetricsEndpoints: []prometheusoperatorv1.PodMetricsEndpoint{
					{Port: ptr.To("metrics")},
				},
			},
		}
	}

	podMonitorTestCases := []struct {
		name             string
		hcpAnnotations   map[string]string
		existingObjects  []crclient.Object
		expectPodMonitor bool
		expectDeployment bool
		expectProxy      bool
	}{
		{
			name: "When machine management is enabled and all metrics TLS assets exist, it should reconcile the cluster-api PodMonitor, the metrics TLS sidecar and its certificate and config",
			hcpAnnotations: map[string]string{
				k8sutil.HostedClusterAnnotation: hostedCluster,
			},
			existingObjects:  []crclient.Object{servingCert, metricsClientCert, rootCAConfigMap},
			expectPodMonitor: true,
			expectDeployment: true,
			expectProxy:      true,
		},
		{
			name: "When machine management is enabled and the root-ca ConfigMap is missing, it should defer creating the cluster-api PodMonitor",
			hcpAnnotations: map[string]string{
				k8sutil.HostedClusterAnnotation: hostedCluster,
			},
			existingObjects:  []crclient.Object{servingCert, metricsClientCert},
			expectPodMonitor: false,
			expectDeployment: true,
			expectProxy:      true,
		},
		{
			name: "When machine management is enabled and metrics-client lacks client cert keys, it should defer creating the cluster-api PodMonitor",
			hcpAnnotations: map[string]string{
				k8sutil.HostedClusterAnnotation: hostedCluster,
			},
			existingObjects:  []crclient.Object{servingCert, metricsClientCA, rootCAConfigMap},
			expectPodMonitor: false,
			expectDeployment: true,
			expectProxy:      true,
		},
		{
			name: "When machine management is enabled and the metrics serving Secret is missing, it should defer creating the cluster-api PodMonitor",
			hcpAnnotations: map[string]string{
				k8sutil.HostedClusterAnnotation: hostedCluster,
			},
			existingObjects:  []crclient.Object{metricsClientCert, rootCAConfigMap},
			expectPodMonitor: false,
			expectDeployment: true,
			expectProxy:      false,
		},
		{
			name: "When DisableMachineManagement annotation is set and the cluster-api resources exist, it should delete the PodMonitor, the Deployment and the metrics resources",
			hcpAnnotations: map[string]string{
				k8sutil.HostedClusterAnnotation:  hostedCluster,
				hyperv1.DisableMachineManagement: "true",
			},
			existingObjects: []crclient.Object{
				existingPodMonitor(),
				&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: ComponentName, Namespace: hcpNamespace}},
				&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "cluster-api-metrics-tls", Namespace: hcpNamespace}},
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cluster-api-kube-rbac-proxy", Namespace: hcpNamespace}},
			},
			expectPodMonitor: false,
			expectDeployment: false,
			expectProxy:      false,
		},
		{
			name: "When DisableMachineManagement annotation is set and no PodMonitor exists, it should not create one",
			hcpAnnotations: map[string]string{
				k8sutil.HostedClusterAnnotation:  hostedCluster,
				hyperv1.DisableMachineManagement: "true",
			},
			expectPodMonitor: false,
			expectDeployment: false,
			expectProxy:      false,
		},
	}

	for _, tc := range podMonitorTestCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "hcp",
					Namespace:   hcpNamespace,
					Annotations: tc.hcpAnnotations,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					ClusterID: clusterID,
				},
			}

			// The fake tracker assigns resource versions to its inputs. Parallel cases share fixture pointers.
			for i, obj := range tc.existingObjects {
				tc.existingObjects[i] = obj.DeepCopyObject().(crclient.Object)
			}
			fakeClient := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(tc.existingObjects...).
				Build()

			// Mirror how the HyperShift Operator reconciles the CAPI manager: no owner reference
			// and the component predicate evaluated.
			cpContext := component.ControlPlaneContext{
				Context:                t.Context(),
				Client:                 fakeClient,
				ApplyProvider:          upsert.NewApplyProvider(false),
				ReleaseImageProvider:   testutil.FakeImageProvider(),
				HCP:                    hcp,
				OmitOwnerReference:     true,
				SkipCertificateSigning: true,
			}

			g.Expect(NewComponent("", false).Reconcile(cpContext)).To(Succeed())

			podMonitor := &prometheusoperatorv1.PodMonitor{}
			err := fakeClient.Get(t.Context(), crclient.ObjectKey{Namespace: hcpNamespace, Name: ComponentName}, podMonitor)
			if !tc.expectPodMonitor {
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "expected cluster-api PodMonitor to be absent, got err=%v", err)
			} else {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(podMonitor.Spec.Selector.MatchLabels).To(Equal(map[string]string{"app": ComponentName}))
				g.Expect(podMonitor.Spec.NamespaceSelector.MatchNames).To(ConsistOf(hcpNamespace))
				g.Expect(podMonitor.Spec.PodMetricsEndpoints).To(HaveLen(1))
				endpoint := podMonitor.Spec.PodMetricsEndpoints[0]
				g.Expect(endpoint.Port).To(Equal(ptr.To("metrics")))
				g.Expect(endpoint.Path).To(Equal("/metrics"))
				g.Expect(endpoint.Interval).To(Equal(prometheusoperatorv1.Duration("30s")))
				g.Expect(endpoint.Scheme).To(Equal(ptr.To(prometheusoperatorv1.Scheme("https"))))
				g.Expect(endpoint.TLSConfig).To(Equal(expectedTLSConfig()))
				clusterIDRelabel := prometheusoperatorv1.RelabelConfig{
					TargetLabel: "_id",
					Action:      "replace",
					Replacement: ptr.To(clusterID),
				}
				g.Expect(endpoint.RelabelConfigs).To(ConsistOf(clusterIDRelabel))
				g.Expect(endpoint.MetricRelabelConfigs).To(ConsistOf(clusterIDRelabel))
				g.Expect(podMonitor.Annotations).To(HaveKeyWithValue(k8sutil.HostedClusterAnnotation, hostedCluster))
			}

			deployment := &appsv1.Deployment{}
			err = fakeClient.Get(t.Context(), crclient.ObjectKey{Namespace: hcpNamespace, Name: ComponentName}, deployment)
			if !tc.expectDeployment {
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "expected cluster-api Deployment to be absent, got err=%v", err)
			} else {
				g.Expect(err).ToNot(HaveOccurred())
				manager := podspec.FindContainer("manager", deployment.Spec.Template.Spec.Containers)
				g.Expect(manager).ToNot(BeNil())
				g.Expect(manager.Ports).To(BeEmpty())
				g.Expect(manager.Args).To(ContainElements("--diagnostics-address=127.0.0.1:8080", "--insecure-diagnostics"))
				proxy := podspec.FindContainer("kube-rbac-proxy", deployment.Spec.Template.Spec.Containers)
				if tc.expectProxy {
					g.Expect(proxy).ToNot(BeNil())
					g.Expect(proxy.Ports).To(ConsistOf(corev1.ContainerPort{
						Name:          "metrics",
						ContainerPort: 8444,
						Protocol:      corev1.ProtocolTCP,
					}))
				} else {
					g.Expect(proxy).To(BeNil())
				}
			}

			metricsTLSSecret := &corev1.Secret{}
			err = fakeClient.Get(t.Context(), crclient.ObjectKey{Namespace: hcpNamespace, Name: "cluster-api-metrics-tls"}, metricsTLSSecret)
			proxyConfig := &corev1.ConfigMap{}
			proxyConfigErr := fakeClient.Get(t.Context(), crclient.ObjectKey{Namespace: hcpNamespace, Name: "cluster-api-kube-rbac-proxy"}, proxyConfig)
			if !tc.expectDeployment {
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "expected metrics TLS secret to be absent, got err=%v", err)
				g.Expect(apierrors.IsNotFound(proxyConfigErr)).To(BeTrue(), "expected kube-rbac-proxy config to be absent, got err=%v", proxyConfigErr)
			} else {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(metricsTLSSecret.Type).To(Equal(corev1.SecretTypeTLS))
				g.Expect(metricsTLSSecret.Annotations).To(HaveKeyWithValue(k8sutil.HostedClusterAnnotation, hostedCluster))
				g.Expect(proxyConfigErr).ToNot(HaveOccurred())
				g.Expect(proxyConfig.Annotations).To(HaveKeyWithValue(k8sutil.HostedClusterAnnotation, hostedCluster))
				g.Expect(proxyConfig.Data["config.yaml"]).To(MatchYAML(fmt.Sprintf(`
authorization:
  static:
    - user:
        name: %s
      verb: get
      path: /metrics
      resourceRequest: false
`, config.MetricsClientCommonName)))
			}
		})
	}

	metricsTLSTestCases := []struct {
		name        string
		annotations map[string]string
	}{
		{
			name: "When the metrics certificates are pending, it should reconcile the CAPI manager without the metrics proxy",
		},
		{
			name: "When PKI reconciliation is disabled and the metrics certificates are missing, it should reconcile the CAPI manager without the metrics proxy",
			annotations: map[string]string{
				hyperv1.DisablePKIReconciliationAnnotation: "true",
			},
		},
	}

	for _, tc := range metricsTLSTestCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "hcp",
					Namespace:   "clusters-example",
					Annotations: tc.annotations,
				},
			}
			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
			cpContext := component.ControlPlaneContext{
				Context:              t.Context(),
				Client:               fakeClient,
				ApplyProvider:        upsert.NewApplyProvider(false),
				ReleaseImageProvider: testutil.FakeImageProvider(),
				HCP:                  hcp,
				OmitOwnerReference:   true,
			}

			capi := NewComponent("", false)
			g.Expect(capi.Reconcile(cpContext)).To(Succeed())

			deployment := &appsv1.Deployment{}
			key := crclient.ObjectKey{Namespace: hcp.Namespace, Name: ComponentName}
			g.Expect(fakeClient.Get(t.Context(), key, deployment)).To(Succeed())
			containers := deployment.Spec.Template.Spec.Containers
			g.Expect(podspec.FindContainer("manager", containers)).NotTo(BeNil())
			g.Expect(podspec.FindContainer("kube-rbac-proxy", containers)).To(BeNil(), "the manager deployment should start without an unconfigured metrics proxy")

			servingCert, metricsClientCA := metricsProxyTestSecrets(hcp.Namespace)
			_, err := cpContext.ApplyManifest(t.Context(), fakeClient, servingCert)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(capi.Reconcile(cpContext)).To(Succeed())
			g.Expect(fakeClient.Get(t.Context(), key, deployment)).To(Succeed())
			g.Expect(podspec.FindContainer("kube-rbac-proxy", deployment.Spec.Template.Spec.Containers)).To(BeNil(), "the metrics proxy needs the client CA as well as its serving certificate")

			_, err = cpContext.ApplyManifest(t.Context(), fakeClient, metricsClientCA)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(capi.Reconcile(cpContext)).To(Succeed())
			g.Expect(fakeClient.Get(t.Context(), key, deployment)).To(Succeed())
			g.Expect(podspec.FindContainer("kube-rbac-proxy", deployment.Spec.Template.Spec.Containers)).NotTo(BeNil(), "the metrics proxy should be added once its TLS credentials are available")

			g.Expect(fakeClient.Delete(t.Context(), servingCert)).To(Succeed())
			g.Expect(capi.Reconcile(cpContext)).To(Succeed())
			g.Expect(fakeClient.Get(t.Context(), key, deployment)).To(Succeed())
			g.Expect(podspec.FindContainer("manager", deployment.Spec.Template.Spec.Containers)).NotTo(BeNil())
			g.Expect(podspec.FindContainer("kube-rbac-proxy", deployment.Spec.Template.Spec.Containers)).To(BeNil(), "the manager should stay available if the metrics serving certificate is deleted")
		})
	}
}

func metricsProxyTestSecrets(namespace string) (*corev1.Secret, *corev1.Secret) {
	serving := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: config.CAPIMetricsServingSecretName},
		Type:       corev1.SecretTypeTLS,
		Data: map[string][]byte{
			corev1.TLSCertKey:       []byte("serving certificate"),
			corev1.TLSPrivateKeyKey: []byte("serving key"),
		},
	}
	metricsClient := manifests.MetricsClientCertSecret(namespace)
	metricsClient.Data = map[string][]byte{certs.CASignerCertMapKey: []byte("client CA")}
	return serving, metricsClient
}

// Check that the monitor and component status agree across PKI changes.
func testPodMonitorReadiness(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name       string
		ownerRef   bool
		readFailed bool
	}{
		{name: "When the root CA arrives last and disappears, it should retain the monitor in status"},
		{name: "When the root CA read fails, it should retry without blocking the deployment", readFailed: true},
		{name: "When the root CA read fails for an HCP-owned monitor, it should preserve the monitor", ownerRef: true, readFailed: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			ctx := t.Context()
			key := crclient.ObjectKey{Namespace: "clusters-example", Name: ComponentName}
			serving, _ := metricsProxyTestSecrets(key.Namespace)
			rootCA := rootCATestConfigMap(key.Namespace)
			readErr := fmt.Errorf("root CA read failed")
			failRead := tc.readFailed
			cpc := &hyperv1.ControlPlaneComponent{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}
			c := fake.NewClientBuilder().WithScheme(api.Scheme).
				WithStatusSubresource(cpc).
				WithObjects(cpc, serving, metricsClientTestSecret(key.Namespace)).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c crclient.WithWatch, k crclient.ObjectKey, obj crclient.Object, opts ...crclient.GetOption) error {
						if _, ok := obj.(*corev1.ConfigMap); ok && failRead && k == crclient.ObjectKeyFromObject(rootCA) {
							return readErr
						}
						return c.Get(ctx, k, obj, opts...)
					},
				}).Build()
			cpContext := component.ControlPlaneContext{
				Context:              ctx,
				Client:               c,
				ApplyProvider:        upsert.NewApplyProvider(false),
				ReleaseImageProvider: testutil.FakeImageProvider(),
				HCP: &hyperv1.HostedControlPlane{ObjectMeta: metav1.ObjectMeta{
					Name: "hcp", Namespace: key.Namespace, UID: "hcp-uid",
				}},
				OmitOwnerReference:     !tc.ownerRef,
				SkipCertificateSigning: true,
			}
			capi := NewComponent("", false)
			resource := hyperv1.ComponentResource{Group: "monitoring.coreos.com", Kind: "PodMonitor", Name: ComponentName}
			check := func(wantMonitor bool) {
				t.Helper()
				err := capi.Reconcile(cpContext)
				if failRead {
					g.Expect(err).To(MatchError(readErr))
				} else {
					g.Expect(err).NotTo(HaveOccurred())
				}
				g.Expect(c.Get(ctx, key, &appsv1.Deployment{})).To(Succeed())
				status := &hyperv1.ControlPlaneComponent{}
				g.Expect(c.Get(ctx, key, status)).To(Succeed())
				monitor := &prometheusoperatorv1.PodMonitor{}
				err = c.Get(ctx, key, monitor)
				if !wantMonitor {
					g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
					g.Expect(status.Status.Resources).NotTo(ContainElement(resource))
					return
				}
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(monitor.Spec.PodMetricsEndpoints).To(HaveLen(1))
				g.Expect(monitor.Spec.PodMetricsEndpoints[0].TLSConfig).To(Equal(expectedTLSConfig()))
				g.Expect(status.Status.Resources).To(ContainElement(resource))
			}

			if tc.readFailed {
				g.Expect(c.Create(ctx, rootCA)).To(Succeed())
			}
			check(false)
			if !tc.readFailed {
				g.Expect(c.Create(ctx, rootCA)).To(Succeed())
			}
			failRead = false
			check(true)
			if tc.readFailed {
				failRead = true
			} else {
				g.Expect(c.Delete(ctx, rootCA)).To(Succeed())
			}
			check(true)
		})
	}
}

// Build the metrics client credentials used by both the proxy and the monitor.
func metricsClientTestSecret(namespace string) *corev1.Secret {
	metricsClient := manifests.MetricsClientCertSecret(namespace)
	metricsClient.Data = map[string][]byte{
		certs.CASignerCertMapKey: []byte("client CA"),
		corev1.TLSCertKey:        []byte("client certificate"),
		corev1.TLSPrivateKeyKey:  []byte("client key"),
	}
	return metricsClient
}

// Build the CA bundle referenced by the PodMonitor.
func rootCATestConfigMap(namespace string) *corev1.ConfigMap {
	rootCA := manifests.RootCAConfigMap(namespace)
	rootCA.Data = map[string]string{
		certs.CASignerCertMapKey: "root CA",
	}
	return rootCA
}

func TestPredicate(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name           string
		hcpAnnotations map[string]string
		expected       bool
	}{
		{
			name:     "When HCP has no annotations, it should return true",
			expected: true,
		},
		{
			name: "When HCP has DisableMachineManagement annotation, it should return false",
			hcpAnnotations: map[string]string{
				hyperv1.DisableMachineManagement: "true",
			},
			expected: false,
		},
		{
			name: "When HCP has other annotations but not DisableMachineManagement, it should return true",
			hcpAnnotations: map[string]string{
				"some.other/annotation": "value",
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
					Name:        "test-hcp",
					Namespace:   "test-namespace",
					Annotations: tc.hcpAnnotations,
				},
			}

			cpContext := component.WorkloadContext{
				Context: t.Context(),
				HCP:     hcp,
			}

			result, err := predicate(cpContext)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(result).To(Equal(tc.expected))
		})
	}
}

func TestCAPIManagerOptions_IsRequestServing(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	capi := &CAPIManagerOptions{}
	g.Expect(capi.IsRequestServing()).To(BeFalse())
}

func TestCAPIManagerOptions_MultiZoneSpread(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	capi := &CAPIManagerOptions{}
	g.Expect(capi.MultiZoneSpread()).To(BeFalse())
}

func TestCAPIManagerOptions_NeedsManagementKASAccess(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	capi := &CAPIManagerOptions{}
	g.Expect(capi.NeedsManagementKASAccess()).To(BeTrue())
}
