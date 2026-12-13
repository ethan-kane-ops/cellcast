package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ScoringStrategy selects between placements that are already permitted and
// eligible. It never widens the candidate set.
// +kubebuilder:validation:Enum=LeastLoaded;RoundRobin
type ScoringStrategy string

const (
	// ScoringLeastLoaded picks the survivor with the lowest committed
	// utilisation.
	ScoringLeastLoaded ScoringStrategy = "LeastLoaded"
	// ScoringRoundRobin cycles through survivors deterministically.
	ScoringRoundRobin ScoringStrategy = "RoundRobin"
)

// SubjectSelector matches an authenticated caller.
//
// Claims are matched against the values extracted from the caller's workload
// identity token by the provider that owns the issuer. All entries must match;
// an empty Claims map matches any caller from the issuer, which is almost
// always too broad for anything but a development policy.
type SubjectSelector struct {
	// Issuer is the OIDC issuer URL the caller's token must come from. It must
	// also be on the hub's issuer allowlist; naming it here does not add it.
	// +kubebuilder:validation:MinLength=1
	Issuer string `json:"issuer"`

	// Subject is an exact-match requirement on the caller's `sub` claim.
	//
	// Needed because `sub` is the only claim some issuers carry that
	// distinguishes one caller from another. A Kubernetes ServiceAccount token
	// has `sub` and a nested object and nothing else usable, so an
	// issuer-only selector against a cluster issuer permits every workload in
	// that cluster.
	// +optional
	Subject string `json:"subject,omitempty"`

	// Claims are exact-match requirements on the extracted caller claims,
	// for example {"repository": "ethan-kane-ops/cellcast"}.
	// +optional
	Claims map[string]string `json:"claims,omitempty"`
}

// MintIdentity is the identity a policy's credentials act as in a cell.
type MintIdentity struct {
	// ServiceAccount is the Kubernetes service account to mint a token for.
	// It must appear in the allowedServiceAccounts of every cell the policy
	// should place on.
	ServiceAccount ServiceAccountReference `json:"serviceAccount"`
}

// TokenTTLPolicy bounds the lifetime of credentials minted under this policy.
//
// A caller may request a shorter TTL than Default. A caller may never request
// one longer than Max. See docs/architecture.md ADR-004.
type TokenTTLPolicy struct {
	// Default is the TTL granted when the caller does not ask for one.
	// +optional
	Default *metav1.Duration `json:"default,omitempty"`

	// Max is the ceiling no request can raise. This is the operator-set bound
	// that limits the blast radius of a compromised hub process
	// (docs/threat-model.md T-01).
	// +optional
	Max *metav1.Duration `json:"max,omitempty"`
}

// PlacementPolicySpec maps authenticated callers to the cells they may reach.
type PlacementPolicySpec struct {
	// Subjects are the callers this policy applies to. A request matching no
	// policy is rejected; there is no implicit "any cell" fallback.
	// +kubebuilder:validation:MinItems=1
	Subjects []SubjectSelector `json:"subjects"`

	// PermittedCells selects the Cluster resources matching callers may reach.
	// This is the filter step, and it runs before any scoring. Running scoring
	// first is how a dev pipeline lands in the least-loaded production cluster
	// (docs/architecture.md ADR-005, docs/threat-model.md T-03).
	PermittedCells metav1.LabelSelector `json:"permittedCells"`

	// Strategy selects among permitted, eligible cells.
	//
	// Chosen by policy rather than per request: a caller that can
	// pick the strategy can steer itself into a specific cell.
	// +kubebuilder:default=LeastLoaded
	// +optional
	Strategy ScoringStrategy `json:"strategy,omitempty"`

	// TokenTTL bounds credential lifetime for placements made under this
	// policy.
	// +optional
	TokenTTL *TokenTTLPolicy `json:"tokenTTL,omitempty"`

	// MintAs names the identity credentials are minted as under this policy.
	//
	// Unset, a credential acts as the service account the chosen cell's
	// TrustConfig names. Set, the chosen cell's TrustConfig must list the
	// account in spec.kubernetes.allowedServiceAccounts, and a cell that does
	// not is refused at placement rather than minted for as its default.
	// +optional
	MintAs *MintIdentity `json:"mintAs,omitempty"`

	// AllowDarkTargeting permits matching callers to explicitly request a DARK
	// cell. Off by default: dark cells exist so that QA can smoke-test without
	// production traffic, and a pipeline reaching one by accident defeats that.
	// +kubebuilder:default=false
	// +optional
	AllowDarkTargeting bool `json:"allowDarkTargeting,omitempty"`

	// Stickiness keeps a workload in the cell it was last placed in.
	//
	// On unless set to None. Without it, two deploys of one service minutes
	// apart can land in different cells as utilisation shifts, and the service
	// ends up split across both with nobody having decided that. None suits
	// workloads meant to spread, such as batch jobs under RoundRobin.
	// +kubebuilder:default={}
	// +optional
	Stickiness *Stickiness `json:"stickiness,omitempty"`

	// FreezeWindows are periods during which every placement under this policy
	// is refused with Frozen: a release, a holiday, an incident.
	//
	// A freeze is policy rather than cell state. Draining every cell stops
	// every policy at once and records nothing about why; a window stops the
	// callers this policy governs, says why, and says until when. Windows in
	// the past are ignored, so they can be left in place as a record.
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	// +optional
	FreezeWindows []FreezeWindow `json:"freezeWindows,omitempty"`
}

// FreezeWindow is one period during which placement is refused.
//
// Half-open: frozen from the instant Start is reached, open again at the
// instant End is, so two windows that meet leave neither a gap nor an overlap.
// +kubebuilder:validation:XValidation:rule="self.end > self.start",message="end must be after start"
type FreezeWindow struct {
	// Start is when the freeze begins, as an RFC 3339 time.
	Start metav1.Time `json:"start"`

	// End is when the freeze lifts, as an RFC 3339 time. It must be after
	// Start.
	End metav1.Time `json:"end"`

	// Reason is why placement is frozen. It is returned to a refused caller
	// and written to the audit trail, so write it for the person reading a
	// failed pipeline's log.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Reason string `json:"reason"`
}

// StickinessMode says whether a placement prefers the cell a workload was last
// placed in.
// +kubebuilder:validation:Enum=Preferred;None
type StickinessMode string

const (
	// StickinessPreferred keeps a workload in the cell it was last placed in
	// while that cell stays permitted, eligible and reporting capacity, and
	// places it afresh when it does not.
	StickinessPreferred StickinessMode = "Preferred"
	// StickinessNone decides every placement afresh.
	StickinessNone StickinessMode = "None"
)

// Stickiness is what a placement does with where a workload already is.
type Stickiness struct {
	// Mode is Preferred or None.
	//
	// Preferred is a preference and never a refusal. A workload whose cell is
	// draining, has left the policy's selector or has stopped reporting is
	// placed afresh and remembered where it lands. A cell that is merely busy
	// keeps its workloads: moving them off is what DRAINING is for.
	// +kubebuilder:default=Preferred
	// +optional
	Mode StickinessMode `json:"mode,omitempty"`
}

// PlacementPolicyStatus is the observed state of a policy.
type PlacementPolicyStatus struct {
	// ObservedGeneration is the .metadata.generation this status reflects.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions describe the policy's current condition, including whether its
	// selector currently matches any registered cell.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=ccpol
// +kubebuilder:deprecatedversion:warning="cellcast.io/v1alpha1 is deprecated; use cellcast.io/v1beta1"
// +kubebuilder:printcolumn:name="Strategy",type=string,JSONPath=`.spec.strategy`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Issuers",type=string,JSONPath=`.status.conditions[?(@.type=="IssuerTrusted")].status`
// +kubebuilder:printcolumn:name="Frozen",type=string,JSONPath=`.status.conditions[?(@.type=="Frozen")].status`
// +kubebuilder:printcolumn:name="Cells",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].message`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// PlacementPolicy authorizes a set of callers to a set of cells.
//
// Policy is a custom resource rather than hub configuration so that it is
// GitOps-managed, reviewable in a pull request, and auditable through the API
// server. Policy nobody can diff is policy that drifts.
type PlacementPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   PlacementPolicySpec   `json:"spec,omitempty"`
	Status PlacementPolicyStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// PlacementPolicyList contains a list of PlacementPolicy.
type PlacementPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PlacementPolicy `json:"items"`
}
