package globalconfig

import (
	"fmt"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	configv1 "github.com/openshift/api/config/v1"

	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestReconcileDNSConfig(t *testing.T) {
	fakeHCPName := "cluster"
	fakeBaseDomain := "example.com"
	fakeBaseDomainPrefix := "fake-prefix"
	fakePublicZoneID := "publiczone1"
	fakePrivateZoneID := "privatezone1"
	testsCases := []struct {
		name              string
		inputHCP          *hyperv1.HostedControlPlane
		inputDNSConfig    *configv1.DNS
		expectedDNSConfig *configv1.DNS
	}{
		{
			name:           "when DNS parameters specified on the HostedControlPlane then they are copied to the DNS object",
			inputDNSConfig: DNSConfig(),
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: v1.ObjectMeta{
					Name: fakeHCPName,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					DNS: hyperv1.DNSSpec{
						BaseDomain:    fakeBaseDomain,
						PrivateZoneID: fakePrivateZoneID,
						PublicZoneID:  fakePublicZoneID,
					},
				},
			},
			expectedDNSConfig: &configv1.DNS{
				ObjectMeta: v1.ObjectMeta{
					Name: "cluster",
				},
				Spec: configv1.DNSSpec{
					BaseDomain: fmt.Sprintf("%s.%s", fakeHCPName, fakeBaseDomain),
					PublicZone: &configv1.DNSZone{
						ID: fakePublicZoneID,
					},
					PrivateZone: &configv1.DNSZone{
						ID: fakePrivateZoneID,
					},
				},
			},
		},
		{
			name:           "when IBM Cloud platform is used then the base domain is set to the value on the HostedControlPlane",
			inputDNSConfig: DNSConfig(),
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: v1.ObjectMeta{
					Name: fakeHCPName,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					DNS: hyperv1.DNSSpec{
						BaseDomain: fakeBaseDomain,
					},
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.IBMCloudPlatform,
					},
				},
			},
			expectedDNSConfig: &configv1.DNS{
				ObjectMeta: v1.ObjectMeta{
					Name: "cluster",
				},
				Spec: configv1.DNSSpec{
					BaseDomain: fakeBaseDomain,
				},
			},
		},
		{
			name:           "when DNS BaseDomainPrefix is specified on the HostedControlPlane then, it will be used on the DNS object instead of the hcp Name",
			inputDNSConfig: DNSConfig(),
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: v1.ObjectMeta{
					Name: fakeHCPName,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					DNS: hyperv1.DNSSpec{
						BaseDomain:       fakeBaseDomain,
						BaseDomainPrefix: &fakeBaseDomainPrefix,
					},
				},
			},
			expectedDNSConfig: &configv1.DNS{
				ObjectMeta: v1.ObjectMeta{
					Name: "cluster",
				},
				Spec: configv1.DNSSpec{
					BaseDomain: fmt.Sprintf("%s.%s", fakeBaseDomainPrefix, fakeBaseDomain),
				},
			},
		},
		{
			name:           "when DNS BaseDomainPrefix is set to empty string on the HostedControlPlane then, DNS config BaseDomain will not prepended with any prefix",
			inputDNSConfig: DNSConfig(),
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: v1.ObjectMeta{
					Name: fakeHCPName,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					DNS: hyperv1.DNSSpec{
						BaseDomain:       fakeBaseDomain,
						BaseDomainPrefix: new(string),
					},
				},
			},
			expectedDNSConfig: &configv1.DNS{
				ObjectMeta: v1.ObjectMeta{
					Name: "cluster",
				},
				Spec: configv1.DNSSpec{
					BaseDomain: fakeBaseDomain,
				},
			},
		},
		{
			name:           "When Azure platform topology is Private, it should include both zones",
			inputDNSConfig: DNSConfig(),
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: v1.ObjectMeta{
					Name: fakeHCPName,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					DNS: hyperv1.DNSSpec{
						BaseDomain:    fakeBaseDomain,
						PublicZoneID:  fakePublicZoneID,
						PrivateZoneID: fakePrivateZoneID,
					},
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AzurePlatform,
						Azure: &hyperv1.AzurePlatformSpec{
							Topology: hyperv1.AzureTopologyPrivate,
						},
					},
				},
			},
			expectedDNSConfig: &configv1.DNS{
				ObjectMeta: v1.ObjectMeta{
					Name: "cluster",
				},
				Spec: configv1.DNSSpec{
					BaseDomain: fmt.Sprintf("%s.%s", fakeHCPName, fakeBaseDomain),
					PublicZone: &configv1.DNSZone{
						ID: fakePublicZoneID,
					},
					PrivateZone: &configv1.DNSZone{
						ID: fakePrivateZoneID,
					},
				},
			},
		},
		{
			name:           "When AWS SharedVPC is configured, it should set PrivateZoneIAMRole",
			inputDNSConfig: DNSConfig(),
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: v1.ObjectMeta{
					Name: fakeHCPName,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					DNS: hyperv1.DNSSpec{
						BaseDomain:    fakeBaseDomain,
						PublicZoneID:  fakePublicZoneID,
						PrivateZoneID: fakePrivateZoneID,
					},
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSPlatformSpec{
							SharedVPC: &hyperv1.AWSSharedVPC{
								RolesRef: hyperv1.AWSSharedVPCRolesRef{
									IngressARN: "arn:aws:iam::123456789012:role/ingress-role",
								},
							},
						},
					},
				},
			},
			expectedDNSConfig: &configv1.DNS{
				ObjectMeta: v1.ObjectMeta{
					Name: "cluster",
				},
				Spec: configv1.DNSSpec{
					BaseDomain: fmt.Sprintf("%s.%s", fakeHCPName, fakeBaseDomain),
					PublicZone: &configv1.DNSZone{
						ID: fakePublicZoneID,
					},
					PrivateZone: &configv1.DNSZone{
						ID: fakePrivateZoneID,
					},
					Platform: configv1.DNSPlatformSpec{
						Type: configv1.AWSPlatformType,
						AWS: &configv1.AWSDNSSpec{
							PrivateZoneIAMRole: "arn:aws:iam::123456789012:role/ingress-role",
						},
					},
				},
			},
		},
		{
			name:           "when managed ingress DNS is active, zones are overridden with ingress zone IDs from HCP status",
			inputDNSConfig: DNSConfig(),
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: v1.ObjectMeta{
					Name: fakeHCPName,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					DNS: hyperv1.DNSSpec{
						BaseDomain:    fakeBaseDomain,
						PublicZoneID:  fakePublicZoneID,
						PrivateZoneID: fakePrivateZoneID,
					},
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSPlatformSpec{
							ManagedDNS: hyperv1.AWSManagedDNSSpec{IngressDomainPrefix: "in"},
						},
					},
				},
				Status: hyperv1.HostedControlPlaneStatus{
					Platform: &hyperv1.PlatformStatus{
						AWS: &hyperv1.AWSPlatformStatus{
							DNSZones: []hyperv1.AWSDNSZoneStatus{
								{ZoneID: "Z-INGRESS-PUB", ZoneType: hyperv1.PublicIngressZone, Name: "in.cluster.example.com"},
								{ZoneID: "Z-INGRESS-PRIV", ZoneType: hyperv1.PrivateIngressZone, Name: "in.cluster.example.com"},
							},
						},
					},
				},
			},
			expectedDNSConfig: &configv1.DNS{
				ObjectMeta: v1.ObjectMeta{
					Name: "cluster",
				},
				Spec: configv1.DNSSpec{
					BaseDomain: fmt.Sprintf("%s.%s", fakeHCPName, fakeBaseDomain),
					PublicZone: &configv1.DNSZone{
						ID: "Z-INGRESS-PUB",
					},
					PrivateZone: &configv1.DNSZone{
						ID: "Z-INGRESS-PRIV",
					},
				},
			},
		},
		{
			name:           "when managed ingress DNS is active but HCP status has no zones, HC-level zones are preserved",
			inputDNSConfig: DNSConfig(),
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: v1.ObjectMeta{
					Name: fakeHCPName,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					DNS: hyperv1.DNSSpec{
						BaseDomain:    fakeBaseDomain,
						PublicZoneID:  fakePublicZoneID,
						PrivateZoneID: fakePrivateZoneID,
					},
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSPlatformSpec{
							ManagedDNS: hyperv1.AWSManagedDNSSpec{IngressDomainPrefix: "in"},
						},
					},
				},
			},
			expectedDNSConfig: &configv1.DNS{
				ObjectMeta: v1.ObjectMeta{
					Name: "cluster",
				},
				Spec: configv1.DNSSpec{
					BaseDomain: fmt.Sprintf("%s.%s", fakeHCPName, fakeBaseDomain),
					PublicZone: &configv1.DNSZone{
						ID: fakePublicZoneID,
					},
					PrivateZone: &configv1.DNSZone{
						ID: fakePrivateZoneID,
					},
				},
			},
		},
		{
			name:           "When GCP platform is used, ingress zone IDs are derived from the raw base domain",
			inputDNSConfig: DNSConfig(),
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: v1.ObjectMeta{
					Name: fakeHCPName,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					DNS: hyperv1.DNSSpec{
						BaseDomain: fakeBaseDomain,
					},
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.GCPPlatform,
					},
				},
			},
			expectedDNSConfig: &configv1.DNS{
				ObjectMeta: v1.ObjectMeta{
					Name: "cluster",
				},
				Spec: configv1.DNSSpec{
					BaseDomain: fmt.Sprintf("%s.%s", fakeHCPName, fakeBaseDomain),
					PublicZone: &configv1.DNSZone{
						ID: "example-com-public",
					},
					PrivateZone: &configv1.DNSZone{
						ID: "example-com-private",
					},
				},
			},
		},
		{
			name:           "When GCP platform has explicit zone IDs, they are preserved and not overwritten by derived names",
			inputDNSConfig: DNSConfig(),
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: v1.ObjectMeta{
					Name: fakeHCPName,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					DNS: hyperv1.DNSSpec{
						BaseDomain:    fakeBaseDomain,
						PublicZoneID:  "custom-public-zone",
						PrivateZoneID: "custom-private-zone",
					},
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.GCPPlatform,
					},
				},
			},
			expectedDNSConfig: &configv1.DNS{
				ObjectMeta: v1.ObjectMeta{
					Name: "cluster",
				},
				Spec: configv1.DNSSpec{
					BaseDomain: fmt.Sprintf("%s.%s", fakeHCPName, fakeBaseDomain),
					PublicZone: &configv1.DNSZone{
						ID: "custom-public-zone",
					},
					PrivateZone: &configv1.DNSZone{
						ID: "custom-private-zone",
					},
				},
			},
		},
		{
			name:           "When InitialPrivateZoneID and PrivateZoneID differ, it should prefer InitialPrivateZoneID",
			inputDNSConfig: DNSConfig(),
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: v1.ObjectMeta{
					Name: fakeHCPName,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					DNS: hyperv1.DNSSpec{
						BaseDomain:           fakeBaseDomain,
						PublicZoneID:         fakePublicZoneID,
						PrivateZoneID:        "deprecated-zone",
						InitialPrivateZoneID: "initial-zone",
					},
				},
			},
			expectedDNSConfig: &configv1.DNS{
				ObjectMeta: v1.ObjectMeta{
					Name: "cluster",
				},
				Spec: configv1.DNSSpec{
					BaseDomain: fmt.Sprintf("%s.%s", fakeHCPName, fakeBaseDomain),
					PublicZone: &configv1.DNSZone{
						ID: fakePublicZoneID,
					},
					PrivateZone: &configv1.DNSZone{
						ID: "initial-zone",
					},
				},
			},
		},
		{
			name: "When only InitialPrivateZoneID is set and the guest zone already differs, it should keep the existing guest zone",
			inputDNSConfig: func() *configv1.DNS {
				d := DNSConfig()
				d.Spec.PrivateZone = &configv1.DNSZone{ID: "existing-different-zone"}
				return d
			}(),
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: v1.ObjectMeta{
					Name: fakeHCPName,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					DNS: hyperv1.DNSSpec{
						BaseDomain:           fakeBaseDomain,
						InitialPrivateZoneID: "original-zone",
					},
				},
			},
			expectedDNSConfig: &configv1.DNS{
				ObjectMeta: v1.ObjectMeta{
					Name: "cluster",
				},
				Spec: configv1.DNSSpec{
					BaseDomain: fmt.Sprintf("%s.%s", fakeHCPName, fakeBaseDomain),
					PrivateZone: &configv1.DNSZone{
						ID: "existing-different-zone",
					},
				},
			},
		},
		{
			name:           "When only PrivateZoneID is set, it should fall back to PrivateZoneID",
			inputDNSConfig: DNSConfig(),
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: v1.ObjectMeta{
					Name: fakeHCPName,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					DNS: hyperv1.DNSSpec{
						BaseDomain:    fakeBaseDomain,
						PrivateZoneID: fakePrivateZoneID,
					},
				},
			},
			expectedDNSConfig: &configv1.DNS{
				ObjectMeta: v1.ObjectMeta{
					Name: "cluster",
				},
				Spec: configv1.DNSSpec{
					BaseDomain: fmt.Sprintf("%s.%s", fakeHCPName, fakeBaseDomain),
					PrivateZone: &configv1.DNSZone{
						ID: fakePrivateZoneID,
					},
				},
			},
		},
		{
			name:           "When GCP platform has only InitialPrivateZoneID, it should preserve that zone",
			inputDNSConfig: DNSConfig(),
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: v1.ObjectMeta{
					Name: fakeHCPName,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					DNS: hyperv1.DNSSpec{
						BaseDomain:           fakeBaseDomain,
						InitialPrivateZoneID: "custom-private-zone",
					},
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.GCPPlatform,
					},
				},
			},
			expectedDNSConfig: &configv1.DNS{
				ObjectMeta: v1.ObjectMeta{
					Name: "cluster",
				},
				Spec: configv1.DNSSpec{
					BaseDomain: fmt.Sprintf("%s.%s", fakeHCPName, fakeBaseDomain),
					PublicZone: &configv1.DNSZone{
						ID: "example-com-public",
					},
					PrivateZone: &configv1.DNSZone{
						ID: "custom-private-zone",
					},
				},
			},
		},
		{
			name:           "When managed ingress DNS is active, it should override InitialPrivateZoneID with the ingress zone",
			inputDNSConfig: DNSConfig(),
			inputHCP: &hyperv1.HostedControlPlane{
				ObjectMeta: v1.ObjectMeta{
					Name: fakeHCPName,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					DNS: hyperv1.DNSSpec{
						BaseDomain:           fakeBaseDomain,
						PublicZoneID:         fakePublicZoneID,
						PrivateZoneID:        fakePrivateZoneID,
						InitialPrivateZoneID: "initial-zone",
					},
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSPlatformSpec{
							ManagedDNS: hyperv1.AWSManagedDNSSpec{IngressDomainPrefix: "in"},
						},
					},
				},
				Status: hyperv1.HostedControlPlaneStatus{
					Platform: &hyperv1.PlatformStatus{
						AWS: &hyperv1.AWSPlatformStatus{
							DNSZones: []hyperv1.AWSDNSZoneStatus{
								{ZoneID: "Z-INGRESS-PUB", ZoneType: hyperv1.PublicIngressZone, Name: "in.cluster.example.com"},
								{ZoneID: "Z-INGRESS-PRIV", ZoneType: hyperv1.PrivateIngressZone, Name: "in.cluster.example.com"},
							},
						},
					},
				},
			},
			expectedDNSConfig: &configv1.DNS{
				ObjectMeta: v1.ObjectMeta{
					Name: "cluster",
				},
				Spec: configv1.DNSSpec{
					BaseDomain: fmt.Sprintf("%s.%s", fakeHCPName, fakeBaseDomain),
					PublicZone: &configv1.DNSZone{
						ID: "Z-INGRESS-PUB",
					},
					PrivateZone: &configv1.DNSZone{
						ID: "Z-INGRESS-PRIV",
					},
				},
			},
		},
	}
	for _, tc := range testsCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ReconcileDNSConfig(tc.inputDNSConfig, tc.inputHCP)
			g.Expect(tc.expectedDNSConfig).To(BeEquivalentTo(tc.inputDNSConfig))
		})
	}
}
