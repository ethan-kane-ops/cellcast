// Package audit records what the hub decided and what it issued.
//
// A credential broker with no audit trail is unadoptable. The first question in
// any security review is "show me every token this thing has minted, and who
// asked for it".
//
// Two properties are load-bearing.
//
// It holds no token material and has no field that could carry any. A minted
// token reaches this package only through HashToken, as a SHA-256 digest, which
// is enough to match a token found in a build log against the record that
// issued it and is not enough to use one (docs/threat-model.md T-05).
//
// It cannot be turned off by a log level. Records are written through a logger
// whose handler admits everything it is given, so a hub started with
// --log-level=error still produces a complete trail.
package audit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"slices"
	"time"

	"github.com/ethan-kane-ops/cellcast/internal/refusal"
)

// Msg is the slog message every audit record carries.
//
// Fixed so that a log pipeline can select the audit trail out of the hub's
// ordinary output with an exact match on one field, rather than by pattern
// matching on prose that is free to change.
const Msg = "audit"

// Event is the kind of thing being recorded.
//
// Placement and mint are separate records for one request rather than one
// combined record, because they are separate facts and either can happen
// without the other: a dry run places and never mints, and a mint can fail
// against a cell that placement legitimately chose.
type Event string

const (
	// EventPlacement is a decision about which cell a caller may reach.
	EventPlacement Event = "placement"

	// EventMint is the issue of a credential for a cell already chosen.
	EventMint Event = "mint"

	// EventRegister is a cell being added to the registry through the API.
	EventRegister Event = "register"

	// EventStateChange is a cell's spec.state being set through the API.
	EventStateChange Event = "state-change"
)

// Outcome is what happened.
type Outcome string

const (
	// OutcomeGranted means the hub did the thing that was asked of it.
	OutcomeGranted Outcome = "granted"

	// OutcomeDryRun means a decision was reached and not acted on.
	// Distinct from granted so that "which pipeline deployed here" is not
	// answered with a list of pipelines that only asked.
	OutcomeDryRun Outcome = "dry-run"

	// OutcomeRefused means the hub declined. Recorded with the same fields as a
	// success, so that a refusal is as answerable as a grant.
	OutcomeRefused Outcome = "refused"
)

// Candidate is one cell's journey through the placement filter.
//
// A copy of the placement engine's own candidate rather than a reference to it,
// so that this package stays free of every other package in the hub and the
// audit schema can be read from one file.
type Candidate struct {
	Cell        string  `json:"cell"`
	Admitted    bool    `json:"admitted"`
	Stage       string  `json:"stage,omitempty"`
	Reason      string  `json:"reason,omitempty"`
	Utilisation float64 `json:"utilisation"`
}

// Record is one audited fact.
//
// Every field is either derived from a verified token, from operator-authored
// configuration, or from the hub's own decision. None of them can hold
// credential material: the closest is TokenSHA256, which is a digest.
type Record struct {
	// Event is which half of the request this record covers.
	Event Event
	// Outcome is what happened.
	Outcome Outcome
	// RequestID ties the placement and mint records for one request together,
	// and ties both to the request log line and to the X-Request-Id the caller
	// was handed.
	RequestID string

	// Issuer is the OIDC issuer that vouched for the caller.
	Issuer string
	// Subject is the caller's `sub` claim.
	Subject string
	// Claims are the provider claims the caller's identity was derived from,
	// which are also the only claims a PlacementPolicy could have matched on.
	Claims map[string]string

	// Workload is what the caller said it was deploying.
	Workload string
	// TargetedDark is whether the caller asked for a dark cell.
	TargetedDark bool
	// RequestedTTL is the credential lifetime the caller asked for, zero if it
	// asked for none.
	RequestedTTL time.Duration

	// Cell is the chosen cell, empty when the request was refused before one
	// was chosen.
	Cell string
	// PreviousCell is where the workload was last placed under the same policy,
	// empty when nothing was remembered. Equal to Cell when the placement kept
	// it there, and the only record of a move when it did not.
	PreviousCell string
	// Policy is the PlacementPolicy that governed the decision. Present on a
	// refusal too whenever a policy matched and then permitted nothing, which
	// is the case an operator most often has to debug.
	Policy string
	// Strategy is the scoring strategy that policy selected.
	Strategy string
	// Confidence is how much of the permitted fleet the hub could see.
	Confidence string
	// Candidates is every registered cell with its verdict. Carried on the
	// placement record only: repeating the table on the mint record would
	// double the volume of the trail and say nothing new.
	Candidates []Candidate
	// Grant is the agent grant this record concerns, nil on every placement,
	// mint and registry record (docs/agent-callers.md).
	Grant *GrantDetail

	// Provider is the trust mechanism the credential was issued through, taken
	// from the chosen cell's spec. Present on a mint record whenever the cell
	// was readable, including one that then failed to mint.
	Provider string
	// Env is the chosen cell's env label. The label selects the built-in TTL
	// bounds, so it is part of why the granted lifetime is what it is.
	Env string
	// Namespace and ServiceAccount are the scope the credential was issued
	// against, which is the blast radius of the token this record describes.
	Namespace      string
	ServiceAccount string
	// GrantedTTL is the lifetime actually granted, which is not necessarily the
	// one requested.
	GrantedTTL time.Duration
	// ExpiresAt is when the credential stops working, as reported by the
	// issuing authority rather than as requested.
	ExpiresAt time.Time
	// TokenSHA256 is the correlation handle for the minted token. See
	// HashToken.
	TokenSHA256 string

	// Reason is the machine-readable refusal code, empty on success. It is the
	// same taxonomy the caller received, so an operator and a pipeline are
	// reading the same word for the same event.
	Reason refusal.Reason
	// FreezeReason and FrozenUntil are the freeze window behind a Frozen
	// refusal: the operator's reason from the policy, and when the freeze
	// lifts. Empty on every other record.
	FreezeReason string
	FrozenUntil  time.Time
	// Error is the internal detail behind a refusal, empty on success. It goes
	// here and not to the caller: a minting failure names service accounts and
	// namespaces inside the target cell.
	Error string
}

// Notifier publishes a record somewhere besides the log.
//
// It exists so that this package can stay free of Kubernetes: the hub supplies
// an implementation that turns a record into an Event on the Cluster it
// concerns, and neither half has to know how the other works.
//
// An implementation must be best-effort and must not block. A trail entry that
// could not be published a second way is not a reason to fail the deploy it
// describes, and the log record has already been written by the time Notify is
// called.
type Notifier interface {
	Notify(ctx context.Context, rec Record)
}

// Auditor writes audit records.
type Auditor struct {
	log       *slog.Logger
	notifiers []Notifier
}

// New builds an auditor writing through log.
//
// Any number of notifiers may be attached, including none, and a nil one is
// skipped. The log is not optional and there is no constructor that omits it:
// an auditor writing nowhere would let the hub run without a trail while
// looking as though it had one.
func New(log *slog.Logger, notifiers ...Notifier) *Auditor {
	return &Auditor{log: log, notifiers: notifiers}
}

// With returns an auditor writing to the same log with n added to its
// notifiers.
func (a *Auditor) With(n ...Notifier) *Auditor {
	return &Auditor{log: a.log, notifiers: append(slices.Clone(a.notifiers), n...)}
}

// Record writes one record.
//
// The log is written first and unconditionally. A notifier that panics or
// blocks must not be able to cost the trail a record, which is why it is the
// notifier contract that forbids both rather than a recover here: swallowing a
// panic would hide a broken view indefinitely.
func (a *Auditor) Record(ctx context.Context, rec Record) {
	a.log.LogAttrs(ctx, slog.LevelInfo, Msg, rec.attrs()...)
	for _, n := range a.notifiers {
		if n != nil {
			n.Notify(ctx, rec)
		}
	}
}

// attrs renders a record as structured attributes.
//
// Empty fields are omitted so that a placement refusal does not carry eight
// zero values for a mint that never happened. Durations are rendered as Go
// duration strings rather than as slog.Duration, which a JSON handler writes as
// a nanosecond count that nobody reads correctly at a glance.
func (r Record) attrs() []slog.Attr {
	attrs := make([]slog.Attr, 0, 20)
	attrs = append(attrs,
		slog.String("event", string(r.Event)),
		slog.String("outcome", string(r.Outcome)),
	)
	attrs = appendNonEmpty(attrs,
		"request_id", r.RequestID,
		"issuer", r.Issuer,
		"subject", r.Subject,
	)
	if len(r.Claims) > 0 {
		attrs = append(attrs, slog.Any("claims", r.Claims))
	}
	attrs = appendNonEmpty(attrs, "workload", r.Workload)
	if r.TargetedDark {
		attrs = append(attrs, slog.Bool("targeted_dark", true))
	}
	if r.RequestedTTL > 0 {
		attrs = append(attrs, slog.String("requested_ttl", r.RequestedTTL.String()))
	}
	attrs = appendNonEmpty(attrs,
		"cell", r.Cell,
		"previous_cell", r.PreviousCell,
		"policy", r.Policy,
		"strategy", r.Strategy,
		"confidence", r.Confidence,
	)
	if len(r.Candidates) > 0 {
		attrs = append(attrs, slog.Any("candidates", r.Candidates))
	}
	if r.Grant != nil {
		attrs = append(attrs, r.Grant.attr())
	}
	attrs = appendNonEmpty(attrs,
		"provider", r.Provider,
		"env", r.Env,
		"namespace", r.Namespace,
		"service_account", r.ServiceAccount,
	)
	if r.GrantedTTL > 0 {
		attrs = append(attrs, slog.String("granted_ttl", r.GrantedTTL.String()))
	}
	if !r.ExpiresAt.IsZero() {
		attrs = append(attrs, slog.Time("expires_at", r.ExpiresAt))
	}
	attrs = appendNonEmpty(attrs,
		"token_sha256", r.TokenSHA256,
		"reason", string(r.Reason),
		"freeze_reason", r.FreezeReason,
	)
	if !r.FrozenUntil.IsZero() {
		attrs = append(attrs, slog.Time("frozen_until", r.FrozenUntil))
	}
	attrs = appendNonEmpty(attrs, "error", r.Error)
	return attrs
}

// untraced are the audit fields a span does not carry.
//
// A trace backend is often a third party and is usually read by more people
// than the audit trail, so a span gets the fields that answer "what happened to
// this request" and not the rest:
//
//   - claims and candidates are structures, and the candidate table names every
//     cell in the fleet on every placement;
//   - token_sha256 matches a leaked token to the record that issued it, which
//     is a job for the trail and nobody else;
//   - error is internal detail naming service accounts and namespaces inside
//     the target cell, which is why the caller never sees it either. The
//     request_id on the span leads back to it.
//   - grant carries the agent's own free text, which is untrusted and has no
//     place in a backend more people read than the trail.
var untraced = map[string]bool{"claims": true, "candidates": true, "grant": true, "token_sha256": true, "error": true}

// TraceAttrs renders a record for a span: the trail's own rendering, less the
// untraced fields.
//
// Derived from attrs rather than written beside it, so that a span can never
// carry something the trail does not, and TestRecordHasNoFieldThatCouldHoldAToken
// rules on both at once.
func (r Record) TraceAttrs() []slog.Attr {
	all := r.attrs()
	out := make([]slog.Attr, 0, len(all))
	for _, a := range all {
		if !untraced[a.Key] {
			out = append(out, a)
		}
	}
	return out
}

// appendNonEmpty appends key/value pairs, skipping the empty ones.
func appendNonEmpty(attrs []slog.Attr, kv ...string) []slog.Attr {
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] != "" {
			attrs = append(attrs, slog.String(kv[i], kv[i+1]))
		}
	}
	return attrs
}

// HashToken returns the correlation handle for a minted token.
//
// SHA-256 over the whole token, hex, labelled with the algorithm so that the
// digest stays readable if a second one is ever added. An operator holding a
// token that leaked into a build log can compute this and find the record that
// issued it; nobody holding the digest can reconstruct the token.
//
// A prefix of the token would correlate just as well and is forbidden. A JWT's
// leading bytes are its header and the segment boundaries move, so "just a
// prefix" is not a fixed amount of the secret.
func HashToken(token string) string {
	if token == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(token))
	return "sha256:" + hex.EncodeToString(sum[:])
}
