package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// SandboxExecutionAuthority is opt-in installation execution authority. Any spec
// generation change fences existing attempts, including disable/enable cycles
// which occur entirely between controller observations. Deletion denies grants.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
type SandboxExecutionAuthority struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              SandboxExecutionAuthoritySpec   `json:"spec"`
	Status            SandboxExecutionAuthorityStatus `json:"status,omitempty"`
}
type SandboxExecutionAuthoritySpec struct {
	// SigningSecretName pins the trusted issuer credential into the durable epoch.
	SigningSecretName string `json:"signingSecretName"`

	InstallationID string `json:"installationID"`
	Enabled        bool   `json:"enabled"`
	// TransportSecretName names a trusted bridge credential Secret in this namespace.
	TransportSecretName string `json:"transportSecretName"`
}
type SandboxExecutionAuthorityStatus struct {
	SigningCredentialUID     string `json:"signingCredentialUID,omitempty"`
	SigningCredentialVersion string `json:"signingCredentialVersion,omitempty"`

	ObservedGeneration  int64  `json:"observedGeneration,omitempty"`
	AuthorityGeneration int64  `json:"authorityGeneration,omitempty"`
	CredentialUID       string `json:"credentialUID,omitempty"`
	CredentialVersion   string `json:"credentialVersion,omitempty"`
	CredentialDigest    string `json:"credentialDigest,omitempty"`
	Enabled             bool   `json:"enabled,omitempty"`
}

// +kubebuilder:object:root=true
type SandboxExecutionAuthorityList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SandboxExecutionAuthority `json:"items"`
}

// ExecutionScope identifies an immutable execution attempt; it contains no secrets.
type ExecutionScope struct {
	// +kubebuilder:validation:MaxLength=256
	InstallationID string `json:"installationID"`
	// +kubebuilder:validation:MaxLength=256
	OwnerUID string `json:"ownerUID"`
	// +kubebuilder:validation:MaxLength=256
	ToolCallUID string `json:"toolCallUID"`
	// +kubebuilder:validation:MaxLength=256
	AttemptID string `json:"attemptID"`
	// +kubebuilder:validation:MaxLength=256
	PolicyDigest string `json:"policyDigest"`
}

// SandboxExecutionLease is the durable, bounded per-attempt sequence/revoke latch.
// A fresh installation enablement or credential cannot reset this record.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
type SandboxExecutionLease struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="execution lease scope is immutable"
	Spec   SandboxExecutionLeaseSpec   `json:"spec"`
	Status SandboxExecutionLeaseStatus `json:"status,omitempty"`
}
type SandboxExecutionLeaseSpec struct {
	AuthorityName  string         `json:"authorityName"`
	Scope          ExecutionScope `json:"scope"`
	AbsoluteExpiry metav1.Time    `json:"absoluteExpiry"`
}
type SandboxExecutionLeaseStatus struct {
	InstallationUID     string `json:"installationUID,omitempty"`
	AuthorityGeneration int64  `json:"authorityGeneration,omitempty"`
	Sequence            int64  `json:"sequence,omitempty"`
	Revoked             bool   `json:"revoked,omitempty"`
	Reason              string `json:"reason,omitempty"`
}

// +kubebuilder:object:root=true
type SandboxExecutionLeaseList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SandboxExecutionLease `json:"items"`
}

func init() {
	SchemeBuilder.Register(&SandboxExecutionAuthority{}, &SandboxExecutionAuthorityList{}, &SandboxExecutionLease{}, &SandboxExecutionLeaseList{})
}
