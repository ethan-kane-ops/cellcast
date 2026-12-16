package refusal

// Grant refusals are the wire contract for the agent grant endpoints
// (docs/agent-callers.md, ADR-019).
//
// They are kept apart from All because they answer a different request. All is
// the set a placement client's fallback stance is classified against; a grant
// has no fallback stance, and none of these is ever an optimisation failure.
const (
	// GrantNotPermitted means no AgentPolicy admits the request: no policy
	// names the agent, or the cell, namespace or a rule is outside it.
	GrantNotPermitted Reason = "GrantNotPermitted"

	// GrantForbiddenRule means a requested rule can never be granted, or is
	// sensitive under a policy that does not allow sensitive rules. Refused
	// before any policy is consulted and before any approver is asked.
	GrantForbiddenRule Reason = "GrantForbiddenRule"

	// GrantPendingLimit means the agent already has as many grants waiting as
	// its policy allows.
	GrantPendingLimit Reason = "GrantPendingLimit"

	// GrantNotIssued means a credential was asked for on a grant that is
	// pending, denied, expired, revoked, or out of fetches.
	GrantNotIssued Reason = "GrantNotIssued"

	// GrantNotFound means no grant by that id is visible to the caller. A
	// grant the caller may not see is reported the same way as one that does
	// not exist.
	GrantNotFound Reason = "GrantNotFound"

	// SelfApproval means an approver tried to decide their own request.
	SelfApproval Reason = "SelfApproval"

	// NotAnApprover means the caller is not an approver for the grant's policy.
	NotAnApprover Reason = "NotAnApprover"

	// GrantAlreadyDecided means a decision arrived for a grant that is no
	// longer pending. Nothing changed.
	GrantAlreadyDecided Reason = "GrantAlreadyDecided"
)

// Grant is every reason the grant endpoints define.
func Grant() []Reason {
	return []Reason{
		GrantNotPermitted, GrantForbiddenRule, GrantPendingLimit, GrantNotIssued,
		GrantNotFound, SelfApproval, NotAnApprover, GrantAlreadyDecided,
		InvalidRequest, RateLimited, MintUnavailable, MintFailed,
	}
}
