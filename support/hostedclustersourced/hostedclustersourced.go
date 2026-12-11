package hostedclustersourced

import (
	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/azureutil"
)

// IsSupportedByHC reports whether the HostedCluster's platform honors the
// hosted-cluster-sourced annotation (hypershift.openshift.io/hosted-cluster-sourced)
// on secrets referenced by spec.configuration.authentication.oidcProviders[*].
// oidcClients[*].clientSecret. On such platforms the secret is provided by the
// end-user directly in the hosted cluster and must stay empty on the management
// cluster side.
func IsSupportedByHC(hc *hyperv1.HostedCluster) bool {
	switch hc.Spec.Platform.Type {
	case hyperv1.GCPPlatform:
		return true
	case hyperv1.AzurePlatform:
		return azureutil.IsAroHCPByHC(hc)
	default:
		return false
	}
}

// IsSupportedByHCP is the HostedControlPlane counterpart of IsSupportedByHC.
func IsSupportedByHCP(hcp *hyperv1.HostedControlPlane) bool {
	switch hcp.Spec.Platform.Type {
	case hyperv1.GCPPlatform:
		return true
	case hyperv1.AzurePlatform:
		return azureutil.IsAroHCPByHCP(hcp)
	default:
		return false
	}
}
