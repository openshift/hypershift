package azureutil

import (
	"time"

	azruntime "github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
)

const (
	// PollTimeout is the timeout for Azure long-running operations (PollUntilDone)
	// to prevent reconciler goroutines from blocking indefinitely.
	PollTimeout = 5 * time.Minute

	// PollFrequency is the polling interval for Azure long-running operations
	// (PollUntilDone) when ARM does not return a Retry-After header. The Azure SDK
	// defaults to 30s when options are nil, which adds substantial idle latency
	// across LROs; Azure's Retry-After header still takes precedence when present.
	PollFrequency = 5 * time.Second

	// DriftDetectionRequeueInterval is the interval for periodic reconciliation
	// to detect out-of-band changes to Azure resources.
	DriftDetectionRequeueInterval = 5 * time.Minute

	// PLSRequeueInterval is the interval used when requeuing because a prerequisite
	// (PLS alias, KAS hostname, Private Endpoint IP, or LoadBalancerIP) is not yet available.
	PLSRequeueInterval = 30 * time.Second

	// AzureResourceNameMaxLength is the maximum length for Azure resource names.
	AzureResourceNameMaxLength = 80

	// PEConnectionStateApproved indicates a Private Endpoint connection has been approved.
	PEConnectionStateApproved = "Approved"
	// PEConnectionStatePending indicates a Private Endpoint connection is awaiting approval.
	PEConnectionStatePending = "Pending"
	// PEConnectionStateRejected indicates a Private Endpoint connection has been rejected.
	PEConnectionStateRejected = "Rejected"
)

// PollUntilDoneOptions returns polling options for Azure long-running operations
// configured with PollFrequency. Azure's Retry-After response header still takes
// precedence whenever ARM returns one.
func PollUntilDoneOptions() *azruntime.PollUntilDoneOptions {
	return &azruntime.PollUntilDoneOptions{
		Frequency: PollFrequency,
	}
}

const (
	azurePublicKeyVaultDNSSuffix       = "vault.azure.net"
	azurePublicManagedHSMDNSSuffix     = "managedhsm.azure.net"
	azureGovernmentKeyVaultDNSSuffix   = "vault.usgovcloudapi.net"
	azureGovernmentManagedHSMDNSSuffix = "managedhsm.usgovcloudapi.net"
	azureChinaKeyVaultDNSSuffix        = "vault.azure.cn"
	azureChinaManagedHSMDNSSuffix      = "managedhsm.azure.cn"
	azureGermanKeyVaultDNSSuffix       = "vault.microsoftazure.de"
	azureGermanManagedHSMDNSSuffix     = "managedhsm.microsoftazure.de"
	azureBleuKeyVaultDNSSuffix         = "vault.sovcloud-api.fr"
	azureBleuManagedHSMDNSSuffix       = "managedhsm.sovcloud-api.fr"
	azurePublicBlobDNSSuffix           = "blob.core.windows.net"
	azureGovernmentBlobDNSSuffix       = "blob.core.usgovcloudapi.net"
	azureChinaBlobDNSSuffix            = "blob.core.chinacloudapi.cn"
	azureGermanBlobDNSSuffix           = "blob.core.cloudapi.de"
	azureBleuBlobDNSSuffix             = "blob.core.sovcloud-api.fr"
)
