package v1beta1

// "Condition values may change back and forth, but some condition transitions may be monotonic, depending on the resource and condition type.
// However, conditions are observations and not, themselves, state machines."
// https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md#typical-status-properties

// Conditions.
const (
	// HostedClusterAvailable indicates whether the HostedCluster has a healthy
	// control plane.
	// When this is false for too long and there's no clear indication in the "Reason", please check the remaining more granular conditions.
	HostedClusterAvailable ConditionType = "Available"
	// HostedClusterProgressing indicates whether the HostedCluster is attempting
	// an initial deployment or upgrade.
	// When this is false for too long and there's no clear indication in the "Reason", please check the remaining more granular conditions.
	HostedClusterProgressing ConditionType = "Progressing"
	// HostedClusterDegraded indicates whether the HostedCluster is encountering
	// an error that may require user intervention to resolve.
	HostedClusterDegraded ConditionType = "Degraded"

	// Bubble up from HCP.

	// InfrastructureReady bubbles up the same condition from HCP. It signals if the infrastructure for a control plane to be operational,
	// e.g. load balancers were created successfully.
	// A failure here may require external user intervention to resolve. E.g. hitting quotas on the cloud provider.
	InfrastructureReady ConditionType = "InfrastructureReady"
	// KubeAPIServerAvailable bubbles up the same condition from HCP. It signals if the kube API server is available.
	// A failure here often means a software bug or a non-stable cluster.
	KubeAPIServerAvailable ConditionType = "KubeAPIServerAvailable"
	// EtcdAvailable bubbles up the same condition from HCP. It signals if etcd is available.
	// A failure here often means a software bug or a non-stable cluster.
	EtcdAvailable ConditionType = "EtcdAvailable"
	// EtcdVolumeSizeUpToDate bubbles up the same condition from HCP. It signals if every etcd
	// PersistentVolumeClaim has reached the size requested in spec.etcd.managed.storage.persistentVolume.size.
	// True (AsExpected): every etcd PersistentVolumeClaim has at least the requested size. EmptyDir shards are not resized.
	// False (Resizing): the new size has not reached the control plane yet, or the expansion is in progress.
	// False (ResizeFailed): a resize was rejected or failed, for example because the StorageClass does not allow volume expansion.
	// False (UnsupportedControlPlaneOperator): the control plane operator image cannot expand etcd volumes, so the previous size is kept.
	// False (FeatureGateDisabled): the EtcdVolumeExpansion feature gate is not enabled, so the previous size is kept.
	// Unknown (StatusUnknown): the state of the etcd volumes could not be read.
	// Absent: etcd is unmanaged, spec.etcd.managed.storage.persistentVolume is not set, or the control plane
	// operator does not report the condition and no increase is waiting to be applied.
	EtcdVolumeSizeUpToDate ConditionType = "EtcdVolumeSizeUpToDate"
	// EtcdStorageClassUpToDate bubbles up the same condition from HCP. It signals if every etcd
	// PersistentVolumeClaim uses the StorageClass requested in spec.etcd.managed.storage.persistentVolume.storageClassName,
	// or in the storageClassName of a PersistentVolume shard.
	// True (AsExpected): every etcd PersistentVolumeClaim uses the requested StorageClass. After a migration
	// this is only reported once the replaced members are ready.
	// False (Migrating): the new StorageClass has not reached the control plane yet, or members are being replaced
	// or are syncing.
	// False (MigrationBlocked): the StorageClass does not exist, or a member cannot be replaced safely now.
	// False (MigrationStalled): a replaced member did not become ready in time.
	// False (SingleMemberUnsupported): etcd has a single member, which cannot be replaced without losing its data.
	// False (UnsupportedControlPlaneOperator): the control plane operator image cannot migrate etcd storage, so the previous StorageClass is kept.
	// False (FeatureGateDisabled): the EtcdStorageClassMigration feature gate is not enabled, so the previous StorageClass is kept.
	// Unknown (StatusUnknown): the state of the etcd volumes could not be read.
	// Absent: etcd is unmanaged, no storageClassName is set, or the control plane operator does not
	// report the condition and no change is waiting to be applied.
	EtcdStorageClassUpToDate ConditionType = "EtcdStorageClassUpToDate"
	// ValidHostedControlPlaneConfiguration bubbles up the same condition from HCP. It signals if the hostedControlPlane input is valid and
	// supported by the underlying management cluster.
	// A failure here is unlikely to resolve without the changing user input.
	ValidHostedControlPlaneConfiguration ConditionType = "ValidHostedControlPlaneConfiguration"
	// CloudResourcesDestroyed bubbles up the same condition from HCP. It signals if the cloud provider infrastructure created by Kubernetes
	// in the consumer cloud provider account was destroyed.
	// A failure here may require external user intervention to resolve. E.g. cloud provider perms were corrupted. E.g. the guest cluster was broken
	// and kube resource deletion that affects cloud infra like service type load balancer can't succeed.
	CloudResourcesDestroyed ConditionType = "CloudResourcesDestroyed"
	// HostedClusterDestroyed indicates that a hosted has finished destroying and that it is waiting for a destroy grace period to go away.
	// The grace period is determined by the hypershift.openshift.io/destroy-grace-period annotation in the HostedCluster if present.
	HostedClusterDestroyed ConditionType = "HostedClusterDestroyed"
	// ExternalDNSReachable bubbles up the same condition from HCP. It signals if the configured external DNS is reachable.
	// A failure here requires external user intervention to resolve. E.g. changing the external DNS domain or making sure the domain is created
	// and registered correctly.
	ExternalDNSReachable ConditionType = "ExternalDNSReachable"
	// ValidReleaseInfo bubbles up the same condition from HCP. It indicates if the release contains all the images used by hypershift
	// and reports missing images if any.
	ValidReleaseInfo ConditionType = "ValidReleaseInfo"

	// Bubble up from HCP which bubbles up from CVO.

	// ClusterVersionSucceeding indicates the current status of the desired release
	// version of the HostedCluster as indicated by the Failing condition in the
	// underlying cluster's ClusterVersion.
	ClusterVersionSucceeding ConditionType = "ClusterVersionSucceeding"
	// ClusterVersionUpgradeable indicates the Upgradeable condition in the
	// underlying cluster's ClusterVersion.
	ClusterVersionUpgradeable ConditionType = "ClusterVersionUpgradeable"
	// ClusterVersionFailing bubbles up Failing from the CVO.
	ClusterVersionFailing ConditionType = "ClusterVersionFailing"
	// ClusterVersionProgressing bubbles up configv1.OperatorProgressing from the CVO.
	ClusterVersionProgressing ConditionType = "ClusterVersionProgressing"
	// ClusterVersionAvailable bubbles up Failing configv1.OperatorAvailable from the CVO.
	ClusterVersionAvailable ConditionType = "ClusterVersionAvailable"
	// ClusterVersionReleaseAccepted bubbles up Failing ReleaseAccepted from the CVO.
	ClusterVersionReleaseAccepted ConditionType = "ClusterVersionReleaseAccepted"
	// ClusterVersionRetrievedUpdates bubbles up RetrievedUpdates from the CVO.
	ClusterVersionRetrievedUpdates ConditionType = "ClusterVersionRetrievedUpdates"

	// UnmanagedEtcdAvailable indicates whether a user-managed etcd cluster is
	// healthy.
	UnmanagedEtcdAvailable ConditionType = "UnmanagedEtcdAvailable"

	// IgnitionEndpointAvailable indicates whether the ignition server for the
	// HostedCluster is available to handle ignition requests.
	// A failure here often means a software bug or a non-stable cluster.
	IgnitionEndpointAvailable ConditionType = "IgnitionEndpointAvailable"

	// IgnitionServerValidReleaseInfo indicates if the release contains all the images used by the local ignition provider
	// and reports missing images if any.
	IgnitionServerValidReleaseInfo ConditionType = "IgnitionServerValidReleaseInfo"

	// ValidHostedClusterConfiguration signals if the hostedCluster input is valid and
	// supported by the underlying management cluster.
	// A failure here is unlikely to resolve without the changing user input.
	ValidHostedClusterConfiguration ConditionType = "ValidConfiguration"

	// SupportedHostedCluster indicates whether a HostedCluster is supported by
	// the current configuration of the hypershift-operator.
	// e.g. If HostedCluster requests endpointAcess Private but the hypershift-operator
	// is running on a management cluster outside AWS or is not configured with AWS
	// credentials, the HostedCluster is not supported.
	// A failure here is unlikely to resolve without the changing user input.
	SupportedHostedCluster ConditionType = "SupportedHostedCluster"

	// ValidOIDCConfiguration indicates if an AWS cluster's OIDC condition is
	// detected as invalid.
	// A failure here may require external user intervention to resolve. E.g. oidc was deleted out of band.
	ValidOIDCConfiguration ConditionType = "ValidOIDCConfiguration"

	// ValidProxyConfiguration indicates if the proxy CA bundle is valid.
	// A failure here may require external user intervention to resolve. E.g. certificates in the CA bundle have expired.
	ValidProxyConfiguration ConditionType = "ValidProxyConfiguration"

	// ValidIDPConfiguration indicates if the Identity Provider configuration is valid.
	// A failure here may require external user intervention to resolve
	// e.g. the user-provided IDP configuration provided is invalid or the IDP is not reachable.
	ValidIDPConfiguration ConditionType = "ValidIDPConfiguration"

	// ValidReleaseImage indicates if the release image set in the spec is valid
	// for the HostedCluster. For example, this can be set false if the
	// HostedCluster itself attempts an unsupported version before 4.9 or an
	// unsupported upgrade e.g y-stream upgrade before 4.11.
	// A failure here is unlikely to resolve without the changing user input.
	ValidReleaseImage ConditionType = "ValidReleaseImage"

	// ValidKubeVirtInfraNetworkMTU indicates if the MTU configured on an infra cluster
	// hosting a guest cluster utilizing kubevirt platform is a sufficient value that will avoid
	// performance degradation due to fragmentation of the double encapsulation in ovn-kubernetes
	ValidKubeVirtInfraNetworkMTU ConditionType = "ValidKubeVirtInfraNetworkMTU"

	// ValidKubeVirtInfraNetworkPolicyRBAC indicates whether the external infra
	// kubeconfig has sufficient permissions to create/update the virt-launcher network policy
	// on the infrastructure cluster. This covers both reading the
	// cluster network configuration (networks.config.openshift.io) for CIDR-
	// based egress blocking and creating/updating NetworkPolicy resources in
	// the infra namespace. When false, tenant isolation may be weaker: the
	// NetworkPolicy may be missing or lack CIDR-based egress restrictions.
	ValidKubeVirtInfraNetworkPolicyRBAC ConditionType = "ValidKubeVirtInfraNetworkPolicyRBAC"

	// KubeVirtNodesLiveMigratable indicates if all nodes (VirtualMachines) of the kubevirt
	// hosted cluster can be live migrated without experiencing a node restart
	KubeVirtNodesLiveMigratable ConditionType = "KubeVirtNodesLiveMigratable"

	// ValidAWSIdentityProvider indicates if the Identity Provider referenced
	// in the cloud credentials is healthy. E.g. for AWS the idp ARN is referenced in the iam roles.
	// 		"Version": "2012-10-17",
	//		"Statement": [
	//			{
	//				"Effect": "Allow",
	//				"Principal": {
	//					"Federated": "{{ .ProviderARN }}"
	//				},
	//					"Action": "sts:AssumeRoleWithWebIdentity",
	//				"Condition": {
	//					"StringEquals": {
	//						"{{ .ProviderName }}:sub": {{ .ServiceAccounts }}
	//					}
	//				}
	//			}
	//		]
	//
	// A failure here may require external user intervention to resolve.
	ValidAWSIdentityProvider ConditionType = "ValidAWSIdentityProvider"

	// ValidAWSKMSConfig indicates whether the AWS KMS role and encryption key are valid and operational
	// A failure here indicates that the role or the key are invalid, or the role doesn't have access to use the key.
	ValidAWSKMSConfig ConditionType = "ValidAWSKMSConfig"

	// ValidAzureKMSConfig indicates whether the given KMS input for the Azure platform is valid and operational
	// A failure here indicates that the input is invalid, or permissions are missing to use the encryption key.
	ValidAzureKMSConfig ConditionType = "ValidAzureKMSConfig"

	// ValidGCPCredentials indicates if GCP credentials are valid and operational
	// for the HostedCluster. This includes service account authentication and
	// proper IAM permissions for CAPG controllers.
	// A failure here may require external user intervention to resolve.
	ValidGCPCredentials ConditionType = "ValidGCPCredentials"

	// ValidGCPWorkloadIdentity indicates if GCP Workload Identity Federation
	// is properly configured and operational for the cluster.
	// A failure here may require external user intervention to resolve.
	ValidGCPWorkloadIdentity ConditionType = "ValidGCPWorkloadIdentity"

	// AWSDefaultSecurityGroupCreated indicates whether the default security group
	// for AWS workers has been created.
	// A failure here indicates that NodePools without a security group will be
	// blocked from creating machines.
	AWSDefaultSecurityGroupCreated ConditionType = "AWSDefaultSecurityGroupCreated"

	// AWSDefaultSecurityGroupDeleted indicates whether the default security group
	// for AWS workers has been deleted.
	// A failure here indicates that the Security Group has some dependencies that
	// there are still pending cloud resources to be deleted that are using that SG.
	AWSDefaultSecurityGroupDeleted ConditionType = "AWSDefaultSecurityGroupDeleted"

	// GCPFirewallRulesReady indicates whether the control-plane-operator has
	// reconciled the managed GCP worker firewall rule (<infra-id>-internal-cluster)
	// to its desired state.
	// This reconcile is best-effort: expected, recoverable states such as missing
	// Workload Identity Federation credentials, insufficient IAM permissions (the
	// ctrlplane-op service account is missing roles/compute.securityAdmin), an
	// unresolvable project/VPC, or an ownership conflict set this condition to
	// False with an actionable message but do not fail the overall HCP reconcile.
	// The next periodic reconcile converges automatically once the underlying
	// condition clears.
	GCPFirewallRulesReady ConditionType = "GCPFirewallRulesReady"

	// PlatformCredentialsFound indicates that credentials required for the
	// desired platform are valid.
	// A failure here is unlikely to resolve without the changing user input.
	PlatformCredentialsFound ConditionType = "PlatformCredentialsFound"

	// IngressCredentialsFound indicates whether the optional ingress-operator
	// credentials are configured. It is only evaluated for platforms whose
	// ingress operator needs cloud credentials (today: GCP). A False condition
	// is non-blocking: the HostedCluster keeps reconciling, but the guest
	// ingress operator runs without cloud credentials and cannot publish the
	// *.apps DNS records.
	IngressCredentialsFound ConditionType = "IngressCredentialsFound"

	// ReconciliationActive indicates if reconciliation of the HostedCluster is
	// active or paused hostedCluster.spec.pausedUntil.
	ReconciliationActive ConditionType = "ReconciliationActive"
	// ReconciliationSucceeded indicates if the HostedCluster reconciliation
	// succeeded.
	// A failure here often means a software bug or a non-stable cluster.
	ReconciliationSucceeded ConditionType = "ReconciliationSucceeded"

	// ConfigOperatorReconciliationSucceeded indicates if the HostedCluster Config
	// Operator (HCCO) reconciliation succeeded. The HCCO is responsible for
	// reconciling resources inside the hosted cluster (e.g. global configuration,
	// CRDs, RBAC, and connectivity checks).
	// A failure here often means a software bug, a non-stable cluster, or
	// connectivity issues between the control plane and the hosted cluster.
	ConfigOperatorReconciliationSucceeded ConditionType = "ConfigOperatorReconciliationSucceeded"

	// EtcdRecoveryActive indicates that the Etcd cluster is failing and the
	// recovery job was triggered.
	EtcdRecoveryActive ConditionType = "EtcdRecoveryActive"

	// EtcdBackupSucceeded bubbles up from HCP. It indicates the result of the
	// most recent etcd backup. True means the last backup completed successfully;
	// False means a backup is in progress or the last backup failed.
	EtcdBackupSucceeded ConditionType = "EtcdBackupSucceeded"

	// ClusterSizeComputed indicates that a t-shirt size was computed for this HostedCluster.
	// The last transition time for this condition is used to manage how quickly transitions occur.
	ClusterSizeComputed = "ClusterSizeComputed"
	// ClusterSizeTransitionPending indicates that a t-shirt size transition is pending, but has
	// not been applied yet. This may either be due to transition delays on the cluster itself
	// or from management-cluster-wide limits to transition throughput.
	ClusterSizeTransitionPending = "ClusterSizeTransitionPending"
	// ClusterSizeTransitionRequired exposes the next t-shirt size that the cluster will transition to.
	ClusterSizeTransitionRequired = "ClusterSizeTransitionRequired"

	// HostedClusterRestoredFromBackup indicates that the HostedCluster was restored from backup.
	// This condition is set to true when the HostedCluster is restored from backup and the recovery process is complete.
	// This condition is used to track the status of the recovery process and to determine if the HostedCluster
	// is ready to be used after restoration.
	HostedClusterRestoredFromBackup ConditionType = "HostedClusterRestoredFromBackup"

	// DataPlaneConnectionAvailable indicates whether the control plane has a successful
	// network connection to the data plane components.
	// **True** means the control plane can successfully reach the data plane nodes.
	// **False** means there are network connection issues preventing the control plane from reaching the data plane.
	// A failure here suggests potential issues such as: network policy restrictions,
	// firewall rules, missing data plane nodes, or problems with infrastructure
	// components like the konnectivity-agent workload.
	// **Unknown** means the status cannot be determined (e.g., no worker nodes available or unable to inspect).
	DataPlaneConnectionAvailable ConditionType = "DataPlaneConnectionAvailable"

	// ControlPlaneConnectionAvailable indicates whether data plane workloads have a successful
	// network connection to the control plane components. This condition is computed using
	// a 3-replica Deployment that tests the full data path (DNS resolution of kubernetes.default.svc
	// -> advertise address on lo -> apiserver proxy -> KAS on HCP) and reports results to a shared
	// ConfigMap. The HCCO evaluates the staleness of the lastSucceeded timestamp in the ConfigMap.
	// **True** means the data plane can successfully reach the control plane (a recent successful check was recorded).
	// **False** means there are connectivity failures preventing the data plane from reaching the control plane,
	// or the last successful check is stale (older than 5 minutes).
	// **Unknown** means the status cannot be determined due to true inability to inspect (e.g., no worker nodes exist or inspection cannot be performed),
	// not due to missing required components.
	ControlPlaneConnectionAvailable ConditionType = "ControlPlaneConnectionAvailable"

	// AutoNodeEnabled indicates whether AutoNode is configured and operational for this HostedCluster.
	// **True** means AutoNode is configured in the HostedCluster spec and the Karpenter components are fully rolled out and ready.
	// **False / AutoNodeProgressing** means AutoNode is being enabled or disabled — the operation is in progress.
	// **False / AutoNodeNotConfigured** means AutoNode is not configured in the spec and all Karpenter components have been removed.
	AutoNodeEnabled ConditionType = "AutoNodeEnabled"

	// PublicEndpointExposed indicates whether public API server endpoints are
	// currently configured and exposed for this cluster via the management
	// cluster's shared ingress. Status reflects observed state: True means
	// public endpoints are reachable, False means they are not.
	PublicEndpointExposed ConditionType = "PublicEndpointExposed"

	// HostedClusterConfigurationDeprecated indicates whether any deprecated
	// mechanism is being used to configure the hosted cluster. It is intentionally
	// generic so that a single condition can surface any deprecated configuration
	// surface as they are added; the message identifies the specific deprecated
	// mechanism in use.
	// **True** (reason DeprecatedConfigurationInUse) means a deprecated
	// configuration mechanism is set. For example, the deprecated
	// hypershift.openshift.io/kube-apiserver-verbosity-level annotation fires this
	// whenever the annotation is present, even if
	// spec.operatorConfiguration.kubeAPIServer.logLevel is also set and taking
	// precedence, so that users are guided to migrate to the logLevel field and
	// remove the annotation.
	// **False** (reason AsExpected) means no deprecated configuration is in use.
	HostedClusterConfigurationDeprecated ConditionType = "HostedClusterConfigurationDeprecated"

	// IngressDefaultCertificateSynced indicates whether the user-provided default
	// ingress certificate referenced by
	// spec.operatorConfiguration.ingressOperator.defaultCertificate has been
	// synced from the HostedCluster namespace into the control plane namespace.
	// **True** means the referenced Secret was found, contains tls.crt and tls.key,
	// and its data was synced.
	// **False** means the referenced Secret is missing or malformed; in that case
	// the previously synced certificate (or the auto-generated wildcard certificate)
	// keeps serving and the HostedCluster does not become degraded.
	// The condition is absent when no defaultCertificate is configured.
	IngressDefaultCertificateSynced ConditionType = "IngressDefaultCertificateSynced"

	// ManagementClusterResourcePressure indicates whether any control plane pods
	// are experiencing scheduling failures due to resource pressure on the
	// management cluster (e.g., insufficient CPU, memory, or node capacity).
	// **True** means one or more control plane pods cannot be scheduled.
	// **False** means all control plane pods are scheduled or running.
	// **Unknown** means the pod status could not be determined.
	ManagementClusterResourcePressure ConditionType = "ManagementClusterResourcePressure"
)

// Reasons for PublicEndpointExposed condition.
const (
	PublicEndpointSharedIngressConfiguredReason = "SharedIngressConfigured"
	PublicEndpointTopologyPrivateReason         = "TopologyPrivate"
	PublicEndpointConvergenceInProgressReason   = "ConvergenceInProgress"
)

// AWSManagedDNSAvailable indicates whether the managed DNS configuration
// has been successfully created for the hosted cluster. This condition is
// only set when spec.platform.aws.managedDNS is configured.
const AWSManagedDNSAvailable ConditionType = "AWSManagedDNSAvailable"

const (
	AWSManagedDNSSuccessReason = "ManagedDNSSuccess"
	AWSManagedDNSErrorReason   = "ManagedDNSError"
	AWSManagedDNSPendingReason = "NSDelegationPending"
	// EtcdDataEncryptionUpToDate indicates whether all etcd data is encrypted with the
	// currently active encryption key.
	// True: all data confirmed encrypted with the active key.
	// False: re-encryption is in progress or has failed.
	// Absent: encryption is not configured.
	EtcdDataEncryptionUpToDate ConditionType = "EtcdDataEncryptionUpToDate"

	// DeterministicLBIPSupported indicates whether the HostedCluster's
	// deterministic load balancer configuration (loadBalancer.serviceAnnotations
	// and loadBalancer.loadBalancerClass on the APIServer service) is honored by
	// the control plane operator image in use.
	// A False condition means the HostedCluster asks for annotations or an LB
	// class that the control plane operator image predates, so the fields are
	// ignored. Upgrading the control plane release image resolves it; the
	// HostedCluster keeps reconciling in the meantime.
	DeterministicLBIPSupported ConditionType = "DeterministicLBIPSupported"
)

// Reasons.
const (
	StatusUnknownReason = "StatusUnknown"
	AsExpectedReason    = "AsExpected"
	// DeprecatedConfigurationInUseReason is used with the
	// HostedClusterConfigurationDeprecated condition when a deprecated configuration
	// mechanism is set. It indicates the deprecated mechanism is present; it does not
	// imply the mechanism is currently driving configuration, since a non-deprecated
	// field may take precedence over it.
	DeprecatedConfigurationInUseReason = "DeprecatedConfigurationInUse"
	NotFoundReason                     = "NotFound"
	WaitingForAvailableReason          = "WaitingForAvailable"
	SecretNotFoundReason               = "SecretNotFound"
	WaitingForGracePeriodReason        = "WaitingForGracePeriod"
	BlockedReason                      = "Blocked"
	// UnsupportedControlPlaneOperatorReason is used with the
	// DeterministicLBIPSupported, EtcdVolumeSizeUpToDate and EtcdStorageClassUpToDate conditions when the
	// control plane operator image does not implement a feature the HostedCluster
	// has configured.
	UnsupportedControlPlaneOperatorReason = "UnsupportedControlPlaneOperator"
	// EtcdVolumeResizingReason is used with the EtcdVolumeSizeUpToDate condition
	// while the requested size is being applied to the etcd volumes.
	EtcdVolumeResizingReason = "Resizing"
	// EtcdVolumeResizeFailedReason is used with the EtcdVolumeSizeUpToDate condition
	// when a resize was rejected or failed, for example because the StorageClass
	// does not allow volume expansion.
	EtcdVolumeResizeFailedReason = "ResizeFailed"
	// EtcdVolumeExpansionDisabledReason is used with the EtcdVolumeSizeUpToDate
	// condition when an increase is requested but the EtcdVolumeExpansion feature
	// gate is not enabled on the HyperShift Operator.
	EtcdVolumeExpansionDisabledReason = "FeatureGateDisabled"
	// EtcdStorageClassMigratingReason is used with the EtcdStorageClassUpToDate
	// condition while etcd members are moved to the requested StorageClass.
	EtcdStorageClassMigratingReason = "Migrating"
	// EtcdStorageClassMigrationBlockedReason is used with the EtcdStorageClassUpToDate
	// condition when the migration cannot start or continue safely, for example
	// because the StorageClass does not exist or another etcd member is not ready.
	EtcdStorageClassMigrationBlockedReason = "MigrationBlocked"
	// EtcdStorageClassMigrationStalledReason is used with the EtcdStorageClassUpToDate
	// condition when a replaced etcd member did not become ready in time.
	EtcdStorageClassMigrationStalledReason = "MigrationStalled"
	// EtcdStorageClassSingleMemberReason is used with the EtcdStorageClassUpToDate
	// condition when etcd has a single member, which cannot be replaced without
	// losing its data.
	EtcdStorageClassSingleMemberReason = "SingleMemberUnsupported"
	// EtcdStorageClassMigrationDisabledReason is used with the EtcdStorageClassUpToDate
	// condition when a new StorageClass is requested but the EtcdStorageClassMigration
	// feature gate is not enabled on the HyperShift Operator.
	EtcdStorageClassMigrationDisabledReason = "FeatureGateDisabled"

	InfraStatusFailureReason           = "InfraStatusFailure"
	WaitingOnInfrastructureReadyReason = "WaitingOnInfrastructureReady"

	EtcdQuorumAvailableReason     = "QuorumAvailable"
	EtcdWaitingForQuorumReason    = "EtcdWaitingForQuorum"
	EtcdStatefulSetNotFoundReason = "StatefulSetNotFound"
	EtcdRecoveryJobFailedReason   = "EtcdRecoveryJobFailed"

	UnmanagedEtcdMisconfiguredReason = "UnmanagedEtcdMisconfigured"
	UnmanagedEtcdAsExpected          = "UnmanagedEtcdAsExpected"

	FromClusterVersionReason = "FromClusterVersion"

	InvalidConfigurationReason            = "InvalidConfiguration"
	KubeconfigWaitingForCreateReason      = "KubeconfigWaitingForCreate"
	UnsupportedHostedClusterReason        = "UnsupportedHostedCluster"
	InsufficientClusterCapabilitiesReason = "InsufficientClusterCapabilities"
	OIDCConfigurationInvalidReason        = "OIDCConfigurationInvalid"
	ProxyCABundleInvalidReason            = "ProxyCABundleInvalid"
	PlatformCredentialsNotFoundReason     = "PlatformCredentialsNotFound"
	IngressServiceAccountNotFoundReason   = "IngressServiceAccountNotFound"
	InvalidImageReason                    = "InvalidImage"
	InvalidIdentityProvider               = "InvalidIdentityProvider"
	PayloadArchNotFoundReason             = "PayloadArchNotFound"

	InfraClusterNetworkReadFailedReason         = "InfraClusterNetworkReadFailed"
	InfraClusterNetworkPolicyCreateFailedReason = "InfraClusterNetworkPolicyCreateFailed"

	InvalidIAMRoleReason = "InvalidIAMRole"

	InvalidAzureCredentialsReason = "InvalidAzureCredentials"
	AzureErrorReason              = "AzureError"
	// PrivateKeyVaultValidationPendingReason is used with ValidAzureKMSConfig when a
	// private Key Vault cannot be probed yet because the private router that relays
	// the connection is not available. It is transient: the next reconcile retries
	// and resolves the condition to True or False.
	PrivateKeyVaultValidationPendingReason = "PrivateKeyVaultValidationPending"

	ExternalDNSHostNotReachableReason = "ExternalDNSHostNotReachable"

	KASLoadBalancerNotReachableReason = "KASLoadBalancerNotReachable"

	MissingReleaseImagesReason = "MissingReleaseImages"

	ReconciliationPausedConditionReason             = "ReconciliationPaused"
	ReconciliationInvalidPausedUntilConditionReason = "InvalidPausedUntilValue"

	KubeVirtSuboptimalMTUReason = "KubeVirtSuboptimalMTUDetected"

	KubeVirtNodesLiveMigratableReason = "KubeVirtNodesNotLiveMigratable"

	RecoveryFinishedReason = "RecoveryFinished"

	ReconcileErrorReason = "ReconcileError"

	// IngressDefaultCertificateInvalidReason is used when the referenced default
	// ingress certificate Secret exists but does not contain the required tls.crt
	// and tls.key entries.
	IngressDefaultCertificateInvalidReason = "InvalidCertificateSecret"

	// IngressDefaultCertificatePlatformNotSupportedReason is used when a default
	// ingress certificate is configured on a platform whose ingress controller does
	// not consume it (e.g. IBM Cloud), so the certificate is intentionally not synced.
	IngressDefaultCertificatePlatformNotSupportedReason = "PlatformNotSupported"

	CloudResourcesCleanupSkippedReason = "CloudResourcesCleanupSkipped"

	CloudResourcesDeletionTimedOutReason = "CloudResourcesDeletionTimedOut"

	DataPlaneConnectionNoKonnectivityAgentPodsNotFoundReason = "KonnectivityAgentPodsNotFound"

	DataPlaneConnectionLogsAccessFailedReason = "LogsAccessFailed"

	DataPlaneConnectionNoWorkerNodesAvailableReason = "NoWorkerNodesAvailable"

	ControlPlaneConnectionKASAccessFailedReason = "KASAccessFailed"

	ControlPlaneConnectionCheckStaleReason = "ConnectionCheckStale"

	ControlPlaneConnectionConfigMapNotFoundReason = "ConfigMapNotFound"

	ControlPlaneConnectionNoWorkerNodesAvailableReason = "NoWorkerNodesAvailable"

	ControlPlaneComponentsNotAvailable = "ComponentsNotAvailable"

	AutoNodeNotConfiguredReason    = "AutoNodeNotConfigured"
	AutoNodeProgressingReason      = "AutoNodeProgressing"
	AutoNodeEvaluationFailedReason = "AutoNodeEvaluationFailed"

	// Reasons for the GCPFirewallRulesReady condition.
	// GCPFirewallInsufficientPermissions is set when the GCP API returns a 403,
	// typically because the ctrlplane-op service account has not been granted
	// roles/compute.securityAdmin. This is the primary existing-cluster case and
	// is recoverable by re-running the IAM setup.
	GCPFirewallInsufficientPermissions = "GCPFirewallInsufficientPermissions"
	// GCPFirewallWaitingForCredentials is set when the Workload Identity Federation
	// token is not yet available, so the Compute client cannot be built.
	GCPFirewallWaitingForCredentials = "GCPFirewallWaitingForCredentials"
	// GCPFirewallWaitingForInfra is set when the HCP's GCP project or VPC cannot
	// yet be resolved.
	GCPFirewallWaitingForInfra = "GCPFirewallWaitingForInfra"
	// GCPFirewallOwnershipConflict is set when a same-named firewall rule exists
	// but is not owned by (or is incompatible with) the control-plane-operator, so
	// it is left untouched.
	GCPFirewallOwnershipConflict = "GCPFirewallOwnershipConflict"
	// GCPFirewallInvalidConfiguration is set when the derived firewall request is
	// rejected for a reason that cannot succeed on retry (e.g. an infra ID that
	// yields a firewall name over GCP's 63-character RFC1035 limit, or an
	// otherwise malformed request). It requires a configuration or code change,
	// not a retry, so it is reported as a terminal, actionable state rather than
	// being masked as waiting for infrastructure.
	GCPFirewallInvalidConfiguration = "GCPFirewallInvalidConfiguration"

	ReadOnlyRolloutInProgressReason = "ReadOnlyRolloutInProgress"
	WritePromotionInProgressReason  = "WritePromotionInProgress"
	ReEncryptionInProgressReason    = "ReEncryptionInProgress"
	ReEncryptionCompletedReason     = "ReEncryptionCompleted"
	ReEncryptionFailedReason        = "ReEncryptionFailed"
	ReEncryptionWaitingForKASReason = "ReEncryptionWaitingForKASConvergence"

	PodSchedulingFailedReason              = "PodSchedulingFailed"
	CrashLoopBackOffReason                 = "CrashLoopBackOff"
	ImagePullBackOffReason                 = "ImagePullBackOff"
	RouteNotAdmittedReason                 = "RouteNotAdmitted"
	ControlPlanePodStatusUnavailableReason = "ControlPlanePodStatusUnavailable"
	NoPressureReason                       = "NoPressure"
)

// Messages.
const (
	// AllIsWellMessage is standard message.
	AllIsWellMessage = "All is well"
)
