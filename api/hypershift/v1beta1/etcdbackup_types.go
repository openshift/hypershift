package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func init() {
	SchemeBuilder.Register(func(scheme *runtime.Scheme) error {
		scheme.AddKnownTypes(SchemeGroupVersion,
			&HCPEtcdBackup{},
			&HCPEtcdBackupList{},
		)
		return nil
	})
}

// Condition types and reasons for HCPEtcdBackup.
const (
	// BackupCompleted indicates whether the etcd backup has completed.
	BackupCompleted ConditionType = "BackupCompleted"

	BackupSucceededReason             string = "BackupSucceeded"
	BackupFailedReason                string = "BackupFailed"
	BackupInProgressReason            string = "BackupInProgress"
	BackupRejectedReason              string = "BackupRejected"
	BackupWaitingForCredentialsReason string = "BackupWaitingForCredentials"
	EtcdUnhealthyReason               string = "EtcdUnhealthy"
	// BackupResultIncompleteReason indicates the backup Job succeeded but the
	// shard snapshot results it reported do not contain exactly one valid
	// entry per expected shard (missing, duplicate, or unexpected entries).
	BackupResultIncompleteReason string = "BackupResultIncomplete"
	// BackupResultExtractionFailedReason indicates the shard snapshot results
	// could not be extracted from the completed backup Job (for example the
	// pod or its termination message is gone), after bounded retries.
	BackupResultExtractionFailedReason string = "BackupResultExtractionFailed"
	// BackupWaitingForCPOCapabilityReason indicates a multi-shard backup is
	// waiting because the deployed control plane operator image does not (yet)
	// advertise multi-shard etcd backup support on the HostedControlPlane
	// (the multi-shard backup capability label is absent).
	BackupWaitingForCPOCapabilityReason string = "BackupWaitingForCPOCapability"
)

// HCPEtcdBackupStorageType is the type of storage for etcd backups.
// +kubebuilder:validation:Enum=S3;AzureBlob
type HCPEtcdBackupStorageType string

const (
	// S3BackupStorage indicates that the backup is stored in AWS S3.
	S3BackupStorage HCPEtcdBackupStorageType = "S3"

	// AzureBlobBackupStorage indicates that the backup is stored in Azure Blob Storage.
	AzureBlobBackupStorage HCPEtcdBackupStorageType = "AzureBlob"
)

// SecretReference contains a reference to a Secret by name.
// The Secret must exist in the same namespace as the referencing resource.
type SecretReference struct {
	// name is the name of the Secret. It must be a valid DNS-1123 subdomain: at most
	// 253 characters, consisting of lowercase alphanumeric characters, hyphens, and periods.
	// Each period-separated segment must start and end with an alphanumeric character.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$')",message="name must consist only of lowercase alphanumeric characters, hyphens, and periods. Each period-separated segment must start and end with an alphanumeric character."
	Name string `json:"name,omitempty"`
}

// HCPEtcdBackupSpec defines the desired state of HCPEtcdBackup.
// HCPEtcdBackup is a one-shot backup request; the entire spec is immutable once created.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="HCPEtcdBackupSpec is immutable"
type HCPEtcdBackupSpec struct {
	// storage defines the cloud storage backend where the etcd snapshot will be uploaded.
	// +required
	Storage HCPEtcdBackupStorage `json:"storage,omitzero"`
}

// HCPEtcdBackupStorage defines the cloud storage backend configuration for the backup.
// Exactly one storage backend must be specified, matching the storageType discriminator.
// +union
// +kubebuilder:validation:XValidation:rule="self.storageType == 'S3' ? has(self.s3) : !has(self.s3)",message="s3 configuration is required when storageType is S3, and forbidden otherwise"
// +kubebuilder:validation:XValidation:rule="self.storageType == 'AzureBlob' ? has(self.azureBlob) : !has(self.azureBlob)",message="azureBlob configuration is required when storageType is AzureBlob, and forbidden otherwise"
type HCPEtcdBackupStorage struct {
	// storageType specifies the type of cloud storage backend for the etcd backup.
	// Valid values are "S3" for AWS S3 storage and "AzureBlob" for Azure Blob Storage.
	// +unionDiscriminator
	// +required
	StorageType HCPEtcdBackupStorageType `json:"storageType,omitempty"`

	// s3 specifies the S3 storage configuration for the etcd backup.
	// Required when storageType is "S3", and forbidden otherwise.
	// +optional
	// +unionMember
	S3 HCPEtcdBackupS3 `json:"s3,omitzero"`

	// azureBlob specifies the Azure Blob storage configuration for the etcd backup.
	// Required when storageType is "AzureBlob", and forbidden otherwise.
	// +optional
	// +unionMember
	AzureBlob HCPEtcdBackupAzureBlob `json:"azureBlob,omitzero"`
}

// HCPEtcdBackupS3 defines the S3 storage configuration for etcd backups.
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.kmsKeyARN) || has(self.kmsKeyARN)",message="kmsKeyARN cannot be removed once set"
type HCPEtcdBackupS3 struct {
	// bucket is the name of the S3 bucket where backups are stored.
	// Must be 3-63 characters, lowercase letters, numbers, hyphens, and periods only.
	// Must start and end with a letter or number. Consecutive periods are not allowed.
	// See https://docs.aws.amazon.com/AmazonS3/latest/userguide/bucketnamingrules.html
	// +required
	// +kubebuilder:validation:MinLength=3
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9][a-z0-9.-]*[a-z0-9]$')",message="bucket must consist of lowercase letters, numbers, hyphens, and periods, and must start and end with a letter or number"
	// +kubebuilder:validation:XValidation:rule="!self.contains('..')",message="bucket must not contain consecutive periods"
	Bucket string `json:"bucket,omitempty"`

	// region is the AWS region where the S3 bucket is located (e.g. "us-east-1").
	// Must be a valid AWS region identifier: lowercase letters, digits, and hyphens.
	// Must start and end with an alphanumeric character, no consecutive hyphens.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z][a-z0-9-]*[a-z0-9]$')",message="region must consist of lowercase letters, digits, and hyphens, must start with a letter and end with an alphanumeric character"
	// +kubebuilder:validation:XValidation:rule="!self.contains('--')",message="region must not contain consecutive hyphens"
	Region string `json:"region,omitempty"`

	// keyPrefix is the S3 key prefix for the backup file.
	// Must consist of safe S3 object key characters: alphanumeric characters,
	// forward slashes, hyphens, underscores, periods, exclamation marks,
	// asterisks, single quotes, and parentheses.
	// See https://docs.aws.amazon.com/AmazonS3/latest/userguide/object-keys.html
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-zA-Z0-9!_.*\\'()/-]+$')",message="keyPrefix must consist of safe S3 key characters: alphanumeric characters, forward slashes, hyphens, underscores, periods, exclamation marks, asterisks, single quotes, and parentheses"
	KeyPrefix string `json:"keyPrefix,omitempty"`

	// credentials references a Secret containing AWS credentials for uploading
	// to S3. The Secret must exist in the Hypershift Operator namespace and contain a
	// 'credentials' key with a valid AWS credentials file.
	// +required
	Credentials SecretReference `json:"credentials,omitzero"`

	// kmsKeyARN is the ARN of the KMS key used for server-side encryption of the backup.
	// Must be a valid AWS KMS key ARN in the format
	// "arn:<partition>:kms:<region>:<account-id>:key/<key-id>"
	// where partition is one of aws, aws-cn, or aws-us-gov.
	// This field is immutable once set and cannot be removed.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:XValidation:rule="self.matches('^arn:(aws|aws-cn|aws-us-gov):kms:[a-z0-9-]+:[0-9]{12}:key/[a-zA-Z0-9-]+$')",message="kmsKeyARN must be a valid AWS KMS key ARN (arn:<partition>:kms:<region>:<account-id>:key/<key-id>)"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="kmsKeyARN is immutable"
	KMSKeyARN string `json:"kmsKeyARN,omitempty"`
}

// HCPEtcdBackupAzureBlob defines the Azure Blob storage configuration for etcd backups.
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.encryptionKeyURL) || has(self.encryptionKeyURL)",message="encryptionKeyURL cannot be removed once set"
type HCPEtcdBackupAzureBlob struct {
	// container is the name of the Azure Blob container where backups are stored.
	// Must be 3-63 characters, lowercase letters, numbers, and hyphens only.
	// Must start and end with a letter or number. Consecutive hyphens are not allowed.
	// See https://learn.microsoft.com/en-us/rest/api/storageservices/naming-and-referencing-containers--blobs--and-metadata#container-names
	// +required
	// +kubebuilder:validation:MinLength=3
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([a-z0-9-]*[a-z0-9])?$')",message="container must consist of lowercase letters, numbers, and hyphens, and must start and end with a letter or number"
	// +kubebuilder:validation:XValidation:rule="!self.contains('--')",message="container must not contain consecutive hyphens"
	Container string `json:"container,omitempty"`

	// storageAccount is the name of the Azure Storage Account.
	// Must be 3-24 characters, lowercase letters and numbers only.
	// See https://learn.microsoft.com/en-us/azure/storage/common/storage-account-overview#storage-account-name
	// +required
	// +kubebuilder:validation:MinLength=3
	// +kubebuilder:validation:MaxLength=24
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]+$')",message="storageAccount must consist of lowercase letters and numbers only"
	StorageAccount string `json:"storageAccount,omitempty"`

	// keyPrefix is the blob name prefix for the backup file.
	// Must consist of valid blob name characters: alphanumeric characters, forward slashes,
	// hyphens, underscores, and periods.
	// See https://learn.microsoft.com/en-us/rest/api/storageservices/naming-and-referencing-containers--blobs--and-metadata#blob-names
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-zA-Z0-9/_.-]+$')",message="keyPrefix must consist of alphanumeric characters, forward slashes, hyphens, underscores, and periods"
	KeyPrefix string `json:"keyPrefix,omitempty"`

	// credentials references a Secret containing Azure credentials for uploading
	// to Blob Storage. The Secret must exist in the Hypershift Operator namespace.
	// +required
	Credentials SecretReference `json:"credentials,omitzero"`

	// encryptionKeyURL is the URL of the Azure Key Vault or Managed HSM key used for encryption.
	// Key Vault URLs are supported in Azure Public Cloud (vault.azure.net), Azure US Government Cloud (vault.usgovcloudapi.net), Azure China Cloud (vault.azure.cn), Azure German Cloud (vault.microsoftazure.de), and Azure Bleu Cloud (vault.sovcloud-api.fr).
	// Managed HSM URLs are supported in Azure Public Cloud (managedhsm.azure.net), Azure US Government Cloud (managedhsm.usgovcloudapi.net), Azure China Cloud (managedhsm.azure.cn), Azure German Cloud (managedhsm.microsoftazure.de), and Azure Bleu Cloud (managedhsm.sovcloud-api.fr).
	// Supporting another cloud requires adding its DNS suffix to this validation and the Azure endpoint resolver.
	// This field is immutable once set and cannot be removed.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=210
	// +kubebuilder:validation:XValidation:rule="self.matches('^https://[a-zA-Z0-9-]+\\\\.(vault\\\\.(azure\\\\.net|usgovcloudapi\\\\.net|azure\\\\.cn|microsoftazure\\\\.de|sovcloud-api\\\\.fr)|managedhsm\\\\.(azure\\\\.net|usgovcloudapi\\\\.net|azure\\\\.cn|microsoftazure\\\\.de|sovcloud-api\\\\.fr))/keys/[a-zA-Z0-9-]+(/[a-zA-Z0-9]+)?$')",message="encryptionKeyURL must be a valid Azure Key Vault or Managed HSM HTTPS URL"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="encryptionKeyURL is immutable"
	EncryptionKeyURL string `json:"encryptionKeyURL,omitempty"`
}

// HCPEtcdBackupStatus defines the observed state of HCPEtcdBackup.
// +kubebuilder:validation:MinProperties=1
type HCPEtcdBackupStatus struct {
	// conditions contains details for the current state of the etcd backup.
	// The following condition types are expected:
	// - "BackupCompleted": indicates whether the etcd backup has completed (True=success, False=failure).
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=10
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// snapshotURL is the URL of the completed backup snapshot in cloud storage.
	// This field contains the default shard's snapshot URL for backward compatibility.
	// New consumers should prefer shardSnapshots.
	// It is written by the backup controller, not by users.
	// When set, it must be between 1 and 2048 characters and the same rule
	// applies to both schemes: an https or s3 scheme, "://", and a non-empty
	// authority. Everything after the authority is unconstrained, so path
	// segments, query parameters and fragments are all accepted and presigned
	// https URLs (whose credential and signature live in the query string)
	// fit. User information in the authority (https://user:password@host/key)
	// is not rejected by this rule, although HyperShift never produces it.
	// Note that the restore fields this value is eventually fed to
	// (spec.etcd.managed.storage.restoreSnapshotURL and
	// spec.etcd.managed.shards[].restoreSnapshotURL on HostedCluster) accept
	// https only, so an s3 URL must be presigned before it can be restored.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:XValidation:rule="self.matches('^(https|s3)://[^/]+')",message="snapshotURL must be a valid URL with scheme https or s3 and a non-empty authority"
	SnapshotURL string `json:"snapshotURL,omitempty"`

	// shardSnapshots contains the snapshot URLs for each etcd shard that was
	// backed up. When etcd sharding is not enabled, this list contains a single
	// entry for the default shard. Each entry maps a shard name to its snapshot URL.
	// It contains between 1 and 11 entries (1 default shard plus up to 10 named
	// shards). When omitted, no backup has completed yet: the field is only
	// populated by the backup controller after a successful upload.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=11
	ShardSnapshots []HCPEtcdShardSnapshot `json:"shardSnapshots,omitempty"`

	// encryptionMetadata contains metadata about the encryption of the backup.
	// When present, at least one platform-specific encryption block must be set.
	// +optional
	EncryptionMetadata HCPEtcdBackupEncryptionMetadata `json:"encryptionMetadata,omitzero"`

	// attemptKeyPrefix is the object key prefix used by the most recent
	// backup attempt for this HCPEtcdBackup, in the format
	// "<keyPrefix>/<unix-timestamp>" (e.g. "backups/my-cluster/1731400000").
	// It is written by the backup controller, not by users, and only for
	// multi-shard backups: the legacy single-shard uploader picks its own
	// timestamp.
	// The keyPrefix part is normalized before it is recorded - trailing
	// slashes are removed, and "root" is substituted when nothing remains
	// (the spec admits keyPrefix "/") - so the recorded value always has a
	// non-empty first path segment. A degenerate value such as
	// "//123456789", whose keyPrefix part is empty, is therefore never
	// published by HyperShift even though the format rule below admits it; it
	// would identify objects written at the bucket root for an empty prefix.
	// Objects written by the attempt are <attemptKeyPrefix>/<shard>.db for
	// multi-shard backups, or <attemptKeyPrefix>.db for single-shard backups.
	// The field lets operators identify and clean up objects left behind by
	// failed attempts, which are not deleted automatically.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:XValidation:rule="self.matches('^.+/[0-9]+$')",message="attemptKeyPrefix must be in the format <keyPrefix>/<unix-timestamp>"
	AttemptKeyPrefix string `json:"attemptKeyPrefix,omitempty"`
}

// MissingPersistentShards returns the public shard identities of the
// persistent (non-EmptyDir) shards in the given ManagedEtcdSpec that have no
// entry in the per-shard backup mapping; the default shard is always
// expected. An empty result means every persistent shard is represented.
// Consumers of the mapping during restore (the OADP HyperShift plugin, and
// the restore validation in the control plane operator) use this to fail a
// restore whose archived mapping does not cover every persistent shard,
// instead of silently starting those shards with empty data directories.
func MissingPersistentShards(mapping []HCPEtcdShardSnapshot, managed *ManagedEtcdSpec) []string {
	covered := make(map[string]struct{}, len(mapping))
	for _, entry := range mapping {
		covered[entry.Name] = struct{}{}
	}
	var missing []string
	if _, ok := covered["default"]; !ok {
		missing = append(missing, "default")
	}
	if managed != nil {
		for _, shard := range managed.Shards {
			if shard.Storage.Type == EmptyDirEtcdShardStorage {
				continue
			}
			if _, ok := covered[shard.Name]; !ok {
				missing = append(missing, shard.Name)
			}
		}
	}
	return missing
}

// HCPEtcdShardSnapshot represents the snapshot URL for a single etcd shard.
type HCPEtcdShardSnapshot struct {

	// name is the public shard identity: "default" for the default shard,
	// or the exact ManagedEtcdShardSpec.name for a named shard
	// (e.g., "events"). It is a DNS1123 label matching the shard's
	// spec name, or the reserved value "default".
	// It must be between 1 and 63 characters.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name,omitempty"`

	// snapshotURL is the URL of the snapshot in cloud storage.
	// It must be between 1 and 2048 characters and follow the same rule as the
	// top-level snapshotURL field: an https or s3 scheme, "://", and a
	// non-empty authority, with anything after the authority (path, query
	// parameters, fragments) unconstrained so presigned URLs fit.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:XValidation:rule="self.matches('^(https|s3)://[^/]+')",message="snapshotURL must be a valid URL with scheme https or s3 and a non-empty authority"
	SnapshotURL string `json:"snapshotURL,omitempty"`
}

// HCPEtcdBackupEncryptionMetadata contains platform-specific metadata about the
// encryption applied to the backup artifact in cloud storage.
// The presence of a platform block indicates that encryption was applied.
// +kubebuilder:validation:MinProperties=1
// +kubebuilder:validation:MaxProperties=1
type HCPEtcdBackupEncryptionMetadata struct {
	// aws contains AWS-specific encryption metadata for the backup.
	// +optional
	AWS HCPEtcdBackupEncryptionMetadataAWS `json:"aws,omitzero"`

	// azure contains Azure-specific encryption metadata for the backup.
	// +optional
	Azure HCPEtcdBackupEncryptionMetadataAzure `json:"azure,omitzero"`
}

// HCPEtcdBackupEncryptionMetadataAWS contains AWS-specific encryption metadata.
// The values here reflect the encryption settings from the HCPEtcdBackupConfig input.
type HCPEtcdBackupEncryptionMetadataAWS struct {
	// kmsKeyARN is the ARN of the KMS key used for server-side encryption of the backup in S3.
	// Must be a valid AWS KMS key ARN in the format
	// "arn:<partition>:kms:<region>:<account-id>:key/<key-id>"
	// where partition is one of aws, aws-cn, or aws-us-gov.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:XValidation:rule="self.matches('^arn:(aws|aws-cn|aws-us-gov):kms:[a-z0-9-]+:[0-9]{12}:key/[a-zA-Z0-9-]+$')",message="kmsKeyARN must be a valid AWS KMS key ARN (arn:<partition>:kms:<region>:<account-id>:key/<key-id>)"
	KMSKeyARN string `json:"kmsKeyARN,omitempty"`
}

// HCPEtcdBackupEncryptionMetadataAzure contains Azure-specific encryption metadata.
// The values here reflect the encryption settings from the HCPEtcdBackupConfig input.
type HCPEtcdBackupEncryptionMetadataAzure struct {
	// encryptionKeyURL is the URL of the Azure Key Vault or Managed HSM key used for encryption of the backup.
	// Key Vault URLs are supported in Azure Public Cloud (vault.azure.net), Azure US Government Cloud (vault.usgovcloudapi.net), Azure China Cloud (vault.azure.cn), Azure German Cloud (vault.microsoftazure.de), and Azure Bleu Cloud (vault.sovcloud-api.fr).
	// Managed HSM URLs are supported in Azure Public Cloud (managedhsm.azure.net), Azure US Government Cloud (managedhsm.usgovcloudapi.net), Azure China Cloud (managedhsm.azure.cn), Azure German Cloud (managedhsm.microsoftazure.de), and Azure Bleu Cloud (managedhsm.sovcloud-api.fr).
	// Supporting another cloud requires adding its DNS suffix to this validation and the Azure endpoint resolver.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=210
	// +kubebuilder:validation:XValidation:rule="self.matches('^https://[a-zA-Z0-9-]+\\\\.(vault\\\\.(azure\\\\.net|usgovcloudapi\\\\.net|azure\\\\.cn|microsoftazure\\\\.de|sovcloud-api\\\\.fr)|managedhsm\\\\.(azure\\\\.net|usgovcloudapi\\\\.net|azure\\\\.cn|microsoftazure\\\\.de|sovcloud-api\\\\.fr))/keys/[a-zA-Z0-9-]+(/[a-zA-Z0-9]+)?$')",message="encryptionKeyURL must be a valid Azure Key Vault or Managed HSM HTTPS URL"
	EncryptionKeyURL string `json:"encryptionKeyURL,omitempty"`
}

// +genclient
// +kubebuilder:object:root=true
// +kubebuilder:resource:path=hcpetcdbackups,scope=Namespaced,shortName=hcpetcdbk
// +kubebuilder:storageversion
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Completed",type="string",JSONPath=".status.conditions[?(@.type==\"BackupCompleted\")].status",description="Backup completion status"
// +kubebuilder:printcolumn:name="URL",type="string",JSONPath=".status.snapshotURL",description="Snapshot URL"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +openshift:enable:FeatureGate=HCPEtcdBackup

// HCPEtcdBackup represents a request to back up etcd for a hosted control plane.
// This resource is feature-gated behind the HCPEtcdBackup feature gate.
type HCPEtcdBackup struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the metadata for the HCPEtcdBackup.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// spec is the specification for the HCPEtcdBackup.
	// +required
	Spec HCPEtcdBackupSpec `json:"spec,omitzero"`
	// status is the status of the HCPEtcdBackup.
	// +optional
	Status HCPEtcdBackupStatus `json:"status,omitzero"`
}

// HCPEtcdBackupList contains a list of HCPEtcdBackup.
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type HCPEtcdBackupList struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is standard list metadata.
	// +optional
	metav1.ListMeta `json:"metadata,omitempty"`
	// items is the list of HCPEtcdBackups.
	// +required
	Items []HCPEtcdBackup `json:"items,omitempty"`
}

// HCPEtcdBackupConfigPlatform identifies the cloud platform for backup encryption configuration.
// +kubebuilder:validation:Enum=AWS;Azure
type HCPEtcdBackupConfigPlatform string

const (
	// AWSBackupConfigPlatform indicates AWS KMS encryption for backup artifacts.
	AWSBackupConfigPlatform HCPEtcdBackupConfigPlatform = "AWS"

	// AzureBackupConfigPlatform indicates Azure Key Vault encryption for backup artifacts.
	AzureBackupConfigPlatform HCPEtcdBackupConfigPlatform = "Azure"
)

// HCPEtcdBackupConfig defines the backup encryption configuration that is propagated
// from the HostedCluster to the HostedControlPlane via ManagedEtcdSpec.
// Exactly one platform-specific block must be specified, matching the platform discriminator.
// +union
// +kubebuilder:validation:XValidation:rule="self.platform == 'AWS' ? has(self.aws) : !has(self.aws)",message="aws configuration is required when platform is AWS, and forbidden otherwise"
// +kubebuilder:validation:XValidation:rule="self.platform == 'Azure' ? has(self.azure) : !has(self.azure)",message="azure configuration is required when platform is Azure, and forbidden otherwise"
type HCPEtcdBackupConfig struct {
	// platform specifies the cloud platform for backup encryption configuration.
	// Valid values are "AWS" for AWS KMS encryption and "Azure" for Azure Key Vault encryption.
	// +unionDiscriminator
	// +required
	Platform HCPEtcdBackupConfigPlatform `json:"platform,omitempty"`

	// aws contains AWS-specific backup encryption configuration.
	// Required when platform is "AWS", and forbidden otherwise.
	// +optional
	// +unionMember
	AWS HCPEtcdBackupConfigAWS `json:"aws,omitzero"`

	// azure contains Azure-specific backup encryption configuration.
	// Required when platform is "Azure", and forbidden otherwise.
	// +optional
	// +unionMember
	Azure HCPEtcdBackupConfigAzure `json:"azure,omitzero"`
}

// HCPEtcdBackupConfigAWS defines AWS-specific encryption settings for etcd backups.
type HCPEtcdBackupConfigAWS struct {
	// kmsKeyARN is the ARN of the AWS KMS key to use for encrypting etcd backup artifacts in S3.
	// Must be a valid AWS KMS key ARN in the format
	// "arn:<partition>:kms:<region>:<account-id>:key/<key-id>"
	// where partition is one of aws, aws-cn, or aws-us-gov.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:XValidation:rule="self.matches('^arn:(aws|aws-cn|aws-us-gov):kms:[a-z0-9-]+:[0-9]{12}:key/[a-zA-Z0-9-]+$')",message="kmsKeyARN must be a valid AWS KMS key ARN (arn:<partition>:kms:<region>:<account-id>:key/<key-id>)"
	KMSKeyARN string `json:"kmsKeyARN,omitempty"`
}

// HCPEtcdBackupConfigAzure defines Azure-specific encryption settings for etcd backups.
type HCPEtcdBackupConfigAzure struct {
	// encryptionKeyURL is the URL of the Azure Key Vault or Managed HSM key to use for encrypting etcd backup artifacts.
	// Key Vault URLs are supported in Azure Public Cloud (vault.azure.net), Azure US Government Cloud (vault.usgovcloudapi.net), Azure China Cloud (vault.azure.cn), Azure German Cloud (vault.microsoftazure.de), and Azure Bleu Cloud (vault.sovcloud-api.fr).
	// Managed HSM URLs are supported in Azure Public Cloud (managedhsm.azure.net), Azure US Government Cloud (managedhsm.usgovcloudapi.net), Azure China Cloud (managedhsm.azure.cn), Azure German Cloud (managedhsm.microsoftazure.de), and Azure Bleu Cloud (managedhsm.sovcloud-api.fr).
	// Supporting another cloud requires adding its DNS suffix to this validation and the Azure endpoint resolver.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=210
	// +kubebuilder:validation:XValidation:rule="self.matches('^https://[a-zA-Z0-9-]+\\\\.(vault\\\\.(azure\\\\.net|usgovcloudapi\\\\.net|azure\\\\.cn|microsoftazure\\\\.de|sovcloud-api\\\\.fr)|managedhsm\\\\.(azure\\\\.net|usgovcloudapi\\\\.net|azure\\\\.cn|microsoftazure\\\\.de|sovcloud-api\\\\.fr))/keys/[a-zA-Z0-9-]+(/[a-zA-Z0-9]+)?$')",message="encryptionKeyURL must be a valid Azure Key Vault or Managed HSM HTTPS URL"
	EncryptionKeyURL string `json:"encryptionKeyURL,omitempty"`
}
