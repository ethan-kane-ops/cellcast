package grants

import (
	"time"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
)

// View is a grant as the API returns it. It never carries a token; that is
// fetched separately, by the requester only.
type View struct {
	ID            string                           `json:"id"`
	Phase         cellcastv1beta1.GrantPhase       `json:"phase"`
	Policy        string                           `json:"policy"`
	Cell          string                           `json:"cell"`
	Namespace     string                           `json:"namespace"`
	Rules         []cellcastv1beta1.ResourceRule   `json:"rules"`
	TTL           string                           `json:"ttl"`
	NeedsApproval bool                             `json:"needsApproval"`
	Sensitive     bool                             `json:"sensitive"`
	Requester     cellcastv1beta1.ApproverIdentity `json:"requester"`
	Reason        string                           `json:"reason,omitempty"`
	IncidentRef   string                           `json:"incidentRef,omitempty"`
	Decisions     []cellcastv1beta1.GrantDecision  `json:"decisions,omitempty"`
	PendingUntil  *time.Time                       `json:"pendingUntil,omitempty"`
	IssuedAt      *time.Time                       `json:"issuedAt,omitempty"`
	ExpiresAt     *time.Time                       `json:"expiresAt,omitempty"`
	Fetches       int32                            `json:"fetches"`
}

// ViewOf renders a grant for the API.
func ViewOf(g *cellcastv1beta1.CredentialGrant) View {
	v := View{
		ID: g.Name, Phase: g.Status.Phase, Policy: g.Spec.Policy, Cell: g.Spec.Cell,
		Namespace: g.Spec.Namespace, Rules: g.Spec.Rules, TTL: g.Spec.TTL.Duration.String(),
		NeedsApproval: g.Spec.NeedsApproval, Sensitive: g.Spec.Sensitive, Requester: g.Spec.Requester,
		Reason: g.Spec.Reason, IncidentRef: g.Spec.IncidentRef, Decisions: g.Status.Decisions,
		Fetches: g.Status.Fetches,
	}
	if t := g.Status.PendingUntil; t != nil {
		v.PendingUntil = &t.Time
	}
	if t := g.Status.IssuedAt; t != nil {
		v.IssuedAt = &t.Time
	}
	if t := g.Status.ExpiresAt; t != nil {
		v.ExpiresAt = &t.Time
	}
	return v
}
