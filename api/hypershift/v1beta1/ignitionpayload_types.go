package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func init() {
	SchemeBuilder.Register(func(scheme *runtime.Scheme) error {
		scheme.AddKnownTypes(SchemeGroupVersion,
			&IgnitionPayload{},
			&IgnitionPayloadList{},
		)
		return nil
	})
}

// IgnitionPayload requests an Ignition payload for booting nodes. spec describes the
// inputs used to generate the payload, and status reports the generated payloads and
// rollout progress.
//
// +genclient
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=ignitionpayloads,shortName=ignpayload,scope=Namespaced
// +kubebuilder:printcolumn:name="RolloutGeneration",type=integer,JSONPath=".status.current.rolloutGeneration"
// +kubebuilder:printcolumn:name="Generated",type=string,JSONPath=".status.conditions[?(@.type==\"PayloadGenerated\")].status"
// +kubebuilder:printcolumn:name="Reached",type=string,JSONPath=".status.conditions[?(@.type==\"IgnitionReached\")].status"
// +openshift:enable:FeatureGate=IgnitionPayloadSystem
type IgnitionPayload struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the standard object metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec describes the inputs used to generate the payload.
	// +required
	Spec IgnitionPayloadSpec `json:"spec,omitzero"`

	// status reports the generated payloads and rollout progress.
	// +optional
	Status IgnitionPayloadStatus `json:"status,omitzero"`
}

// IgnitionPayloadList contains a list of IgnitionPayload.
//
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type IgnitionPayloadList struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is standard list metadata.
	// +optional
	metav1.ListMeta `json:"metadata,omitempty"`
	// items is the list of IgnitionPayloads.
	// +required
	Items []IgnitionPayload `json:"items,omitempty"`
}

// Condition types reported in IgnitionPayloadStatus.Conditions.
const (
	// IgnitionPayloadPayloadGeneratedCondition is set by the PayloadController to
	// report whether the payload for the current spec has been generated. Its
	// observedGeneration tracks the spec generation last processed, whether generation
	// succeeded or failed, so consumers can tell whether the generator has seen their latest
	// spec and, when True, whether status.current reflects it.
	IgnitionPayloadPayloadGeneratedCondition = "PayloadGenerated"
	// IgnitionPayloadIgnitionReachedCondition is False after each new rollout until a
	// node has fetched the current payload, then True: the PayloadController resets it to
	// False when rolloutGeneration advances and the serving tier sets it True on fetch.
	IgnitionPayloadIgnitionReachedCondition = "IgnitionReached"
	// IgnitionPayloadRetentionLimitExceededCondition is set by the PayloadController. It is True
	// when the generator has freed a generation above spec.retiredRolloutGeneration because more
	// generations than the retention cap were unacknowledged, so the consumer may still reference
	// a payload that no longer exists. It returns to False once the watermark catches up. A
	// consumer that never sets the watermark relies on the cap alone, so for it the condition
	// stays True once more generations than the cap exist.
	IgnitionPayloadRetentionLimitExceededCondition = "RetentionLimitExceeded"
)

// Condition reasons reported in IgnitionPayloadStatus.Conditions. PayloadGenerated and
// RetentionLimitExceeded report AsExpectedReason when they hold as expected.
const (
	// IgnitionPayloadNewGenerationReason: IgnitionReached is False because a new generation was
	// rolled out and no node has fetched it yet.
	IgnitionPayloadNewGenerationReason = "NewGeneration"
	// IgnitionPayloadServedReason: IgnitionReached is True because a node has fetched the current
	// generation.
	IgnitionPayloadServedReason = "Served"
	// IgnitionPayloadPausedReason: PayloadGenerated is False because spec.reconciliation is
	// RolloutsPaused and the rollout inputs changed. The generator waits for the consumer to
	// finish writing its inputs; this is a normal step of a consumer write pass, not a failure.
	IgnitionPayloadPausedReason = "Paused"
	// IgnitionPayloadInvalidConfigReason: PayloadGenerated is False because a referenced
	// manifest failed validation. The consumer must correct its inputs.
	IgnitionPayloadInvalidConfigReason = "InvalidConfig"
	// IgnitionPayloadInputsUnavailableReason: PayloadGenerated is False because an input could not
	// be read (for example a referenced ConfigMap or Secret that does not exist yet, or a release
	// image that cannot be resolved). The generator retries.
	IgnitionPayloadInputsUnavailableReason = "InputsUnavailable"
	// IgnitionPayloadRenderFailedReason: PayloadGenerated is False because rendering the payload
	// failed. The generator retries.
	IgnitionPayloadRenderFailedReason = "RenderFailed"
	// IgnitionPayloadUserDataUnavailableReason: PayloadGenerated is False because the userData
	// Secret for the generation could not be written. The generator retries.
	IgnitionPayloadUserDataUnavailableReason = "UserDataUnavailable"
	// IgnitionPayloadRetentionCapExceededReason: RetentionLimitExceeded is True because more
	// generations than the retention cap are above spec.retiredRolloutGeneration.
	IgnitionPayloadRetentionCapExceededReason = "RetentionCapExceeded"
)

// IgnitionPayloadSpec is written entirely by the consumer; the PayloadController
// treats it as read-only input.
//
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.retiredRolloutGeneration) || (has(self.retiredRolloutGeneration) && self.retiredRolloutGeneration >= oldSelf.retiredRolloutGeneration)",message="retiredRolloutGeneration cannot decrease or be removed"
// +kubebuilder:validation:XValidation:rule="!has(self.rolloutConfigMaps) || !has(self.managementConfigMaps) || self.rolloutConfigMaps.all(r, !self.managementConfigMaps.exists(m, m.name == r.name))",message="a ConfigMap cannot be listed in both rolloutConfigMaps and managementConfigMaps"
type IgnitionPayloadSpec struct {
	// releaseImage is the pullspec of the OCP release whose machine-config-server
	// binaries render the payload. It is resolved to an immutable digest before the
	// payload is generated. This field is required.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule=`self.matches('^(\\w+\\S+)$')`,message="releaseImage must start with a word character (letters, digits, or underscores) and contain no whitespace"
	ReleaseImage string `json:"releaseImage,omitempty"`

	// pullSecret references the pull-secret Secret in the IgnitionPayload's namespace
	// (conventionally named "pull-secret") that the generator reads to fetch the release
	// image and embed in the generated payload. This field is required and immutable:
	// change the pull secret in place (via the global pull secret mechanism) rather than
	// updating this reference, so it never triggers a node rollout.
	// +required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="pullSecret is immutable; update the pull secret in place via the global pull secret mechanism"
	PullSecret SecretReference `json:"pullSecret,omitzero"`

	// additionalTrustBundle optionally references a ConfigMap in the IgnitionPayload's namespace
	// holding additional CA certificates for booting nodes to trust. The CA bundle is
	// read from the "ca-bundle.crt" key, PEM-encoded. When omitted, no additional
	// trust bundle is embedded in the payload.
	// +optional
	AdditionalTrustBundle ConfigMapReference `json:"additionalTrustBundle,omitzero"`

	// osImageStream selects the RHEL OS stream the payload targets. Valid values are
	// "rhel-9" (RHEL 9 boot images) and "rhel-10" (RHEL 10 boot images). When omitted,
	// the stream defaults to the one implied by the release version (rhel-9 for OCP < 5.0,
	// rhel-10 for OCP >= 5.0). rhel-9 is the legacy stream and is expected to be retired
	// as supported releases move to RHEL 10. If the generator does not support the selected
	// stream, it does not render a payload and reports PayloadGenerated=False.
	// +optional
	OSImageStream OSImageStreamReference `json:"osImageStream,omitzero"`

	// additionalRolloutInputs is an opaque, consumer-authored summary of rollout-relevant inputs
	// that are not otherwise captured by the referenced ConfigMaps. It is folded into the rollout
	// hash only (never into configHash), so setting or changing it advances rolloutGeneration and
	// rolls running nodes, while the payload bytes (and configHash) are unaffected. Use it to roll
	// running nodes for a change the rollout hash would otherwise miss: an input that lives in a
	// managementConfigMaps ConfigMap (which on its own only refreshes the payload for new nodes),
	// such as the API server endpoint identity carried in the apiserver-HAProxy config, or a change
	// to the hosted cluster's global configuration, which reaches the payload through the control
	// plane rather than through any referenced ConfigMap. It stays out of configHash so configHash
	// remains the payload's byte identity. Must be printable ASCII with no whitespace
	// so the rollout hash stays deterministic. When omitted, no out-of-band input contributes to the
	// rollout hash.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	// +kubebuilder:validation:XValidation:rule="self.matches('^[!-~]*$')",message="additionalRolloutInputs must contain only printable ASCII characters and no whitespace, so the rollout hash stays deterministic"
	AdditionalRolloutInputs string `json:"additionalRolloutInputs,omitempty"`

	// rolloutConfigMaps lists ConfigMaps in the IgnitionPayload's namespace whose
	// contents are rollout-relevant (user, core, and NTO machine configs). Each referenced
	// ConfigMap provides its content under the "config" key as multi-document YAML of
	// MachineConfig manifests; a ConfigMap missing that key contributes nothing. Names
	// must be unique (enforced as a map keyed by name) and must not also appear in
	// managementConfigMaps. A change to any listed ConfigMap feeds the rollout hash and
	// can therefore trigger a node rollout. When omitted, no rollout-relevant ConfigMaps
	// contribute to the payload. At least 1 and at most 100 entries.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=100
	RolloutConfigMaps []ConfigMapReference `json:"rolloutConfigMaps,omitempty"`

	// managementConfigMaps lists ConfigMaps in the IgnitionPayload's namespace whose
	// contents are management-side only (e.g. the apiserver-HAProxy config). Each
	// referenced ConfigMap provides its content under the "config" key as multi-document
	// YAML of MachineConfig manifests; a ConfigMap missing that key contributes nothing.
	// Names must be unique (enforced as a map keyed by name) and must not also appear in
	// rolloutConfigMaps. A change to any listed ConfigMap refreshes the generated payload
	// bytes WITHOUT advancing rolloutGeneration, so it does not trigger a node rollout.
	// When omitted, no management-only ConfigMaps contribute to the payload. At least 1
	// and at most 100 entries.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=100
	ManagementConfigMaps []ConfigMapReference `json:"managementConfigMaps,omitempty"`

	// retiredRolloutGeneration is the consumer's retention watermark: the consumer asserts that
	// none of its machines (running, provisioning, or referenced by a machine template) uses any
	// rolloutGeneration at or below this value. The generator retains every generation above it,
	// up to a cap counted from status.current (currently 5 generations, current included, subject
	// to change), and frees generations at or below it. The current generation is always retained,
	// whatever this value. Consumers should set it: without it, retention falls back to the cap
	// alone, and RetentionLimitExceeded reports True once more generations than the cap exist.
	// Once set, it cannot be decreased or removed. Minimum 1, maximum 9007199254740991 (2^53 - 1).
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=9007199254740991
	RetiredRolloutGeneration int64 `json:"retiredRolloutGeneration,omitempty"`

	// reconciliation tells the generator which work to hold. Active, the default when omitted,
	// reconciles normally: a change to the rollout inputs is validated, built into a new payload,
	// and rolled out as a new rolloutGeneration. RolloutsPaused holds rollouts: the generator does
	// not advance rolloutGeneration and does not build a payload from changed rollout inputs, and
	// it reports PayloadGenerated=False with reason Paused until reconciliation is Active again.
	// Everything else continues while rollouts are paused: input validation still runs, so an
	// invalid input is reported as InvalidConfig; bootstrap tokens of the retained generations are
	// still re-issued; and while the rollout inputs are unchanged, the current payload is still
	// refreshed for management-side and credential changes. A consumer sets RolloutsPaused before
	// writing this spec and the ConfigMaps it references, and back to Active once every write has
	// landed, so the generator never derives a new rolloutGeneration from a partially written set
	// of inputs. Valid values are Active and RolloutsPaused.
	// +optional
	Reconciliation IgnitionPayloadReconciliation `json:"reconciliation,omitempty"`
}

// IgnitionPayloadReconciliation tells the generator which reconciliation work to hold.
// +kubebuilder:validation:Enum=Active;RolloutsPaused
type IgnitionPayloadReconciliation string

const (
	// IgnitionPayloadReconciliationActive reconciles normally: changed rollout inputs are rolled out.
	IgnitionPayloadReconciliationActive IgnitionPayloadReconciliation = "Active"
	// IgnitionPayloadReconciliationRolloutsPaused holds rollouts while the consumer updates its
	// inputs.
	IgnitionPayloadReconciliationRolloutsPaused IgnitionPayloadReconciliation = "RolloutsPaused"
)

// ConfigMapReference references a ConfigMap by name.
// The ConfigMap must exist in the same namespace as the referencing resource.
type ConfigMapReference struct {
	// name is the name of a ConfigMap in the same namespace as this resource. It must
	// be a valid DNS-1123 subdomain: at most 253 characters, consisting of lowercase
	// alphanumeric characters, hyphens, and periods. Each period-separated segment must
	// start and end with an alphanumeric character.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$')",message="name must consist only of lowercase alphanumeric characters, hyphens, and periods. Each period-separated segment must start and end with an alphanumeric character."
	Name string `json:"name,omitempty"`
}

// IgnitionPayloadStatus has two writers. The PayloadController owns current,
// oldestRetainedRolloutGeneration, and the PayloadGenerated and RetentionLimitExceeded
// conditions, and resets IgnitionReached to False when rolloutGeneration advances; the
// serving tier sets IgnitionReached to True (field-scoped patch) once a node fetches the
// current payload.
//
// +kubebuilder:validation:MinProperties=1
// +kubebuilder:validation:XValidation:rule="!has(self.oldestRetainedRolloutGeneration) || has(self.current)",message="oldestRetainedRolloutGeneration requires current"
// +kubebuilder:validation:XValidation:rule="!has(self.oldestRetainedRolloutGeneration) || !has(self.current) || self.oldestRetainedRolloutGeneration <= self.current.rolloutGeneration",message="oldestRetainedRolloutGeneration must not exceed current.rolloutGeneration"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.oldestRetainedRolloutGeneration) || (has(self.oldestRetainedRolloutGeneration) && self.oldestRetainedRolloutGeneration >= oldSelf.oldestRetainedRolloutGeneration)",message="oldestRetainedRolloutGeneration cannot decrease or be removed"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.current) || (has(self.current) && self.current.rolloutGeneration >= oldSelf.current.rolloutGeneration)",message="current.rolloutGeneration cannot decrease and current cannot be removed"
type IgnitionPayloadStatus struct {
	// conditions reports generation and rollout progress. Known condition types are
	// PayloadGenerated, IgnitionReached, and RetentionLimitExceeded. PayloadGenerated is True
	// (reason AsExpected) when the payload for the current spec has been generated, and False
	// when it has not: reason Paused while spec.reconciliation is RolloutsPaused and the rollout
	// inputs changed (a normal step of a consumer write pass), or InvalidConfig, InputsUnavailable,
	// RenderFailed, or UserDataUnavailable when generation failed. In every case its
	// observedGeneration is the metadata.generation last processed, so it shows whether the
	// generator has seen the latest
	// spec. IgnitionReached is False (reason NewGeneration) after each new rollout until a node
	// has fetched the current payload, then True (reason Served). RetentionLimitExceeded is True
	// (reason RetentionCapExceeded) when the retention cap has excluded a generation above
	// spec.retiredRolloutGeneration from retention; that generation is no longer served, and its
	// payload and userData Secret are freed by the generator. At least 1 and at most 100 entries.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=100
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// current describes the payload for the latest validated, generated config. It is
	// absent until the first payload has been generated.
	// +optional
	Current PayloadReference `json:"current,omitzero"`

	// oldestRetainedRolloutGeneration is the lowest rolloutGeneration whose payload and userData
	// Secret the generator still retains. Every generation from it through current.rolloutGeneration
	// is retained and served, so machines still booting from an earlier rollout keep working until
	// the consumer's retiredRolloutGeneration watermark passes them or the retention cap is
	// exceeded. A generation below it is no longer served, and the generator frees it. It is
	// absent until the first payload has been generated. It never decreases and never exceeds
	// current.rolloutGeneration. Minimum 1, maximum 9007199254740991 (2^53 - 1).
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=9007199254740991
	OldestRetainedRolloutGeneration int64 `json:"oldestRetainedRolloutGeneration,omitempty"`

	// rolloutHashVersion identifies the version of the formula used to compute
	// current.rolloutHash. It is absent until the first payload has been generated. When a
	// newer formula is adopted, current.rolloutHash is recomputed and this field is updated
	// without advancing rolloutGeneration, so a formula change does not trigger a node
	// rollout. When present, it must be at least 1 and at most 9007199254740991 (2^53 - 1).
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=9007199254740991
	RolloutHashVersion int64 `json:"rolloutHashVersion,omitempty"`
}

// PayloadReference identifies one generated payload version and its store key.
type PayloadReference struct {
	// configHash is the payload-identity hash over the whole validated config. It is an
	// opaque hash string: consumers compare it for equality and must not parse it.
	// It is required and consists of 1 to 64 lowercase hexadecimal characters (0-9, a-f).
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:XValidation:rule="self.matches('^[0-9a-f]+$')",message="configHash must consist of lowercase hexadecimal characters"
	ConfigHash string `json:"configHash,omitempty"`

	// rolloutHash is the hash over the rollout-relevant inputs. It is an opaque hash
	// string: consumers compare it for equality and must not parse it.
	// It is required and consists of 1 to 64 lowercase hexadecimal characters (0-9, a-f).
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:XValidation:rule="self.matches('^[0-9a-f]+$')",message="rolloutHash must consist of lowercase hexadecimal characters"
	RolloutHash string `json:"rolloutHash,omitempty"`

	// userDataSecret references the generator-authored pointer-ignition Secret in the
	// IgnitionPayload's namespace, named `<ignitionpayload-name>-<rolloutGeneration>`. The
	// consumer points its machines' bootstrap dataSecretName at it; it is a non-secret reference.
	// That Secret embeds the per-payload endpoint (`/ignition/<name>`), the CA, a static
	// rollout-generation header, and the bearer token; the token authenticates the fetch, lives
	// only inside that Secret (never in the PayloadStore, which holds only payload bytes keyed by
	// rollout identity, and never in status).
	// +required
	UserDataSecret SecretReference `json:"userDataSecret,omitzero"`

	// rolloutGeneration is a monotonically increasing counter the consumer watches to execute a
	// rollout. It advances only when rolloutHash changes (so a management-only payload refresh does
	// not advance it); each advance mints a new token, while a refresh re-issues the token with a
	// fresh expiry under the same rollout identity. It is also the serving/storage identity: the
	// PayloadStore entry, the userDataSecret, and the node's rollout-generation header are all
	// keyed on it, so a rolloutHash formula rebaseline — which rewrites rolloutHash without advancing
	// this counter — never moves serving identity. Minimum 1, maximum 9007199254740991 (2^53 - 1).
	// +required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=9007199254740991
	RolloutGeneration int64 `json:"rolloutGeneration,omitempty"`
}
