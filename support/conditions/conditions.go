package conditions

import (
	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/netutil"
	"github.com/openshift/hypershift/support/operatorconfig"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func ExpectedHCConditions(hostedCluster *hyperv1.HostedCluster) map[hyperv1.ConditionType]metav1.ConditionStatus {
	conditions := map[hyperv1.ConditionType]metav1.ConditionStatus{
		hyperv1.HostedClusterAvailable:                metav1.ConditionTrue,
		hyperv1.InfrastructureReady:                   metav1.ConditionTrue,
		hyperv1.KubeAPIServerAvailable:                metav1.ConditionTrue,
		hyperv1.IgnitionEndpointAvailable:             metav1.ConditionTrue,
		hyperv1.EtcdAvailable:                         metav1.ConditionTrue,
		hyperv1.ValidReleaseInfo:                      metav1.ConditionTrue,
		hyperv1.ValidHostedClusterConfiguration:       metav1.ConditionTrue,
		hyperv1.SupportedHostedCluster:                metav1.ConditionTrue,
		hyperv1.ClusterVersionSucceeding:              metav1.ConditionTrue,
		hyperv1.ClusterVersionAvailable:               metav1.ConditionTrue,
		hyperv1.ClusterVersionReleaseAccepted:         metav1.ConditionTrue,
		hyperv1.ReconciliationActive:                  metav1.ConditionTrue,
		hyperv1.ReconciliationSucceeded:               metav1.ConditionTrue,
		hyperv1.ConfigOperatorReconciliationSucceeded: metav1.ConditionTrue,
		hyperv1.ValidHostedControlPlaneConfiguration:  metav1.ConditionTrue,
		hyperv1.ValidReleaseImage:                     metav1.ConditionTrue,
		hyperv1.PlatformCredentialsFound:              metav1.ConditionTrue,
		hyperv1.DataPlaneConnectionAvailable:          metav1.ConditionTrue,
		hyperv1.ControlPlaneConnectionAvailable:       metav1.ConditionTrue,

		hyperv1.HostedClusterProgressing:  metav1.ConditionFalse,
		hyperv1.HostedClusterDegraded:     metav1.ConditionFalse,
		hyperv1.ClusterVersionProgressing: metav1.ConditionFalse,
	}

	switch hostedCluster.Spec.Platform.Type {
	case hyperv1.AWSPlatform:
		// TODO: hyperv1.ValidOIDCConfiguration should really be platform-agnostic, but tooday it's not
		conditions[hyperv1.ValidOIDCConfiguration] = metav1.ConditionTrue

		conditions[hyperv1.ValidAWSIdentityProvider] = metav1.ConditionTrue
		conditions[hyperv1.AWSDefaultSecurityGroupCreated] = metav1.ConditionTrue
		if hostedCluster.Spec.Platform.AWS != nil {
			if hostedCluster.Spec.Platform.AWS.EndpointAccess == hyperv1.Private || hostedCluster.Spec.Platform.AWS.EndpointAccess == hyperv1.PublicAndPrivate {
				conditions[hyperv1.AWSEndpointAvailable] = metav1.ConditionTrue
				conditions[hyperv1.AWSEndpointServiceAvailable] = metav1.ConditionTrue
			}
		}
		if hostedCluster.Spec.SecretEncryption == nil || hostedCluster.Spec.SecretEncryption.KMS == nil || hostedCluster.Spec.SecretEncryption.KMS.AWS == nil {
			// AWS KMS is not configured
			conditions[hyperv1.ValidAWSKMSConfig] = metav1.ConditionUnknown
		} else {
			conditions[hyperv1.ValidAWSKMSConfig] = metav1.ConditionTrue
		}
	case hyperv1.AzurePlatform:
		if hostedCluster.Spec.SecretEncryption == nil || hostedCluster.Spec.SecretEncryption.KMS == nil || hostedCluster.Spec.SecretEncryption.KMS.Azure == nil {
			// Azure KMS is not configured
			conditions[hyperv1.ValidAzureKMSConfig] = metav1.ConditionUnknown
		} else {
			// Private Key Vaults are validated too: the CPO reaches them
			// through the private router rather than the public endpoint.
			conditions[hyperv1.ValidAzureKMSConfig] = metav1.ConditionTrue
			if netutil.IsAroHCPByHC(hostedCluster) && hostedCluster.Spec.SecretEncryption.KMS.Azure.KeyVaultAccess == hyperv1.AzureKeyVaultPrivate {
				// Two Unknowns are expected for a private vault, discriminated by
				// Reason rather than by message text so that rewording a message
				// cannot silently change the health expectation:
				//
				//   - StatusUnknownReason: an older CPO image skipped the probe
				//     entirely. The current validator never emits that reason for a
				//     configured private vault, so it identifies the legacy
				//     behavior unambiguously. Matching on the reason rather than
				//     the control plane version is deliberate: overrides and
				//     backports can change support without changing the version.
				//   - PrivateKeyVaultValidationPendingReason: the private router
				//     that relays the probe is still provisioning. Without this,
				//     every router rollout window would count as a failure on a
				//     freshly created cluster.
				//
				// The pending reason is tolerated for as long as it lasts rather
				// than only for a provisioning window. A router that never becomes
				// available already fails the cluster through HostedClusterAvailable,
				// since the router ControlPlaneComponent gates
				// HostedControlPlaneAvailable. Bounding the tolerance here would
				// duplicate that signal, report it under a misleading condition and
				// make this function depend on a clock.
				//
				// Any other Unknown comes from the current validator and must still
				// fail the health expectation until a probe succeeds.
				condition := meta.FindStatusCondition(hostedCluster.Status.Conditions, string(hyperv1.ValidAzureKMSConfig))
				if condition != nil && condition.Status == metav1.ConditionUnknown &&
					(condition.Reason == hyperv1.StatusUnknownReason ||
						condition.Reason == hyperv1.PrivateKeyVaultValidationPendingReason) {
					conditions[hyperv1.ValidAzureKMSConfig] = metav1.ConditionUnknown
				}
			}
		}
	case hyperv1.GCPPlatform:
		// Only a known unsupported version relaxes runtime validation. An
		// undetermined version must not make an unvalidated cluster healthy.
		expected := metav1.ConditionTrue
		if supported, known := SupportsGCPRuntimeCredentialValidation(hostedCluster.Status.ControlPlaneVersion.Desired.Version); known && !supported {
			expected = metav1.ConditionUnknown
		}
		conditions[hyperv1.ValidGCPWorkloadIdentity] = expected
		conditions[hyperv1.ValidGCPCredentials] = expected

		// GCP Private Service Connect conditions - both GCP endpoint access modes
		// (Private and PublicAndPrivate) use PSC, so no EndpointAccess gate is needed.
		conditions[hyperv1.GCPEndpointAvailable] = metav1.ConditionTrue
		conditions[hyperv1.GCPServiceAttachmentAvailable] = metav1.ConditionTrue

		// GCP is the only platform that reconciles the ingress credentials
		// condition. It reports True whether the Ingress capability is enabled
		// (the ingress service account is required) or disabled (no ingress
		// credentials are needed), so a healthy cluster must always carry it.
		conditions[hyperv1.IngressCredentialsFound] = metav1.ConditionTrue

		// GCP KMS validation - future support for GCP KMS secret encryption
		// Following the same pattern as AWS and Azure
		// Note: GCP KMS integration is not yet implemented but prepared for future use
		// When GCP KMS is implemented, we'll check for hostedCluster.Spec.SecretEncryption.KMS.GCP
		// conditions[hyperv1.ValidGCPKMSConfig] = metav1.ConditionUnknown
	case hyperv1.KubevirtPlatform:
		if hostedCluster.Spec.Networking.NetworkType == hyperv1.OVNKubernetes {
			if hostedCluster.Annotations[hyperv1.ManagementPlatformAnnotation] == string(hyperv1.AWSPlatform) {
				// AWS platform supports Jumbo frames
				conditions[hyperv1.ValidKubeVirtInfraNetworkMTU] = metav1.ConditionTrue
			} else if hostedCluster.Annotations[hyperv1.ManagementPlatformAnnotation] == string(hyperv1.AzurePlatform) {
				// Azure platform doesn't support Jumbo frames
				conditions[hyperv1.ValidKubeVirtInfraNetworkMTU] = metav1.ConditionFalse
			}
		}
		if hostedCluster.Annotations[hyperv1.ManagementPlatformAnnotation] == string(hyperv1.AWSPlatform) {
			// in the e2e the VM root volumes are backed by a storage class that only
			// offers RWO, thus VMs are expected to be non-live-migratable
			conditions[hyperv1.KubeVirtNodesLiveMigratable] = metav1.ConditionFalse
		}
		if hostedCluster.Spec.Platform.Kubevirt != nil && hostedCluster.Spec.Platform.Kubevirt.Credentials != nil {
			conditions[hyperv1.ValidKubeVirtInfraNetworkPolicyRBAC] = metav1.ConditionTrue
		}
	}

	if hostedCluster.Spec.Etcd.ManagementType == hyperv1.Unmanaged {
		conditions[hyperv1.UnmanagedEtcdAvailable] = metav1.ConditionTrue
	}

	conditions[hyperv1.OperatorConfigurationHonored] = expectedOperatorConfigurationHonored(hostedCluster)

	kasExternalHostname := netutil.ServiceExternalDNSHostnameByHC(hostedCluster, hyperv1.APIServer)
	if kasExternalHostname == "" {
		// ExternalDNS is not configured
		conditions[hyperv1.ExternalDNSReachable] = metav1.ConditionUnknown
	} else {
		conditions[hyperv1.ExternalDNSReachable] = metav1.ConditionTrue
	}

	return conditions
}

// expectedOperatorConfigurationHonored returns the OperatorConfigurationHonored status a
// healthy cluster carries. A control plane operator that predates honoredFields reporting
// cannot say which operatorConfiguration settings it honors, so the condition is
// legitimately Unknown there. With nothing configured there is nothing to establish and it
// is True.
//
// Kept out of ExpectedHCConditions because that function is already at the cyclomatic
// complexity limit.
func expectedOperatorConfigurationHonored(hostedCluster *hyperv1.HostedCluster) metav1.ConditionStatus {
	if hostedCluster.Spec.OperatorConfiguration == nil {
		return metav1.ConditionTrue
	}
	if supported, known := operatorconfig.SupportsHonoredFieldsReporting(hostedCluster.Status.ControlPlaneVersion.Desired.Version); known && supported {
		return metav1.ConditionTrue
	}
	return metav1.ConditionUnknown
}

func ExpectedNodePoolConditions(nodePool *hyperv1.NodePool) map[string]corev1.ConditionStatus {
	conditions := map[string]corev1.ConditionStatus{
		hyperv1.NodePoolReadyConditionType:                   corev1.ConditionTrue,
		hyperv1.NodePoolValidReleaseImageConditionType:       corev1.ConditionTrue,
		hyperv1.NodePoolValidGeneratedPayloadConditionType:   corev1.ConditionTrue,
		hyperv1.NodePoolValidMachineConfigConditionType:      corev1.ConditionTrue,
		hyperv1.NodePoolValidTuningConfigConditionType:       corev1.ConditionTrue,
		hyperv1.NodePoolAllMachinesReadyConditionType:        corev1.ConditionTrue,
		hyperv1.NodePoolAllNodesHealthyConditionType:         corev1.ConditionTrue,
		hyperv1.NodePoolReconciliationActiveConditionType:    corev1.ConditionTrue,
		hyperv1.NodePoolReachedIgnitionEndpoint:              corev1.ConditionTrue,
		hyperv1.NodePoolUpdateManagementEnabledConditionType: corev1.ConditionTrue,
		hyperv1.NodePoolValidArchPlatform:                    corev1.ConditionTrue,
		hyperv1.NodePoolSupportedVersionSkewConditionType:    corev1.ConditionTrue,

		hyperv1.NodePoolUpdatingVersionConditionType:                 corev1.ConditionFalse,
		hyperv1.NodePoolUpdatingConfigConditionType:                  corev1.ConditionFalse,
		hyperv1.NodePoolUpdatingPlatformMachineTemplateConditionType: corev1.ConditionFalse,
	}

	switch nodePool.Spec.Platform.Type {
	case hyperv1.AWSPlatform:
		conditions[hyperv1.NodePoolAWSSecurityGroupAvailableConditionType] = corev1.ConditionTrue
		conditions[hyperv1.NodePoolValidPlatformImageType] = corev1.ConditionTrue
	case hyperv1.KubevirtPlatform:
		conditions[hyperv1.NodePoolValidPlatformImageType] = corev1.ConditionTrue
	case hyperv1.PowerVSPlatform:
		conditions[hyperv1.NodePoolValidPlatformImageType] = corev1.ConditionTrue
	}

	if nodePool.Spec.AutoScaling != nil {
		conditions[hyperv1.NodePoolAutoscalingEnabledConditionType] = corev1.ConditionTrue
	} else {
		conditions[hyperv1.NodePoolAutoscalingEnabledConditionType] = corev1.ConditionFalse
	}

	if nodePool.Spec.Management.AutoRepair {
		conditions[hyperv1.NodePoolAutorepairEnabledConditionType] = corev1.ConditionTrue
	} else {
		conditions[hyperv1.NodePoolAutorepairEnabledConditionType] = corev1.ConditionFalse
	}

	return conditions
}

func SetFalseCondition(hcp *hyperv1.HostedControlPlane, conditionType hyperv1.ConditionType, reason, message string) {
	condition := metav1.Condition{
		Type:               string(conditionType),
		ObservedGeneration: hcp.Generation,
		Status:             metav1.ConditionFalse,
		Message:            message,
		Reason:             reason,
	}
	meta.SetStatusCondition(&hcp.Status.Conditions, condition)
}
