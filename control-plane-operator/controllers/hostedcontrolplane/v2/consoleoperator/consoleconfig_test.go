package consoleoperator

import (
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/certs"
	component "github.com/openshift/hypershift/support/controlplane-component"
	supportpki "github.com/openshift/hypershift/support/pki"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func testHCP(console hyperv1.ConsoleConfig, apiEndpointHost string) *hyperv1.HostedControlPlane {
	return &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters-example"},
		Spec: hyperv1.HostedControlPlaneSpec{
			Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
			Console:  console,
		},
		Status: hyperv1.HostedControlPlaneStatus{
			ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: apiEndpointHost, Port: 6443},
		},
	}
}

func newFakeClient(objects ...client.Object) client.Client {
	return fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objects...).Build()
}

// selfSignedCertWithSANs generates a self-signed certificate covering the
// given DNS names and returns its PEM encoding.
func selfSignedCertWithSANs(t *testing.T, dnsNames ...string) []byte {
	_, crt, err := certs.GenerateSelfSignedCertificate(&certs.CertCfg{
		Subject:  pkix.Name{CommonName: "test", OrganizationalUnit: []string{"openshift"}},
		DNSNames: dnsNames,
		Validity: certs.ValidityOneYear,
	})
	if err != nil {
		t.Fatalf("failed to generate certificate: %v", err)
	}
	return certs.CertToPem(crt)
}

func TestResolveConsoleHostname(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name             string
		console          hyperv1.ConsoleConfig
		apiEndpointHost  string
		expectedHostname string
		expectedErr      string
	}{
		{
			name:             "When spec.console.hostname is set, it should win over the API endpoint",
			console:          hyperv1.ConsoleConfig{Hostname: "console.example.com"},
			apiEndpointHost:  "api.example.com",
			expectedHostname: "console.example.com",
		},
		{
			name:             "When the API endpoint starts with the api label, it should replace it with console",
			apiEndpointHost:  "api.example.com",
			expectedHostname: "console.example.com",
		},
		{
			name:            "When the API endpoint is unknown, it should return an empty hostname",
			apiEndpointHost: "",
		},
		{
			name:            "When the API endpoint does not start with the api label, it should return an error",
			apiEndpointHost: "k8s-123.elb.amazonaws.com",
			expectedErr:     `cannot derive the console hostname from the API endpoint hostname k8s-123.elb.amazonaws.com`,
		},
		{
			name:            "When the API endpoint is a bare host without dots, it should return an error",
			apiEndpointHost: "kube-apiserver",
			expectedErr:     `cannot derive the console hostname from the API endpoint hostname kube-apiserver`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hostname, err := ResolveConsoleHostname(testHCP(tc.console, tc.apiEndpointHost))
			if tc.expectedErr != "" {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring(tc.expectedErr))
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(hostname).To(Equal(tc.expectedHostname))
		})
	}
}

func TestResolveDownloadsHostname(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name             string
		console          hyperv1.ConsoleConfig
		consoleHostname  string
		expectedHostname string
	}{
		{
			name:             "When spec.console.downloadsHostname is set, it should win over the derived value",
			console:          hyperv1.ConsoleConfig{DownloadsHostname: "cli.example.com"},
			consoleHostname:  "console.example.com",
			expectedHostname: "cli.example.com",
		},
		{
			name:             "When the console hostname starts with console, it should replace it with downloads",
			consoleHostname:  "console.example.com",
			expectedHostname: "downloads.example.com",
		},
		{
			name:             "When the console hostname is custom, it should replace its leading label with downloads",
			consoleHostname:  "myconsole.example.com",
			expectedHostname: "downloads.example.com",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hostname := resolveDownloadsHostname(testHCP(tc.console, ""), tc.consoleHostname)
			g.Expect(hostname).To(Equal(tc.expectedHostname))
		})
	}
}

func TestCertificateCoversHostname(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		dnsNames []string
		hostname string
		covers   bool
	}{
		{
			name:     "When a SAN equals the hostname, it should cover it",
			dnsNames: []string{"api.example.com", "kubernetes"},
			hostname: "api.example.com",
			covers:   true,
		},
		{
			name:     "When no SAN equals the hostname, it should not cover it",
			dnsNames: []string{"api.example.com"},
			hostname: "console.example.com",
			covers:   false,
		},
		{
			name:     "When a wildcard SAN matches the hostname's suffix, it should cover it",
			dnsNames: []string{"*.example.com"},
			hostname: "console.example.com",
			covers:   true,
		},
		{
			name:     "When a wildcard SAN does not match the hostname, it should not cover it",
			dnsNames: []string{"*.other.com"},
			hostname: "console.example.com",
			covers:   false,
		},
		{
			name:     "When a wildcard SAN would need to match multiple labels, it should not cover it",
			dnsNames: []string{"*.example.com"},
			hostname: "a.b.example.com",
			covers:   false,
		},
		{
			name:     "When the hostname equals the wildcard suffix without a leading label, it should not cover it",
			dnsNames: []string{"*.example.com"},
			hostname: "example.com",
			covers:   false,
		},
		{
			name:     "When the SAN differs only in case, it should cover the hostname",
			dnsNames: []string{"Console.Example.COM"},
			hostname: "console.example.com",
			covers:   true,
		},
		{
			name:     "When the hostname has a trailing dot, it should still be covered",
			dnsNames: []string{"console.example.com"},
			hostname: "console.example.com.",
			covers:   true,
		},
		{
			name:     "When the SAN has a trailing dot, it should still cover the hostname",
			dnsNames: []string{"console.example.com."},
			hostname: "console.example.com",
			covers:   true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			g.Expect(certificateCoversHostname(tc.dnsNames, tc.hostname)).To(Equal(tc.covers))
		})
	}
}

func TestResolveServingCertSecretName(t *testing.T) {
	t.Parallel()

	kasServerCert := func(t *testing.T, dnsNames ...string) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "kas-server-crt", Namespace: "clusters-example"},
			Data: map[string][]byte{
				corev1.TLSCertKey: selfSignedCertWithSANs(t, dnsNames...),
			},
		}
	}

	testCases := []struct {
		name         string
		console      hyperv1.ConsoleConfig
		annotations  map[string]string
		objects      func(t *testing.T) []client.Object
		expectedName string
		expectedErr  string
	}{
		{
			name:         "When spec.console.servingCertSecretName is set, it should win over every other source",
			console:      hyperv1.ConsoleConfig{ServingCertSecretName: "my-console-cert"},
			expectedName: "my-console-cert",
		},
		{
			name: "When the API server certificate covers the console hostname, it should be reused",
			objects: func(t *testing.T) []client.Object {
				return []client.Object{kasServerCert(t, "api.example.com", "console.example.com")}
			},
			expectedName: "kas-server-crt",
		},
		{
			name: "When the API server certificate is a wildcard covering the console hostname, it should be reused",
			objects: func(t *testing.T) []client.Object {
				return []client.Object{kasServerCert(t, "*.example.com")}
			},
			expectedName: "kas-server-crt",
		},
		{
			name: "When the API server certificate only covers the API hostname, it should fall back to the component secret",
			objects: func(t *testing.T) []client.Object {
				return []client.Object{kasServerCert(t, "api.example.com")}
			},
			expectedName: ConsoleServingCertSecretName,
		},
		{
			name:         "When the API server certificate secret does not exist, it should fall back to the component secret",
			expectedName: ConsoleServingCertSecretName,
		},
		{
			name:        "When PKI reconciliation is disabled and no covering certificate exists, it should require a user-provided secret",
			annotations: map[string]string{hyperv1.DisablePKIReconciliationAnnotation: "true"},
			objects: func(t *testing.T) []client.Object {
				return []client.Object{kasServerCert(t, "api.example.com")}
			},
			expectedErr: "spec.console.servingCertSecretName must be set",
		},
		{
			name:        "When PKI reconciliation is disabled and the API server certificate covers the hostname, it should be reused",
			annotations: map[string]string{hyperv1.DisablePKIReconciliationAnnotation: "true"},
			objects: func(t *testing.T) []client.Object {
				return []client.Object{kasServerCert(t, "api.example.com", "console.example.com")}
			},
			expectedName: "kas-server-crt",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			var objects []client.Object
			if tc.objects != nil {
				objects = tc.objects(t)
			}
			hcp := testHCP(tc.console, "api.example.com")
			hcp.Annotations = tc.annotations
			cpContext := component.WorkloadContext{
				Context: t.Context(),
				Client:  newFakeClient(objects...),
				HCP:     hcp,
			}

			name, err := resolveServingCertSecretName(cpContext, "console.example.com")
			if tc.expectedErr != "" {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring(tc.expectedErr))
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(name).To(Equal(tc.expectedName))
		})
	}
}

func TestResolveConsoleConfig(t *testing.T) {
	t.Parallel()

	t.Run("When the API endpoint is unknown, it should return a nil config", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		cpContext := component.WorkloadContext{
			Context: t.Context(),
			Client:  newFakeClient(),
			HCP:     testHCP(hyperv1.ConsoleConfig{}, ""),
		}

		cfg, err := resolveConsoleConfig(cpContext)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(cfg).To(BeNil())
	})

	t.Run("When the console configuration resolves, it should return every derived value", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		cpContext := component.WorkloadContext{
			Context: t.Context(),
			Client:  newFakeClient(),
			HCP:     testHCP(hyperv1.ConsoleConfig{}, "api.example.com"),
		}

		cfg, err := resolveConsoleConfig(cpContext)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(cfg).ToNot(BeNil())
		g.Expect(cfg.ConsoleHostname).To(Equal("console.example.com"))
		g.Expect(cfg.DownloadsHostname).To(Equal("downloads.example.com"))
		g.Expect(cfg.ServingCertSecretName).To(Equal(ConsoleServingCertSecretName))
	})

	t.Run("When the API endpoint hostname cannot be mapped, it should return the error", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		cpContext := component.WorkloadContext{
			Context: t.Context(),
			Client:  newFakeClient(),
			HCP:     testHCP(hyperv1.ConsoleConfig{}, "k8s-123.elb.amazonaws.com"),
		}

		cfg, err := resolveConsoleConfig(cpContext)
		g.Expect(err).To(HaveOccurred())
		g.Expect(cfg).To(BeNil())
	})
}

func TestAdaptConsoleServingCertSecret(t *testing.T) {
	t.Parallel()

	rootCA := func(t *testing.T) *corev1.Secret {
		var key *rsa.PrivateKey
		var crt *x509.Certificate
		key, crt, err := certs.GenerateSelfSignedCertificate(&certs.CertCfg{
			Subject:   pkix.Name{CommonName: "root-ca", OrganizationalUnit: []string{"openshift"}},
			IsCA:      true,
			KeyUsages: x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
			Validity:  certs.ValidityTenYears,
		})
		if err != nil {
			t.Fatalf("failed to generate CA: %v", err)
		}
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "root-ca", Namespace: "clusters-example"},
			Data: map[string][]byte{
				certs.CASignerCertMapKey: certs.CertToPem(crt),
				certs.CASignerKeyMapKey:  certs.PrivateKeyToPem(key),
			},
		}
	}

	t.Run("When it is the resolved source, it should reconcile a certificate for the console hostname", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		cpContext := component.WorkloadContext{
			Context: t.Context(),
			Client:  newFakeClient(rootCA(t)),
			HCP:     testHCP(hyperv1.ConsoleConfig{Hostname: "console.example.com"}, "api.example.com"),
		}

		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: ConsoleServingCertSecretName, Namespace: "clusters-example"}}
		g.Expect(adaptConsoleServingCertSecret(cpContext, secret)).To(Succeed())
		g.Expect(secret.Type).To(Equal(corev1.SecretTypeTLS))
		g.Expect(secret.Data).To(HaveKey(corev1.TLSCertKey))
		g.Expect(secret.Data).To(HaveKey(corev1.TLSPrivateKeyKey))

		block, _ := pem.Decode(secret.Data[corev1.TLSCertKey])
		g.Expect(block).ToNot(BeNil())
		dnsNames, _, err := supportpki.GetSANsFromCertificate(block.Bytes)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(dnsNames).To(ContainElement("console.example.com"))
	})

	t.Run("When certificate signing is skipped, it should not touch the secret", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		cpContext := component.WorkloadContext{
			Context:                t.Context(),
			Client:                 newFakeClient(rootCA(t)),
			HCP:                    testHCP(hyperv1.ConsoleConfig{Hostname: "console.example.com"}, "api.example.com"),
			SkipCertificateSigning: true,
		}

		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: ConsoleServingCertSecretName, Namespace: "clusters-example"}}
		g.Expect(adaptConsoleServingCertSecret(cpContext, secret)).To(Succeed())
		g.Expect(secret.Data).To(BeEmpty())
	})

	t.Run("When the root CA secret is missing, it should return an error", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		cpContext := component.WorkloadContext{
			Context: t.Context(),
			Client:  newFakeClient(),
			HCP:     testHCP(hyperv1.ConsoleConfig{Hostname: "console.example.com"}, "api.example.com"),
		}

		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: ConsoleServingCertSecretName, Namespace: "clusters-example"}}
		err := adaptConsoleServingCertSecret(cpContext, secret)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("failed to get the root CA secret"))
	})
}

func TestIsConsoleServingCertReconciled(t *testing.T) {
	t.Parallel()

	kasServerCert := func(t *testing.T, dnsNames ...string) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: manifests.KASServerCertSecret("").Name, Namespace: "clusters-example"},
			Data: map[string][]byte{
				corev1.TLSCertKey: selfSignedCertWithSANs(t, dnsNames...),
			},
		}
	}

	testCases := []struct {
		name     string
		console  hyperv1.ConsoleConfig
		apiHost  string
		annotate bool
		objects  func(t *testing.T) []client.Object
		expected bool
	}{
		{
			name:     "When it is the resolved source, it should be reconciled",
			console:  hyperv1.ConsoleConfig{Hostname: "console.example.com"},
			apiHost:  "api.example.com",
			expected: true,
		},
		{
			name:    "When spec.console.servingCertSecretName is set, it should not be reconciled",
			console: hyperv1.ConsoleConfig{Hostname: "console.example.com", ServingCertSecretName: "my-console-cert"},
			apiHost: "api.example.com",
		},
		{
			name:    "When the API server certificate covers the console hostname, it should not be reconciled",
			console: hyperv1.ConsoleConfig{Hostname: "console.example.com"},
			apiHost: "api.example.com",
			objects: func(t *testing.T) []client.Object {
				return []client.Object{kasServerCert(t, "api.example.com", "console.example.com")}
			},
		},
		{
			name:     "When PKI reconciliation is disabled, it should not be reconciled",
			console:  hyperv1.ConsoleConfig{Hostname: "console.example.com"},
			apiHost:  "api.example.com",
			annotate: true,
		},
		{
			name:    "When the console hostname cannot be derived, it should not be reconciled",
			console: hyperv1.ConsoleConfig{ServingCertSecretName: "unused"},
			apiHost: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			var objects []client.Object
			if tc.objects != nil {
				objects = tc.objects(t)
			}
			hcp := testHCP(tc.console, tc.apiHost)
			if tc.annotate {
				hcp.Annotations = map[string]string{hyperv1.DisablePKIReconciliationAnnotation: "true"}
			}
			cpContext := component.WorkloadContext{
				Context: t.Context(),
				Client:  newFakeClient(objects...),
				HCP:     hcp,
			}

			g.Expect(isConsoleServingCertReconciled(cpContext)).To(Equal(tc.expected))
		})
	}
}
