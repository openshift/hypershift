package azureutil

import (
	"reflect"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/config"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

func TestGetSubnetNameFromSubnetID(t *testing.T) {
	tests := []struct {
		testCaseName       string
		subnetID           string
		expectedSubnetName string
		expectedErr        bool
	}{
		{
			testCaseName:       "empty subnet ID",
			subnetID:           "",
			expectedSubnetName: "",
			expectedErr:        true,
		},
		{
			testCaseName:       "improperly formed subnet ID",
			subnetID:           "/subscriptions/mySubscriptionID/resourceGroups/myResourceGroupName/providers/Microsoft.Network/virtualNetworks/myVnetName/subnets",
			expectedSubnetName: "",
			expectedErr:        true,
		},
		{
			testCaseName:       "properly formed subnet ID",
			subnetID:           "/subscriptions/mySubscriptionID/resourceGroups/myResourceGroupName/providers/Microsoft.Network/virtualNetworks/myVnetName/subnets/mySubnetName",
			expectedSubnetName: "mySubnetName",
			expectedErr:        false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.testCaseName, func(t *testing.T) {
			g := NewGomegaWithT(t)
			subnetID, err := GetSubnetNameFromSubnetID(tc.subnetID)
			if tc.expectedErr {
				g.Expect(err).To(Not(BeNil()))
				g.Expect(err).To(HaveOccurred(), "invalid subnet ID format: "+tc.subnetID)
			} else {
				g.Expect(err).To(BeNil())
				g.Expect(subnetID).To(Equal(tc.expectedSubnetName))
			}
		})
	}
}

func TestGetNetworkSecurityGroupNameFromNetworkSecurityGroupID(t *testing.T) {
	tests := []struct {
		testCaseName    string
		nsgID           string
		expectedNSGName string
		expectedNSGRG   string
		expectedErr     bool
	}{
		{
			testCaseName:    "empty NSG ID",
			nsgID:           "",
			expectedNSGName: "",
			expectedNSGRG:   "",
			expectedErr:     true,
		},
		{
			testCaseName:    "improperly formed nsg ID",
			nsgID:           "/subscriptions/mySubscriptionID/resourceGroups/myResourceGroupName/providers/Microsoft.Network/networkSecurityGroups",
			expectedNSGName: "",
			expectedNSGRG:   "",
			expectedErr:     true,
		},
		{
			testCaseName:    "properly formed nsg ID",
			nsgID:           "/subscriptions/mySubscriptionID/resourceGroups/myResourceGroupName/providers/Microsoft.Network/networkSecurityGroups/myNSGName",
			expectedNSGName: "myNSGName",
			expectedNSGRG:   "myResourceGroupName",
			expectedErr:     false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.testCaseName, func(t *testing.T) {
			g := NewGomegaWithT(t)
			nsgName, nsgRG, err := GetNameAndResourceGroupFromNetworkSecurityGroupID(tc.nsgID)
			if tc.expectedErr {
				g.Expect(err).To(Not(BeNil()))
				g.Expect(err).To(HaveOccurred(), "invalid nsg ID format: "+tc.nsgID)
			} else {
				g.Expect(err).To(BeNil())
				g.Expect(nsgName).To(Equal(tc.expectedNSGName))
				g.Expect(nsgRG).To(Equal(tc.expectedNSGRG))
			}
		})
	}
}

func TestGetVnetNameAndResourceGroupFromVnetID(t *testing.T) {
	tests := []struct {
		testCaseName     string
		vnetID           string
		expectedVnetName string
		expectedVnetRG   string
		expectedErr      bool
	}{
		{
			testCaseName:     "empty VNET ID",
			vnetID:           "",
			expectedVnetName: "",
			expectedVnetRG:   "",
			expectedErr:      true,
		},
		{
			testCaseName:     "improperly formed VNET ID",
			vnetID:           "/subscriptions/mySubscriptionID/resourceGroups/myResourceGroupName/providers/Microsoft.Network/virtualNetworks/",
			expectedVnetName: "",
			expectedVnetRG:   "",
			expectedErr:      true,
		},
		{
			testCaseName:     "properly formed VNET ID",
			vnetID:           "/subscriptions/mySubscriptionID/resourceGroups/myResourceGroupName/providers/Microsoft.Network/virtualNetworks/myVnetName",
			expectedVnetName: "myVnetName",
			expectedVnetRG:   "myResourceGroupName",
			expectedErr:      false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.testCaseName, func(t *testing.T) {
			g := NewGomegaWithT(t)
			vnetName, vnetRG, err := GetVnetNameAndResourceGroupFromVnetID(tc.vnetID)
			if tc.expectedErr {
				g.Expect(err).To(Not(BeNil()))
				g.Expect(err).To(HaveOccurred(), "invalid VNET ID format: "+tc.vnetID)
			} else {
				g.Expect(err).To(BeNil())
				g.Expect(vnetName).To(Equal(tc.expectedVnetName))
				g.Expect(vnetRG).To(Equal(tc.expectedVnetRG))
			}
		})
	}
}

func TestIsAroHCP(t *testing.T) {
	testCases := []struct {
		name          string
		envVarValue   string
		expectedValue bool
	}{
		{
			name:          "Sets the managed service env var to hyperv1.AroHCP so the function should return true",
			envVarValue:   hyperv1.AroHCP,
			expectedValue: true,
		},
		{
			name:          "Sets the managed service env var to nothing so the function should return false",
			envVarValue:   "",
			expectedValue: false,
		},
		{
			name:          "Sets the managed service env var to 'asdf' so the function should return false",
			envVarValue:   "asdf",
			expectedValue: false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			t.Setenv("MANAGED_SERVICE", tc.envVarValue)
			isAroHcp := IsAroHCP()
			g.Expect(isAroHcp).To(Equal(tc.expectedValue))
		})
	}
}

func TestIsPrivateKeyVault(t *testing.T) {
	tests := []struct {
		name     string
		hcp      *hyperv1.HostedControlPlane
		expected bool
	}{
		{
			name: "When KeyVaultAccess is Private it should return true",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					SecretEncryption: &hyperv1.SecretEncryptionSpec{
						KMS: &hyperv1.KMSSpec{
							Azure: &hyperv1.AzureKMSSpec{
								KeyVaultAccess: hyperv1.AzureKeyVaultPrivate,
							},
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "When KeyVaultAccess is Public it should return false",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					SecretEncryption: &hyperv1.SecretEncryptionSpec{
						KMS: &hyperv1.KMSSpec{
							Azure: &hyperv1.AzureKMSSpec{
								KeyVaultAccess: hyperv1.AzureKeyVaultPublic,
							},
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "When KeyVaultAccess is empty it should return false",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					SecretEncryption: &hyperv1.SecretEncryptionSpec{
						KMS: &hyperv1.KMSSpec{
							Azure: &hyperv1.AzureKMSSpec{},
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "When SecretEncryption is nil it should return false",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{},
			},
			expected: false,
		},
		{
			name: "When KMS is nil it should return false",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					SecretEncryption: &hyperv1.SecretEncryptionSpec{},
				},
			},
			expected: false,
		},
		{
			name: "When Azure KMS is nil it should return false",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					SecretEncryption: &hyperv1.SecretEncryptionSpec{
						KMS: &hyperv1.KMSSpec{},
					},
				},
			},
			expected: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			g.Expect(IsPrivateKeyVault(tc.hcp)).To(Equal(tc.expected))
		})
	}
}

func TestCreateEnvVarsForAzureManagedIdentity(t *testing.T) {
	type args struct {
		azureCredentialsFilepath string
	}
	tests := []struct {
		name string
		args args
		want []corev1.EnvVar
	}{
		{
			name: "returns a slice of environment variables with the azure creds",
			args: args{
				azureCredentialsFilepath: "my-credentials-file",
			},
			want: []corev1.EnvVar{
				{
					Name:  config.ManagedAzureCredentialsFilePath,
					Value: config.ManagedAzureCertificatePath + "my-credentials-file",
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CreateEnvVarsForAzureManagedIdentity(tt.args.azureCredentialsFilepath); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("CreateEnvVarsForAzureManagedIdentity() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCreateVolumeMountForAzureSecretStoreProviderClass(t *testing.T) {
	tests := []struct {
		name                  string
		secretStoreVolumeName string
		want                  corev1.VolumeMount
	}{
		{
			name:                  "return a volume mount for a secret store provider",
			secretStoreVolumeName: "my-secret-store",
			want: corev1.VolumeMount{
				Name:      "my-secret-store",
				MountPath: config.ManagedAzureCertificateMountPath,
				ReadOnly:  true,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CreateVolumeMountForAzureSecretStoreProviderClass(tt.secretStoreVolumeName); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("CreateVolumeMountForAzureSecretStoreProviderClass() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCreateVolumeForAzureSecretStoreProviderClass(t *testing.T) {
	tests := []struct {
		name                    string
		secretStoreVolumeName   string
		secretProviderClassName string
		want                    corev1.Volume
	}{
		{
			name:                    "return a volume for a secret store provider",
			secretStoreVolumeName:   "my-secret-store",
			secretProviderClassName: "my-secret-provider-class",
			want: corev1.Volume{
				Name: "my-secret-store",
				VolumeSource: corev1.VolumeSource{
					CSI: &corev1.CSIVolumeSource{
						Driver:   config.ManagedAzureSecretsStoreCSIDriver,
						ReadOnly: ptr.To(true),
						VolumeAttributes: map[string]string{
							config.ManagedAzureSecretProviderClass: "my-secret-provider-class",
						},
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CreateVolumeForAzureSecretStoreProviderClass(tt.secretStoreVolumeName, tt.secretProviderClassName); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("CreateVolumeForAzureSecretStoreProviderClass() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNewARMClientOptions(t *testing.T) {
	tests := []struct {
		name               string
		cloudConfig        cloud.Configuration
		wantApplicationID  string
		wantCloudActiveDir string
	}{
		{
			name:               "When public cloud is provided it should return options with correct cloud and telemetry",
			cloudConfig:        cloud.AzurePublic,
			wantApplicationID:  CPOUserAgent,
			wantCloudActiveDir: cloud.AzurePublic.ActiveDirectoryAuthorityHost,
		},
		{
			name:               "When government cloud is provided it should return options with correct cloud and telemetry",
			cloudConfig:        cloud.AzureGovernment,
			wantApplicationID:  CPOUserAgent,
			wantCloudActiveDir: cloud.AzureGovernment.ActiveDirectoryAuthorityHost,
		},
		{
			name:               "When China cloud is provided it should return options with correct cloud and telemetry",
			cloudConfig:        cloud.AzureChina,
			wantApplicationID:  CPOUserAgent,
			wantCloudActiveDir: cloud.AzureChina.ActiveDirectoryAuthorityHost,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			got := NewARMClientOptions(tt.cloudConfig)

			g.Expect(got).NotTo(BeNil())
			g.Expect(got.Cloud.ActiveDirectoryAuthorityHost).To(Equal(tt.wantCloudActiveDir))
			g.Expect(got.Telemetry.ApplicationID).To(Equal(tt.wantApplicationID))
		})
	}
}

func TestGetKeyVaultFQDN(t *testing.T) {
	tests := []struct {
		name     string
		hcp      *hyperv1.HostedControlPlane
		wantFQDN string
		wantErr  bool
	}{
		{
			name: "When Azure KMS is configured with public cloud it should return correct FQDN",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Azure: &hyperv1.AzurePlatformSpec{
							Cloud: "AzurePublicCloud",
						},
					},
					SecretEncryption: &hyperv1.SecretEncryptionSpec{
						KMS: &hyperv1.KMSSpec{
							Azure: &hyperv1.AzureKMSSpec{
								ActiveKey: hyperv1.AzureKMSKey{
									KeyVaultName: "my-keyvault",
								},
							},
						},
					},
				},
			},
			wantFQDN: "my-keyvault.vault.azure.net",
		},
		{
			name: "When Azure KMS is configured with gov cloud it should return correct FQDN",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Azure: &hyperv1.AzurePlatformSpec{
							Cloud: "AzureUSGovernmentCloud",
						},
					},
					SecretEncryption: &hyperv1.SecretEncryptionSpec{
						KMS: &hyperv1.KMSSpec{
							Azure: &hyperv1.AzureKMSSpec{
								ActiveKey: hyperv1.AzureKMSKey{
									KeyVaultName: "gov-vault",
								},
							},
						},
					},
				},
			},
			wantFQDN: "gov-vault.vault.usgovcloudapi.net",
		},
		{
			name: "When SecretEncryption is nil it should return error",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Azure: &hyperv1.AzurePlatformSpec{
							Cloud: "AzurePublicCloud",
						},
					},
				},
			},
			wantErr: true,
		},
		{
			name: "When KMS Azure is nil it should return error",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Azure: &hyperv1.AzurePlatformSpec{
							Cloud: "AzurePublicCloud",
						},
					},
					SecretEncryption: &hyperv1.SecretEncryptionSpec{
						KMS: &hyperv1.KMSSpec{},
					},
				},
			},
			wantErr: true,
		},
		{
			name: "When KeyVaultName carries a URL delimiter, it should return error",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Azure: &hyperv1.AzurePlatformSpec{
							Cloud: "AzurePublicCloud",
						},
					},
					SecretEncryption: &hyperv1.SecretEncryptionSpec{
						KMS: &hyperv1.KMSSpec{
							Azure: &hyperv1.AzureKMSSpec{
								ActiveKey: hyperv1.AzureKMSKey{
									// Would otherwise move the host of every URL
									// built from the returned FQDN.
									KeyVaultName: "evil.example.com/",
								},
							},
						},
					},
				},
			},
			wantErr: true,
		},
		{
			name: "When KeyVaultName is longer than Azure allows, it should return error",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Azure: &hyperv1.AzurePlatformSpec{
							Cloud: "AzurePublicCloud",
						},
					},
					SecretEncryption: &hyperv1.SecretEncryptionSpec{
						KMS: &hyperv1.KMSSpec{
							Azure: &hyperv1.AzureKMSSpec{
								ActiveKey: hyperv1.AzureKMSKey{
									KeyVaultName: strings.Repeat("a", 25),
								},
							},
						},
					},
				},
			},
			wantErr: true,
		},
		{
			name: "When KeyVaultName is empty it should return error",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Azure: &hyperv1.AzurePlatformSpec{
							Cloud: "AzurePublicCloud",
						},
					},
					SecretEncryption: &hyperv1.SecretEncryptionSpec{
						KMS: &hyperv1.KMSSpec{
							Azure: &hyperv1.AzureKMSSpec{
								ActiveKey: hyperv1.AzureKMSKey{
									KeyVaultName: "",
								},
							},
						},
					},
				},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			got, err := GetKeyVaultFQDN(tt.hcp)
			if tt.wantErr {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(got).To(Equal(tt.wantFQDN))
		})
	}
}
