package v1beta1

import (
	"encoding/json"
	"reflect"
	"testing"

	hyperconfigv1alpha1 "github.com/openshift/hypershift/api/openshift/config/v1alpha1"

	configv1 "github.com/openshift/api/config/v1"

	corev1 "k8s.io/api/core/v1"
)

// hostedClusterSpecNMinus1 is the N-1 version of HostedClusterSpec, before the
// pki field was added. It is used to verify that JSON produced by the current
// type can be deserialized by the previous version of the code, and vice versa.
type hostedClusterSpecNMinus1 struct {
	// release is the N-1 form of the field.
	Release Release `json:"release"` //nolint:kubeapilinter // test-only N-1 compat struct

	// controlPlaneRelease is the N-1 form of the field.
	ControlPlaneRelease *Release `json:"controlPlaneRelease,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// clusterID is the N-1 form of the field.
	ClusterID string `json:"clusterID,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// infraID is the N-1 form of the field.
	InfraID string `json:"infraID,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// updateService is the N-1 form of the field.
	UpdateService configv1.URL `json:"updateService,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// channel is the N-1 form of the field.
	Channel string `json:"channel,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// platform is the N-1 form of the field.
	Platform PlatformSpec `json:"platform"` //nolint:kubeapilinter // test-only N-1 compat struct

	// kubeAPIServerDNSName is the N-1 form of the field.
	KubeAPIServerDNSName string `json:"kubeAPIServerDNSName,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// controllerAvailabilityPolicy is the N-1 form of the field.
	ControllerAvailabilityPolicy AvailabilityPolicy `json:"controllerAvailabilityPolicy,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// infrastructureAvailabilityPolicy is the N-1 form of the field.
	InfrastructureAvailabilityPolicy AvailabilityPolicy `json:"infrastructureAvailabilityPolicy,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// dns is the N-1 form of the field.
	DNS DNSSpec `json:"dns,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// networking is the N-1 form of the field.
	Networking ClusterNetworking `json:"networking"` //nolint:kubeapilinter // test-only N-1 compat struct

	// autoscaling is the N-1 form of the field.
	Autoscaling ClusterAutoscaling `json:"autoscaling,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// autoNode is the N-1 form of the field.
	AutoNode AutoNode `json:"autoNode,omitzero"` //nolint:kubeapilinter // test-only N-1 compat struct

	// etcd is the N-1 form of the field.
	Etcd EtcdSpec `json:"etcd"` //nolint:kubeapilinter // test-only N-1 compat struct

	// services is the N-1 form of the field.
	Services []ServicePublishingStrategyMapping `json:"services"` //nolint:kubeapilinter // test-only N-1 compat struct

	// pullSecret is the N-1 form of the field.
	PullSecret corev1.LocalObjectReference `json:"pullSecret"` //nolint:kubeapilinter // test-only N-1 compat struct

	// sshKey is the N-1 form of the field.
	SSHKey corev1.LocalObjectReference `json:"sshKey"` //nolint:kubeapilinter // test-only N-1 compat struct

	// issuerURL is the N-1 form of the field.
	IssuerURL string `json:"issuerURL,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// serviceAccountSigningKey is the N-1 form of the field.
	ServiceAccountSigningKey *corev1.LocalObjectReference `json:"serviceAccountSigningKey,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// configuration is the N-1 form of the field.
	Configuration *ClusterConfiguration `json:"configuration,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// operatorConfiguration is the N-1 form of the field.
	OperatorConfiguration *OperatorConfiguration `json:"operatorConfiguration,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// auditWebhook is the N-1 form of the field.
	AuditWebhook *corev1.LocalObjectReference `json:"auditWebhook,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// imageContentSources is the N-1 form of the field.
	ImageContentSources []ImageContentSource `json:"imageContentSources,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// additionalTrustBundle is the N-1 form of the field.
	AdditionalTrustBundle *corev1.LocalObjectReference `json:"additionalTrustBundle,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// secretEncryption is the N-1 form of the field.
	SecretEncryption *SecretEncryptionSpec `json:"secretEncryption,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// fips is the N-1 form of the field.
	FIPS bool `json:"fips"` //nolint:kubeapilinter // test-only N-1 compat struct

	// pausedUntil is the N-1 form of the field.
	PausedUntil *string `json:"pausedUntil,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// olmCatalogPlacement is the N-1 form of the field.
	OLMCatalogPlacement OLMCatalogPlacement `json:"olmCatalogPlacement,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// nodeSelector is the N-1 form of the field.
	NodeSelector map[string]string `json:"nodeSelector,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// tolerations is the N-1 form of the field.
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// labels is the N-1 form of the field.
	Labels map[string]string `json:"labels,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// capabilities is the N-1 form of the field.
	Capabilities *Capabilities `json:"capabilities,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// monitoring is the N-1 form of the field.
	Monitoring MonitoringSpec `json:"monitoring,omitzero"` //nolint:kubeapilinter // test-only N-1 compat struct
}

// hostedControlPlaneSpecNMinus1 is the N-1 version of HostedControlPlaneSpec,
// before the pki field was added.
type hostedControlPlaneSpecNMinus1 struct {
	// releaseImage is the N-1 form of the field.
	ReleaseImage string `json:"releaseImage"` //nolint:kubeapilinter // test-only N-1 compat struct

	// controlPlaneReleaseImage is the N-1 form of the field.
	ControlPlaneReleaseImage *string `json:"controlPlaneReleaseImage,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// updateService is the N-1 form of the field.
	UpdateService configv1.URL `json:"updateService,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// channel is the N-1 form of the field.
	Channel string `json:"channel,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// pullSecret is the N-1 form of the field.
	PullSecret corev1.LocalObjectReference `json:"pullSecret"` //nolint:kubeapilinter // test-only N-1 compat struct

	// issuerURL is the N-1 form of the field.
	IssuerURL string `json:"issuerURL"` //nolint:kubeapilinter // test-only N-1 compat struct

	// networking is the N-1 form of the field.
	Networking ClusterNetworking `json:"networking,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// sshKey is the N-1 form of the field.
	SSHKey corev1.LocalObjectReference `json:"sshKey"` //nolint:kubeapilinter // test-only N-1 compat struct

	// clusterID is the N-1 form of the field.
	ClusterID string `json:"clusterID,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// infraID is the N-1 form of the field.
	InfraID string `json:"infraID"` //nolint:kubeapilinter // test-only N-1 compat struct

	// platform is the N-1 form of the field.
	Platform PlatformSpec `json:"platform"` //nolint:kubeapilinter // test-only N-1 compat struct

	// dns is the N-1 form of the field.
	DNS DNSSpec `json:"dns"` //nolint:kubeapilinter // test-only N-1 compat struct

	// serviceAccountSigningKey is the N-1 form of the field.
	ServiceAccountSigningKey *corev1.LocalObjectReference `json:"serviceAccountSigningKey,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// controllerAvailabilityPolicy is the N-1 form of the field.
	ControllerAvailabilityPolicy AvailabilityPolicy `json:"controllerAvailabilityPolicy,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// infrastructureAvailabilityPolicy is the N-1 form of the field.
	InfrastructureAvailabilityPolicy AvailabilityPolicy `json:"infrastructureAvailabilityPolicy,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// fips is the N-1 form of the field.
	FIPS bool `json:"fips"` //nolint:kubeapilinter // test-only N-1 compat struct

	// kubeconfig is the N-1 form of the field.
	KubeConfig *KubeconfigSecretRef `json:"kubeconfig,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// kubeAPIServerDNSName is the N-1 form of the field.
	KubeAPIServerDNSName string `json:"kubeAPIServerDNSName,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// services is the N-1 form of the field.
	Services []ServicePublishingStrategyMapping `json:"services"` //nolint:kubeapilinter // test-only N-1 compat struct

	// auditWebhook is the N-1 form of the field.
	AuditWebhook *corev1.LocalObjectReference `json:"auditWebhook,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// etcd is the N-1 form of the field.
	Etcd EtcdSpec `json:"etcd"` //nolint:kubeapilinter // test-only N-1 compat struct

	// configuration is the N-1 form of the field.
	Configuration *ClusterConfiguration `json:"configuration,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// operatorConfiguration is the N-1 form of the field.
	OperatorConfiguration *OperatorConfiguration `json:"operatorConfiguration,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// monitoring is the N-1 form of the field.
	Monitoring MonitoringSpec `json:"monitoring,omitzero"` //nolint:kubeapilinter // test-only N-1 compat struct

	// imageContentSources is the N-1 form of the field.
	ImageContentSources []ImageContentSource `json:"imageContentSources,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// additionalTrustBundle is the N-1 form of the field.
	AdditionalTrustBundle *corev1.LocalObjectReference `json:"additionalTrustBundle,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// secretEncryption is the N-1 form of the field.
	SecretEncryption *SecretEncryptionSpec `json:"secretEncryption,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// pausedUntil is the N-1 form of the field.
	PausedUntil *string `json:"pausedUntil,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// olmCatalogPlacement is the N-1 form of the field.
	OLMCatalogPlacement OLMCatalogPlacement `json:"olmCatalogPlacement,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// autoscaling is the N-1 form of the field.
	Autoscaling ClusterAutoscaling `json:"autoscaling,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// autoNode is the N-1 form of the field.
	AutoNode AutoNode `json:"autoNode,omitzero"` //nolint:kubeapilinter // test-only N-1 compat struct

	// nodeSelector is the N-1 form of the field.
	NodeSelector map[string]string `json:"nodeSelector,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// tolerations is the N-1 form of the field.
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// labels is the N-1 form of the field.
	Labels map[string]string `json:"labels,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct

	// capabilities is the N-1 form of the field.
	Capabilities *Capabilities `json:"capabilities,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct
}

func pkiRSADefaultsPKISpec() *hyperconfigv1alpha1.PKISpec {
	return &hyperconfigv1alpha1.PKISpec{
		Certificates: hyperconfigv1alpha1.PKICertificatePolicy{
			Defaults: hyperconfigv1alpha1.PKIDefaultCertificateConfig{
				Key: hyperconfigv1alpha1.PKIKeyConfig{
					Algorithm: hyperconfigv1alpha1.PKIKeyAlgorithmRSA,
					RSA:       hyperconfigv1alpha1.PKIRSAKeyConfig{KeySize: 2048},
				},
			},
		},
	}
}

func pkiTopLevelKeyPresence(t *testing.T, data []byte, key string) bool {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("failed to unmarshal JSON into map: %v", err)
	}
	_, ok := m[key]
	return ok
}

func TestPKIManagementSpecSerializationCompatibility(t *testing.T) {
	testCases := []struct {
		name         string
		current      PKIManagementSpec
		expectedJSON string
	}{
		{
			name:         "When the struct is zero it should serialize as an empty object",
			current:      PKIManagementSpec{},
			expectedJSON: `{}`,
		},
		{
			name: "When managementType is Managed it should serialize only managementType",
			current: PKIManagementSpec{
				ManagementType: ManagedPKI,
			},
			expectedJSON: `{"managementType":"Managed"}`,
		},
		{
			name: "When managementType is Unmanaged with the marker set it should serialize both",
			current: PKIManagementSpec{
				ManagementType: UnmanagedPKI,
				Unmanaged:      &UnmanagedPKISpec{},
			},
			expectedJSON: `{"managementType":"Unmanaged","unmanaged":{}}`,
		},
		{
			name: "When managed with a configuration is set it should serialize the configuration",
			current: PKIManagementSpec{
				ManagementType: ManagedPKI,
				Managed: ManagedPKISpec{
					Configuration: pkiRSADefaultsPKISpec(),
				},
			},
			expectedJSON: `{"managementType":"Managed","managed":{"configuration":{"certificates":{"defaults":{"key":{"algorithm":"RSA","rsa":{"keySize":2048}}}}}}}`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(tc.current)
			if err != nil {
				t.Fatalf("failed to marshal PKIManagementSpec: %v", err)
			}
			if string(data) != tc.expectedJSON {
				t.Errorf("unexpected JSON output: got %s, want %s", string(data), tc.expectedJSON)
			}

			var roundTripped PKIManagementSpec
			if err := json.Unmarshal(data, &roundTripped); err != nil {
				t.Fatalf("failed to unmarshal PKIManagementSpec: %v", err)
			}
			if !reflect.DeepEqual(roundTripped, tc.current) {
				t.Errorf("round-trip mismatch: got %+v, want %+v", roundTripped, tc.current)
			}
		})
	}
}

func TestHostedClusterSpecPKISerializationCompatibility(t *testing.T) {
	base := HostedClusterSpec{
		Release: Release{Image: "quay.io/openshift-release-dev/ocp-release:4.19.0-x86_64"},
		InfraID: "i-1234567890abcdef0",
	}
	nMinus1Base := hostedClusterSpecNMinus1{
		Release: Release{Image: "quay.io/openshift-release-dev/ocp-release:4.19.0-x86_64"},
		InfraID: "i-1234567890abcdef0",
	}

	pkis := map[string]PKIManagementSpec{
		"managed with defaults":      {ManagementType: ManagedPKI},
		"unmanaged with marker":      {ManagementType: UnmanagedPKI, Unmanaged: &UnmanagedPKISpec{}},
		"managed with configuration": {ManagementType: ManagedPKI, Managed: ManagedPKISpec{Configuration: pkiRSADefaultsPKISpec()}},
	}

	t.Run("N to N-1", func(t *testing.T) {
		t.Run("When pki is omitted it should not serialize the key and N-1 should read the same spec", func(t *testing.T) {
			data, err := json.Marshal(base)
			if err != nil {
				t.Fatalf("failed to marshal HostedClusterSpec: %v", err)
			}
			if pkiTopLevelKeyPresence(t, data, "pki") {
				t.Errorf("expected no pki key in serialized output, got %s", string(data))
			}

			var nMinus1 hostedClusterSpecNMinus1
			if err := json.Unmarshal(data, &nMinus1); err != nil {
				t.Fatalf("N-1 failed to unmarshal JSON from current version: %v", err)
			}
			if !reflect.DeepEqual(nMinus1, nMinus1Base) {
				t.Errorf("N-1 result mismatch: got %+v, want %+v", nMinus1, nMinus1Base)
			}
		})

		for name, pki := range pkis {
			t.Run("When pki is "+name+" it should be ignored by N-1 and the other fields kept", func(t *testing.T) {
				current := base
				current.PKI = pki
				data, err := json.Marshal(current)
				if err != nil {
					t.Fatalf("failed to marshal HostedClusterSpec: %v", err)
				}
				if !pkiTopLevelKeyPresence(t, data, "pki") {
					t.Errorf("expected pki key in serialized output, got %s", string(data))
				}

				var nMinus1 hostedClusterSpecNMinus1
				if err := json.Unmarshal(data, &nMinus1); err != nil {
					t.Fatalf("N-1 failed to unmarshal JSON from current version: %v", err)
				}
				if !reflect.DeepEqual(nMinus1, nMinus1Base) {
					t.Errorf("N-1 result mismatch: got %+v, want %+v", nMinus1, nMinus1Base)
				}

				var roundTripped HostedClusterSpec
				if err := json.Unmarshal(data, &roundTripped); err != nil {
					t.Fatalf("failed to unmarshal back into current type: %v", err)
				}
				if !reflect.DeepEqual(roundTripped, current) {
					t.Errorf("round-trip mismatch: got %+v, want %+v", roundTripped, current)
				}
			})
		}
	})

	t.Run("N-1 to N", func(t *testing.T) {
		data, err := json.Marshal(nMinus1Base)
		if err != nil {
			t.Fatalf("failed to marshal N-1 struct: %v", err)
		}
		if pkiTopLevelKeyPresence(t, data, "pki") {
			t.Errorf("expected no pki key in N-1 serialized output, got %s", string(data))
		}

		var current HostedClusterSpec
		if err := json.Unmarshal(data, &current); err != nil {
			t.Fatalf("current version failed to unmarshal JSON from N-1: %v", err)
		}
		if !reflect.DeepEqual(current.PKI, PKIManagementSpec{}) {
			t.Errorf("expected zero PKIManagementSpec for N-1 JSON without pki, got %+v", current.PKI)
		}
		if current.Release.Image != nMinus1Base.Release.Image || current.InfraID != nMinus1Base.InfraID {
			t.Errorf("fields mismatch after N-1 to N unmarshal: got %+v", current)
		}

		remarshaled, err := json.Marshal(current)
		if err != nil {
			t.Fatalf("failed to re-marshal current struct: %v", err)
		}
		if pkiTopLevelKeyPresence(t, remarshaled, "pki") {
			t.Errorf("expected no pki key after N-1 to N round-trip, got %s", string(remarshaled))
		}
	})
}

func TestHostedControlPlaneSpecPKISerializationCompatibility(t *testing.T) {
	base := HostedControlPlaneSpec{
		ReleaseImage: "quay.io/openshift-release-dev/ocp-release:4.19.0-x86_64",
		IssuerURL:    "https://kubernetes.default.svc",
		InfraID:      "i-1234567890abcdef0",
	}
	nMinus1Base := hostedControlPlaneSpecNMinus1{
		ReleaseImage: "quay.io/openshift-release-dev/ocp-release:4.19.0-x86_64",
		IssuerURL:    "https://kubernetes.default.svc",
		InfraID:      "i-1234567890abcdef0",
	}

	pkis := map[string]PKIManagementSpec{
		"managed with defaults":      {ManagementType: ManagedPKI},
		"unmanaged with marker":      {ManagementType: UnmanagedPKI, Unmanaged: &UnmanagedPKISpec{}},
		"managed with configuration": {ManagementType: ManagedPKI, Managed: ManagedPKISpec{Configuration: pkiRSADefaultsPKISpec()}},
	}

	t.Run("N to N-1", func(t *testing.T) {
		t.Run("When pki is omitted it should not serialize the key and N-1 should read the same spec", func(t *testing.T) {
			data, err := json.Marshal(base)
			if err != nil {
				t.Fatalf("failed to marshal HostedControlPlaneSpec: %v", err)
			}
			if pkiTopLevelKeyPresence(t, data, "pki") {
				t.Errorf("expected no pki key in serialized output, got %s", string(data))
			}

			var nMinus1 hostedControlPlaneSpecNMinus1
			if err := json.Unmarshal(data, &nMinus1); err != nil {
				t.Fatalf("N-1 failed to unmarshal JSON from current version: %v", err)
			}
			if !reflect.DeepEqual(nMinus1, nMinus1Base) {
				t.Errorf("N-1 result mismatch: got %+v, want %+v", nMinus1, nMinus1Base)
			}
		})

		for name, pki := range pkis {
			t.Run("When pki is "+name+" it should be ignored by N-1 and the other fields kept", func(t *testing.T) {
				current := base
				current.PKI = pki
				data, err := json.Marshal(current)
				if err != nil {
					t.Fatalf("failed to marshal HostedControlPlaneSpec: %v", err)
				}
				if !pkiTopLevelKeyPresence(t, data, "pki") {
					t.Errorf("expected pki key in serialized output, got %s", string(data))
				}

				var nMinus1 hostedControlPlaneSpecNMinus1
				if err := json.Unmarshal(data, &nMinus1); err != nil {
					t.Fatalf("N-1 failed to unmarshal JSON from current version: %v", err)
				}
				if !reflect.DeepEqual(nMinus1, nMinus1Base) {
					t.Errorf("N-1 result mismatch: got %+v, want %+v", nMinus1, nMinus1Base)
				}

				var roundTripped HostedControlPlaneSpec
				if err := json.Unmarshal(data, &roundTripped); err != nil {
					t.Fatalf("failed to unmarshal back into current type: %v", err)
				}
				if !reflect.DeepEqual(roundTripped, current) {
					t.Errorf("round-trip mismatch: got %+v, want %+v", roundTripped, current)
				}
			})
		}
	})

	t.Run("N-1 to N", func(t *testing.T) {
		data, err := json.Marshal(nMinus1Base)
		if err != nil {
			t.Fatalf("failed to marshal N-1 struct: %v", err)
		}
		if pkiTopLevelKeyPresence(t, data, "pki") {
			t.Errorf("expected no pki key in N-1 serialized output, got %s", string(data))
		}

		var current HostedControlPlaneSpec
		if err := json.Unmarshal(data, &current); err != nil {
			t.Fatalf("current version failed to unmarshal JSON from N-1: %v", err)
		}
		if !reflect.DeepEqual(current.PKI, PKIManagementSpec{}) {
			t.Errorf("expected zero PKIManagementSpec for N-1 JSON without pki, got %+v", current.PKI)
		}
		if current.ReleaseImage != nMinus1Base.ReleaseImage || current.InfraID != nMinus1Base.InfraID {
			t.Errorf("fields mismatch after N-1 to N unmarshal: got %+v", current)
		}

		remarshaled, err := json.Marshal(current)
		if err != nil {
			t.Fatalf("failed to re-marshal current struct: %v", err)
		}
		if pkiTopLevelKeyPresence(t, remarshaled, "pki") {
			t.Errorf("expected no pki key after N-1 to N round-trip, got %s", string(remarshaled))
		}
	})
}
