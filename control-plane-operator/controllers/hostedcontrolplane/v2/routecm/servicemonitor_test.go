package routecm

import (
	"crypto/x509"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/pki"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/assets"
	"github.com/openshift/hypershift/support/certs"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/metrics"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	prometheusoperatorv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
)

func TestAdaptServiceMonitor(t *testing.T) {
	t.Parallel()

	const (
		namespace                 = "clusters-test"
		expectedManagedServerName = "openshift-route-controller-manager"
		expectedLegacyServerName  = "openshift-controller-manager"
	)

	testCases := []struct {
		name        string
		annotations map[string]string
		// issueServingCert issues the serving certificate that the
		// route-controller-manager presents in this configuration.
		issueServingCert   func(secret, ca *corev1.Secret, ownerRef config.OwnerRef) error
		expectedServerName string
		otherServerName    string
	}{
		{
			name:               "When the control-plane-operator manages PKI, it should pin the route-controller-manager server name",
			issueServingCert:   pki.ReconcileOpenShiftRouteControllerManagerCertSecret,
			expectedServerName: expectedManagedServerName,
			otherServerName:    expectedLegacyServerName,
		},
		{
			name:               "When only unrelated annotations are set, it should pin the route-controller-manager server name",
			annotations:        map[string]string{hyperv1.DisableProfilingAnnotation: "openshift-route-controller-manager"},
			issueServingCert:   pki.ReconcileOpenShiftRouteControllerManagerCertSecret,
			expectedServerName: expectedManagedServerName,
			otherServerName:    expectedLegacyServerName,
		},
		{
			// With PKI reconciliation disabled the certificate is supplied
			// externally; it was issued for the previously pinned server name,
			// which the legacy issuance function reproduces.
			name:               "When PKI reconciliation is disabled, it should keep the server name of the externally supplied certificate",
			annotations:        map[string]string{hyperv1.DisablePKIReconciliationAnnotation: "true"},
			issueServingCert:   pki.ReconcileOpenShiftControllerManagerCertSecret,
			expectedServerName: expectedLegacyServerName,
			otherServerName:    expectedManagedServerName,
		},
		{
			name:               "When the PKI reconciliation annotation has an empty value, it should keep the legacy server name like the PKI gate",
			annotations:        map[string]string{hyperv1.DisablePKIReconciliationAnnotation: ""},
			issueServingCert:   pki.ReconcileOpenShiftControllerManagerCertSecret,
			expectedServerName: expectedLegacyServerName,
			otherServerName:    expectedManagedServerName,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			obj, _, err := assets.LoadManifest(ComponentName, "servicemonitor.yaml")
			g.Expect(err).ToNot(HaveOccurred())
			sm, ok := obj.(*prometheusoperatorv1.ServiceMonitor)
			g.Expect(ok).To(BeTrue())
			sm.Namespace = namespace
			g.Expect(sm.Spec.Endpoints).To(HaveLen(1))
			asset := sm.DeepCopy()

			cpContext := component.WorkloadContext{
				Context: t.Context(),
				HCP: &hyperv1.HostedControlPlane{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "test-hcp",
						Namespace:   namespace,
						Annotations: tc.annotations,
					},
					Spec: hyperv1.HostedControlPlaneSpec{ClusterID: "test-cluster-id"},
				},
				MetricsSet: metrics.MetricsSetTelemetry,
			}
			g.Expect(adaptServiceMonitor(cpContext, sm)).To(Succeed())

			endpoint := sm.Spec.Endpoints[0]
			g.Expect(endpoint.TLSConfig).ToNot(BeNil())
			g.Expect(endpoint.TLSConfig.ServerName).To(Equal(ptr.To(tc.expectedServerName)))

			// Only the server name may differ from the asset: the CA, client
			// certificate, key and verification settings stay unchanged.
			expectedTLSConfig := asset.Spec.Endpoints[0].TLSConfig.DeepCopy()
			expectedTLSConfig.ServerName = ptr.To(tc.expectedServerName)
			g.Expect(endpoint.TLSConfig).To(Equal(expectedTLSConfig))
			g.Expect(endpoint.TLSConfig.InsecureSkipVerify).To(BeNil())
			g.Expect(endpoint.TLSConfig.CA.ConfigMap).ToNot(BeNil())
			g.Expect(endpoint.TLSConfig.CA.ConfigMap.Name).To(Equal("root-ca"))
			g.Expect(endpoint.TLSConfig.CA.ConfigMap.Key).To(Equal("ca.crt"))
			g.Expect(endpoint.TLSConfig.Cert.Secret).ToNot(BeNil())
			g.Expect(endpoint.TLSConfig.Cert.Secret.Name).To(Equal("metrics-client"))
			g.Expect(endpoint.TLSConfig.KeySecret).ToNot(BeNil())
			g.Expect(endpoint.TLSConfig.KeySecret.Name).To(Equal("metrics-client"))
			g.Expect(endpoint.Scheme).To(Equal(asset.Spec.Endpoints[0].Scheme))
			g.Expect(endpoint.TargetPort).To(Equal(asset.Spec.Endpoints[0].TargetPort))

			// The pinned server name verifies the serving certificate presented
			// in this configuration, and the other name does not.
			rootCA := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "root-ca", Namespace: namespace}}
			g.Expect(pki.ReconcileRootCA(rootCA, config.OwnerRef{})).To(Succeed())
			servingCert := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "openshift-route-controller-manager-cert", Namespace: namespace}}
			g.Expect(tc.issueServingCert(servingCert, rootCA, config.OwnerRef{})).To(Succeed())
			cert, err := certs.PemToCertificate(servingCert.Data[corev1.TLSCertKey])
			g.Expect(err).ToNot(HaveOccurred())

			roots := x509.NewCertPool()
			g.Expect(roots.AppendCertsFromPEM(rootCA.Data[certs.CASignerCertMapKey])).To(BeTrue())
			verifyOptions := func(serverName string) x509.VerifyOptions {
				return x509.VerifyOptions{Roots: roots, DNSName: serverName, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
			}
			_, err = cert.Verify(verifyOptions(*endpoint.TLSConfig.ServerName))
			g.Expect(err).ToNot(HaveOccurred())
			_, err = cert.Verify(verifyOptions(tc.otherServerName))
			g.Expect(err).To(HaveOccurred())
		})
	}

	t.Run("When PKI reconciliation is disabled and the endpoint has no TLS config, it should not add one", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		obj, _, err := assets.LoadManifest(ComponentName, "servicemonitor.yaml")
		g.Expect(err).ToNot(HaveOccurred())
		sm, ok := obj.(*prometheusoperatorv1.ServiceMonitor)
		g.Expect(ok).To(BeTrue())
		sm.Namespace = namespace
		g.Expect(sm.Spec.Endpoints).To(HaveLen(1))
		sm.Spec.Endpoints[0].TLSConfig = nil

		cpContext := component.WorkloadContext{
			Context: t.Context(),
			HCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-hcp",
					Namespace:   namespace,
					Annotations: map[string]string{hyperv1.DisablePKIReconciliationAnnotation: "true"},
				},
			},
			MetricsSet: metrics.MetricsSetTelemetry,
		}
		g.Expect(adaptServiceMonitor(cpContext, sm)).To(Succeed())
		g.Expect(sm.Spec.Endpoints[0].TLSConfig).To(BeNil())
	})
}
