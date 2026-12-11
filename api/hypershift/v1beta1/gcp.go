package v1beta1

// GCPResourceReference represents a reference to a GCP resource by name.
// Follows GCP naming patterns (name-based APIs, not ID-based like AWS).
// See https://google.aip.dev/122 for GCP resource name standards.
type GCPResourceReference struct {
	// name is the name of the GCP resource.
	// Must conform to GCP resource naming standards: lowercase letters, numbers, and hyphens only.
	// Must start with a lowercase letter and end with a lowercase letter or number, max 63 characters.
	// Pattern: "^[a-z]([-a-z0-9]*[a-z0-9])?$" (max 63 chars), per GCP naming requirements.
	// See https://cloud.google.com/compute/docs/naming-resources for details.
	//
	// +required
	Name GCPResourceName `json:"name,omitempty"`
}

// GCPResourceLabel is a label to apply to GCP resources created for the cluster.
// Labels are key-value pairs used for organizing and managing GCP resources.
// See https://cloud.google.com/compute/docs/labeling-resources for GCP labeling guidance.
type GCPResourceLabel struct {
	// key is the key part of the label. A label key can have a maximum of 63 characters and cannot be empty.
	// For Compute Engine resources (VMs, disks, networks created by CAPG), keys must:
	// - Start with a lowercase letter
	// - Contain only lowercase letters, digits, underscores, or hyphens
	// - End with a lowercase letter or digit (not a hyphen or underscore)
	// - Be 1-63 characters long
	// GCP reserves the 'goog' prefix for system labels, with the exception of
	// 'goog-partner-solution' which Google requires for partner attribution tracking.
	// See https://cloud.google.com/compute/docs/labeling-resources for Compute Engine label requirements.
	//
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z]([_a-z0-9-]{0,61}[a-z0-9])?$')",message="key must start with a lowercase letter, contain only lowercase letters, digits, underscores, or hyphens, and end with a letter or digit"
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('goog') || self == 'goog-partner-solution'",message="Label keys starting with the reserved 'goog' prefix are not allowed (exception: 'goog-partner-solution')"
	Key string `json:"key,omitempty"`

	// value is the value part of the label. A label value can have a maximum of 63 characters.
	// Empty values are allowed by GCP. If non-empty, it must start with a lowercase letter,
	// contain only lowercase letters, digits, underscores, or hyphens, and end with a lowercase letter or digit.
	// See https://cloud.google.com/compute/docs/labeling-resources for Compute Engine label requirements.
	//
	// +required
	// +kubebuilder:validation:MinLength=0
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self.matches('^$|^[a-z]([_a-z0-9-]{0,61}[a-z0-9])?$')",message="value must be empty or start with a lowercase letter, contain only lowercase letters, digits, underscores, or hyphens, and end with a letter or digit"
	Value *string `json:"value,omitempty"`
}

// GCPResourceTag selects a pre-existing Google Cloud Resource Manager tag by
// its parent, short key, and short value. The tag must be defined in the
// HostedCluster project or an organization before the cluster is created.
// See https://cloud.google.com/resource-manager/docs/tags/tags-overview.
type GCPResourceTag struct {
	// parentID is the ID of the project or organization that defines the TagKey.
	// When omitted, the HostedCluster's GCP project is used.
	// An explicit value must be the HostedCluster's GCP project ID or a numeric
	// organization ID. A numeric value is treated as an organization ID; project
	// numbers are not supported.
	// An organization ID consists of 1 to 32 decimal digits and must not start with 0.
	// A project ID is 6 to 30 characters long, contains only lowercase letters, digits
	// and hyphens, starts with a letter and must not end with a hyphen.
	//
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule="self.matches('(^[1-9][0-9]{0,31}$)|(^[a-z][a-z0-9-]{4,28}[a-z0-9]$)')",message="parentID must be a numeric organization ID or a valid GCP project ID"
	ParentID string `json:"parentID,omitempty"`

	// key is required and is the short name of the pre-existing Resource Manager TagKey.
	// A key is 1-63 characters, begins and ends with
	// an ASCII alphanumeric character, and may contain letters, digits, '.',
	// '_', or '-' between them.
	//
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-zA-Z0-9]([0-9A-Za-z_.-]{0,61}[a-zA-Z0-9])?$')",message="key must start and end with an ASCII letter or digit and contain only ASCII letters, digits, '.', '_' or '-'"
	Key string `json:"key,omitempty"`

	// value is required and is the short name of the pre-existing Resource Manager TagValue for
	// key. Exactly one value for a TagKey can be attached to a resource. A value
	// is 1-63 characters, begins and ends with an ASCII alphanumeric character,
	// and may contain ASCII letters and digits, `_-.@%=+:,*#&()[]{}`, and
	// spaces between them.
	//
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-zA-Z0-9]([0-9A-Za-z_.@%=+:,*#&()\\\\[\\\\]{}\\\\- ]{0,61}[a-zA-Z0-9])?$')",message="value must start and end with an ASCII letter or digit and contain only ASCII letters, digits, spaces or the characters _-.@%=+:,*#&()[]{}"
	Value string `json:"value,omitempty"`
}

// GCPEndpointAccessType defines the endpoint access type for GCP clusters.
// Equivalent to AWS EndpointAccessType but adapted for GCP networking model.
type GCPEndpointAccessType string

const (
	// GCPEndpointAccessPublicAndPrivate endpoint access allows public API server access and
	// private node communication with the control plane via Private Service Connect.
	GCPEndpointAccessPublicAndPrivate GCPEndpointAccessType = "PublicAndPrivate"

	// GCPEndpointAccessPrivate endpoint access allows only private API server access and private
	// node communication with the control plane via Private Service Connect.
	GCPEndpointAccessPrivate GCPEndpointAccessType = "Private"
)

// GCPProvisioningModel defines the provisioning model for GCP node instances.
// Follows GCP's provisioning model terminology for compute instances.
type GCPProvisioningModel string

const (
	// GCPProvisioningModelStandard specifies standard (non-preemptible) instances.
	// Standard instances run until explicitly stopped and are not subject to automatic termination.
	GCPProvisioningModelStandard GCPProvisioningModel = "Standard"

	// GCPProvisioningModelSpot specifies Spot instances.
	// Spot instances are lower-cost instances that can be terminated by GCP
	// with 30 seconds notice when capacity is needed elsewhere.
	// Unlike preemptible instances, Spot instances have no maximum runtime limit.
	// This is the recommended option for cost-effective, interruptible workloads.
	GCPProvisioningModelSpot GCPProvisioningModel = "Spot"

	// GCPProvisioningModelPreemptible specifies preemptible instances (legacy).
	// Preemptible instances are lower-cost instances that can be terminated by GCP
	// with 30 seconds notice when capacity is needed elsewhere.
	// Note: Preemptible instances have a maximum runtime of 24 hours.
	// Consider using Spot instances instead, which have no maximum runtime limit.
	GCPProvisioningModelPreemptible GCPProvisioningModel = "Preemptible"
)

// GCPNetworkConfig specifies VPC configuration for GCP clusters and Private Service Connect endpoint creation.
type GCPNetworkConfig struct {
	// network is the VPC network name
	// +required
	// +immutable
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Network is immutable"
	Network GCPResourceReference `json:"network,omitzero"`

	// privateServiceConnectSubnet is a regular subnet in the cluster's
	// network where the Private Service Connect endpoint addresses are
	// reserved. It must NOT be a Private Service Connect-purpose subnet
	// (one created with --purpose=PRIVATE_SERVICE_CONNECT): those are
	// producer-side constructs GCP reserves automatically for service
	// attachments, and they cannot host the consumer endpoints this field
	// describes. The endpoint IPs are reserved in this subnet when the
	// endpoints are created.
	// +required
	// +immutable
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Private Service Connect subnet is immutable"
	PrivateServiceConnectSubnet GCPResourceReference `json:"privateServiceConnectSubnet,omitzero"`
}

// GCPDNSDelegationSpec configures DNS delegation for the ingress wildcard
// certificate of a GCP hosted cluster.
//
// +kubebuilder:validation:MinProperties=1
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.acmeChallengeTarget) || has(self.acmeChallengeTarget)",message="acmeChallengeTarget cannot be removed once set"
type GCPDNSDelegationSpec struct {
	// acmeChallengeTarget delegates the ACME DNS-01 challenge for the ingress
	// wildcard certificate (*.apps) to a solver running outside the cluster.
	// When set, HyperShift publishes a CNAME record at
	// _acme-challenge.<ingress domain> in the cluster's public ingress DNS zone,
	// pointing at this target, so an external certificate issuer that can write
	// the target's zone but not the cluster's ingress zone (for example a central
	// cert-manager) can solve the challenge by following the CNAME.
	//
	// The value is the fully qualified name the external solver writes its
	// challenge TXT records to. It must be lowercase, must start with the
	// _acme-challenge. label, must contain at least two further labels, must not
	// end with a dot, and is limited to 253 characters.
	//
	// The record is only created when the cluster's ingress domain
	// (apps.<name>.<baseDomain> by default, apps.<baseDomainPrefix>.<baseDomain>
	// when spec.dns.baseDomainPrefix is set, or the spec.configuration.ingress
	// domain or appsDomain override when set) is within the cluster's base
	// domain, and when the target differs from the record name. When the record
	// is not created, the GCPACMECNAMEAvailable condition on the HostedCluster
	// reports why.
	//
	// When this field is not set, no record is created and the deployment is
	// responsible for issuing the ingress wildcard certificate, solving its
	// DNS-01 challenge in the ingress zone itself.
	//
	// The field can be set when the cluster is created or added later, but once
	// set it cannot be changed or removed.
	//
	// +optional
	// +immutable
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="acmeChallengeTarget is immutable"
	// +kubebuilder:validation:XValidation:rule=`self.matches('^_acme-challenge(\\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?){2,}$')`,message="acmeChallengeTarget must be a lowercase fully qualified name starting with _acme-challenge. and containing at least two further labels (e.g., _acme-challenge.apps.example.com)"
	ACMEChallengeTarget string `json:"acmeChallengeTarget,omitempty"`
}

// GCPPlatformSpec specifies configuration for clusters running on Google Cloud Platform.
// +kubebuilder:validation:XValidation:rule="self.workloadIdentity.serviceAccountsEmails.controlPlane.contains('@') && self.workloadIdentity.serviceAccountsEmails.controlPlane.endsWith('@' + self.project + '.iam.gserviceaccount.com')",message="controlPlane service account must belong to the same project"
// +kubebuilder:validation:XValidation:rule="self.workloadIdentity.serviceAccountsEmails.nodePool.contains('@') && self.workloadIdentity.serviceAccountsEmails.nodePool.endsWith('@' + self.project + '.iam.gserviceaccount.com')",message="nodePool service account must belong to the same project"
// +kubebuilder:validation:XValidation:rule="self.workloadIdentity.serviceAccountsEmails.cloudController.contains('@') && self.workloadIdentity.serviceAccountsEmails.cloudController.endsWith('@' + self.project + '.iam.gserviceaccount.com')",message="cloudController service account must belong to the same project"
// +kubebuilder:validation:XValidation:rule="self.workloadIdentity.serviceAccountsEmails.storage.contains('@') && self.workloadIdentity.serviceAccountsEmails.storage.endsWith('@' + self.project + '.iam.gserviceaccount.com')",message="storage service account must belong to the same project"
// +kubebuilder:validation:XValidation:rule="self.workloadIdentity.serviceAccountsEmails.imageRegistry.contains('@') && self.workloadIdentity.serviceAccountsEmails.imageRegistry.endsWith('@' + self.project + '.iam.gserviceaccount.com')",message="imageRegistry service account must belong to the same project"
// +kubebuilder:validation:XValidation:rule="self.workloadIdentity.serviceAccountsEmails.network.endsWith('@' + self.project + '.iam.gserviceaccount.com')",message="network service account must belong to the same project"
// +kubebuilder:validation:XValidation:rule="has(self.resourceTags) == has(oldSelf.resourceTags)",message="resourceTags may only be configured during installation",fieldPath=".resourceTags"
// +kubebuilder:validation:XValidation:rule="!has(self.resourceTags) || self.resourceTags.all(t, !has(t.parentID) || t.parentID.matches('^[1-9][0-9]{0,31}$') || t.parentID == self.project)",message="resourceTags parentID must be an organization ID or the GCP platform project",fieldPath=".resourceTags"
// +kubebuilder:validation:XValidation:rule="!has(self.workloadIdentity.serviceAccountsEmails.ingress) || self.workloadIdentity.serviceAccountsEmails.ingress.endsWith('@' + self.project + '.iam.gserviceaccount.com')",message="ingress service account must belong to the same project"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.delegation) || has(self.delegation)",message="delegation cannot be removed once set",fieldPath=".delegation"
type GCPPlatformSpec struct {
	// project is the GCP project ID.
	// A valid project ID must satisfy the following rules:
	//   length: Must be between 6 and 30 characters, inclusive
	//   characters: Only lowercase letters (`a-z`), digits (`0-9`), and hyphens (`-`) are allowed
	//   start and end: Must begin with a lowercase letter and must not end with a hyphen
	//   valid examples: "my-project", "my-project-1", "my-project-123".
	// See https://cloud.google.com/resource-manager/docs/creating-managing-projects for project ID naming rules.
	//
	// +required
	// +immutable
	// +kubebuilder:validation:MinLength=6
	// +kubebuilder:validation:MaxLength=30
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z][a-z0-9-]{4,28}[a-z0-9]$')",message="project must start with a lowercase letter, contain only lowercase letters, digits, or hyphens, and end with a letter or digit"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Project is immutable"
	Project string `json:"project,omitempty"`

	// region is the GCP region in which the cluster resides (e.g., us-central1, europe-west2).
	// Must start with lowercase letters, contain exactly one hyphen, and end with digits.
	// For a full list of valid regions, see: https://cloud.google.com/compute/docs/regions-zones.
	//
	// +required
	// +immutable
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z]+-[a-z]+[0-9]+$')",message="region must be a valid GCP region (e.g., us-central1, europe-west2)"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Region is immutable"
	Region string `json:"region,omitempty"`

	// networkConfig specifies VPC configuration for Private Service Connect.
	// Required for VPC configuration in Private Service Connect deployments.
	// +required
	NetworkConfig GCPNetworkConfig `json:"networkConfig,omitzero"`

	// endpointAccess controls API endpoint accessibility for the HostedControlPlane on GCP.
	// Allowed values: "Private", "PublicAndPrivate". Defaults to "Private".
	// +kubebuilder:validation:Enum=PublicAndPrivate;Private
	// +default="Private"
	// +optional
	EndpointAccess GCPEndpointAccessType `json:"endpointAccess,omitempty"`

	// resourceLabels are applied to all GCP resources created for the cluster.
	// Labels are key-value pairs used for organizing and managing GCP resources.
	// Changes to this field will be propagated in-place to GCP resources where supported.
	// GCP supports a maximum of 64 labels per resource. HyperShift reserves approximately 4 labels for system use.
	// HyperShift sets hypershift-openshift-io-cluster to the HostedCluster name and,
	// when an infrastructure ID is available, hypershift-openshift-io-infra-id to that ID.
	// These system values override user-supplied values for those keys on GCPCluster
	// and NodePool machine resources.
	// For GCP labeling guidance, see https://cloud.google.com/compute/docs/labeling-resources
	//
	// +optional
	// +listType=map
	// +listMapKey=key
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=60
	ResourceLabels []GCPResourceLabel `json:"resourceLabels,omitempty"`

	// resourceTags are pre-existing Google Cloud Resource Manager tags to apply to
	// GCP resources created for the hosted cluster.
	// Currently, tags are applied to newly provisioned persistent disks and, when the
	// image registry is enabled, to its storage bucket. Other GCP resources, such as
	// worker VMs and their boot disks, are not tagged.
	// The set of tagged resources is subject to change over time.
	//
	// When omitted, no tags are applied through this setting. When specified,
	// the list must contain 1 to 50 entries, and each short key must be unique
	// across the list, even when the tags have different parents. A tag's
	// parentID defaults to the HostedCluster's GCP project if omitted.
	// Google Cloud permits at most 50 directly attached tags per resource,
	// including tags attached by other actors. Coordinate with external tagging
	// automation to leave sufficient capacity; admission does not reserve tag slots.
	//
	// The referenced tags must already exist, and the storage and imageRegistry
	// service accounts must have permission to use them. Neither is checked when the
	// HostedCluster is created. When a tag cannot be applied, provisioning of the
	// affected disk or bucket can fail, and the error is reported in the persistent
	// volume claim's events or the image registry operator's status.
	//
	// resourceTags can only be set when the HostedCluster is created. It cannot be
	// added, removed or changed afterwards. If the configured list must change,
	// the HostedCluster must be recreated.
	// Resource tags require a control plane operator image that supports GCP resource
	// tag propagation. When that capability is unavailable, reconciliation fails
	// with a message identifying resourceTags on the ReconciliationSucceeded
	// condition, and dependent component deployments are blocked until a
	// supporting control plane operator image is configured.
	//
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=50
	// +immutable
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="resourceTags are immutable"
	// +kubebuilder:validation:XValidation:rule="self.all(t, self.exists_one(u, u.key == t.key))",message="resourceTags keys must be unique across all parents"
	ResourceTags []GCPResourceTag `json:"resourceTags,omitempty"`

	// delegation configures DNS delegation for the ingress wildcard certificate
	// of the hosted cluster. When omitted, no delegation record is created.
	// +optional
	Delegation GCPDNSDelegationSpec `json:"delegation,omitzero"`

	// workloadIdentity configures Workload Identity Federation for the cluster.
	// This enables secure, short-lived token-based authentication without storing
	// long-term service account keys. These fields are immutable after cluster creation
	// to prevent breaking the authentication chain.
	//
	// Prerequisites for WIF setup:
	//   - Workload Identity Pool and Provider must exist in the GCP project
	//   - Provider must be configured with audience mapping for OpenShift SA tokens
	//   - Target Google Service Account must have roles/iam.workloadIdentityUser
	//     granted to the workload pool principal (e.g., principal://iam.googleapis.com/projects/PROJECT_NUMBER/locations/global/workloadIdentityPools/POOL_ID/subject/system:serviceaccount:kube-system:capi-gcp-controller-manager)
	//   - Attribute mappings on the provider should include google.subject for token subject verification
	//
	// +required
	// +immutable
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="WorkloadIdentity is immutable"
	WorkloadIdentity GCPWorkloadIdentityConfig `json:"workloadIdentity,omitzero"`
}

// GCPWorkloadIdentityConfig configures Workload Identity Federation for GCP clusters.
// This enables secure, short-lived token-based authentication without storing
// long-term service account keys.
type GCPWorkloadIdentityConfig struct {
	// projectNumber is the numeric GCP project identifier for WIF configuration.
	// This differs from the project ID and is required for workload identity pools.
	// Must be a numeric string representing the GCP project number.
	// See https://cloud.google.com/resource-manager/docs/creating-managing-projects for project number details.
	//
	// This is a user-provided value obtained from GCP (found in GCP Console or via `gcloud projects describe PROJECT_ID`).
	// Also available in the output of `hypershift infra create gcp`.
	//
	// +required
	// +immutable
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=25
	// +kubebuilder:validation:XValidation:rule="self.matches('^[0-9]+$')",message="projectNumber must contain only digits"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Project number is immutable"
	ProjectNumber string `json:"projectNumber,omitempty"`

	// poolID is the workload identity pool identifier within the project.
	// This pool is used to manage external identity mappings.
	// Must be 4-32 characters and start with a lowercase letter.
	// Allowed characters: lowercase letters (a-z), digits (0-9), hyphens (-).
	// Cannot start or end with a hyphen.
	// The prefix "gcp-" is reserved by Google and cannot be used.
	// See https://cloud.google.com/iam/docs/manage-workload-identity-pools-providers for naming rules.
	//
	// This is a user-provided value referencing a pre-created Workload Identity Pool.
	// Typically obtained from the output of `hypershift infra create gcp` which creates
	// the WIF infrastructure and generates appropriate pool IDs.
	//
	// +required
	// +immutable
	// +kubebuilder:validation:MinLength=4
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z][a-z0-9-]{2,30}[a-z0-9]$')",message="poolID must start with a lowercase letter, contain only lowercase letters, digits, or hyphens, and end with a letter or digit"
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('gcp-')", message="Pool ID cannot start with reserved prefix 'gcp-'"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Pool ID is immutable"
	PoolID string `json:"poolID,omitempty"`

	// providerID is the workload identity provider identifier within the pool.
	// This provider handles the token exchange between external and GCP identities.
	// Must be 4-32 characters and start with a lowercase letter.
	// Allowed characters: lowercase letters (a-z), digits (0-9), hyphens (-).
	// Cannot start or end with a hyphen.
	// The prefix "gcp-" is reserved by Google and cannot be used.
	// See https://cloud.google.com/iam/docs/manage-workload-identity-pools-providers for naming rules.
	//
	// This is a user-provided value referencing a pre-created OIDC Provider within the WIF Pool.
	// Typically obtained from the output of `hypershift infra create gcp`.
	//
	// +required
	// +immutable
	// +kubebuilder:validation:MinLength=4
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z][a-z0-9-]{2,30}[a-z0-9]$')",message="providerID must start with a lowercase letter, contain only lowercase letters, digits, or hyphens, and end with a letter or digit"
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('gcp-')", message="Provider ID cannot start with reserved prefix 'gcp-'"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Provider ID is immutable"
	ProviderID string `json:"providerID,omitempty"`

	// serviceAccountsEmails contains email addresses of various Google Service Accounts
	// required to enable integrations for different controllers and operators.
	// This follows the AWS pattern of having different roles for different purposes.
	//
	// +required
	// +immutable
	ServiceAccountsEmails GCPServiceAccountsEmails `json:"serviceAccountsEmails,omitzero"`
}

// GCPServiceAccountEmail is the email address of a Google Service Account.
// Format: service-account-name@project-id.iam.gserviceaccount.com
// See https://cloud.google.com/iam/docs/service-accounts-create for service account naming rules.
//
// +kubebuilder:validation:MinLength=37
// +kubebuilder:validation:MaxLength=85
// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z][a-z0-9-]{4,28}[a-z0-9]@[a-z][a-z0-9-]{4,28}[a-z0-9]\\\\.iam\\\\.gserviceaccount\\\\.com$')",message="email must be a valid GCP service account email (format: name@project.iam.gserviceaccount.com)"
type GCPServiceAccountEmail string

// GCPResourceName is the name of a GCP resource following RFC 1035 naming conventions.
// Must start with a lowercase letter, contain only lowercase letters, digits, and hyphens,
// must not end with a hyphen, and be 1-63 characters long.
// See https://cloud.google.com/compute/docs/naming-resources for details.
//
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=63
// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z]([-a-z0-9]*[a-z0-9])?$')",message="must start with a lowercase letter, contain only lowercase letters, digits, or hyphens, and not end with a hyphen"
type GCPResourceName string

// GCPServiceAccountsEmails contains email addresses of Google Service Accounts for different controllers.
// Each service account should have the appropriate IAM permissions for its specific role.
type GCPServiceAccountsEmails struct {
	// nodePool is the Google Service Account email for CAPG controllers
	// that manage NodePool infrastructure (VMs, networks, disks, etc.).
	// This GSA requires the following IAM roles:
	// - roles/compute.instanceAdmin.v1 (Compute Instance Admin v1)
	// - roles/compute.networkAdmin (Compute Network Admin)
	// - roles/iam.serviceAccountUser (Service Account User - to attach service accounts to VMs)
	// See cmd/infra/gcp/iam-bindings.json for the authoritative role definitions.
	// Format: service-account-name@project-id.iam.gserviceaccount.com
	//
	// This is a user-provided value referencing a pre-created Google Service Account.
	// Typically obtained from the output of `hypershift infra create gcp` which creates
	// the required service accounts with appropriate IAM roles and WIF bindings.
	//
	// +required
	// +immutable
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="NodePool is immutable"
	NodePool GCPServiceAccountEmail `json:"nodePool,omitempty"`

	// controlPlane is the Google Service Account email for the Control Plane Operator
	// that manages control plane infrastructure and resources.
	// This GSA requires the following IAM roles:
	// - roles/dns.admin (DNS Admin - for managing DNS records)
	// - roles/compute.networkAdmin (Compute Network Admin - for network management)
	// - roles/compute.viewer (Compute Viewer - for CCM to read instance metadata)
	// - roles/compute.securityAdmin (Security Admin - for managing worker firewall rules)
	// See cmd/infra/gcp/iam-bindings.json for the authoritative role definitions.
	// Format: service-account-name@project-id.iam.gserviceaccount.com
	//
	// This is a user-provided value referencing a pre-created Google Service Account.
	// Typically obtained from the output of `hypershift infra create gcp` which creates
	// the required service accounts with appropriate IAM roles and WIF bindings.
	//
	// +required
	// +immutable
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="ControlPlane is immutable"
	ControlPlane GCPServiceAccountEmail `json:"controlPlane,omitempty"`

	// cloudController is the Google Service Account email for the Cloud Controller Manager
	// that manages LoadBalancer services and node lifecycle in the hosted cluster.
	// This GSA requires the following IAM roles:
	// - roles/compute.loadBalancerAdmin (Load Balancer Admin - for provisioning GCP load balancers)
	// - roles/compute.securityAdmin (Security Admin - for managing firewall rules)
	// - roles/compute.viewer (Compute Viewer - for reading instance metadata for node management)
	// See cmd/infra/gcp/iam-bindings.json for the authoritative role definitions.
	// Format: service-account-name@project-id.iam.gserviceaccount.com
	//
	// This is a user-provided value referencing a pre-created Google Service Account.
	// Typically obtained from the output of `hypershift infra create gcp` which creates
	// the required service accounts with appropriate IAM roles and WIF bindings.
	//
	// +required
	// +immutable
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="CloudController is immutable"
	CloudController GCPServiceAccountEmail `json:"cloudController,omitempty"`

	// storage is the Google Service Account email for the GCP PD CSI Driver
	// that manages Persistent Disk storage operations (create, attach, delete volumes).
	// This GSA requires the following IAM roles:
	// - roles/compute.storageAdmin (Compute Storage Admin - for managing persistent disks)
	// - roles/compute.instanceAdmin.v1 (Compute Instance Admin - for attaching disks to VMs)
	// - roles/iam.serviceAccountUser (Service Account User - for impersonation)
	// - roles/resourcemanager.tagUser (Tag User - for applying resource tags to disks)
	// See cmd/infra/gcp/iam-bindings.json for the authoritative role definitions.
	// Format: service-account-name@project-id.iam.gserviceaccount.com
	//
	// This is a user-provided value referencing a pre-created Google Service Account.
	// Typically obtained from the output of `hypershift infra create gcp` which creates
	// the required service accounts with appropriate IAM roles and WIF bindings.
	//
	// +required
	// +immutable
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Storage is immutable"
	Storage GCPServiceAccountEmail `json:"storage,omitempty"`

	// imageRegistry is the Google Service Account email for the Image Registry Operator
	// that manages GCS storage for the internal container image registry.
	// This GSA requires the following IAM roles:
	// - roles/storage.admin (Storage Admin - for creating and managing GCS buckets and objects)
	// - roles/resourcemanager.tagUser (Tag User - for applying resource tags to the bucket)
	// See cmd/infra/gcp/iam-bindings.json for the authoritative role definitions.
	// Format: service-account-name@project-id.iam.gserviceaccount.com
	//
	// This is a user-provided value referencing a pre-created Google Service Account.
	// Typically obtained from the output of `hypershift infra create gcp` which creates
	// the required service accounts with appropriate IAM roles and WIF bindings.
	//
	// +required
	// +immutable
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="ImageRegistry is immutable"
	ImageRegistry GCPServiceAccountEmail `json:"imageRegistry,omitempty"`

	// network is the Google Service Account email for the Cloud Network Config Controller
	// that manages cloud-level network configurations (egress IPs, subnets).
	// This GSA requires the following IAM roles:
	// - roles/compute.instanceAdmin.v1 (Compute Instance Admin - for managing network interfaces)
	// - roles/compute.networkUser (Compute Network User - for using subnets)
	// See cmd/infra/gcp/iam-bindings.json for the authoritative role definitions.
	// Format: service-account-name@project-id.iam.gserviceaccount.com
	//
	// This is a user-provided value referencing a pre-created Google Service Account.
	// Typically obtained from the output of `hypershift infra create gcp` which creates
	// the required service accounts with appropriate IAM roles and WIF bindings.
	//
	// +required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Network is immutable"
	Network GCPServiceAccountEmail `json:"network,omitempty"`

	// ingress is the Google Service Account email for the cluster Ingress Operator
	// that manages the default IngressController's wildcard (*.apps) Cloud DNS records.
	// This GSA requires the following IAM role:
	// - roles/dns.admin (DNS Admin - for managing records in the ingress managed zone)
	// See cmd/infra/gcp/iam-bindings.json for the authoritative role definitions.
	//
	// When the Ingress capability is enabled (the default), creating the cluster
	// through the CLI without this field fails fast, and a cluster created
	// without it (e.g. via direct YAML) reports a non-blocking
	// IngressCredentialsFound condition: the guest ingress operator runs
	// without credentials and cannot publish the *.apps DNS records. Because
	// the field is immutable, such a cluster cannot be fixed after creation.
	// When the Ingress capability is disabled, this field is ignored. The email
	// must belong to the GCP project in spec.platform.gcp.project, and it can
	// only be set at creation time.
	//
	// This is a user-provided value referencing a pre-created Google Service Account.
	// Typically obtained from the output of `hypershift infra create gcp` which creates
	// the required service accounts with appropriate IAM roles and WIF bindings.
	//
	// +optional
	// +immutable
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Ingress is immutable"
	Ingress GCPServiceAccountEmail `json:"ingress,omitempty"`
}

// GCPOnHostMaintenance defines the behavior when a host maintenance event occurs.
type GCPOnHostMaintenance string

const (
	// GCPOnHostMaintenanceMigrate causes Compute Engine to live migrate an instance during host maintenance.
	GCPOnHostMaintenanceMigrate GCPOnHostMaintenance = "MIGRATE"

	// GCPOnHostMaintenanceTerminate causes Compute Engine to stop an instance during host maintenance.
	GCPOnHostMaintenanceTerminate GCPOnHostMaintenance = "TERMINATE"
)

// GCPNodePoolPlatform specifies the configuration of a NodePool when operating on GCP.
// This follows the AWS and Azure patterns for platform-specific NodePool configuration.
// +kubebuilder:validation:XValidation:rule="!has(self.onHostMaintenance) || !has(self.provisioningModel) || self.provisioningModel == 'Standard' || self.onHostMaintenance == 'TERMINATE'",message="onHostMaintenance must be TERMINATE when provisioningModel is Spot or Preemptible"
type GCPNodePoolPlatform struct {
	// machineType is the GCP machine type for node instances (e.g. n2-standard-4).
	// Must follow GCP machine type naming conventions as documented at:
	// https://cloud.google.com/compute/docs/machine-resource#machine_type_comparison
	//
	// Valid machine type formats:
	//   - predefined: n1-standard-1, n2-highmem-4, c2-standard-8, etc.
	//   - custom: custom-{cpus}-{memory} (e.g. custom-4-8192)
	//   - custom with extended memory: custom-{cpus}-{memory}-ext (e.g. custom-2-13312-ext)
	//
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]+(-[a-z0-9]+)*$')",message="machineType must start and end with a lowercase letter or digit, and contain only lowercase letters, digits, and hyphens"
	MachineType string `json:"machineType,omitempty"`

	// zone is the GCP zone where node instances will be created.
	// Must be a valid zone within the cluster's region.
	// Format: {region}-{zone} (e.g. us-central1-a, europe-west2-b)
	// See https://cloud.google.com/compute/docs/regions-zones for available zones.
	//
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z]+(?:-[a-z0-9]+)*-[a-z]$')",message="zone must be in the form of region-zone (e.g., us-central1-a)"
	Zone string `json:"zone,omitempty"`

	// subnet is the name of the subnet where node instances will be created.
	// Must be a subnet within the VPC network specified in the HostedCluster's
	// networkConfig and located in the same region as the zone.
	// The subnet must have enough IP addresses available for the expected number of nodes.
	//
	// +required
	Subnet GCPResourceName `json:"subnet,omitempty"`

	// image specifies the boot image for node instances.
	// If unspecified, the default RHCOS image will be used based on the NodePool release payload.
	// Can be:
	//   - A family name: projects/rhel-cloud/global/images/family/rhel-8
	//   - A specific image: projects/rhel-cloud/global/images/rhel-8-v20231010
	//   - A full resource URL: https://www.googleapis.com/compute/v1/projects/rhel-cloud/global/images/rhel-8-v20231010
	//
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	Image string `json:"image,omitempty"`

	// bootDisk specifies the configuration for the boot disk of node instances.
	//
	// +optional
	BootDisk *GCPBootDisk `json:"bootDisk,omitempty"`

	// serviceAccount configures the Google Service Account attached to node instances.
	// If not specified, uses the default compute service account for the project.
	//
	// +optional
	ServiceAccount *GCPNodeServiceAccount `json:"serviceAccount,omitempty"`

	// resourceLabels is an optional list of additional labels to apply to GCP node
	// instances and their associated resources (disks, etc.).
	// Labels will be merged with cluster-level resource labels, with NodePool labels
	// taking precedence in case of conflicts.
	// HyperShift overrides user values for hypershift-openshift-io-cluster with the
	// HostedCluster name and, when an infrastructure ID is available,
	// hypershift-openshift-io-infra-id with that ID.
	//
	// Keys and values must conform to GCP labeling requirements:
	//   - Keys: 1–63 chars, must start with a lowercase letter; allowed [a-z0-9_-]
	//   - Values: empty or 1–63 chars; allowed [a-z0-9_-]
	//   - Maximum 60 user labels per resource (GCP limit is 64 total, with ~4 reserved)
	//
	// +optional
	// +listType=map
	// +listMapKey=key
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=60
	ResourceLabels []GCPResourceLabel `json:"resourceLabels,omitempty"`

	// networkTags is an optional list of network tags to apply to node instances.
	// These tags are used by GCP firewall rules to control network access.
	// Tags must conform to GCP naming conventions:
	//   - 1-63 characters
	//   - Lowercase letters, numbers, and hyphens only
	//   - Must start with lowercase letter
	//   - Cannot end with hyphen
	//
	// +optional
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	NetworkTags []GCPResourceName `json:"networkTags,omitempty"`

	// provisioningModel specifies the provisioning model for node instances.
	// Spot and Preemptible instances cost less but can be terminated by GCP with 30 seconds notice.
	// Spot instances are recommended over Preemptible as they have no maximum runtime limit.
	// Standard instances are regular VMs that run until explicitly stopped.
	// If not specified, defaults to "Standard".
	//
	// +optional
	// +default="Standard"
	// +kubebuilder:validation:Enum=Standard;Spot;Preemptible
	ProvisioningModel GCPProvisioningModel `json:"provisioningModel,omitempty"`

	// onHostMaintenance specifies the behavior when host maintenance occurs.
	// For Spot and Preemptible instances, this must be "TERMINATE".
	// For Standard instances, can be "MIGRATE" (live migrate) or "TERMINATE".
	// If not specified, defaults to "MIGRATE" for Standard instances and "TERMINATE" for Spot/Preemptible.
	//
	// +optional
	// +kubebuilder:validation:Enum=MIGRATE;TERMINATE
	OnHostMaintenance GCPOnHostMaintenance `json:"onHostMaintenance,omitempty"`
}

// GCPBootDisk specifies configuration for the boot disk of GCP node instances.
type GCPBootDisk struct {
	// diskSizeGB specifies the size of the boot disk in gigabytes.
	// Must be at least 20 GB for RHCOS images.
	//
	// +optional
	// +default=64
	// +kubebuilder:validation:Minimum=20
	// +kubebuilder:validation:Maximum=65536
	DiskSizeGB int64 `json:"diskSizeGB,omitempty"`

	// diskType specifies the disk type for the boot disk.
	// Valid values include:
	//   - "pd-standard" - Standard persistent disk (magnetic)
	//   - "pd-ssd" - SSD persistent disk
	//   - "pd-balanced" - Balanced persistent disk (recommended)
	// If not specified, defaults to "pd-balanced".
	//
	// +optional
	// +default="pd-balanced"
	// +kubebuilder:validation:Enum=pd-standard;pd-ssd;pd-balanced
	DiskType string `json:"diskType,omitempty"`

	// encryptionKey specifies customer-managed encryption key (CMEK) configuration.
	// If not specified, Google-managed encryption keys are used.
	//
	// +optional
	EncryptionKey GCPDiskEncryptionKey `json:"encryptionKey,omitzero"`
}

// GCPDiskEncryptionKey specifies configuration for customer-managed encryption keys.
type GCPDiskEncryptionKey struct {
	// kmsKeyName is the resource name of the Cloud KMS key used for disk encryption.
	// Format: projects/{project}/locations/{location}/keyRings/{keyRing}/cryptoKeys/{key}
	//
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:XValidation:rule="self.matches('^projects/[a-z][a-z0-9-]{4,28}[a-z0-9]/locations/[a-z0-9-]+/keyRings/[a-zA-Z0-9_-]+/cryptoKeys/[a-zA-Z0-9_-]+$')",message="kmsKeyName must be in the format projects/{project}/locations/{location}/keyRings/{keyRing}/cryptoKeys/{key}"
	KMSKeyName string `json:"kmsKeyName,omitempty"`
}

// GCPNodeServiceAccount specifies the Google Service Account configuration for node instances.
type GCPNodeServiceAccount struct {
	// email specifies the email address of the Google Service Account to use for node instances.
	// If not specified, uses the default compute service account for the project.
	// The service account must have the necessary permissions for the node to function:
	//   - Logging writer
	//   - Monitoring metric writer
	//   - Storage object viewer (for pulling container images)
	//
	// +optional
	Email GCPServiceAccountEmail `json:"email,omitempty"`

	// scopes specifies the access scopes for the service account.
	// If not specified, defaults to standard compute scopes.
	// Common scopes include:
	//   - "https://www.googleapis.com/auth/devstorage.read_only" - Storage read-only
	//   - "https://www.googleapis.com/auth/logging.write" - Logging write
	//   - "https://www.googleapis.com/auth/monitoring.write" - Monitoring write
	//   - "https://www.googleapis.com/auth/cloud-platform" - Full access (use with caution)
	//
	// +optional
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=50
	// +kubebuilder:validation:items:MaxLength=512
	Scopes []string `json:"scopes,omitempty"`
}
