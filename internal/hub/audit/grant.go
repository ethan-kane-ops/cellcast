package audit

import (
	"log/slog"
	"time"
)

// Events for the agent grant lifecycle (docs/agent-callers.md, ADR-019). One
// record per transition, so "who could do what, where, and who said yes" is a
// query over the trail rather than over the API server's history.
const (
	// EventGrantRequest is an agent asking for a grant.
	EventGrantRequest Event = "grant-request"
	// EventGrantDecision is an approver approving or denying one.
	EventGrantDecision Event = "grant-decision"
	// EventGrantCredential is a token minted for an issued grant.
	EventGrantCredential Event = "grant-credential"
	// EventGrantRevoke is a grant ended early.
	EventGrantRevoke Event = "grant-revoke"
	// EventGrantExpire is a grant that ran out of time, waiting or issued.
	EventGrantExpire Event = "grant-expire"
	// EventGrantCleanup is a grant's objects removed from its cell, or a
	// failure to remove them.
	EventGrantCleanup Event = "grant-cleanup"
)

// OutcomePending means a grant was accepted and is waiting for an approver.
const OutcomePending Outcome = "pending"

// GrantDetail is what a grant record carries beyond the common fields.
//
// One nested value rather than a field each on Record, so that the grant half
// of the schema reads from this file. Every field is classified in
// TestGrantDetailHasNoFieldThatCouldHoldAToken.
type GrantDetail struct {
	// ID is the CredentialGrant's name.
	ID string
	// Phase is the grant's phase after this event.
	Phase string
	// Requester is the agent that asked, as issuer and subject. On a request
	// record it repeats the record's own caller; on a decision record it is
	// the agent the approver decided for.
	RequesterIssuer  string
	RequesterSubject string
	// Rules are the granted rules, rendered as "verbs group/resources".
	Rules []string
	// Decision and Via are an approver's answer and the channel it came by.
	Decision string
	Via      string
	// Waited is how long the grant was pending before this decision.
	Waited time.Duration
	// AgentReason and IncidentRef are the agent's own text, recorded as
	// written. Bounded in length and refused if it carries control
	// characters, but not otherwise trusted: an agent could paste anything
	// here, including a secret of its own.
	AgentReason string
	IncidentRef string
}

func (g *GrantDetail) attr() slog.Attr {
	attrs := make([]any, 0, 10)
	for _, kv := range [][2]string{
		{"id", g.ID}, {"phase", g.Phase},
		{"requester_issuer", g.RequesterIssuer}, {"requester_subject", g.RequesterSubject},
		{"decision", g.Decision}, {"via", g.Via},
		{"agent_reason", g.AgentReason}, {"incident_ref", g.IncidentRef},
	} {
		if kv[1] != "" {
			attrs = append(attrs, slog.String(kv[0], kv[1]))
		}
	}
	if len(g.Rules) > 0 {
		attrs = append(attrs, slog.Any("rules", g.Rules))
	}
	if g.Waited > 0 {
		attrs = append(attrs, slog.String("waited", g.Waited.String()))
	}
	return slog.Group("grant", attrs...)
}
