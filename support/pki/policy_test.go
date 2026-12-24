package pki

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	hyperconfigv1alpha1 "github.com/openshift/hypershift/api/openshift/config/v1alpha1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"

	configv1alpha1 "github.com/openshift/api/config/v1alpha1"
	"github.com/openshift/library-go/pkg/crypto"
	librarygopki "github.com/openshift/library-go/pkg/pki"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/validate/content"

	"sigs.k8s.io/randfill"
)

func TestToUpstreamPKISpec(t *testing.T) {
	testCases := []struct {
		name string
		give *hyperconfigv1alpha1.PKISpec
	}{
		{
			name: "When the input is nil, it should return the zero upstream spec",
			give: nil,
		},
		{
			name: "When the input is empty, it should round-trip identically",
			give: &hyperconfigv1alpha1.PKISpec{},
		},
		{
			name: "When the input carries the certificates shape, it should round-trip identically",
			give: certificatesSpec(),
		},
		{
			name: "When the input carries the deprecated certificateManagement shape, it should round-trip identically",
			give: deprecatedCertificateManagementSpec(),
		},
		{
			name: "When the input carries a deprecated custom profile with category overrides, it should round-trip identically",
			give: deprecatedCustomProfileSpec(),
		},
		{
			name: "When the input sets both certificates and certificateManagement, it should round-trip identically",
			give: bothCertificatesAndManagementSpec(),
		},
		{
			name: "When the input carries the maximum number of named certificates and named keys, it should round-trip identically",
			give: maxConfigSpec(),
		},
		{
			name: "When the input carries empty (but non-nil) override slices, it should round-trip identically",
			give: &hyperconfigv1alpha1.PKISpec{
				Certificates: hyperconfigv1alpha1.PKICertificatePolicy{
					NamedCertificates: []hyperconfigv1alpha1.PKINamedCertificateConfig{},
				},
				Keys: hyperconfigv1alpha1.PKIKeyPolicy{
					NamedKeys: []hyperconfigv1alpha1.PKINamedKeyConfig{},
				},
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := ToUpstreamPKISpec(tc.give)
			assertPKISpecsSerializeIdentically(t, tc.give, &got)
		})
	}

	t.Run("When the input carries override slices, it should deep-copy them", func(t *testing.T) {
		give := certificatesSpec()
		got := ToUpstreamPKISpec(give)
		giveNamed := give.Certificates.NamedCertificates[0].Name
		giveKey := give.Keys.NamedKeys[0].Name
		got.Certificates.NamedCertificates[0].Name = "hypershift.openshift.io/mutated"
		got.Keys.NamedKeys[0].Name = "hypershift.openshift.io/mutated"
		if have := give.Certificates.NamedCertificates[0].Name; have != giveNamed {
			t.Errorf("converting the spec aliased the input's namedCertificates: input entry changed to %q", have)
		}
		if have := give.Keys.NamedKeys[0].Name; have != giveKey {
			t.Errorf("converting the spec aliased the input's namedKeys: input entry changed to %q", have)
		}
	})

	t.Run("When inputs are generated pseudo-randomly, it should round-trip identically", func(t *testing.T) {
		// randfill reflects over the generated types, so fields added by a future
		// openshift/api bump are filled automatically. Seeding makes failures reproducible.
		rng := randfill.NewWithSeed(42).NilChance(0.3).NumElements(0, 8)
		for i := 0; i < 1000; i++ {
			give := &hyperconfigv1alpha1.PKISpec{}
			rng.Fill(give)
			got := ToUpstreamPKISpec(give)
			wantJSON, err := json.Marshal(give)
			if err != nil {
				t.Fatalf("marshaling input spec %d: %v", i, err)
			}
			haveJSON, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("marshaling converted spec %d: %v", i, err)
			}
			if !bytes.Equal(haveJSON, wantJSON) {
				t.Fatalf("input and converted spec serialize differently (iteration %d):\ninput:     %s\nconverted: %s", i, wantJSON, haveJSON)
			}
		}
	})
}

func TestControlPlaneConfigProvider(t *testing.T) {
	testCases := []struct {
		name    string
		give    *hyperv1.HostedControlPlane
		wantNil bool
	}{
		{
			name:    "When the hosted control plane is nil, it should return a nil provider",
			give:    nil,
			wantNil: true,
		},
		{
			name:    "When spec.pki is nil, it should return a nil provider",
			give:    hcpWithPKI(nil),
			wantNil: true,
		},
		{
			name: "When the management type is Unmanaged and a configuration is set, it should return a nil provider",
			give: hcpWithPKI(&hyperv1.PKIManagementSpec{
				ManagementType: hyperv1.UnmanagedPKI,
				Managed:        hyperv1.ManagedPKISpec{Configuration: certificatesSpec()},
			}),
			wantNil: true,
		},
		{
			name: "When the management type is Managed and no configuration is set, it should return a nil provider",
			give: hcpWithPKI(&hyperv1.PKIManagementSpec{
				ManagementType: hyperv1.ManagedPKI,
			}),
			wantNil: true,
		},
		{
			name:    "When the management type is unset and no configuration is set, it should return a nil provider",
			give:    hcpWithPKI(&hyperv1.PKIManagementSpec{}),
			wantNil: true,
		},
		{
			name: "When the management type is not managed, it should return a nil provider",
			give: hcpWithPKI(&hyperv1.PKIManagementSpec{
				ManagementType: hyperv1.PKIManagementType("Bogus"),
				Managed:        hyperv1.ManagedPKISpec{Configuration: certificatesSpec()},
			}),
			wantNil: true,
		},
		{
			name: "When the management type is Managed and a configuration is set, it should return a non-nil provider",
			give: hcpWithPKI(&hyperv1.PKIManagementSpec{
				ManagementType: hyperv1.ManagedPKI,
				Managed:        hyperv1.ManagedPKISpec{Configuration: certificatesSpec()},
			}),
			wantNil: false,
		},
		{
			name: "When the management type is unset and a configuration is set, it should return a non-nil provider",
			give: hcpWithPKI(&hyperv1.PKIManagementSpec{
				Managed: hyperv1.ManagedPKISpec{Configuration: certificatesSpec()},
			}),
			wantNil: false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			provider := ControlPlaneConfigProvider(tc.give)
			if tc.wantNil {
				if provider != nil {
					t.Fatalf("got a non-nil provider, want nil")
				}
				return
			}
			if provider == nil {
				t.Fatalf("got a nil provider, want non-nil")
			}
		})
	}

	t.Run("When the provider serves the configuration, it should match the converted spec", func(t *testing.T) {
		give := certificatesSpec()
		hcp := hcpWithPKI(&hyperv1.PKIManagementSpec{
			ManagementType: hyperv1.ManagedPKI,
			Managed:        hyperv1.ManagedPKISpec{Configuration: give},
		})
		provider := ControlPlaneConfigProvider(hcp)
		if provider == nil {
			t.Fatal("got a nil provider, want non-nil")
		}
		config, err := provider.Config()
		if err != nil {
			t.Fatalf("provider failed to serve the configuration: %v", err)
		}
		gotJSON, err := json.Marshal(config)
		if err != nil {
			t.Fatalf("marshaling the served configuration: %v", err)
		}
		want := ToUpstreamPKISpec(give)
		wantJSON, err := json.Marshal(want)
		if err != nil {
			t.Fatalf("marshaling the converted configuration: %v", err)
		}
		if !bytes.Equal(gotJSON, wantJSON) {
			t.Errorf("the provider served a configuration that differs from the converted spec:\nserved:    %s\nconverted: %s", gotJSON, wantJSON)
		}
	})

	t.Run("When the hosted control plane is mutated after the provider is built, it should keep serving the original policy", func(t *testing.T) {
		hcp := hcpWithPKI(&hyperv1.PKIManagementSpec{
			ManagementType: hyperv1.ManagedPKI,
			Managed:        hyperv1.ManagedPKISpec{Configuration: certificatesSpec()},
		})
		provider := ControlPlaneConfigProvider(hcp)
		if provider == nil {
			t.Fatal("got a nil provider, want non-nil")
		}
		hcp.Spec.PKI.Managed.Configuration.Certificates.Defaults.Key.RSA.KeySize = 8192
		config, err := provider.Config()
		if err != nil {
			t.Fatalf("provider failed to serve the configuration: %v", err)
		}
		if got := config.Certificates.Defaults.Key.RSA.KeySize; got != 2048 {
			t.Errorf("the provider served KeySize %d, want 2048 (the value at build time)", got)
		}
	})

	t.Run("When the deprecated certificateManagement mode is Unmanaged, it should serve the OpenShift default policy", func(t *testing.T) {
		// The HyperShift copy of PKISpec documents Unmanaged as "legacy RSA 2048", but the
		// library-go compat layer serving it maps Unmanaged and Default to the built-in
		// OpenShift defaults (ECDSA P-256, CAs P-384). This test pins that behavior; whether
		// to reject the deprecated shape at the API layer is a follow-up decision.
		hcp := hcpWithPKI(managedPKI(deprecatedCertificateManagementSpec()))
		provider := ControlPlaneConfigProvider(hcp)
		if provider == nil {
			t.Fatal("got a nil provider, want non-nil (deprecated Unmanaged maps to the OpenShift defaults)")
		}
		config, err := provider.Config()
		if err != nil {
			t.Fatalf("provider failed to serve the configuration: %v", err)
		}
		if got := config.Certificates.Defaults.Key.Algorithm; got != configv1alpha1.PKIKeyAlgorithmECDSA {
			t.Errorf("defaults algorithm = %q, want ECDSA (library-go's compat mapping)", got)
		}
		if got := config.Certificates.CACertificates.Key.ECDSA.Curve; got != configv1alpha1.PKIECDSACurveP384 {
			t.Errorf("CA certificates curve = %q, want P384 (library-go's compat mapping)", got)
		}
	})

	t.Run("When the deprecated certificateManagement mode is invalid, it should return an error from Config", func(t *testing.T) {
		hcp := hcpWithPKI(managedPKI(invalidDeprecatedManagementSpec()))
		provider := ControlPlaneConfigProvider(hcp)
		if provider == nil {
			t.Fatal("got a nil provider, want non-nil (the error surfaces from Config, not the constructor)")
		}
		if _, err := provider.Config(); err == nil {
			t.Fatal("got no error from Config, want the invalid mode rejected")
		}
	})
}

func TestResolveCertificate(t *testing.T) {
	testCases := []struct {
		name         string
		give         *hyperv1.HostedControlPlane
		category     librarygopki.CertificateType
		certName     string
		want         *crypto.KeySpec
		wantErr      bool
		wantSentinel bool
	}{
		{
			name:         "When the hosted control plane has no managed PKI configuration, it should return ErrNoManagedPKIConfiguration",
			give:         hcpWithPKI(nil),
			category:     librarygopki.CertificateTypeCA,
			certName:     RootCAName,
			wantErr:      true,
			wantSentinel: true,
		},
		{
			name: "When a named certificate override matches, it should return the named key spec",
			give: hcpWithPKI(managedPKI(certificatesSpec())),

			category: librarygopki.CertificateTypeCA,
			certName: RootCAName,
			want:     &crypto.KeySpec{Algorithm: crypto.ECDSAKeyAlgorithm, ECDSACurve: crypto.P256},
		},
		{
			name: "When no named certificate override matches, it should return the category override",
			give: hcpWithPKI(managedPKI(certificatesSpec())),

			category: librarygopki.CertificateTypeServer,
			certName: "hypershift.openshift.io/no-such-certificate",
			want:     &crypto.KeySpec{Algorithm: crypto.RSAKeyAlgorithm, RSABits: 3072},
		},
		{
			name: "When no named or category override matches, it should return the defaults",
			give: hcpWithPKI(managedPKI(&hyperconfigv1alpha1.PKISpec{
				Certificates: hyperconfigv1alpha1.PKICertificatePolicy{
					Defaults: hyperconfigv1alpha1.PKIDefaultCertificateConfig{
						Key: keyConfig(hyperconfigv1alpha1.PKIRSAKeyConfig{KeySize: 2048}),
					},
				},
			})),

			category: librarygopki.CertificateTypeClient,
			certName: "",
			want:     &crypto.KeySpec{Algorithm: crypto.RSAKeyAlgorithm, RSABits: 2048},
		},
		{
			name: "When the category is peer, it should return the stronger of the server and client keys",
			give: hcpWithPKI(managedPKI(&hyperconfigv1alpha1.PKISpec{
				Certificates: hyperconfigv1alpha1.PKICertificatePolicy{
					Defaults: hyperconfigv1alpha1.PKIDefaultCertificateConfig{
						Key: keyConfig(hyperconfigv1alpha1.PKIECDSAKeyConfig{Curve: hyperconfigv1alpha1.PKIECDSACurveP256}),
					},
					ServerCertificates: hyperconfigv1alpha1.PKICertificateConfig{
						Key: keyConfig(hyperconfigv1alpha1.PKIECDSAKeyConfig{Curve: hyperconfigv1alpha1.PKIECDSACurveP384}),
					},
				},
			})),

			category: librarygopki.CertificateTypePeer,
			certName: "",
			want:     &crypto.KeySpec{Algorithm: crypto.ECDSAKeyAlgorithm, ECDSACurve: crypto.P384},
		},
		{
			name:     "When the category is not a known certificate type, it should return an error",
			give:     hcpWithPKI(managedPKI(certificatesSpec())),
			category: librarygopki.CertificateType("bogus"),
			certName: "",
			wantErr:  true,
		},
		{
			name:     "When a named certificate override matches but the category is not a known certificate type, it should return an error",
			give:     hcpWithPKI(managedPKI(certificatesSpec())),
			category: librarygopki.CertificateType("bogus"),
			certName: RootCAName,
			wantErr:  true,
		},
		{
			name:     "When the configuration defaults are invalid, it should return an error",
			give:     hcpWithPKI(managedPKI(&hyperconfigv1alpha1.PKISpec{})),
			category: librarygopki.CertificateTypeServer,
			certName: "",
			wantErr:  true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveCertificate(tc.give, tc.category, tc.certName)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("got key spec %+v, want an error", got)
				}
				if gotSentinel := errors.Is(err, ErrNoManagedPKIConfiguration); gotSentinel != tc.wantSentinel {
					t.Errorf("error %v: errors.Is(err, ErrNoManagedPKIConfiguration) = %t, want %t", err, gotSentinel, tc.wantSentinel)
				}
				return
			}
			if err != nil {
				t.Fatalf("got error %v, want a key spec", err)
			}
			if *got != *tc.want {
				t.Errorf("got key spec %+v, want %+v", *got, *tc.want)
			}
		})
	}

	t.Run("When the hosted control plane has no managed PKI configuration, it should error with ErrNoManagedPKIConfiguration", func(t *testing.T) {
		_, err := ResolveCertificate(hcpWithPKI(nil), librarygopki.CertificateTypeCA, RootCAName)
		if !errors.Is(err, ErrNoManagedPKIConfiguration) {
			t.Errorf("got error %v, want ErrNoManagedPKIConfiguration", err)
		}
	})
}

// TestWellKnownPKINames pins every well-known constant to the name openshift/enhancements#2115
// proposes for HyperShift hosted control planes and to the identity of the Secret its manifests
// constructor declares, so the registry cannot silently drift from either contract.
func TestWellKnownPKINames(t *testing.T) {
	testCases := []struct {
		constant       string
		want           string
		wantSecretName string
		constructor    func(ns string) *corev1.Secret
	}{
		{constant: RootCAName, want: "hypershift.openshift.io/control-plane.root-ca", wantSecretName: "root-ca", constructor: manifests.RootCASecret},
		{constant: EtcdSignerName, want: "hypershift.openshift.io/control-plane.etcd-ca", wantSecretName: "etcd-signer", constructor: manifests.EtcdSignerSecret},
		{constant: EtcdMetricsSignerName, want: "hypershift.openshift.io/control-plane.etcd-metrics-ca", wantSecretName: "etcd-metrics-signer", constructor: manifests.EtcdMetricsSignerSecret},
		{constant: AggregatorClientSignerName, want: "hypershift.openshift.io/control-plane.kube-apiserver-aggregator-front-proxy-ca", wantSecretName: "kas-aggregator-client-signer", constructor: manifests.AggregatorClientSigner},
		{constant: KubeControlPlaneSignerName, want: "hypershift.openshift.io/control-plane.kube-apiserver-control-plane-client-ca", wantSecretName: "kube-control-plane-signer", constructor: manifests.KubeControlPlaneSigner},
		{constant: KubeAPIServerToKubeletSignerName, want: "hypershift.openshift.io/control-plane.kube-apiserver-kubelet-client-ca", wantSecretName: "kube-apiserver-to-kubelet-signer", constructor: manifests.KubeAPIServerToKubeletSigner},
		{constant: SystemAdminSignerName, want: "hypershift.openshift.io/control-plane.admin-kubeconfig-ca", wantSecretName: "system-admin-signer", constructor: manifests.SystemAdminSigner},
		{constant: HCCOSignerName, want: "hypershift.openshift.io/control-plane.hosted-cluster-config-operator-client-ca", wantSecretName: "hcco-signer", constructor: manifests.HCCOSigner},
		{constant: KASBootstrapContainerSignerName, want: "hypershift.openshift.io/control-plane.kube-apiserver-bootstrap-container-client-ca", wantSecretName: "kas-bootstrap-container-signer", constructor: manifests.KASBootstrapContainerSigner},
		{constant: CSRSignerCAName, want: "hypershift.openshift.io/control-plane.kube-controller-manager-cluster-signing-ca", wantSecretName: "cluster-signer-ca", constructor: manifests.CSRSignerCASecret},
		{constant: KonnectivitySignerName, want: "hypershift.openshift.io/control-plane.konnectivity-legacy-ca", wantSecretName: "konnectivity-signer", constructor: manifests.KonnectivitySignerSecret},
		{constant: KonnectivityServerServingSignerName, want: "hypershift.openshift.io/control-plane.konnectivity-server-ca", wantSecretName: "konnectivity-server-serving-signer", constructor: manifests.KonnectivityServerServingSignerSecret},
		{constant: KonnectivityClusterServingSignerName, want: "hypershift.openshift.io/control-plane.konnectivity-cluster-server-ca", wantSecretName: "konnectivity-cluster-serving-signer", constructor: manifests.KonnectivityClusterServingSignerSecret},
		{constant: KonnectivityServerAuthSignerName, want: "hypershift.openshift.io/control-plane.konnectivity-client-ca", wantSecretName: "konnectivity-server-auth-signer", constructor: manifests.KonnectivityServerAuthSignerSecret},
		{constant: KonnectivityClientAuthSignerName, want: "hypershift.openshift.io/control-plane.konnectivity-agent-client-ca", wantSecretName: "konnectivity-client-auth-signer", constructor: manifests.KonnectivityClientAuthSignerSecret},
		{constant: EtcdClientName, want: "hypershift.openshift.io/control-plane.etcd-client", wantSecretName: "etcd-client-tls", constructor: manifests.EtcdClientSecret},
		{constant: EtcdServerName, want: "hypershift.openshift.io/control-plane.etcd-server", wantSecretName: "etcd-server-tls", constructor: manifests.EtcdServerSecret},
		{constant: EtcdPeerName, want: "hypershift.openshift.io/control-plane.etcd-peer", wantSecretName: "etcd-peer-tls", constructor: manifests.EtcdPeerSecret},
		{constant: EtcdMetricsClientName, want: "hypershift.openshift.io/control-plane.etcd-metrics-client", wantSecretName: "etcd-metrics-client-tls", constructor: manifests.EtcdMetricsClientSecret},
		{constant: KASServerCertName, want: "hypershift.openshift.io/control-plane.kube-apiserver-server", wantSecretName: "kas-server-crt", constructor: manifests.KASServerCertSecret},
		{constant: KASServerPrivateCertName, want: "hypershift.openshift.io/control-plane.kube-apiserver-private-server", wantSecretName: "kas-server-private-crt", constructor: manifests.KASServerPrivateCertSecret},
		{constant: KASKubeletClientCertName, want: "hypershift.openshift.io/control-plane.kube-apiserver-kubelet-client", wantSecretName: "kas-kubelet-client-crt", constructor: manifests.KASKubeletClientCertSecret},
		{constant: KASAggregatorCertName, want: "hypershift.openshift.io/control-plane.kube-apiserver-aggregator-front-proxy-client", wantSecretName: "kas-aggregator-crt", constructor: manifests.KASAggregatorCertSecret},
		{constant: KASBootstrapContainerClientCertName, want: "hypershift.openshift.io/control-plane.kube-apiserver-bootstrap-container-client", wantSecretName: "kas-bootstrap-container-client", constructor: manifests.KASBootstrapContainerClientCertSecret},
		{constant: KASMachineBootstrapClientCertName, want: "hypershift.openshift.io/control-plane.kubelet-bootstrap-client", wantSecretName: "kas-bootstrap-client", constructor: manifests.KASMachineBootstrapClientCertSecret},
		{constant: KubeSchedulerClientCertName, want: "hypershift.openshift.io/control-plane.kube-scheduler-client", wantSecretName: "kube-scheduler-client", constructor: manifests.KubeSchedulerClientCertSecret},
		{constant: KubeControllerManagerClientCertName, want: "hypershift.openshift.io/control-plane.kube-controller-manager-client", wantSecretName: "kube-controller-manager", constructor: manifests.KubeControllerManagerClientCertSecret},
		{constant: SystemAdminClientCertName, want: "hypershift.openshift.io/control-plane.admin-kubeconfig-client", wantSecretName: "system-admin-client", constructor: manifests.SystemAdminClientCertSecret},
		{constant: HCCOClientCertName, want: "hypershift.openshift.io/control-plane.hosted-cluster-config-operator-client", wantSecretName: "hcco-client", constructor: manifests.HCCOClientCertSecret},
		{constant: MetricsClientCertName, want: "hypershift.openshift.io/control-plane.metrics-client", wantSecretName: "metrics-client", constructor: manifests.MetricsClientCertSecret},
		{constant: KCMServerCertName, want: "hypershift.openshift.io/control-plane.kube-controller-manager-server", wantSecretName: "kcm-server", constructor: manifests.KCMServerCertSecret},
		{constant: SchedulerServerCertName, want: "hypershift.openshift.io/control-plane.kube-scheduler-server", wantSecretName: "scheduler-server", constructor: manifests.SchedulerServerCertSecret},
		{constant: OpenShiftAPIServerCertName, want: "hypershift.openshift.io/control-plane.openshift-apiserver-server", wantSecretName: "openshift-apiserver-cert", constructor: manifests.OpenShiftAPIServerCertSecret},
		{constant: OpenShiftOAuthAPIServerCertName, want: "hypershift.openshift.io/control-plane.openshift-oauth-apiserver-server", wantSecretName: "openshift-oauth-apiserver-cert", constructor: manifests.OpenShiftOAuthAPIServerCertSecret},
		{constant: OpenShiftAuthenticatorCertName, want: "hypershift.openshift.io/control-plane.openshift-authenticator-client", wantSecretName: "openshift-authenticator-cert", constructor: manifests.OpenshiftAuthenticatorCertSecret},
		{constant: OpenShiftControllerManagerCertName, want: "hypershift.openshift.io/control-plane.openshift-controller-manager-server", wantSecretName: "openshift-controller-manager-cert", constructor: manifests.OpenShiftControllerManagerCertSecret},
		{constant: OpenShiftRouteControllerManagerCertName, want: "hypershift.openshift.io/control-plane.openshift-route-controller-manager-server", wantSecretName: "openshift-route-controller-manager-cert", constructor: manifests.OpenShiftRouteControllerManagerCertSecret},
		{constant: ClusterPolicyControllerCertName, want: "hypershift.openshift.io/control-plane.cluster-policy-controller-server", wantSecretName: "cluster-policy-controller-cert", constructor: manifests.ClusterPolicyControllerCertSecret},
		{constant: KonnectivityServerName, want: "hypershift.openshift.io/control-plane.konnectivity-server", wantSecretName: "konnectivity-server", constructor: manifests.KonnectivityServerSecret},
		{constant: KonnectivityClusterName, want: "hypershift.openshift.io/control-plane.konnectivity-cluster-server", wantSecretName: "konnectivity-cluster", constructor: manifests.KonnectivityClusterSecret},
		{constant: KonnectivityClientName, want: "hypershift.openshift.io/control-plane.konnectivity-client", wantSecretName: "konnectivity-client", constructor: manifests.KonnectivityClientSecret},
		{constant: KonnectivityAgentName, want: "hypershift.openshift.io/control-plane.konnectivity-agent-client", wantSecretName: "konnectivity-agent", constructor: manifests.KonnectivityAgentSecret},
		{constant: IngressCertName, want: "hypershift.openshift.io/control-plane.ingress-router-server", wantSecretName: "ingress-crt", constructor: manifests.IngressCert},
		{constant: OpenShiftOAuthServerCertName, want: "hypershift.openshift.io/control-plane.openshift-oauth-server", wantSecretName: "oauth-server-crt", constructor: manifests.OpenShiftOAuthServerCert},
		{constant: MachineConfigServerCertName, want: "hypershift.openshift.io/control-plane.machine-config-server", wantSecretName: "mcs-crt", constructor: manifests.MachineConfigServerCert},
		{constant: IgnitionServerCertName, want: "hypershift.openshift.io/control-plane.ignition-server-internal", wantSecretName: "ignition-server", constructor: manifests.IgnitionServerCertSecret},
		{constant: ClusterNodeTuningOperatorServingCertName, want: "hypershift.openshift.io/control-plane.cluster-node-tuning-operator-server", wantSecretName: "node-tuning-operator-tls", constructor: manifests.ClusterNodeTuningOperatorServingCertSecret},
		{constant: OLMPackageServerCertName, want: "hypershift.openshift.io/control-plane.olm-packageserver-server", wantSecretName: "packageserver-cert", constructor: manifests.OLMPackageServerCertSecret},
		{constant: OLMOperatorServingCertName, want: "hypershift.openshift.io/control-plane.olm-operator-server", wantSecretName: "olm-operator-serving-cert", constructor: manifests.OLMOperatorServingCertSecret},
		{constant: OLMCatalogOperatorServingCertName, want: "hypershift.openshift.io/control-plane.olm-catalog-operator-server", wantSecretName: "catalog-operator-serving-cert", constructor: manifests.OLMCatalogOperatorServingCertSecret},
		{constant: ClusterVersionOperatorServerCertName, want: "hypershift.openshift.io/control-plane.cluster-version-operator-server", wantSecretName: "cvo-server", constructor: manifests.ClusterVersionOperatorServerCertSecret},
		{constant: ClusterStorageOperatorServingCertName, want: "hypershift.openshift.io/control-plane.cluster-storage-operator-server", wantSecretName: "cluster-storage-operator-serving-cert", constructor: manifests.ClusterStorageOperatorServingCert},
		{constant: ImageRegistryOperatorServingCertName, want: "hypershift.openshift.io/control-plane.cluster-image-registry-operator-server", wantSecretName: "cluster-image-registry-operator", constructor: manifests.ImageRegistryOperatorServingCert},
		{constant: CSISnapshotControllerOperatorServingCertName, want: "hypershift.openshift.io/control-plane.csi-snapshot-controller-operator-server", wantSecretName: "csi-snapshot-controller-operator-serving-cert", constructor: manifests.CSISnapshotControllerOperatorServingCert},
		{constant: AWSPodIdentityWebhookServingCertName, want: "hypershift.openshift.io/control-plane.aws-pod-identity-webhook-server", wantSecretName: "aws-pod-identity-webhook-serving-cert", constructor: manifests.AWSPodIdentityWebhookServingCert},
		{constant: AzureWorkloadIdentityWebhookServingCertName, want: "hypershift.openshift.io/control-plane.azure-workload-identity-webhook-server", wantSecretName: "azure-workload-identity-webhook-serving-cert", constructor: manifests.AzureWorkloadIdentityWebhookServingCert},
		{constant: GCPWorkloadIdentityFederationWebhookServingCertName, want: "hypershift.openshift.io/control-plane.gcp-workload-identity-federation-webhook-server", wantSecretName: "gcp-workload-identity-federation-webhook-serving-cert", constructor: manifests.GCPWorkloadIdentityFederationWebhookServingCert},
		{constant: AWSEBSCsiDriverOperatorServingCertName, want: "hypershift.openshift.io/control-plane.aws-ebs-csi-driver-operator-server", wantSecretName: "aws-ebs-csi-driver-operator-serving-cert", constructor: manifests.AWSEBSCsiDriverOperatorServingCert},
		{constant: AWSEBSCsiDriverControllerMetricsServingCertName, want: "hypershift.openshift.io/control-plane.aws-ebs-csi-driver-controller-metrics-server", wantSecretName: "aws-ebs-csi-driver-controller-metrics-serving-cert", constructor: manifests.AWSEBSCsiDriverControllerMetricsServingCert},
		{constant: AzureDiskCSIDriverOperatorServingCertName, want: "hypershift.openshift.io/control-plane.azure-disk-csi-driver-operator-server", wantSecretName: "azure-disk-csi-driver-operator-serving-cert", constructor: manifests.AzureDiskCSIDriverOperatorServingCertSecret},
		{constant: AzureDiskCsiDriverControllerMetricsServingCertName, want: "hypershift.openshift.io/control-plane.azure-disk-csi-driver-controller-metrics-server", wantSecretName: "azure-disk-csi-driver-controller-metrics-serving-cert", constructor: manifests.AzureDiskCsiDriverControllerMetricsServingCert},
		{constant: AzureFileCSIDriverOperatorServingCertName, want: "hypershift.openshift.io/control-plane.azure-file-csi-driver-operator-server", wantSecretName: "azure-file-csi-driver-operator-serving-cert", constructor: manifests.AzureFileCSIDriverOperatorServingCertSecret},
		{constant: AzureFileCsiDriverControllerMetricsServingCertName, want: "hypershift.openshift.io/control-plane.azure-file-csi-driver-controller-metrics-server", wantSecretName: "azure-file-csi-driver-controller-metrics-serving-cert", constructor: manifests.AzureFileCsiDriverControllerMetricsServingCert},
		{constant: GCPPDCsiDriverOperatorServingCertName, want: "hypershift.openshift.io/control-plane.gcp-pd-csi-driver-operator-server", wantSecretName: "gcp-pd-csi-driver-operator-serving-cert", constructor: manifests.GCPPDCsiDriverOperatorServingCert},
		{constant: GCPPDCsiDriverControllerMetricsServingCertName, want: "hypershift.openshift.io/control-plane.gcp-pd-csi-driver-controller-metrics-server", wantSecretName: "gcp-pd-csi-driver-controller-metrics-serving-cert", constructor: manifests.GCPPDCsiDriverControllerMetricsServingCert},
		{constant: MultusAdmissionControllerServingCertName, want: "hypershift.openshift.io/control-plane.multus-admission-controller-server", wantSecretName: "multus-admission-controller-secret", constructor: manifests.MultusAdmissionControllerServingCert},
		{constant: NetworkNodeIdentityControllerServingCertName, want: "hypershift.openshift.io/control-plane.network-node-identity-server", wantSecretName: "network-node-identity-secret", constructor: manifests.NetworkNodeIdentityControllerServingCert},
		{constant: OVNControlPlaneMetricsServingCertName, want: "hypershift.openshift.io/control-plane.ovn-control-plane-metrics-server", wantSecretName: "ovn-control-plane-metrics-cert", constructor: manifests.OVNControlPlaneMetricsServingCert},
		{constant: ServiceAccountSigningKeyName, want: "hypershift.openshift.io/control-plane.sa-signing-key", wantSecretName: "sa-signing-key", constructor: manifests.ServiceAccountSigningKeySecret},
	}
	seen := map[string]string{}
	for _, tc := range testCases {
		t.Run("When the "+tc.constant+" override is written, it should match the EP-aligned name and the declaring constructor", func(t *testing.T) {
			if tc.constant != tc.want {
				t.Errorf("constant = %q, want %q", tc.constant, tc.want)
			}
			if secret := tc.constructor("any-namespace"); secret.Name != tc.wantSecretName {
				t.Errorf("constructor for %q declares Secret %q, want %q", tc.constant, secret.Name, tc.wantSecretName)
			}
			if msgs := content.IsLabelKey(tc.constant); len(msgs) != 0 {
				t.Errorf("constant %q is not a valid qualified name: %s", tc.constant, strings.Join(msgs, "; "))
			}
			if !strings.HasPrefix(tc.constant, "hypershift.openshift.io/control-plane.") {
				t.Errorf("constant %q does not carry the control-plane component segment", tc.constant)
			}
			if prev, dup := seen[tc.constant]; dup {
				t.Errorf("constant %q shares its name with the one seen for %q", tc.constant, prev)
			}
			seen[tc.constant] = tc.constant
		})
	}
}

func assertPKISpecsSerializeIdentically(t *testing.T, wantInput *hyperconfigv1alpha1.PKISpec, got any) {
	t.Helper()
	var wantBytes []byte
	var err error
	if wantInput == nil {
		wantBytes, err = json.Marshal(hyperconfigv1alpha1.PKISpec{})
	} else {
		wantBytes, err = json.Marshal(wantInput)
	}
	if err != nil {
		t.Fatalf("marshaling the input spec: %v", err)
	}
	gotBytes, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshaling the converted spec: %v", err)
	}
	if !bytes.Equal(gotBytes, wantBytes) {
		t.Fatalf("the input and the converted spec serialize differently:\ninput:     %s\nconverted: %s", wantBytes, gotBytes)
	}
}

func certificatesSpec() *hyperconfigv1alpha1.PKISpec {
	return &hyperconfigv1alpha1.PKISpec{
		Certificates: hyperconfigv1alpha1.PKICertificatePolicy{
			Defaults: hyperconfigv1alpha1.PKIDefaultCertificateConfig{
				Key: keyConfig(hyperconfigv1alpha1.PKIRSAKeyConfig{KeySize: 2048}),
			},
			CACertificates: hyperconfigv1alpha1.PKICertificateConfig{
				Key: keyConfig(hyperconfigv1alpha1.PKIECDSAKeyConfig{Curve: hyperconfigv1alpha1.PKIECDSACurveP384}),
			},
			ServerCertificates: hyperconfigv1alpha1.PKICertificateConfig{
				Key: keyConfig(hyperconfigv1alpha1.PKIRSAKeyConfig{KeySize: 3072}),
			},
			ClientCertificates: hyperconfigv1alpha1.PKICertificateConfig{
				Key: keyConfig(hyperconfigv1alpha1.PKIECDSAKeyConfig{Curve: hyperconfigv1alpha1.PKIECDSACurveP256}),
			},
			NamedCertificates: []hyperconfigv1alpha1.PKINamedCertificateConfig{
				{
					Name: RootCAName,
					PKICertificateConfig: hyperconfigv1alpha1.PKICertificateConfig{
						Key: keyConfig(hyperconfigv1alpha1.PKIECDSAKeyConfig{Curve: hyperconfigv1alpha1.PKIECDSACurveP256}),
					},
				},
				{
					Name: KonnectivityServerName,
					PKICertificateConfig: hyperconfigv1alpha1.PKICertificateConfig{
						Key: keyConfig(hyperconfigv1alpha1.PKIRSAKeyConfig{KeySize: 4096}),
					},
				},
			},
		},
		Keys: hyperconfigv1alpha1.PKIKeyPolicy{
			NamedKeys: []hyperconfigv1alpha1.PKINamedKeyConfig{
				{
					Name: ServiceAccountSigningKeyName,
					Key:  keyConfig(hyperconfigv1alpha1.PKIECDSAKeyConfig{Curve: hyperconfigv1alpha1.PKIECDSACurveP256}),
				},
			},
		},
	}
}

//nolint:staticcheck // SA1019: the deprecated certificateManagement shape must round-trip until upstream removes it
func deprecatedCertificateManagementSpec() *hyperconfigv1alpha1.PKISpec {
	return &hyperconfigv1alpha1.PKISpec{
		CertificateManagement: hyperconfigv1alpha1.PKICertificateManagement{
			Mode: hyperconfigv1alpha1.PKICertificateManagementModeUnmanaged,
		},
	}
}

//nolint:staticcheck // SA1019: the deprecated certificateManagement shape must round-trip until upstream removes it
func deprecatedCustomProfileSpec() *hyperconfigv1alpha1.PKISpec {
	return &hyperconfigv1alpha1.PKISpec{
		CertificateManagement: hyperconfigv1alpha1.PKICertificateManagement{
			Mode: hyperconfigv1alpha1.PKICertificateManagementModeCustom,
			Custom: hyperconfigv1alpha1.CustomPKIPolicy{
				PKIProfile: hyperconfigv1alpha1.PKIProfile{
					Defaults: hyperconfigv1alpha1.PKIDefaultCertificateConfig{
						Key: keyConfig(hyperconfigv1alpha1.PKIRSAKeyConfig{KeySize: 2048}),
					},
					SignerCertificates: hyperconfigv1alpha1.PKICertificateConfig{
						Key: keyConfig(hyperconfigv1alpha1.PKIRSAKeyConfig{KeySize: 4096}),
					},
					ServingCertificates: hyperconfigv1alpha1.PKICertificateConfig{
						Key: keyConfig(hyperconfigv1alpha1.PKIECDSAKeyConfig{Curve: hyperconfigv1alpha1.PKIECDSACurveP384}),
					},
					ClientCertificates: hyperconfigv1alpha1.PKICertificateConfig{
						Key: keyConfig(hyperconfigv1alpha1.PKIECDSAKeyConfig{Curve: hyperconfigv1alpha1.PKIECDSACurveP256}),
					},
				},
			},
		},
	}
}

//nolint:staticcheck // SA1019: the deprecated certificateManagement shape must round-trip until upstream removes it
func bothCertificatesAndManagementSpec() *hyperconfigv1alpha1.PKISpec {
	spec := certificatesSpec()
	spec.CertificateManagement = hyperconfigv1alpha1.PKICertificateManagement{
		Mode: hyperconfigv1alpha1.PKICertificateManagementModeDefault,
	}
	return spec
}

//nolint:staticcheck // SA1019: the deprecated certificateManagement shape must exercise its error path
func invalidDeprecatedManagementSpec() *hyperconfigv1alpha1.PKISpec {
	return &hyperconfigv1alpha1.PKISpec{
		CertificateManagement: hyperconfigv1alpha1.PKICertificateManagement{Mode: "Bogus"},
	}
}

func maxConfigSpec() *hyperconfigv1alpha1.PKISpec {
	namedCertificates := make([]hyperconfigv1alpha1.PKINamedCertificateConfig, 0, 512)
	for i := 0; i < 512; i++ {
		namedCertificates = append(namedCertificates, hyperconfigv1alpha1.PKINamedCertificateConfig{
			Name: fmt.Sprintf("hypershift.openshift.io/cert-%03d", i),
			PKICertificateConfig: hyperconfigv1alpha1.PKICertificateConfig{
				Key: keyConfig(hyperconfigv1alpha1.PKIECDSAKeyConfig{Curve: hyperconfigv1alpha1.PKIECDSACurveP256}),
			},
		})
	}
	namedKeys := make([]hyperconfigv1alpha1.PKINamedKeyConfig, 0, 16)
	for i := 0; i < 16; i++ {
		namedKeys = append(namedKeys, hyperconfigv1alpha1.PKINamedKeyConfig{
			Name: fmt.Sprintf("hypershift.openshift.io/key-%02d", i),
			Key:  keyConfig(hyperconfigv1alpha1.PKIRSAKeyConfig{KeySize: 2048}),
		})
	}
	return &hyperconfigv1alpha1.PKISpec{
		Certificates: hyperconfigv1alpha1.PKICertificatePolicy{
			Defaults: hyperconfigv1alpha1.PKIDefaultCertificateConfig{
				Key: keyConfig(hyperconfigv1alpha1.PKIRSAKeyConfig{KeySize: 4096}),
			},
			CACertificates: hyperconfigv1alpha1.PKICertificateConfig{
				Key: keyConfig(hyperconfigv1alpha1.PKIRSAKeyConfig{KeySize: 4096}),
			},
			ServerCertificates: hyperconfigv1alpha1.PKICertificateConfig{
				Key: keyConfig(hyperconfigv1alpha1.PKIRSAKeyConfig{KeySize: 4096}),
			},
			ClientCertificates: hyperconfigv1alpha1.PKICertificateConfig{
				Key: keyConfig(hyperconfigv1alpha1.PKIRSAKeyConfig{KeySize: 4096}),
			},
			NamedCertificates: namedCertificates,
		},
		Keys: hyperconfigv1alpha1.PKIKeyPolicy{
			NamedKeys: namedKeys,
		},
	}
}

func hcpWithPKI(spec *hyperv1.PKIManagementSpec) *hyperv1.HostedControlPlane {
	return &hyperv1.HostedControlPlane{
		Spec: hyperv1.HostedControlPlaneSpec{
			PKI: spec,
		},
	}
}

func managedPKI(configuration *hyperconfigv1alpha1.PKISpec) *hyperv1.PKIManagementSpec {
	return &hyperv1.PKIManagementSpec{
		ManagementType: hyperv1.ManagedPKI,
		Managed:        hyperv1.ManagedPKISpec{Configuration: configuration},
	}
}

func keyConfig[T hyperconfigv1alpha1.PKIRSAKeyConfig | hyperconfigv1alpha1.PKIECDSAKeyConfig](value T) hyperconfigv1alpha1.PKIKeyConfig {
	switch v := any(value).(type) {
	case hyperconfigv1alpha1.PKIRSAKeyConfig:
		return hyperconfigv1alpha1.PKIKeyConfig{Algorithm: hyperconfigv1alpha1.PKIKeyAlgorithmRSA, RSA: v}
	case hyperconfigv1alpha1.PKIECDSAKeyConfig:
		return hyperconfigv1alpha1.PKIKeyConfig{Algorithm: hyperconfigv1alpha1.PKIKeyAlgorithmECDSA, ECDSA: v}
	default:
		panic(fmt.Sprintf("unsupported key config type %T", value))
	}
}
