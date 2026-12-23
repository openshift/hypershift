package hostedcluster

import (
	"testing"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
)

func TestDefaultInitialPrivateZoneID(t *testing.T) {
	tests := []struct {
		name     string
		hc       *hyperv1.HostedCluster
		expected string
	}{
		{
			name: "When only PrivateZoneID is set, it should copy it to InitialPrivateZoneID",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					DNS: hyperv1.DNSSpec{PrivateZoneID: "zone-a"},
				},
			},
			expected: "zone-a",
		},
		{
			name: "When both fields are set, it should keep InitialPrivateZoneID",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					DNS: hyperv1.DNSSpec{
						PrivateZoneID:        "zone-a",
						InitialPrivateZoneID: "zone-b",
					},
				},
			},
			expected: "zone-b",
		},
		{
			name: "When only InitialPrivateZoneID is set, it should leave it unchanged",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					DNS: hyperv1.DNSSpec{InitialPrivateZoneID: "zone-b"},
				},
			},
			expected: "zone-b",
		},
		{
			name: "When neither field is set, it should leave InitialPrivateZoneID empty",
			hc: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					DNS: hyperv1.DNSSpec{},
				},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			DefaultInitialPrivateZoneID(tc.hc)
			if tc.hc.Spec.DNS.InitialPrivateZoneID != tc.expected {
				t.Errorf("InitialPrivateZoneID = %q, want %q", tc.hc.Spec.DNS.InitialPrivateZoneID, tc.expected)
			}
		})
	}
}
