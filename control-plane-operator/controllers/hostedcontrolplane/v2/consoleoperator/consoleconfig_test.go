package consoleoperator

import (
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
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

			hostname := ResolveDownloadsHostname(testHCP(tc.console, ""), tc.consoleHostname)
			g.Expect(hostname).To(Equal(tc.expectedHostname))
		})
	}
}

func TestResolveServingCertSecretName(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name         string
		console      hyperv1.ConsoleConfig
		annotations  map[string]string
		expectedName string
		expectedErr  string
	}{
		{
			name:         "When spec.console.servingCertSecretName is set, it should be used",
			console:      hyperv1.ConsoleConfig{ServingCertSecretName: "my-console-cert"},
			expectedName: "my-console-cert",
		},
		{
			name:         "When spec.console.servingCertSecretName is not set, it should fall back to the component secret",
			expectedName: "cpo-console-serving-cert",
		},
		{
			name:        "When PKI reconciliation is disabled, it should require a user-provided secret",
			annotations: map[string]string{hyperv1.DisablePKIReconciliationAnnotation: "true"},
			expectedErr: "spec.console.servingCertSecretName must be set",
		},
		{
			name:         "When PKI reconciliation is disabled and servingCertSecretName is set, it should be used",
			console:      hyperv1.ConsoleConfig{ServingCertSecretName: "my-console-cert"},
			annotations:  map[string]string{hyperv1.DisablePKIReconciliationAnnotation: "true"},
			expectedName: "my-console-cert",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcp := testHCP(tc.console, "api.example.com")
			hcp.Annotations = tc.annotations
			cpContext := component.WorkloadContext{
				Context: t.Context(),
				Client:  newFakeClient(),
				HCP:     hcp,
			}

			name, err := resolveServingCertSecretName(cpContext)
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

func TestResolveDownloadsCertSecretName(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name         string
		console      hyperv1.ConsoleConfig
		annotations  map[string]string
		expectedName string
		expectedErr  string
	}{
		{
			name:         "When spec.console.downloadsCertSecretName is set, it should be used",
			console:      hyperv1.ConsoleConfig{DownloadsCertSecretName: "my-downloads-cert"},
			expectedName: "my-downloads-cert",
		},
		{
			name:         "When spec.console.downloadsCertSecretName is not set, it should fall back to the component secret",
			expectedName: "cpo-downloads-serving-cert",
		},
		{
			name:         "When the console cert is user-provided but the downloads cert is not, the fallback should still be used",
			console:      hyperv1.ConsoleConfig{ServingCertSecretName: "my-console-cert"},
			expectedName: "cpo-downloads-serving-cert",
		},
		{
			name:        "When PKI reconciliation is disabled, it should require a user-provided secret",
			annotations: map[string]string{hyperv1.DisablePKIReconciliationAnnotation: "true"},
			expectedErr: "spec.console.downloadsCertSecretName must be set",
		},
		{
			name:         "When PKI reconciliation is disabled and downloadsCertSecretName is set, it should be used",
			console:      hyperv1.ConsoleConfig{DownloadsCertSecretName: "my-downloads-cert"},
			annotations:  map[string]string{hyperv1.DisablePKIReconciliationAnnotation: "true"},
			expectedName: "my-downloads-cert",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcp := testHCP(tc.console, "api.example.com")
			hcp.Annotations = tc.annotations
			cpContext := component.WorkloadContext{
				Context: t.Context(),
				Client:  newFakeClient(),
				HCP:     hcp,
			}

			name, err := resolveDownloadsCertSecretName(cpContext)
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
		g.Expect(cfg.DownloadsCertSecretName).To(Equal(DownloadsServingCertSecretName))
	})

	t.Run("When the console and downloads certs are both user-provided, it should return both names", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		cpContext := component.WorkloadContext{
			Context: t.Context(),
			Client:  newFakeClient(),
			HCP: testHCP(hyperv1.ConsoleConfig{
				ServingCertSecretName:   "user-console-cert",
				DownloadsCertSecretName: "user-downloads-cert",
			}, "api.example.com"),
		}

		cfg, err := resolveConsoleConfig(cpContext)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(cfg).ToNot(BeNil())
		g.Expect(cfg.ServingCertSecretName).To(Equal("user-console-cert"))
		g.Expect(cfg.DownloadsCertSecretName).To(Equal("user-downloads-cert"))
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

	t.Run("When it is the resolved source, it should reconcile a certificate for the console hostname only", func(t *testing.T) {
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
		// The console certificate must never cover the downloads hostname:
		// a shared SAN lets browsers coalesce the two origins behind the
		// SNI-routed passthrough router (see adaptConsoleServingCertSecret).
		g.Expect(dnsNames).To(ConsistOf("console.example.com"))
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

func TestAdaptDownloadsServingCertSecret(t *testing.T) {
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

	t.Run("When it is the resolved source, it should reconcile a certificate for the downloads hostname only", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		cpContext := component.WorkloadContext{
			Context: t.Context(),
			Client:  newFakeClient(rootCA(t)),
			HCP:     testHCP(hyperv1.ConsoleConfig{Hostname: "console.example.com"}, "api.example.com"),
		}

		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: DownloadsServingCertSecretName, Namespace: "clusters-example"}}
		g.Expect(adaptDownloadsServingCertSecret(cpContext, secret)).To(Succeed())
		g.Expect(secret.Type).To(Equal(corev1.SecretTypeTLS))
		g.Expect(secret.Data).To(HaveKey(corev1.TLSCertKey))
		g.Expect(secret.Data).To(HaveKey(corev1.TLSPrivateKeyKey))

		block, _ := pem.Decode(secret.Data[corev1.TLSCertKey])
		g.Expect(block).ToNot(BeNil())
		dnsNames, _, err := supportpki.GetSANsFromCertificate(block.Bytes)
		g.Expect(err).ToNot(HaveOccurred())
		// The downloads certificate covers the downloads hostname ONLY —
		// never the console hostname, so the two origins cannot share a
		// certificate and HTTP/2 connection coalescing becomes impossible.
		g.Expect(dnsNames).To(ConsistOf("downloads.example.com"))
	})

	t.Run("When a downloads hostname is set, it should honor it", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		cpContext := component.WorkloadContext{
			Context: t.Context(),
			Client:  newFakeClient(rootCA(t)),
			HCP: testHCP(hyperv1.ConsoleConfig{
				Hostname:          "console.example.com",
				DownloadsHostname: "cli.example.com",
			}, "api.example.com"),
		}

		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: DownloadsServingCertSecretName, Namespace: "clusters-example"}}
		g.Expect(adaptDownloadsServingCertSecret(cpContext, secret)).To(Succeed())

		block, _ := pem.Decode(secret.Data[corev1.TLSCertKey])
		g.Expect(block).ToNot(BeNil())
		dnsNames, _, err := supportpki.GetSANsFromCertificate(block.Bytes)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(dnsNames).To(ConsistOf("cli.example.com"))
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

		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: DownloadsServingCertSecretName, Namespace: "clusters-example"}}
		g.Expect(adaptDownloadsServingCertSecret(cpContext, secret)).To(Succeed())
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

		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: DownloadsServingCertSecretName, Namespace: "clusters-example"}}
		err := adaptDownloadsServingCertSecret(cpContext, secret)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("failed to get the root CA secret"))
	})
}

func TestIsConsoleServingCertReconciled(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		console  hyperv1.ConsoleConfig
		apiHost  string
		annotate bool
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

			hcp := testHCP(tc.console, tc.apiHost)
			if tc.annotate {
				hcp.Annotations = map[string]string{hyperv1.DisablePKIReconciliationAnnotation: "true"}
			}
			cpContext := component.WorkloadContext{
				Context: t.Context(),
				Client:  newFakeClient(),
				HCP:     hcp,
			}

			g.Expect(isConsoleServingCertReconciled(cpContext)).To(Equal(tc.expected))
		})
	}
}

func TestIsDownloadsServingCertReconciled(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		console  hyperv1.ConsoleConfig
		apiHost  string
		annotate bool
		expected bool
	}{
		{
			name:     "When it is the resolved source, it should be reconciled",
			console:  hyperv1.ConsoleConfig{Hostname: "console.example.com"},
			apiHost:  "api.example.com",
			expected: true,
		},
		{
			name:    "When spec.console.downloadsCertSecretName is set, it should not be reconciled",
			console: hyperv1.ConsoleConfig{Hostname: "console.example.com", DownloadsCertSecretName: "my-downloads-cert"},
			apiHost: "api.example.com",
		},
		{
			// The console and downloads certs resolve independently: a
			// user-provided console certificate must not stop the downloads
			// fallback from being reconciled.
			name:     "When only spec.console.servingCertSecretName is set, it should still be reconciled",
			console:  hyperv1.ConsoleConfig{Hostname: "console.example.com", ServingCertSecretName: "my-console-cert"},
			apiHost:  "api.example.com",
			expected: true,
		},
		{
			name:     "When PKI reconciliation is disabled, it should not be reconciled",
			console:  hyperv1.ConsoleConfig{Hostname: "console.example.com"},
			apiHost:  "api.example.com",
			annotate: true,
		},
		{
			name:    "When the console hostname cannot be derived, it should not be reconciled",
			console: hyperv1.ConsoleConfig{DownloadsCertSecretName: "unused"},
			apiHost: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcp := testHCP(tc.console, tc.apiHost)
			if tc.annotate {
				hcp.Annotations = map[string]string{hyperv1.DisablePKIReconciliationAnnotation: "true"}
			}
			cpContext := component.WorkloadContext{
				Context: t.Context(),
				Client:  newFakeClient(),
				HCP:     hcp,
			}

			g.Expect(isDownloadsServingCertReconciled(cpContext)).To(Equal(tc.expected))
		})
	}
}
