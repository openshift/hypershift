package v1beta1

import (
	"encoding/json"
	"reflect"
	"testing"

	hyperconfigv1alpha1 "github.com/openshift/hypershift/api/openshift/config/v1alpha1"

	configv1 "github.com/openshift/api/config/v1"
)

// clusterConfigurationNMinus1 is the N-1 version of ClusterConfiguration, before
// the pki field was added. It is used to verify that JSON produced by the
// current type can be deserialized by the previous version of the code, and
// vice versa.
type clusterConfigurationNMinus1 struct {
	// apiServer is the N-1 apiServer field.
	// +optional
	APIServer *configv1.APIServerSpec `json:"apiServer,omitempty"`
	// authentication is the N-1 authentication field.
	// +optional
	Authentication *configv1.AuthenticationSpec `json:"authentication,omitempty"`
	// featureGate is the N-1 featureGate field.
	// +optional
	FeatureGate *configv1.FeatureGateSpec `json:"featureGate,omitempty"`
	// image is the N-1 image field.
	// +optional
	Image *configv1.ImageSpec `json:"image,omitempty"`
	// ingress is the N-1 ingress field.
	// +optional
	Ingress *configv1.IngressSpec `json:"ingress,omitempty"`
	// network is the N-1 network field.
	// +optional
	Network *configv1.NetworkSpec `json:"network,omitempty"`
	// oauth is the N-1 oauth field.
	// +optional
	OAuth *configv1.OAuthSpec `json:"oauth,omitempty"`
	// operatorhub is the N-1 operatorhub field.
	// +optional
	OperatorHub *configv1.OperatorHubSpec `json:"operatorhub,omitempty"`
	// scheduler is the N-1 scheduler field.
	// +optional
	Scheduler *configv1.SchedulerSpec `json:"scheduler,omitempty"`
	// proxy is the N-1 proxy field.
	// +optional
	Proxy *configv1.ProxySpec `json:"proxy,omitempty"`
}

func TestClusterConfigurationSerializationCompatibility(t *testing.T) {
	const (
		proxyJSON = `"proxy":{"httpProxy":"http://proxy.example.com:3128","trustedCA":{"name":""}}`
		pkiJSON   = `"pki":{"certificates":{"defaults":{"key":{"algorithm":"RSA","rsa":{"keySize":4096}}}}}`
	)
	proxy := func() *configv1.ProxySpec {
		return &configv1.ProxySpec{HTTPProxy: "http://proxy.example.com:3128"}
	}
	pki := func() *hyperconfigv1alpha1.PKISpec {
		return &hyperconfigv1alpha1.PKISpec{
			Certificates: hyperconfigv1alpha1.PKICertificatePolicy{
				Defaults: hyperconfigv1alpha1.PKIDefaultCertificateConfig{
					Key: hyperconfigv1alpha1.PKIKeyConfig{
						Algorithm: hyperconfigv1alpha1.PKIKeyAlgorithmRSA,
						RSA:       hyperconfigv1alpha1.PKIRSAKeyConfig{KeySize: 4096},
					},
				},
			},
		}
	}

	t.Run("N to N-1", func(t *testing.T) {
		tests := []struct {
			name string
			// current is the N (current) version of the struct
			current ClusterConfiguration
			// expectedJSON is the expected JSON output from marshalling current
			expectedJSON string
			// nMinus1Result is the expected result when unmarshalling into the N-1 struct
			nMinus1Result clusterConfigurationNMinus1
		}{
			{
				name:          "When pki is nil, it should be omitted and N-1 should read the same configuration",
				current:       ClusterConfiguration{Proxy: proxy()},
				expectedJSON:  `{` + proxyJSON + `}`,
				nMinus1Result: clusterConfigurationNMinus1{Proxy: proxy()},
			},
			{
				name:          "When the configuration is empty, it should serialize as an empty object",
				current:       ClusterConfiguration{},
				expectedJSON:  `{}`,
				nMinus1Result: clusterConfigurationNMinus1{},
			},
			{
				name:          "When pki is set, it should be ignored by N-1 and the other fields should be kept",
				current:       ClusterConfiguration{Proxy: proxy(), PKI: pki()},
				expectedJSON:  `{` + proxyJSON + `,` + pkiJSON + `}`,
				nMinus1Result: clusterConfigurationNMinus1{Proxy: proxy()},
			},
			{
				name:          "When pki is an empty object, it should be serialized and ignored by N-1",
				current:       ClusterConfiguration{PKI: &hyperconfigv1alpha1.PKISpec{}},
				expectedJSON:  `{"pki":{}}`,
				nMinus1Result: clusterConfigurationNMinus1{},
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				data, err := json.Marshal(tt.current)
				if err != nil {
					t.Fatalf("failed to marshal current struct: %v", err)
				}
				if string(data) != tt.expectedJSON {
					t.Errorf("unexpected JSON output: got %s, want %s", string(data), tt.expectedJSON)
				}

				var nMinus1 clusterConfigurationNMinus1
				if err := json.Unmarshal(data, &nMinus1); err != nil {
					t.Fatalf("N-1 failed to unmarshal JSON from current version: %v", err)
				}
				if !reflect.DeepEqual(nMinus1, tt.nMinus1Result) {
					t.Errorf("N-1 result mismatch: got %+v, want %+v", nMinus1, tt.nMinus1Result)
				}

				var roundTripped ClusterConfiguration
				if err := json.Unmarshal(data, &roundTripped); err != nil {
					t.Fatalf("failed to unmarshal JSON back into current struct: %v", err)
				}
				if !reflect.DeepEqual(roundTripped, tt.current) {
					t.Errorf("round-trip mismatch: got %+v, want %+v", roundTripped, tt.current)
				}
			})
		}
	})

	t.Run("N-1 to N", func(t *testing.T) {
		tests := []struct {
			name string
			// nMinus1 is the N-1 version of the struct
			nMinus1 clusterConfigurationNMinus1
			// expectedJSON is the expected JSON output from marshalling nMinus1
			expectedJSON string
			// currentResult is the expected result when unmarshalling into the current struct
			currentResult ClusterConfiguration
		}{
			{
				name:          "When N-1 wrote a configuration, it should be read with a nil pki",
				nMinus1:       clusterConfigurationNMinus1{Proxy: proxy()},
				expectedJSON:  `{` + proxyJSON + `}`,
				currentResult: ClusterConfiguration{Proxy: proxy()},
			},
			{
				name:          "When N-1 wrote an empty configuration, it should be read as an empty configuration",
				nMinus1:       clusterConfigurationNMinus1{},
				expectedJSON:  `{}`,
				currentResult: ClusterConfiguration{},
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				data, err := json.Marshal(tt.nMinus1)
				if err != nil {
					t.Fatalf("failed to marshal N-1 struct: %v", err)
				}
				if string(data) != tt.expectedJSON {
					t.Errorf("unexpected JSON output: got %s, want %s", string(data), tt.expectedJSON)
				}

				var current ClusterConfiguration
				if err := json.Unmarshal(data, &current); err != nil {
					t.Fatalf("current version failed to unmarshal JSON from N-1: %v", err)
				}
				if !reflect.DeepEqual(current, tt.currentResult) {
					t.Errorf("current result mismatch: got %+v, want %+v", current, tt.currentResult)
				}
			})
		}
	})
}
