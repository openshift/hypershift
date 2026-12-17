package capimanager

import (
	"context"
	"errors"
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
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	prometheusoperatorv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
)

func TestNewComponent(t *testing.T) {
	t.Parallel()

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
	}{
		{
			name: "When machine management is enabled, it should reconcile the cluster-api PodMonitor, the metrics TLS sidecar and its certificate and config",
			hcpAnnotations: map[string]string{
				k8sutil.HostedClusterAnnotation: hostedCluster,
			},
			existingObjects:  []crclient.Object{servingCert, metricsClientCA},
			expectPodMonitor: true,
			expectDeployment: true,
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
		},
		{
			name: "When DisableMachineManagement annotation is set and no PodMonitor exists, it should not create one",
			hcpAnnotations: map[string]string{
				k8sutil.HostedClusterAnnotation:  hostedCluster,
				hyperv1.DisableMachineManagement: "true",
			},
			expectPodMonitor: false,
			expectDeployment: false,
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
				g.Expect(proxy).ToNot(BeNil())
				g.Expect(proxy.Ports).To(ConsistOf(corev1.ContainerPort{
					Name:          "metrics",
					ContainerPort: 8444,
					Protocol:      corev1.ProtocolTCP,
				}))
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

	newMetricsClient := func() *fake.ClientBuilder {
		return fake.NewClientBuilder().WithScheme(api.Scheme).WithStatusSubresource(&hyperv1.ControlPlaneComponent{})
	}

	newMetricsContext := func(t *testing.T, c crclient.Client) component.ControlPlaneContext {
		t.Helper()
		return component.ControlPlaneContext{
			Context:              t.Context(),
			Client:               c,
			HCP:                  &hyperv1.HostedControlPlane{ObjectMeta: metav1.ObjectMeta{Name: "hcp", Namespace: hcpNamespace}},
			ApplyProvider:        upsert.NewApplyProvider(false),
			ReleaseImageProvider: testutil.FakeImageProvider(),
			OmitOwnerReference:   true,
		}
	}

	key := crclient.ObjectKey{Namespace: hcpNamespace, Name: ComponentName}
	for _, tc := range []struct {
		name        string
		clientFirst bool
	}{
		{name: "When the root CA arrives first, it should wait for the metrics client CA before creating the manager"},
		{name: "When the metrics client CA arrives first, it should wait for the signed serving certificate before creating the manager", clientFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			c := newMetricsClient().Build()
			cp := newMetricsContext(t, c)
			capi := NewComponent("", false)
			deployment := &appsv1.Deployment{}
			root := manifests.RootCASecret(hcpNamespace)
			g.Expect(certs.ReconcileSelfSignedCA(root, "root-ca", "openshift")).To(Succeed())
			serving, clientCA := metricsProxyTestSecrets(hcpNamespace)
			first, second := root, clientCA
			if tc.clientFirst {
				first, second = clientCA, root
			}

			for range 2 {
				g.Expect(capi.Reconcile(cp)).To(Succeed())
				g.Expect(apierrors.IsNotFound(c.Get(cp, key, deployment))).To(BeTrue())
			}
			for _, resource := range []struct {
				name string
				obj  crclient.Object
			}{
				{serving.Name, &corev1.Secret{}},
				{"capi-webhooks-tls", &corev1.Secret{}},
				{"cluster-api-kube-rbac-proxy", &corev1.ConfigMap{}},
				{ComponentName, &corev1.ServiceAccount{}},
				{ComponentName, &rbacv1.Role{}},
				{ComponentName, &rbacv1.RoleBinding{}},
				{ComponentName, &prometheusoperatorv1.PodMonitor{}},
			} {
				g.Expect(c.Get(cp, crclient.ObjectKey{Namespace: hcpNamespace, Name: resource.name}, resource.obj)).To(Succeed())
			}
			g.Expect(c.Create(cp, first)).To(Succeed())
			g.Expect(capi.Reconcile(cp)).To(Succeed())
			g.Expect(apierrors.IsNotFound(c.Get(cp, key, deployment))).To(BeTrue())
			if !tc.clientFirst {
				g.Expect(c.Get(cp, crclient.ObjectKeyFromObject(serving), serving)).To(Succeed())
				g.Expect(serving.Data[corev1.TLSCertKey]).NotTo(BeEmpty())
				g.Expect(serving.Data[corev1.TLSPrivateKeyKey]).NotTo(BeEmpty())
			}
			g.Expect(c.Create(cp, second)).To(Succeed())
			g.Expect(capi.Reconcile(cp)).To(Succeed())
			g.Expect(c.Get(cp, key, deployment)).To(Succeed())
			template := deployment.Spec.Template.DeepCopy()
			g.Expect(podspec.FindContainer("manager", template.Spec.Containers)).NotTo(BeNil())
			g.Expect(podspec.FindContainer("kube-rbac-proxy", template.Spec.Containers)).NotTo(BeNil())
			for _, name := range []string{"metrics-tls", "metrics-client-ca", "kube-rbac-proxy-config"} {
				g.Expect(podspec.FindVolume(name, template.Spec.Volumes)).NotTo(BeNil())
			}
			g.Expect(capi.Reconcile(cp)).To(Succeed())
			g.Expect(c.Get(cp, key, deployment)).To(Succeed())
			g.Expect(deployment.Spec.Template).To(Equal(*template))
		})
	}

	t.Run("When reading the existing Deployment fails, it should return the error for retry", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		readError := errors.New("deployment read failed")
		c := newMetricsClient().WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c crclient.WithWatch, k crclient.ObjectKey, obj crclient.Object, opts ...crclient.GetOption) error {
				if _, ok := obj.(*appsv1.Deployment); ok && k == key {
					return readError
				}
				return c.Get(ctx, k, obj, opts...)
			},
		}).Build()
		g.Expect(NewComponent("", false).Reconcile(newMetricsContext(t, c))).To(MatchError(readError))
	})

	metricsTLSTestCases := []struct {
		name        string
		annotations map[string]string
		skipSigning bool
	}{
		{
			name:        "When signing is skipped, it should reconcile the CAPI manager without the metrics proxy",
			skipSigning: true,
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

			fakeClient := newMetricsClient().Build()
			cpContext := newMetricsContext(t, fakeClient)
			cpContext.HCP.Annotations = tc.annotations
			cpContext.SkipCertificateSigning = tc.skipSigning

			capi := NewComponent("", false)
			g.Expect(capi.Reconcile(cpContext)).To(Succeed())

			deployment := &appsv1.Deployment{}
			g.Expect(fakeClient.Get(t.Context(), key, deployment)).To(Succeed())
			containers := deployment.Spec.Template.Spec.Containers
			g.Expect(podspec.FindContainer("manager", containers)).NotTo(BeNil())
			g.Expect(podspec.FindContainer("kube-rbac-proxy", containers)).To(BeNil(), "the manager deployment should start without an unconfigured metrics proxy")

			servingCert, metricsClientCA := metricsProxyTestSecrets(hcpNamespace)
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

	t.Run("When an existing manager loses a metrics credential, it should drop the proxy until that credential returns", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		serving, clientCA := metricsProxyTestSecrets(hcpNamespace)
		c := newMetricsClient().WithObjects(serving, clientCA).Build()
		cp := newMetricsContext(t, c)
		capi := NewComponent("", false)
		deployment := &appsv1.Deployment{}
		g.Expect(capi.Reconcile(cp)).To(Succeed())
		g.Expect(c.Get(cp, key, deployment)).To(Succeed())
		g.Expect(podspec.FindContainer("kube-rbac-proxy", deployment.Spec.Template.Spec.Containers)).NotTo(BeNil())

		for _, missing := range []struct {
			secret  *corev1.Secret
			dataKey string
		}{
			{clientCA, certs.CASignerCertMapKey},
			{serving, corev1.TLSCertKey},
			{serving, corev1.TLSPrivateKeyKey},
		} {
			secretKey := crclient.ObjectKeyFromObject(missing.secret)
			secret := &corev1.Secret{}
			g.Expect(c.Get(cp, secretKey, secret)).To(Succeed())
			original := secret.DeepCopy()
			delete(secret.Data, missing.dataKey)
			g.Expect(c.Update(cp, secret)).To(Succeed())
			g.Expect(capi.Reconcile(cp)).To(Succeed())
			g.Expect(c.Get(cp, key, deployment)).To(Succeed())
			pod := &deployment.Spec.Template.Spec
			g.Expect(podspec.FindContainer("manager", pod.Containers)).NotTo(BeNil())
			g.Expect(podspec.FindContainer("kube-rbac-proxy", pod.Containers)).To(BeNil())
			for _, name := range []string{"metrics-tls", "metrics-client-ca", "kube-rbac-proxy-config"} {
				g.Expect(podspec.FindVolume(name, pod.Volumes)).To(BeNil())
			}
			g.Expect(c.Get(cp, secretKey, secret)).To(Succeed())
			secret.Data = original.Data
			g.Expect(c.Update(cp, secret)).To(Succeed())
			g.Expect(capi.Reconcile(cp)).To(Succeed())
			g.Expect(c.Get(cp, key, deployment)).To(Succeed())
			g.Expect(podspec.FindContainer("kube-rbac-proxy", deployment.Spec.Template.Spec.Containers)).NotTo(BeNil())
		}
	})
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
