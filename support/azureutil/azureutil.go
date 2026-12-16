package azureutil

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/config"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v5"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

// CPOUserAgent is the User-Agent identifier for the Control Plane Operator.
// Azure SDK has a 24-character limit for ApplicationID, and spaces are replaced with "/".
const CPOUserAgent = "hypershift-cpo"

// GetAzureCloudConfiguration converts a cloud name string to the Azure SDK cloud.Configuration.
// This function maps the cloud names used in the HyperShift API to the corresponding Azure SDK cloud configurations.
// Valid cloud names are: AzurePublicCloud, AzureUSGovernmentCloud, AzureChinaCloud, and empty string (defaults to AzurePublicCloud).
func GetAzureCloudConfiguration(cloudName string) (cloud.Configuration, error) {
	switch cloudName {
	case "AzurePublicCloud", "":
		return cloud.AzurePublic, nil
	case "AzureUSGovernmentCloud":
		return cloud.AzureGovernment, nil
	case "AzureChinaCloud":
		return cloud.AzureChina, nil
	default:
		return cloud.Configuration{}, fmt.Errorf("unknown Azure cloud: %s", cloudName)
	}
}

// NewARMClientOptions creates Azure ARM client options with proper cloud configuration
// and telemetry settings for the Control Plane Operator.
func NewARMClientOptions(cloudConfig cloud.Configuration) *arm.ClientOptions {
	return &arm.ClientOptions{
		ClientOptions: azcore.ClientOptions{
			Cloud: cloudConfig,
			Telemetry: policy.TelemetryOptions{
				ApplicationID: CPOUserAgent,
			},
		},
	}
}

// GetSubnetNameFromSubnetID extracts the subnet name from a subnet ID
// Example subnet ID: /subscriptions/<subscriptionID>/resourceGroups/<resourceGroupName>/providers/Microsoft.Network/virtualNetworks/<vnetName>/subnets/<subnetName>
func GetSubnetNameFromSubnetID(subnetID string) (string, error) {
	subnet, err := arm.ParseResourceID(subnetID)
	if err != nil {
		return "", fmt.Errorf("failed to parse subnet ID %q: %v", subnetID, err)
	}

	if !strings.EqualFold(subnet.ResourceType.Type, "virtualnetworks/subnets") {
		return "", fmt.Errorf("invalid resource type '%s', expected 'virtualNetworks/subnets'", subnet.ResourceType.Type)
	}

	if subnet.Name == "" {
		return "", fmt.Errorf("failed to parse subnet name from %q", subnetID)
	}

	return subnet.Name, nil
}

// GetNameAndResourceGroupFromNetworkSecurityGroupID extracts the network security group (nsg) name and its resourrce group name from a nsg ID
// Example nsg ID: /subscriptions/<subscriptionID>/resourceGroups/<resourceGroupName>/providers/Microsoft.Network/networkSecurityGroups/<nsgName>
func GetNameAndResourceGroupFromNetworkSecurityGroupID(nsgID string) (string, string, error) {
	nsg, err := arm.ParseResourceID(nsgID)
	if err != nil {
		return "", "", fmt.Errorf("failed to parse network security group ID %q: %v", nsgID, err)
	}

	if !strings.EqualFold(nsg.ResourceType.Type, "networkSecurityGroups") {
		return "", "", fmt.Errorf("invalid resource type '%s', expected 'networkSecurityGroups'", nsg.ResourceType.Type)
	}

	if nsg.Name == "" {
		return "", "", fmt.Errorf("failed to parse network security group name from %q", nsgID)
	}

	if nsg.ResourceGroupName == "" {
		return "", "", fmt.Errorf("failed to parse resource group name from %q", nsgID)
	}

	return nsg.Name, nsg.ResourceGroupName, nil
}

// GetVnetNameAndResourceGroupFromVnetID extracts the VNET name and its resource group from a VNET ID
// Example VNET ID: /subscriptions/<subscriptionID>/resourceGroups/<resourceGroupName>/providers/Microsoft.Network/virtualNetworks/<vnetName>
func GetVnetNameAndResourceGroupFromVnetID(vnetID string) (string, string, error) {
	vnet, err := arm.ParseResourceID(vnetID)
	if err != nil {
		return "", "", fmt.Errorf("failed to parse vnet ID %q: %v", vnetID, err)
	}

	if !strings.EqualFold(vnet.ResourceType.Type, "virtualNetworks") {
		return "", "", fmt.Errorf("invalid resource type '%s', expected 'virtualNetworks'", vnet.ResourceType.Type)
	}

	if vnet.Name == "" {
		return "", "", fmt.Errorf("failed to parse vnet name from %q", vnetID)
	}

	if vnet.ResourceGroupName == "" {
		return "", "", fmt.Errorf("failed to parse vnet resource group name from %q", vnetID)
	}

	return vnet.Name, vnet.ResourceGroupName, nil
}

// GetVnetInfoFromVnetID extracts the full information on a VNET from a VNET ID by first getting the VNET name and
// its resource group's name and then using those parameters to query the full information on the VNET using Azure's SDK.
func GetVnetInfoFromVnetID(ctx context.Context, vnetID string, subscriptionID string, azureCreds azcore.TokenCredential, cloudName string) (armnetwork.VirtualNetworksClientGetResponse, error) {
	partialVnetInfo, err := arm.ParseResourceID(vnetID)
	if err != nil {
		return armnetwork.VirtualNetworksClientGetResponse{}, fmt.Errorf("failed to parse vnet information from vnet ID %q: %v", vnetID, err)
	}

	if !strings.EqualFold(partialVnetInfo.ResourceType.Type, "virtualNetworks") {
		return armnetwork.VirtualNetworksClientGetResponse{}, fmt.Errorf("invalid resource type '%s', expected 'virtualNetworks'", partialVnetInfo.ResourceType.Type)
	}

	if partialVnetInfo.Name == "" {
		return armnetwork.VirtualNetworksClientGetResponse{}, fmt.Errorf("failed to parse vnet name from %q", vnetID)
	}

	if partialVnetInfo.ResourceGroupName == "" {
		return armnetwork.VirtualNetworksClientGetResponse{}, fmt.Errorf("failed to parse vnet resource group name from %q", vnetID)
	}

	vnet, err := getFullVnetInfo(ctx, subscriptionID, partialVnetInfo.ResourceGroupName, partialVnetInfo.Name, azureCreds, cloudName)
	if err != nil {
		return armnetwork.VirtualNetworksClientGetResponse{}, err
	}

	return vnet, nil
}

// getFullVnetInfo gets the full information on a VNET.
func getFullVnetInfo(ctx context.Context, subscriptionID string, vnetResourceGroupName string, clientVnetName string, azureCreds azcore.TokenCredential, cloudName string) (armnetwork.VirtualNetworksClientGetResponse, error) {
	cloudConfig, err := GetAzureCloudConfiguration(cloudName)
	if err != nil {
		return armnetwork.VirtualNetworksClientGetResponse{}, fmt.Errorf("failed to get Azure cloud configuration: %w", err)
	}

	networksClient, err := armnetwork.NewVirtualNetworksClient(subscriptionID, azureCreds, NewARMClientOptions(cloudConfig))
	if err != nil {
		return armnetwork.VirtualNetworksClientGetResponse{}, fmt.Errorf("failed to create new virtual networks client: %w", err)
	}

	vnet, err := networksClient.Get(ctx, vnetResourceGroupName, clientVnetName, nil)
	if err != nil {
		return armnetwork.VirtualNetworksClientGetResponse{}, fmt.Errorf("failed to get virtual network: %w", err)
	}

	if vnet.ID == nil {
		return armnetwork.VirtualNetworksClientGetResponse{}, fmt.Errorf("virtual network has no ID")
	}

	if vnet.Name == nil {
		return armnetwork.VirtualNetworksClientGetResponse{}, fmt.Errorf("virtual network has no name")
	}

	if len(vnet.Properties.Subnets) == 0 {
		return armnetwork.VirtualNetworksClientGetResponse{}, fmt.Errorf("no subnets found for resource group '%s'", vnetResourceGroupName)
	}

	if vnet.Properties.Subnets[0].ID == nil {
		return armnetwork.VirtualNetworksClientGetResponse{}, fmt.Errorf("no subnet ID found for resource group '%s'", vnetResourceGroupName)
	}

	if vnet.Properties.Subnets[0].Name == nil {
		return armnetwork.VirtualNetworksClientGetResponse{}, fmt.Errorf("no subnet name found for resource group '%s'", vnetResourceGroupName)
	}

	return vnet, nil
}

// GetNetworkSecurityGroupInfo gets the full information on a network security group based on its ID.
func GetNetworkSecurityGroupInfo(ctx context.Context, nsgID string, subscriptionID string, azureCreds azcore.TokenCredential, cloudName string) (armnetwork.SecurityGroupsClientGetResponse, error) {
	partialNSGInfo, err := arm.ParseResourceID(nsgID)
	if err != nil {
		return armnetwork.SecurityGroupsClientGetResponse{}, fmt.Errorf("failed to parse network security group id %q: %v", nsgID, err)
	}

	cloudConfig, err := GetAzureCloudConfiguration(cloudName)
	if err != nil {
		return armnetwork.SecurityGroupsClientGetResponse{}, fmt.Errorf("failed to get Azure cloud configuration: %w", err)
	}

	securityGroupClient, err := armnetwork.NewSecurityGroupsClient(subscriptionID, azureCreds, NewARMClientOptions(cloudConfig))
	if err != nil {
		return armnetwork.SecurityGroupsClientGetResponse{}, fmt.Errorf("failed to create security group client: %w", err)
	}

	nsg, err := securityGroupClient.Get(ctx, partialNSGInfo.ResourceGroupName, partialNSGInfo.Name, nil)
	if err != nil {
		return armnetwork.SecurityGroupsClientGetResponse{}, fmt.Errorf("failed to get network security group: %w", err)
	}

	return nsg, nil
}

// GetResourceGroupInfo gets the full information on a resource group based on its name.
func GetResourceGroupInfo(ctx context.Context, rgName string, subscriptionID string, azureCreds azcore.TokenCredential, cloudName string) (armresources.ResourceGroupsClientGetResponse, error) {
	cloudConfig, err := GetAzureCloudConfiguration(cloudName)
	if err != nil {
		return armresources.ResourceGroupsClientGetResponse{}, fmt.Errorf("failed to get Azure cloud configuration: %w", err)
	}

	resourceGroupClient, err := armresources.NewResourceGroupsClient(subscriptionID, azureCreds, NewARMClientOptions(cloudConfig))
	if err != nil {
		return armresources.ResourceGroupsClientGetResponse{}, fmt.Errorf("failed to create new resource groups client: %w", err)
	}

	rg, err := resourceGroupClient.Get(ctx, rgName, nil)
	if err != nil {
		return armresources.ResourceGroupsClientGetResponse{}, fmt.Errorf("failed to get resource group name, '%s': %w", rgName, err)
	}

	return rg, nil
}

// IsPrivateKeyVault returns true if the HCP is configured with private Key Vault access
func IsPrivateKeyVault(hcp *hyperv1.HostedControlPlane) bool {
	if hcp.Spec.SecretEncryption == nil || hcp.Spec.SecretEncryption.KMS == nil || hcp.Spec.SecretEncryption.KMS.Azure == nil {
		return false
	}
	return hcp.Spec.SecretEncryption.KMS.Azure.KeyVaultAccess == hyperv1.AzureKeyVaultPrivate
}

// IsAroHCP returns true if the managed service environment variable is set to ARO-HCP
func IsAroHCP() bool {
	return os.Getenv("MANAGED_SERVICE") == hyperv1.AroHCP
}

// SetAsAroHCPTest sets the proper environment variable for the test, designating this is an ARO-HCP environment
func SetAsAroHCPTest(t *testing.T) {
	t.Setenv("MANAGED_SERVICE", hyperv1.AroHCP)
}

func GetKeyVaultAuthorizedUser() string {
	return os.Getenv(config.AROHCPKeyVaultManagedIdentityClientID)
}

func CreateEnvVarsForAzureManagedIdentity(azureCredentialsName string) []corev1.EnvVar {
	return []corev1.EnvVar{
		{
			Name:  config.ManagedAzureCredentialsFilePath,
			Value: config.ManagedAzureCertificatePath + azureCredentialsName,
		},
	}
}

func CreateVolumeMountForAzureSecretStoreProviderClass(secretStoreVolumeName string) corev1.VolumeMount {
	return corev1.VolumeMount{
		Name:      secretStoreVolumeName,
		MountPath: config.ManagedAzureCertificateMountPath,
		ReadOnly:  true,
	}
}

func CreateVolumeMountForKMSAzureSecretStoreProviderClass(secretStoreVolumeName string) corev1.VolumeMount {
	return corev1.VolumeMount{
		Name:      secretStoreVolumeName,
		MountPath: config.ManagedAzureCredentialsMountPathForKMS,
		ReadOnly:  true,
	}
}

func CreateVolumeForAzureSecretStoreProviderClass(secretStoreVolumeName, secretProviderClassName string) corev1.Volume {
	return corev1.Volume{
		Name: secretStoreVolumeName,
		VolumeSource: corev1.VolumeSource{
			CSI: &corev1.CSIVolumeSource{
				Driver:   config.ManagedAzureSecretsStoreCSIDriver,
				ReadOnly: ptr.To(true),
				VolumeAttributes: map[string]string{
					config.ManagedAzureSecretProviderClass: secretProviderClassName,
				},
			},
		},
	}
}

func GetServicePrincipalScopes(subscriptionID, managedResourceGroupName, nsgResourceGroupName, vnetResourceGroupName, dnsZoneResourceGroupName, component string, assignCustomHCPRoles bool) (string, []string) {
	managedRG := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s", subscriptionID, managedResourceGroupName)
	nsgRG := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s", subscriptionID, nsgResourceGroupName)
	vnetRG := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s", subscriptionID, vnetResourceGroupName)
	dnsZoneRG := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s", subscriptionID, dnsZoneResourceGroupName)

	// Default to the Contributor role
	role := config.ContributorRoleDefinitionID

	scopes := []string{managedRG}

	// TODO CNTRLPLANE-171: CPO, KMS, and NodePoolManagement will need new roles that do not exist today
	switch component {
	case config.CloudProvider:
		role = config.CloudProviderRoleDefinitionID
		scopes = append(scopes, nsgRG, vnetRG)
	case config.Ingress:
		role = config.IngressRoleDefinitionID
		scopes = append(scopes, vnetRG, dnsZoneRG)
	case config.CPO:
		scopes = append(scopes, nsgRG, vnetRG)
		if assignCustomHCPRoles {
			role = config.CPOCustomRoleDefinitionID
		}
	case config.AzureFile:
		role = config.AzureFileRoleDefinitionID
		scopes = append(scopes, nsgRG, vnetRG)
	case config.AzureDisk:
		role = config.AzureDiskRoleDefinitionID
	case config.CNCC:
		scopes = append(scopes, vnetRG)
		role = config.NetworkRoleDefinitionID
	case config.CIRO:
		role = config.ImageRegistryRoleDefinitionID
	case config.NodePoolMgmt:
		scopes = append(scopes, vnetRG)
		if assignCustomHCPRoles {
			role = config.CAPZCustomRoleDefinitionID
		}
	}

	return role, scopes
}

// GetKeyVaultDNSSuffixFromCloudType simply mimics the functionality in environments.go from the Azure SDK, github.com/Azure/go-autorest.
// This function is used to get the DNS suffix for the Key Vault based on the cloud type.
func GetKeyVaultDNSSuffixFromCloudType(cloud string) (string, error) {
	cloud = strings.ToUpper(cloud)

	switch cloud {
	case "AZURECHINACLOUD":
		return "vault.azure.cn", nil
	case "AZURECLOUD":
		return "vault.azure.net", nil
	case "AZUREPUBLICCLOUD":
		return "vault.azure.net", nil
	case "AZUREUSGOVERNMENT":
		return "vault.usgovcloudapi.net", nil
	case "AZUREUSGOVERNMENTCLOUD":
		return "vault.usgovcloudapi.net", nil
	default:
		return "", fmt.Errorf("unknown cloud type %q", cloud)
	}
}

// keyVaultNameRegex matches the names Azure accepts for a Key Vault or Managed
// HSM: 3-24 alphanumerics and dashes, starting and ending with an alphanumeric.
// See https://docs.microsoft.com/en-us/azure/key-vault/general/about-keys-secrets-certificates#vault-name-and-object-name
var keyVaultNameRegex = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]{1,22}[a-zA-Z0-9]$`)

// GetKeyVaultFQDN constructs the fully qualified domain name for an Azure Key Vault
// from the HCP spec. It uses the active key's vault name and the cloud-specific DNS suffix.
//
// The vault name is checked against the characters Azure allows before it is
// interpolated. The CRD only bounds its length, so without this a name carrying
// a URL delimiter such as "/" or ":" would move the host of every URL built from
// this FQDN, and point the KAS hostAlias and the router's relay backend at
// something other than the vault.
func GetKeyVaultFQDN(hcp *hyperv1.HostedControlPlane) (string, error) {
	if hcp.Spec.SecretEncryption == nil || hcp.Spec.SecretEncryption.KMS == nil ||
		hcp.Spec.SecretEncryption.KMS.Azure == nil ||
		hcp.Spec.SecretEncryption.KMS.Azure.ActiveKey.KeyVaultName == "" {
		return "", fmt.Errorf("azure KMS is not configured")
	}

	vaultName := hcp.Spec.SecretEncryption.KMS.Azure.ActiveKey.KeyVaultName
	if !keyVaultNameRegex.MatchString(vaultName) {
		return "", fmt.Errorf("invalid Azure Key Vault name %q: must be 3-24 characters of letters, digits and dashes, starting and ending with a letter or digit", vaultName)
	}
	suffix, err := GetKeyVaultDNSSuffixFromCloudType(hcp.Spec.Platform.Azure.Cloud)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s.%s", vaultName, suffix), nil
}
