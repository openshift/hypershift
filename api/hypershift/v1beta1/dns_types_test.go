package v1beta1

import (
	"encoding/json"
	"testing"
)

func TestDNSSpec_RecordedPrivateZoneID(t *testing.T) {
	tests := []struct {
		name     string
		dns      DNSSpec
		expected string
	}{
		{
			name:     "When only PrivateZoneID is set, it should fall back to PrivateZoneID",
			dns:      DNSSpec{PrivateZoneID: "deprecated-zone"},
			expected: "deprecated-zone",
		},
		{
			name: "When InitialPrivateZoneID and PrivateZoneID differ, it should prefer InitialPrivateZoneID",
			dns: DNSSpec{
				PrivateZoneID:        "deprecated-zone",
				InitialPrivateZoneID: "initial-zone",
			},
			expected: "initial-zone",
		},
		{
			name:     "When only InitialPrivateZoneID is set, it should return InitialPrivateZoneID",
			dns:      DNSSpec{InitialPrivateZoneID: "initial-zone"},
			expected: "initial-zone",
		},
		{
			name: "When neither field is set, it should return an empty zone",
			dns:  DNSSpec{},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.dns.RecordedPrivateZoneID(); got != tc.expected {
				t.Errorf("RecordedPrivateZoneID() = %q, want %q", got, tc.expected)
			}
		})
	}
}

// dnsSpecNMinus1 is the DNSSpec shape from before initialPrivateZoneID existed.
type dnsSpecNMinus1 struct {
	BaseDomain       string  `json:"baseDomain"`                 //nolint:kubeapilinter // test-only N-1 compat struct
	BaseDomainPrefix *string `json:"baseDomainPrefix,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct
	PublicZoneID     string  `json:"publicZoneID,omitempty"`     //nolint:kubeapilinter // test-only N-1 compat struct
	PrivateZoneID    string  `json:"privateZoneID,omitempty"`    //nolint:kubeapilinter // test-only N-1 compat struct
}

func TestDNSSpecSerializationCompatibility(t *testing.T) {
	prefix := "cluster"
	tests := []struct {
		name          string
		current       DNSSpec
		expectedJSON  string
		nMinus1Result dnsSpecNMinus1
	}{
		{
			name: "When initialPrivateZoneID is set it should serialize and be ignored by N-1",
			current: DNSSpec{
				BaseDomain:           "example.com",
				BaseDomainPrefix:     &prefix,
				PublicZoneID:         "public-zone",
				PrivateZoneID:        "private-zone",
				InitialPrivateZoneID: "initial-zone",
			},
			expectedJSON: `{"baseDomain":"example.com","baseDomainPrefix":"cluster","publicZoneID":"public-zone","privateZoneID":"private-zone","initialPrivateZoneID":"initial-zone"}`,
			nMinus1Result: dnsSpecNMinus1{
				BaseDomain:       "example.com",
				BaseDomainPrefix: &prefix,
				PublicZoneID:     "public-zone",
				PrivateZoneID:    "private-zone",
			},
		},
		{
			name: "When initialPrivateZoneID is empty it should be omitted from JSON",
			current: DNSSpec{
				BaseDomain:    "example.com",
				PrivateZoneID: "private-zone",
			},
			expectedJSON: `{"baseDomain":"example.com","privateZoneID":"private-zone"}`,
			nMinus1Result: dnsSpecNMinus1{
				BaseDomain:    "example.com",
				PrivateZoneID: "private-zone",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := json.Marshal(tt.current)
			if err != nil {
				t.Fatalf("failed to marshal current struct: %v", err)
			}
			if string(data) != tt.expectedJSON {
				t.Errorf("unexpected JSON output: got %s, want %s", data, tt.expectedJSON)
			}

			var nMinus1 dnsSpecNMinus1
			if err := json.Unmarshal(data, &nMinus1); err != nil {
				t.Fatalf("N-1 failed to unmarshal JSON from N: %v", err)
			}
			if nMinus1.BaseDomain != tt.nMinus1Result.BaseDomain ||
				nMinus1.PublicZoneID != tt.nMinus1Result.PublicZoneID ||
				nMinus1.PrivateZoneID != tt.nMinus1Result.PrivateZoneID {
				t.Errorf("unexpected N-1 result: got %+v, want %+v", nMinus1, tt.nMinus1Result)
			}
			if (nMinus1.BaseDomainPrefix == nil) != (tt.nMinus1Result.BaseDomainPrefix == nil) {
				t.Errorf("unexpected N-1 baseDomainPrefix presence: got %v, want %v", nMinus1.BaseDomainPrefix, tt.nMinus1Result.BaseDomainPrefix)
			}
			if nMinus1.BaseDomainPrefix != nil && *nMinus1.BaseDomainPrefix != *tt.nMinus1Result.BaseDomainPrefix {
				t.Errorf("unexpected N-1 baseDomainPrefix: got %q, want %q", *nMinus1.BaseDomainPrefix, *tt.nMinus1Result.BaseDomainPrefix)
			}

			nMinus1JSON, err := json.Marshal(tt.nMinus1Result)
			if err != nil {
				t.Fatalf("failed to marshal N-1 struct: %v", err)
			}
			var back DNSSpec
			if err := json.Unmarshal(nMinus1JSON, &back); err != nil {
				t.Fatalf("N failed to unmarshal JSON from N-1: %v", err)
			}
			if back.InitialPrivateZoneID != "" {
				t.Errorf("expected initialPrivateZoneID to be empty after N-1 round-trip, got %q", back.InitialPrivateZoneID)
			}
			if back.PrivateZoneID != tt.current.PrivateZoneID || back.BaseDomain != tt.current.BaseDomain || back.PublicZoneID != tt.current.PublicZoneID {
				t.Errorf("sibling DNS fields changed after N-1 round-trip: got %+v", back)
			}
		})
	}
}
