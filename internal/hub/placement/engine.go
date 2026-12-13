package placement

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
	"github.com/ethan-kane-ops/cellcast/internal/hub/capacity"
	"github.com/ethan-kane-ops/cellcast/internal/hub/identity"
)

// Placement outcomes that callers distinguish.
//
// They are separate errors because they call for different operator action and
// different client behaviour. Collapsing them into one "no
// placement" would make an authorization refusal indistinguishable from a
// fleet-wide capacity blackout, and those must never be handled the same way.
var (
	// ErrNoPolicy means no PlacementPolicy matches the caller. This is the
	// deny-by-default path and it is an authorization refusal.
	ErrNoPolicy = errors.New("no placement policy matches this caller")

	// ErrNoPermittedCells means the policy matched but its selector permits no
	// registered cell. Almost always a selector that does not match the labels
	// anyone actually applied.
	ErrNoPermittedCells = errors.New("policy permits no registered cell")

	// ErrNoEligibleCells means every permitted cell was refused on state:
	// draining, or dark without a dark-targeting request.
	ErrNoEligibleCells = errors.New("no permitted cell is currently accepting placements")

	// ErrCapacityUnknown means every permitted, eligible cell has stale or
	// missing capacity. Distinct (docs/architecture.md ADR-002): the
	// hub refuses to guess, and the client's declared fallback stance decides
	// what happens next. It is never resolved by picking one.
	ErrCapacityUnknown = errors.New("no permitted cell has usable capacity")

	// ErrInsufficientCapacity means every permitted, eligible cell reported
	// fresh capacity and the requested resources fit in none of them. Distinct
	// from ErrCapacityUnknown: there the hub could not see, here it saw and the
	// answer was no.
	ErrInsufficientCapacity = errors.New("the requested resources fit in no permitted cell")

	// ErrDarkNotPermitted means the caller asked for a dark cell under a policy
	// that does not allow it. Refused rather than quietly downgraded to an
	// ordinary placement, because a QA smoke test landing on a live cell is the
	// opposite of what was asked for.
	ErrDarkNotPermitted = errors.New("policy does not permit dark targeting")

	// ErrServiceAccountNotPermitted means the policy names a service account
	// in spec.mintAs and no permitted cell's TrustConfig lists it. An
	// authorization refusal: the cell's owner has not agreed to hand that
	// identity out, and retrying will not change that (ADR-016).
	ErrServiceAccountNotPermitted = errors.New("no permitted cell lists the policy's service account")

	// ErrFrozen means the caller's policy has a freeze window in force. An
	// authorization refusal like the others: an operator has said no for now,
	// and a fallback stance must not be a way past that.
	ErrFrozen = errors.New("placement is frozen by policy")
)

// Stages a candidate can be refused at, in the order they are applied.
const (
	StagePermission = "permission"
	// StageServiceAccount refuses a cell whose TrustConfig does not list the
	// service account the policy names. It runs only for a policy that names
	// one.
	StageServiceAccount = "serviceaccount"
	StageState          = "state"
	StageCapacity       = "capacity"
	StageFit            = "fit"
	StageScore          = "score"

	// StageStickiness refuses nothing. It is how the explain table marks a
	// chosen cell that was kept because the workload was placed there last.
	StageStickiness = "stickiness"
)

// Request is what a caller asked for.
//
// Deliberately small. There is no field here for a preferred cell or a scoring
// strategy: a caller that can pick either can steer itself into the cell it
// wants, which is the whole attack this package exists to prevent.
type Request struct {
	// Workload names what is being deployed. With the policy, it is the key a
	// placement is remembered under, so that a deploy can stay in the cell the
	// last one went to. That only ever chooses among cells that passed the
	// filter: a caller naming a workload remembered elsewhere reaches nothing
	// its policy does not already permit.
	Workload string

	// TargetDark asks for a dark cell, for a QA smoke test against a cell
	// serving no production traffic. Honoured only when the caller's policy
	// sets allowDarkTargeting.
	TargetDark bool

	// Resources is what the workload asks for. The zero value skips the fit
	// stage, so a request that names none is placed as it always was.
	Resources Resources
}

// Candidate is one cell's journey through the filter.
//
// Every registered cell appears exactly once, admitted or not, so `--explain`
// can show why a cell the caller expected was not chosen. A rejection
// nobody can read is a rejection somebody works around.
type Candidate struct {
	Cell string
	// Admitted is whether the cell survived every filter stage.
	Admitted bool
	// Stage is the filter stage that refused it, empty when admitted.
	Stage string
	// Reason is why that stage refused it, empty when admitted.
	Reason string
	// Utilisation is the score, meaningful only when Admitted.
	Utilisation float64
}

// Decision is a placement and the reasoning behind it.
type Decision struct {
	// Cell is the chosen cell.
	Cell string
	// Policy is the PlacementPolicy that governed the decision.
	Policy string
	// Strategy is the scoring strategy that policy selected.
	Strategy cellcastv1beta1.ScoringStrategy
	// TargetedDark is whether the decision was made against dark cells.
	TargetedDark bool
	// TokenTTL is the credential lifetime the governing policy declared, nil
	// when it declared none.
	//
	// Carried on the decision so the broker is bounded by the same policy that
	// authorised the placement. Looking it up again afterwards would open a
	// window where the two could disagree.
	TokenTTL *cellcastv1beta1.TokenTTLPolicy
	// MintAs is the service account the governing policy names, nil when it
	// names none. Carried for the same reason as TokenTTL: the broker mints as
	// the identity the authorising policy chose, not one looked up again.
	MintAs *cellcastv1beta1.ServiceAccountReference
	// Candidates is every registered cell with its verdict, ordered by name.
	Candidates []Candidate
	// Previous is the cell the workload was last placed in under this policy.
	// Empty when nothing was remembered, which includes every request under a
	// policy whose stickiness is None and every dark-targeted request.
	Previous string

	// memo is what Remember writes back, nil when there is nothing to write.
	memo *memo
}

// Kept reports whether the workload stayed in the cell it was last placed in.
func (d *Decision) Kept() bool {
	return d.Previous != "" && d.Previous == d.Cell
}

// Confidence levels a decision can carry.
//
// A placement is a recommendation, not a command (docs/architecture.md
// ADR-006), and a recommendation that does not say how much of the fleet it
// could see is not one a pipeline can reason about.
type Confidence string

const (
	// ConfidenceHigh means every permitted, eligible cell reported fresh
	// capacity and was ranked.
	ConfidenceHigh Confidence = "high"

	// ConfidenceDegraded means at least one permitted, eligible cell was
	// excluded because its capacity was stale or had never arrived. The chosen
	// cell is the best of what the hub could see, which is not the same claim
	// as the best there is.
	ConfidenceDegraded Confidence = "degraded"
)

// Confidence reports how much of the permitted fleet the decision could see.
//
// Only capacity exclusions count. A draining or dark cell was excluded by
// an operator action, and its absence is not a gap in the hub's view;
// a cell whose agent stopped reporting is exactly that gap. A cell refused on
// fit reported fresh capacity, so it is not a gap either.
func (d *Decision) Confidence() Confidence {
	for _, c := range d.Candidates {
		if c.Stage == StageCapacity {
			return ConfidenceDegraded
		}
	}
	return ConfidenceHigh
}

// Admitted returns the candidates that survived the filter, best first.
func (d *Decision) Admitted() []Candidate {
	var out []Candidate
	for _, c := range d.Candidates {
		if c.Admitted {
			out = append(out, c)
		}
	}
	return out
}

// Engine answers placement requests.
type Engine struct {
	reader   client.Reader
	capacity *capacity.Registry
	ns       string
	log      *slog.Logger

	// cursors carry round-robin position per policy. In memory and per replica
	// a shared cursor would need consensus on the deploy critical
	// path, and cellcast is advisory (ADR-006). Rotation across a multi-replica
	// hub is therefore approximate, which is the correct trade for a hint.
	mu      sync.Mutex
	cursors map[string]uint64

	// memory is where each workload was last placed. Nil places every request
	// afresh, whatever a policy's stickiness says.
	memory *Memory

	// headroom is the percentage of each cell's allocatable that the fit
	// stage holds back.
	headroom int

	// now is the clock freeze windows are read against.
	now func() time.Time
}

// Option configures an Engine.
type Option func(*Engine)

// WithMemory keeps a workload in the cell it was last placed in, under every
// policy whose stickiness is Preferred.
func WithMemory(m *Memory) Option {
	return func(e *Engine) { e.memory = m }
}

// WithClock sets the clock freeze windows are read against. Tests use it to
// stand exactly on a window's edge.
func WithClock(now func() time.Time) Option {
	return func(e *Engine) { e.now = now }
}

// NewEngine builds a placement engine.
//
// The capacity index may be nil, in which case no cell has usable capacity and
// every request fails with ErrCapacityUnknown. That is the fail-closed
// behaviour: a hub with no capacity view must not fall back to picking
// arbitrarily.
func NewEngine(reader client.Reader, index *capacity.Registry, namespace string, log *slog.Logger, opts ...Option) *Engine {
	e := &Engine{
		reader:   reader,
		capacity: index,
		ns:       namespace,
		log:      log,
		cursors:  make(map[string]uint64),
		now:      time.Now,
	}
	for _, opt := range opts {
		opt(e)
	}
	return e
}

// Remember records the cell a decision chose, so that the next placement of the
// same workload under the same policy can keep it there.
//
// The hub calls it once a credential has been minted: after, so that a cell
// which could not issue one is not where the workload is kept, and never for a
// dry run, which changes nothing. Nothing is written when there is nothing to
// remember, or when the record already names the same cell and is under an
// hour old.
//
// An error is for the log. Placement is advisory, and the whole cost of a write
// that failed is that the next placement is decided afresh.
func (e *Engine) Remember(ctx context.Context, d *Decision) error {
	return e.memory.remember(ctx, d)
}

// WithHeadroom holds back a percentage of each cell's allocatable CPU and
// memory when checking whether a request fits. It applies only to requests
// that name resources.
func WithHeadroom(percent int) Option {
	return func(e *Engine) { e.headroom = percent }
}

// Place resolves a caller and a request to a cell.
//
// The order below is the security control. Permission is evaluated before
// eligibility, eligibility before scoring, and scoring only ever chooses among
// cells that already passed both.
func (e *Engine) Place(ctx context.Context, id *identity.Identity, req Request) (*Decision, error) {
	if id == nil {
		// Unreachable through the API, where the middleware rejects an
		// unauthenticated request before any handler runs. Guarded anyway
		// because "identity was nil" must never mean "match every policy".
		return nil, ErrNoPolicy
	}

	policy, err := e.policyFor(ctx, id)
	if err != nil {
		return nil, err
	}

	// Before anything else the policy says, because a freeze stops every
	// placement under it, dark-targeted ones included. It runs before the
	// filter, so the refusal names no cell.
	if reason, until, frozen := policy.Spec.FreezeAt(e.now()); frozen {
		return nil, &RefusedError{
			Err:    ErrFrozen,
			Policy: policy.Name,
			Freeze: &Freeze{Reason: reason, Until: until},
		}
	}

	// Asking for a dark cell under a policy that forbids it is refused rather
	// than downgraded. A smoke test that silently lands on a live cell is worse
	// than one that fails.
	if req.TargetDark && !policy.Spec.AllowDarkTargeting {
		return nil, &RefusedError{Err: ErrDarkNotPermitted, Policy: policy.Name}
	}

	candidates, err := e.candidates(ctx, policy, req)
	if err != nil {
		return nil, err
	}

	decision := &Decision{
		Policy:       policy.Name,
		Strategy:     strategyOf(policy),
		TargetedDark: req.TargetDark,
		TokenTTL:     policy.Spec.TokenTTL,
		MintAs:       policy.Spec.MintAsServiceAccount(),
		Candidates:   candidates,
	}

	admitted := decision.Admitted()
	if len(admitted) == 0 {
		// The candidate table goes with the refusal rather than being discarded
		// with the decision. It is the only record of which cells were looked
		// at and what stopped each one, and it is what the audit trail reports.
		return nil, &RefusedError{
			Err:        refusalFor(decision.Candidates),
			Policy:     policy.Name,
			Candidates: decision.Candidates,
		}
	}

	// Stickiness runs in place of the score, over the same survivors. A
	// remembered cell is chosen only from among cells the caller could have been
	// given anyway, so memory steers between permitted, eligible cells and never
	// past the filter.
	if decision.Cell = e.keep(ctx, policy, req, decision, admitted); decision.Cell != "" {
		return decision, nil
	}

	_, span := startSpan(ctx, "score")
	decision.Cell = e.score(policy, decision.Strategy, admitted)
	span.End()
	return decision, nil
}

// keep returns the cell the workload was last placed in when that cell is
// admitted, and records on d what Remember needs whether or not it is.
func (e *Engine) keep(ctx context.Context, policy *cellcastv1beta1.PlacementPolicy, req Request, d *Decision, admitted []Candidate) string {
	// A dark request is a smoke test. Remembering it would make the next real
	// deploy forget where the workload lives, because a dark cell is never
	// eligible for that deploy.
	if e.memory == nil || req.TargetDark || req.Workload == "" || stickinessOf(policy) == cellcastv1beta1.StickinessNone {
		return ""
	}

	ctx, span := startSpan(ctx, "recall")
	defer span.End()

	rec := e.memory.recall(ctx, policy.Name, req.Workload)
	d.memo = &memo{workload: req.Workload, policyUID: policy.UID, record: rec}
	if rec == nil || !e.memory.live(rec) {
		return ""
	}

	d.Previous = rec.Spec.Cell
	for _, c := range admitted {
		if c.Cell == d.Previous {
			return c.Cell
		}
	}
	return ""
}

// stickinessOf resolves an unset stickiness to Preferred, which is what the CRD
// defaults it to, so a policy written by a client that skipped defaulting
// behaves like one that did not.
func stickinessOf(policy *cellcastv1beta1.PlacementPolicy) cellcastv1beta1.StickinessMode {
	if policy.Spec.Stickiness == nil || policy.Spec.Stickiness.Mode == "" {
		return cellcastv1beta1.StickinessPreferred
	}
	return policy.Spec.Stickiness.Mode
}

// policyFor selects the policy that governs this caller.
func (e *Engine) policyFor(ctx context.Context, id *identity.Identity) (*cellcastv1beta1.PlacementPolicy, error) {
	ctx, span := startSpan(ctx, "select policy")
	defer span.End()

	var policies cellcastv1beta1.PlacementPolicyList
	if err := e.reader.List(ctx, &policies, client.InNamespace(e.ns)); err != nil {
		return nil, fmt.Errorf("listing placement policies: %w", err)
	}

	policy, ambiguous, err := selectPolicy(policies.Items, id)
	if err != nil {
		// The refusal returned to the caller is bare, so the
		// detail an operator needs to fix the policy goes here instead.
		e.log.WarnContext(ctx, "placement refused: no policy matches this caller",
			slog.String("issuer", id.Issuer),
			slog.String("subject", id.Subject),
			slog.Int("policies_in_namespace", len(policies.Items)),
		)
		return nil, err
	}
	if ambiguous {
		e.log.WarnContext(ctx, "more than one placement policy matches this caller at the same specificity",
			slog.String("policy", policy.Name),
			slog.String("issuer", id.Issuer),
			slog.String("subject", id.Subject),
		)
	}
	return policy, nil
}

// candidates runs every registered cell through the filter stages under the
// policy's selector.
func (e *Engine) candidates(ctx context.Context, policy *cellcastv1beta1.PlacementPolicy, req Request) ([]Candidate, error) {
	ctx, span := startSpan(ctx, "filter")
	defer span.End()

	selector, err := metav1.LabelSelectorAsSelector(&policy.Spec.PermittedCells)
	if err != nil {
		return nil, fmt.Errorf("policy %s has an invalid permittedCells selector: %w", policy.Name, err)
	}

	var clusters cellcastv1beta1.ClusterList
	if err := e.reader.List(ctx, &clusters, client.InNamespace(e.ns)); err != nil {
		return nil, fmt.Errorf("listing clusters: %w", err)
	}

	mintable, err := e.mintable(ctx, policy)
	if err != nil {
		return nil, err
	}

	var snapshot map[string]capacity.Entry
	if e.capacity != nil {
		snapshot = e.capacity.Snapshot()
	}
	return filter(clusters.Items, selector, mintable, req, e.headroom, snapshot), nil
}

// mintable returns the service account check for a policy, nil for a policy
// that names no account. Nil skips the stage and reads no TrustConfig, so such
// a policy places exactly as it did before the stage existed.
func (e *Engine) mintable(ctx context.Context, policy *cellcastv1beta1.PlacementPolicy) (func(*cellcastv1beta1.Cluster) string, error) {
	want := policy.Spec.MintAsServiceAccount()
	if want == nil {
		return nil, nil
	}

	var trusts cellcastv1beta1.TrustConfigList
	if err := e.reader.List(ctx, &trusts, client.InNamespace(e.ns)); err != nil {
		return nil, fmt.Errorf("listing trust configurations: %w", err)
	}
	byName := make(map[string]*cellcastv1beta1.TrustConfig, len(trusts.Items))
	for i := range trusts.Items {
		byName[trusts.Items[i].Name] = &trusts.Items[i]
	}

	// The reasons are shown to the caller by --explain, so they name neither
	// the account nor the TrustConfig. The policy's ServiceAccountPermitted
	// condition carries both for the operator.
	return func(cl *cellcastv1beta1.Cluster) string {
		trust, ok := byName[cl.Spec.TrustConfigRef.Name]
		switch {
		case !ok:
			return "the cell's trust configuration does not exist"
		case trust.Spec.Kubernetes == nil:
			return "the cell's trust configuration does not mint service account tokens"
		}
		if _, ok := trust.Spec.Kubernetes.ServiceAccountFor(want); !ok {
			return "the cell's trust configuration does not list the service account this policy mints as"
		}
		return ""
	}, nil
}

// startSpan starts a child of the span in ctx, from that span's own provider,
// so that with tracing off it is a no-op like its parent. Timing only: the
// hub's tracing.go is the one place that puts anything on a span.
func startSpan(ctx context.Context, name string) (context.Context, trace.Span) {
	return trace.SpanFromContext(ctx).TracerProvider().
		Tracer("github.com/ethan-kane-ops/cellcast/internal/hub/placement").Start(ctx, name)
}

func strategyOf(policy *cellcastv1beta1.PlacementPolicy) cellcastv1beta1.ScoringStrategy {
	if policy.Spec.Strategy == "" {
		return cellcastv1beta1.ScoringLeastLoaded
	}
	return policy.Spec.Strategy
}

// filter runs the filter stages over every registered cell.
//
// The stages are ordered cheapest-and-most-restrictive first, and a cell is
// recorded at the first stage that refuses it. Permission comes first so that
// a caller can never learn the state or utilisation of a cell it is not
// permitted to reach. mintable is the service account stage, nil to skip it;
// it returns why a cell cannot mint the policy's account, empty when it can.
func filter(
	clusters []cellcastv1beta1.Cluster,
	selector labels.Selector,
	mintable func(*cellcastv1beta1.Cluster) string,
	req Request,
	headroom int,
	snapshot map[string]capacity.Entry,
) []Candidate {
	out := make([]Candidate, 0, len(clusters))

	for i := range clusters {
		cl := &clusters[i]
		c := Candidate{Cell: cl.Name}

		switch {
		case !selector.Matches(labels.Set(cl.Labels)):
			c.Stage, c.Reason = StagePermission, "cell is not permitted by this caller's policy"

		default:
			if mintable != nil {
				if reason := mintable(cl); reason != "" {
					c.Stage, c.Reason = StageServiceAccount, reason
					break
				}
			}
			if reason := cl.Spec.State.RejectsPlacement(req.TargetDark); reason != "" {
				c.Stage, c.Reason = StageState, reason
				break
			}
			entry, ok := snapshot[cl.Name]
			switch {
			case !ok:
				c.Stage, c.Reason = StageCapacity, "no capacity has ever been reported for this cell"
			case entry.Health != capacity.HealthFresh:
				// Never read as empty: a missing entry scores as zero
				// utilisation, which is the best possible score, so the cell
				// that broke badly enough to stop reporting would win every
				// placement (docs/architecture.md ADR-002).
				c.Stage, c.Reason = StageCapacity, "capacity is stale; the cell is Unknown and excluded"
			case !req.Resources.IsZero():
				if reason := fitReason(req.Resources, entry, headroom); reason != "" {
					c.Stage, c.Reason = StageFit, reason
					break
				}
				c.Admitted, c.Utilisation = true, entry.Utilisation
			default:
				c.Admitted, c.Utilisation = true, entry.Utilisation
			}
		}

		out = append(out, c)
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Cell < out[j].Cell })
	return out
}

// refusalFor turns an empty candidate set into the most specific error it
// supports, so an operator is pointed at the stage that actually stopped the
// request rather than at the last one.
//
// A cell refused on fit counts only when every other eligible cell was refused
// on fit too. If any was Unknown, the hub cannot say the workload fits
// nowhere, only that it could not see.
func refusalFor(candidates []Candidate) error {
	var permitted, mintable, unknown, full bool
	for _, c := range candidates {
		if c.Stage != StagePermission {
			permitted = true
		}
		if c.Stage == StageState || c.Stage == StageCapacity || c.Stage == StageFit {
			mintable = true
		}
		switch c.Stage {
		case StageCapacity:
			unknown = true
		case StageFit:
			full = true
		}
	}

	switch {
	case unknown:
		return ErrCapacityUnknown
	case full:
		return ErrInsufficientCapacity
	case mintable:
		return ErrNoEligibleCells
	case permitted:
		return ErrServiceAccountNotPermitted
	default:
		return ErrNoPermittedCells
	}
}

// score picks among cells that have already passed every filter.
//
// Strategy comes from the policy, never the request. A caller that can choose
// the strategy can choose the cell.
func (e *Engine) score(policy *cellcastv1beta1.PlacementPolicy, strategy cellcastv1beta1.ScoringStrategy, admitted []Candidate) string {
	// Admitted is already ordered by cell name, which is what makes both
	// strategies reproducible: least-loaded breaks ties by name, and
	// round-robin walks a stable sequence.
	if strategy == cellcastv1beta1.ScoringRoundRobin {
		e.mu.Lock()
		defer e.mu.Unlock()
		n := e.cursors[policy.Name]
		e.cursors[policy.Name] = n + 1
		return admitted[n%uint64(len(admitted))].Cell
	}

	best := admitted[0]
	for _, c := range admitted[1:] {
		if c.Utilisation < best.Utilisation {
			best = c
		}
	}
	return best.Cell
}
