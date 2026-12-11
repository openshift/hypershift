package azure

import (
	"encoding/json"
	"fmt"
	"strconv"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/assets"
	"github.com/openshift/hypershift/support/azureutil"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/secretproviderclass"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"sigs.k8s.io/controller-runtime/pkg/client"
	secretsstorev1 "sigs.k8s.io/secrets-store-csi-driver/apis/v1"
)

const (
	ConfigKey                                  = "cloud.conf"
	loadBalancerHealthProbeModeShared          = "shared"
	loadBalancerHealthProbeModeServiceNodePort = "servicenodeport"
)

// ReconcileCloudConfig seeds the azure-cloud-config ConfigMap before the
// azure-cloud-controller-manager component reconciles (which waits on kube-apiserver),
// so ignition-server can generate node ignition payloads in parallel with control plane startup.
// Ongoing updates once the ConfigMap exists remain owned by azure-cloud-controller-manager.
func ReconcileCloudConfig(cpContext component.ControlPlaneContext) error {
	if cpContext.HCP.Spec.Platform.Type != hyperv1.AzurePlatform || cpContext.HCP.Spec.Platform.Azure == nil {
		return nil
	}

	existing := &corev1.ConfigMap{}
	if err := cpContext.Client.Get(cpContext, client.ObjectKey{Namespace: cpContext.HCP.Namespace, Name: "azure-cloud-config"}, existing); err == nil {
		return nil
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get azure-cloud-config configmap: %w", err)
	}

	cm := &corev1.ConfigMap{}
	if _, _, err := assets.LoadManifestInto(ComponentName, "config.yaml", cm); err != nil {
		return fmt.Errorf("failed to load azure-cloud-config manifest: %w", err)
	}
	cm.SetNamespace(cpContext.HCP.Namespace)
	if !cpContext.OmitOwnerReference {
		config.OwnerRefFrom(cpContext.HCP).ApplyTo(cm)
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}

	workloadCtx := component.WorkloadContext{
		Context: cpContext.Context,
		Client:  cpContext.Client,
		HCP:     cpContext.HCP,
	}
	if err := adaptConfig(workloadCtx, cm); err != nil {
		return err
	}

	if _, err := cpContext.ApplyManifest(cpContext, cpContext.Client, cm); err != nil {
		return fmt.Errorf("failed to apply azure-cloud-config configmap: %w", err)
	}
	return nil
}

func adaptConfig(cpContext component.WorkloadContext, cm *corev1.ConfigMap) error {
	cfg, err := azureConfig(cpContext, false)
	if err != nil {
		return err
	}

	if cpContext.HCP.Spec.Platform.Azure != nil && cpContext.HCP.Spec.Platform.Azure.ContainerRegistry.Credentials.ManagedIdentity.ResourceID != "" {
		cfg.UserAssignedIdentityID = string(cpContext.HCP.Spec.Platform.Azure.ContainerRegistry.Credentials.ManagedIdentity.ResourceID)
	}

	serializedConfig, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to serialize cloudconfig: %w", err)
	}

	cm.Data[ConfigKey] = string(serializedConfig)
	return nil
}

func adaptConfigSecret(cpContext component.WorkloadContext, secret *corev1.Secret) error {
	cfg, err := azureConfig(cpContext, true)
	if err != nil {
		return err
	}

	if azureutil.IsAroHCPByHCP(cpContext.HCP) {
		cfg.UseManagedIdentityExtension = false
		cfg.UseInstanceMetadata = false
	}

	serializedConfig, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to serialize cloudconfig: %w", err)
	}

	secret.Data[ConfigKey] = serializedConfig
	return nil
}

func adaptSecretProvider(cpContext component.WorkloadContext, secretProvider *secretsstorev1.SecretProviderClass) error {
	if azureutil.IsAroHCPByHCP(cpContext.HCP) {
		secretproviderclass.ReconcileManagedAzureSecretProviderClass(secretProvider, cpContext.HCP, cpContext.HCP.Spec.Platform.Azure.AzureAuthenticationConfig.ManagedIdentities.ControlPlane.CloudProvider)
	}
	return nil
}

func azureConfig(cpContext component.WorkloadContext, withCredentials bool) (AzureConfig, error) {
	hcp := cpContext.HCP
	azureplatform := hcp.Spec.Platform.Azure

	subnetName, err := azureutil.GetSubnetNameFromSubnetID(azureplatform.SubnetID)
	if err != nil {
		return AzureConfig{}, fmt.Errorf("failed to determine subnet name from SubnetID: %w", err)
	}

	securityGroupName, securityGroupResourceGroup, err := azureutil.GetNameAndResourceGroupFromNetworkSecurityGroupID(azureplatform.SecurityGroupID)
	if err != nil {
		return AzureConfig{}, fmt.Errorf("failed to determine security group name from SecurityGroupID: %w", err)
	}

	vnetName, vnetResourceGroup, err := azureutil.GetVnetNameAndResourceGroupFromVnetID(azureplatform.VnetID)
	if err != nil {
		return AzureConfig{}, fmt.Errorf("failed to determine vnet name from VnetID: %w", err)
	}

	probeMode := loadBalancerHealthProbeModeShared
	var (
		probePath string
		probePort int32
	)

	// Check for annotation overrides
	if mode, ok := hcp.Annotations[hyperv1.AzureLoadBalancerHealthProbeModeAnnotation]; ok {
		if mode == loadBalancerHealthProbeModeShared || mode == loadBalancerHealthProbeModeServiceNodePort {
			probeMode = mode
		} else {
			return AzureConfig{}, fmt.Errorf("invalid value for annotation %s: %s (valid values: %s, %s)", hyperv1.AzureLoadBalancerHealthProbeModeAnnotation, mode, loadBalancerHealthProbeModeShared, loadBalancerHealthProbeModeServiceNodePort)
		}
	}

	// Check for shared load balancer health probe path annotation (only applies when mode is shared)
	if path, ok := hcp.Annotations[hyperv1.SharedLoadBalancerHealthProbePathAnnotation]; ok {
		if probeMode == loadBalancerHealthProbeModeShared {
			probePath = path
		}
	}

	// Check for shared load balancer health probe port annotation (only applies when mode is shared)
	if portStr, ok := hcp.Annotations[hyperv1.SharedLoadBalancerHealthProbePortAnnotation]; ok {
		if probeMode == loadBalancerHealthProbeModeShared {
			portNum, err := strconv.Atoi(portStr)
			if err != nil {
				return AzureConfig{}, fmt.Errorf("invalid value for annotation %s: %s (must be a valid port number)", hyperv1.SharedLoadBalancerHealthProbePortAnnotation, portStr)
			}
			if portNum < 1 || portNum > 65535 {
				return AzureConfig{}, fmt.Errorf("invalid value for annotation %s: %d (must be between 1 and 65535)", hyperv1.SharedLoadBalancerHealthProbePortAnnotation, portNum)
			}
			probePort = int32(portNum)
		}
	}

	azureConfig := AzureConfig{
		Cloud:                        azureplatform.Cloud,
		TenantID:                     azureplatform.TenantID,
		SubscriptionID:               azureplatform.SubscriptionID,
		ResourceGroup:                azureplatform.ResourceGroupName,
		Location:                     azureplatform.Location,
		VnetName:                     vnetName,
		VnetResourceGroup:            vnetResourceGroup,
		SubnetName:                   subnetName,
		SecurityGroupName:            securityGroupName,
		SecurityGroupResourceGroup:   securityGroupResourceGroup,
		LoadBalancerName:             hcp.Spec.InfraID,
		CloudProviderBackoff:         true,
		CloudProviderBackoffDuration: 6,
		LoadBalancerSku:              "standard",
		DisableOutboundSNAT:          true,
		ClusterServiceLoadBalancerHealthProbeMode: probeMode,
		UseInstanceMetadata:                       true,
	}
	if probePath != "" {
		azureConfig.ClusterServiceSharedLoadBalancerHealthProbePath = probePath
	}
	if probePort != 0 {
		azureConfig.ClusterServiceSharedLoadBalancerHealthProbePort = probePort
	}

	// Configure authentication method based on platform type
	if azureutil.IsAroHCPByHCP(hcp) {
		// ARO HCP uses managed identity
		azureConfig.UseManagedIdentityExtension = true
	} else {
		// Self-managed Azure uses workload identity
		azureConfig.UseFederatedWorkloadIdentityExtension = true
		azureConfig.AADClientID = string(azureplatform.AzureAuthenticationConfig.WorkloadIdentities.CloudProvider.ClientID)
		azureConfig.AADFederatedTokenFile = "/var/run/secrets/openshift/serviceaccount/token"
	}

	if withCredentials {
		if azureutil.IsAroHCPByHCP(hcp) {
			azureConfig.AADMSIDataPlaneIdentityPath = config.ManagedAzureCertificatePath + hcp.Spec.Platform.Azure.AzureAuthenticationConfig.ManagedIdentities.ControlPlane.CloudProvider.CredentialsSecretName
		}
	}

	return azureConfig, nil
}

// AzureConfig was originally a copy of the relevant subset of the upstream type
// at https://github.com/kubernetes/kubernetes/blob/30a21e9abdbbeb78d2b7ce59a79e46299ced2742/staging/src/k8s.io/legacy-cloud-providers/azure/azure.go#L123
// in order to not pick up the huge amount of transient dependencies that type pulls in.
// Now the source is https://github.com/kubernetes-sigs/cloud-provider-azure/blob/e5d670328a51e31787fc949ddf41a3efcd90d651/examples/out-of-tree/cloud-controller-manager.yaml#L232
// https://github.com/kubernetes-sigs/cloud-provider-azure/tree/e5d670328a51e31787fc949ddf41a3efcd90d651/pkg/provider/config
type AzureConfig struct {
	Cloud                                 string `json:"cloud"`
	TenantID                              string `json:"tenantId"`
	UseManagedIdentityExtension           bool   `json:"useManagedIdentityExtension"`
	UseFederatedWorkloadIdentityExtension bool   `json:"useFederatedWorkloadIdentityExtension"`
	SubscriptionID                        string `json:"subscriptionId"`
	AADClientID                           string `json:"aadClientId"`
	// TODO HOSTEDCP-1542 - Bryan - drop client secret once we have WorkloadIdentity working
	AADClientSecret                                 string `json:"aadClientSecret"`
	AADClientCertPath                               string `json:"aadClientCertPath"`
	AADFederatedTokenFile                           string `json:"aadFederatedTokenFile"`
	AADMSIDataPlaneIdentityPath                     string `json:"aadMSIDataPlaneIdentityPath"`
	ResourceGroup                                   string `json:"resourceGroup"`
	Location                                        string `json:"location"`
	VnetName                                        string `json:"vnetName"`
	VnetResourceGroup                               string `json:"vnetResourceGroup"`
	SubnetName                                      string `json:"subnetName"`
	SecurityGroupName                               string `json:"securityGroupName"`
	SecurityGroupResourceGroup                      string `json:"securityGroupResourceGroup"`
	RouteTableName                                  string `json:"routeTableName"`
	CloudProviderBackoff                            bool   `json:"cloudProviderBackoff"`
	CloudProviderBackoffDuration                    int    `json:"cloudProviderBackoffDuration"`
	UseInstanceMetadata                             bool   `json:"useInstanceMetadata"`
	LoadBalancerSku                                 string `json:"loadBalancerSku"`
	DisableOutboundSNAT                             bool   `json:"disableOutboundSNAT"`
	LoadBalancerName                                string `json:"loadBalancerName"`
	ClusterServiceLoadBalancerHealthProbeMode       string `json:"clusterServiceLoadBalancerHealthProbeMode"`
	ClusterServiceSharedLoadBalancerHealthProbePath string `json:"clusterServiceSharedLoadBalancerHealthProbePath,omitempty"`
	ClusterServiceSharedLoadBalancerHealthProbePort int32  `json:"clusterServiceSharedLoadBalancerHealthProbePort,omitempty"`
	UserAssignedIdentityID                          string `json:"userAssignedIdentityID,omitempty"`
}
