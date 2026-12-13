package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// GrantVerb is a Kubernetes RBAC verb an agent grant may carry.
//
// An enum rather than a free string so that `escalate`, `bind`, `impersonate`
// and `*` cannot be written into a policy at all. The hub refuses them again in
// code, because a grant request arrives over HTTP and not through this schema
// (docs/agent-callers.md).
// +kubebuilder:validation:Enum=get;list;watch;create;update;patch;delete;deletecollection
type GrantVerb string

// GrantApproval says whether a rule may be issued without a human.
// +kubebuilder:validation:Enum=Auto;Required
type GrantApproval string

const (
	// GrantApprovalAuto issues the rule as soon as it is requested. Only read
	// verbs may be Auto; the schema refuses anything else.
	GrantApprovalAuto GrantApproval = "Auto"
	// GrantApprovalRequired holds the grant until an approver decides.
	GrantApprovalRequired GrantApproval = "Required"
)

// ResourceRule is one set of verbs on one set of resources, in the shape of an
// RBAC PolicyRule without the parts that widen it: no wildcards, no
// resourceNames, no nonResourceURLs.
type ResourceRule struct {
	// APIGroups the resources belong to. The empty string is the core group.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:Pattern=`^$|^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +kubebuilder:validation:items:MaxLength=253
	APIGroups []string `json:"apiGroups"`

	// Resources, optionally with a subresource, for example `pods/log`.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]+(/[a-z0-9]+)?$`
	// +kubebuilder:validation:items:MaxLength=128
	Resources []string `json:"resources"`

	// Verbs permitted on those resources.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	Verbs []GrantVerb `json:"verbs"`
}

// AgentRule is a rule an AgentPolicy permits, and whether it needs a human.
// +kubebuilder:validation:XValidation:rule="self.approval == 'Required' || self.verbs.all(v, v in ['get', 'list', 'watch'])",message="only read verbs (get, list, watch) may be approved automatically"
type AgentRule struct {
	ResourceRule `json:",inline"`

	// Approval is Auto or Required. Required unless set, because the safe
	// mistake is asking a human about a read rather than skipping one about a
	// write.
	// +kubebuilder:default=Required
	// +optional
	Approval GrantApproval `json:"approval,omitempty"`
}

// ApproverIdentity is one human identity, compared literally.
type ApproverIdentity struct {
	// Issuer is the OIDC issuer that authenticates this approver.
	// +kubebuilder:validation:MinLength=1
	Issuer string `json:"issuer"`
	// Subject is the approver's `sub` claim at that issuer.
	// +kubebuilder:validation:MinLength=1
	Subject string `json:"subject"`
}

// SlackUser maps a Slack user to the approver identity they act as.
type SlackUser struct {
	// UserID is the Slack member ID, for example U012AB3CD.
	// +kubebuilder:validation:Pattern=`^[UW][A-Z0-9]{2,32}$`
	UserID string `json:"userID"`

	ApproverIdentity `json:",inline"`
}

// SlackApproval lets approvers decide from a Slack message.
type SlackApproval struct {
	// TeamID is the Slack workspace whose callbacks are accepted.
	// +kubebuilder:validation:Pattern=`^T[A-Z0-9]{2,32}$`
	TeamID string `json:"teamID"`

	// Users maps Slack members to approver identities. A member not listed here
	// cannot decide, whatever channel they are in, and the identity they map
	// to must still match spec.approvers.
	// +listType=map
	// +listMapKey=userID
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	Users []SlackUser `json:"users"`

	// AllowSensitive lets Slack approve grants holding sensitive rules. Off by
	// default: a Slack account is a weaker authenticator than the operator's
	// identity provider, so sensitive grants go through the CLI.
	// +optional
	AllowSensitive bool `json:"allowSensitive,omitempty"`
}

// AgentPolicySpec is what a set of agents may ask for.
// +kubebuilder:validation:XValidation:rule="!self.rules.exists(r, !has(r.approval) || r.approval == 'Required') || (has(self.approvers) && size(self.approvers) > 0)",message="a policy with rules that need approval must name approvers"
type AgentPolicySpec struct {
	// Subjects are the agents this policy governs. Same selector as
	// PlacementPolicy; pin `subject` for a ServiceAccount issuer.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	Subjects []SubjectSelector `json:"subjects"`

	// PermittedCells selects the cells a grant may target.
	PermittedCells metav1.LabelSelector `json:"permittedCells"`

	// Namespaces a grant may target, listed explicitly. There is no wildcard:
	// a namespace added to the cell later is not reachable until it is added
	// here.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:items:MaxLength=63
	// +listType=set
	Namespaces []string `json:"namespaces"`

	// Rules a grant may request. A requested rule must be covered by one of
	// these, verb by verb and resource by resource.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	Rules []AgentRule `json:"rules"`

	// AllowSensitive permits rules on Secrets and writes to workloads and
	// ServiceAccounts. Such rules always need approval, whatever their
	// approval field says.
	// +optional
	AllowSensitive bool `json:"allowSensitive,omitempty"`

	// MaxTTL bounds how long an issued grant lasts. The hub's --token-max-ttl
	// bounds it again.
	// +kubebuilder:default="30m"
	// +optional
	MaxTTL *metav1.Duration `json:"maxTTL,omitempty"`

	// PendingTTL is how long a grant waits for a decision before it expires.
	// +kubebuilder:default="15m"
	// +optional
	PendingTTL *metav1.Duration `json:"pendingTTL,omitempty"`

	// MaxPendingPerSubject bounds how many grants one agent may have waiting,
	// so that an agent cannot bury approvers in requests.
	// +kubebuilder:default=3
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=20
	// +optional
	MaxPendingPerSubject int32 `json:"maxPendingPerSubject,omitempty"`

	// MaxFetches bounds how many tokens one grant may mint, so a restarting
	// agent can recover without a grant becoming a token dispenser.
	// +kubebuilder:default=3
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10
	// +optional
	MaxFetches int32 `json:"maxFetches,omitempty"`

	// Approvers are the humans who may approve or deny this policy's grants.
	// One approval issues a grant. An approver is never the requester.
	// +kubebuilder:validation:MaxItems=64
	// +optional
	Approvers []ApproverIdentity `json:"approvers,omitempty"`

	// Slack enables deciding from a Slack message. Off unless set.
	// +optional
	Slack *SlackApproval `json:"slack,omitempty"`
}

// AgentPolicyStatus is the observed state of an agent policy.
type AgentPolicyStatus struct {
	// Conditions describe the policy's current condition.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=ccagent
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="Max TTL",type=string,JSONPath=`.spec.maxTTL`
// +kubebuilder:printcolumn:name="Sensitive",type=boolean,JSONPath=`.spec.allowSensitive`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// AgentPolicy authorizes a set of agents to request verb-scoped grants.
//
// Deny by default: an agent no policy names gets nothing. See
// docs/agent-callers.md (ADR-019).
type AgentPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AgentPolicySpec   `json:"spec,omitempty"`
	Status AgentPolicyStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// AgentPolicyList contains a list of AgentPolicy.
type AgentPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AgentPolicy `json:"items"`
}
