package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// GrantPhase is where a grant is in its lifecycle.
// +kubebuilder:validation:Enum=Pending;Issued;Denied;Expired;Revoked
type GrantPhase string

const (
	// GrantPending waits for an approver.
	GrantPending GrantPhase = "Pending"
	// GrantIssued has its spoke identity in place and can be fetched.
	GrantIssued GrantPhase = "Issued"
	// GrantDenied was refused by an approver.
	GrantDenied GrantPhase = "Denied"
	// GrantExpired ran out of time, either waiting or issued.
	GrantExpired GrantPhase = "Expired"
	// GrantRevoked was ended early.
	GrantRevoked GrantPhase = "Revoked"
)

// Terminal reports whether a grant in this phase can never issue again.
func (p GrantPhase) Terminal() bool {
	return p == GrantDenied || p == GrantExpired || p == GrantRevoked
}

// GrantDecisionKind is what an approver decided.
// +kubebuilder:validation:Enum=Approve;Deny
type GrantDecisionKind string

const (
	// GrantApprove issues the grant.
	GrantApprove GrantDecisionKind = "Approve"
	// GrantDeny refuses it.
	GrantDeny GrantDecisionKind = "Deny"
)

// GrantDecision is one approver's answer.
type GrantDecision struct {
	// Approver is who decided, as the hub authenticated them.
	Approver ApproverIdentity `json:"approver"`
	// Decision is Approve or Deny.
	Decision GrantDecisionKind `json:"decision"`
	// Via is the channel the decision came through: api or slack.
	// +kubebuilder:validation:Enum=api;slack
	Via string `json:"via"`
	// At is when the hub recorded it.
	At metav1.Time `json:"at"`
}

// CredentialGrantSpec is one agent's request. Immutable once created.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="a grant's spec is immutable"
type CredentialGrantSpec struct {
	// Requester is the agent that asked, as the hub authenticated it.
	Requester ApproverIdentity `json:"requester"`

	// Policy is the AgentPolicy that admitted the request.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Policy string `json:"policy"`

	// Cell is the registered Cluster the grant targets.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Cell string `json:"cell"`

	// Namespace in the cell the grant is scoped to.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace"`

	// Rules are exactly what the token will be able to do.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	Rules []ResourceRule `json:"rules"`

	// TTL is how long the grant lasts once issued, already bounded by policy
	// and by the hub.
	TTL metav1.Duration `json:"ttl"`

	// NeedsApproval records whether the grant was created pending.
	// +optional
	NeedsApproval bool `json:"needsApproval,omitempty"`

	// Sensitive records whether any rule is sensitive, which decides whether
	// Slack may approve it.
	// +optional
	Sensitive bool `json:"sensitive,omitempty"`

	// Reason is the agent's own explanation. Untrusted text: shown to approvers
	// as written, never interpreted.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Reason string `json:"reason,omitempty"`

	// IncidentRef is the agent's reference to an incident or ticket.
	// Untrusted text, like Reason.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	IncidentRef string `json:"incidentRef,omitempty"`
}

// CredentialGrantStatus is where the grant is and what exists for it.
type CredentialGrantStatus struct {
	// Phase is the lifecycle position.
	// +optional
	Phase GrantPhase `json:"phase,omitempty"`

	// Decisions are the approvers' answers, in order.
	// +kubebuilder:validation:MaxItems=8
	// +optional
	Decisions []GrantDecision `json:"decisions,omitempty"`

	// PendingUntil is when a pending grant expires undecided.
	// +optional
	PendingUntil *metav1.Time `json:"pendingUntil,omitempty"`

	// IssuedAt is when the spoke identity was created.
	// +optional
	IssuedAt *metav1.Time `json:"issuedAt,omitempty"`

	// ExpiresAt is when the spoke identity is deleted, which ends every token
	// minted for the grant.
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`

	// Fetches is how many tokens have been minted for the grant.
	// +optional
	Fetches int32 `json:"fetches,omitempty"`

	// ServiceAccount is the grant's own account in the cell.
	// +optional
	ServiceAccount string `json:"serviceAccount,omitempty"`

	// ServiceAccountNamespace is where that account lives in the cell.
	// +optional
	ServiceAccountNamespace string `json:"serviceAccountNamespace,omitempty"`

	// Conditions carry the last cleanup error, if any.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=ccgrant
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Cell",type=string,JSONPath=`.spec.cell`
// +kubebuilder:printcolumn:name="Namespace",type=string,JSONPath=`.spec.namespace`
// +kubebuilder:printcolumn:name="Requester",type=string,JSONPath=`.spec.requester.subject`
// +kubebuilder:printcolumn:name="Expires",type=date,JSONPath=`.status.expiresAt`

// CredentialGrant is one agent's request for verb-scoped access to one
// namespace in one cell, and its lifecycle.
//
// Written by the hub, never by a caller. It holds a decision, not a credential:
// a token is minted when the requester fetches it and is not stored. See
// docs/agent-callers.md (ADR-019).
type CredentialGrant struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   CredentialGrantSpec   `json:"spec"`
	Status CredentialGrantStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// CredentialGrantList contains a list of CredentialGrant.
type CredentialGrantList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []CredentialGrant `json:"items"`
}
