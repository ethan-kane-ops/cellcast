package hub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
	"github.com/ethan-kane-ops/cellcast/internal/hub/audit"
	"github.com/ethan-kane-ops/cellcast/internal/hub/broker"
	"github.com/ethan-kane-ops/cellcast/internal/hub/identity"
	"github.com/ethan-kane-ops/cellcast/internal/hub/placement"
	"github.com/ethan-kane-ops/cellcast/internal/refusal"
	"github.com/ethan-kane-ops/cellcast/internal/version"
)

// maxPlacementBytes bounds a placement request body.
const maxPlacementBytes = 4 << 10

// placementRequest is the body of POST /api/v1/placement.
type placementRequest struct {
	// Workload names what is being deployed. It is recorded, not scored.
	Workload string `json:"workload"`
	// TargetDark asks for a dark cell, honoured only under a policy that
	// permits it.
	TargetDark bool `json:"targetDark,omitempty"`
	// TTL is the credential lifetime the caller would like. It may be shorter
	// than policy allows and is clamped if longer.
	TTL string `json:"ttl,omitempty"`
	// DryRun runs the whole decision and stops before minting.
	DryRun bool `json:"dryRun,omitempty"`
	// Explain returns the candidate table alongside the decision.
	Explain bool `json:"explain,omitempty"`
	// Resources asks the hub to refuse cells the workload cannot fit in.
	Resources *resourcesRequest `json:"resources,omitempty"`
}

// resourcesRequest is what each replica requests, in the quantities a pod
// spec uses, and how many replicas there are.
type resourcesRequest struct {
	CPU    string `json:"cpu,omitempty"`
	Memory string `json:"memory,omitempty"`
	// Replicas defaults to 1 when CPU or memory is set. int32, as in a
	// Deployment, so a count past it fails to decode.
	Replicas int32 `json:"replicas,omitempty"`
}

// Upper bounds on one replica's request, so that converting to the engine's
// integer units cannot overflow.
var (
	maxCPU    = resource.NewMilliQuantity(math.MaxInt64/1000*1000, resource.DecimalSI)
	maxMemory = resource.NewQuantity(math.MaxInt64, resource.BinarySI)
)

// quantityShape admits the quantities a pod spec uses and bounds the decimal
// exponent to two digits. resource.ParseQuantity accepts any exponent, and both
// parsing 1e-36854776 and comparing 1e36854776 against a limit take seconds of
// CPU, which from a 60-byte body is a denial of service.
var quantityShape = regexp.MustCompile(`^[+-]?[0-9.]{1,24}([numkMGTPE]|[KMGTPE]i|[eE][+-]?[0-9]{1,2})?$`)

// parseResources turns the wire form into the engine's units, rounding a
// fraction up as the scheduler does. A nil request asks for no fit check.
func parseResources(r *resourcesRequest) (placement.Resources, error) {
	var out placement.Resources
	if r == nil {
		return out, nil
	}

	quantity := func(name, s string, limit *resource.Quantity) (*resource.Quantity, error) {
		if s == "" {
			return nil, nil
		}
		if !quantityShape.MatchString(s) {
			return nil, fmt.Errorf("resources.%s must be a quantity, for example 500m or 1Gi", name)
		}
		q, err := resource.ParseQuantity(s)
		if err != nil {
			return nil, fmt.Errorf("resources.%s must be a quantity, for example 500m or 1Gi", name)
		}
		if q.Sign() < 0 {
			return nil, fmt.Errorf("resources.%s must not be negative", name)
		}
		if q.Cmp(*limit) > 0 {
			return nil, fmt.Errorf("resources.%s is larger than any cell could hold", name)
		}
		return &q, nil
	}

	cpu, err := quantity("cpu", r.CPU, maxCPU)
	if err != nil {
		return out, err
	}
	if cpu != nil {
		out.CPUMilli = cpu.MilliValue()
	}
	mem, err := quantity("memory", r.Memory, maxMemory)
	if err != nil {
		return out, err
	}
	if mem != nil {
		out.MemoryBytes = mem.Value()
	}

	switch {
	case r.Replicas < 0:
		return out, errors.New("resources.replicas must not be negative")
	case out.IsZero() && r.Replicas > 0:
		// Refused rather than ignored: a pipeline passing a replica count
		// believes the fit is being checked, and nothing would be.
		return out, errors.New("resources.replicas needs resources.cpu or resources.memory")
	case out.IsZero():
		return placement.Resources{}, nil
	case r.Replicas == 0:
		out.Replicas = 1
	default:
		out.Replicas = int64(r.Replicas)
	}
	return out, nil
}

// candidateResponse is one cell's journey through the filter.
type candidateResponse struct {
	Cell        string  `json:"cell"`
	Admitted    bool    `json:"admitted"`
	Stage       string  `json:"stage,omitempty"`
	Reason      string  `json:"reason,omitempty"`
	Utilisation float64 `json:"utilisation"`
	Chosen      bool    `json:"chosen,omitempty"`
}

// credentialResponse is the minted credential.
//
// The field names match kubeconfig's own so that assembling one client-side is
// transcription rather than interpretation.
type credentialResponse struct {
	Server                   string    `json:"server"`
	CertificateAuthorityData string    `json:"certificateAuthorityData,omitempty"`
	Namespace                string    `json:"namespace"`
	ServiceAccount           string    `json:"serviceAccount"`
	Token                    string    `json:"token"`
	ExpiresAt                time.Time `json:"expiresAt"`
}

// ttlResponse says what lifetime was granted and why.
//
// Always returned, because a caller that asked for thirty minutes and received
// ten has to find out now rather than when its deploy stops halfway through.
type ttlResponse struct {
	Granted   string `json:"granted"`
	Default   string `json:"default"`
	Max       string `json:"max"`
	Requested string `json:"requested,omitempty"`
	Clamped   bool   `json:"clamped,omitempty"`
}

// freezeResponse is the freeze window behind a Frozen refusal.
//
// The caller's own policy's window, which is the one thing about a policy a
// refused caller is told: without it a pipeline cannot tell a freeze that lifts
// tonight from one that lasts a fortnight, and an operator's reason is written
// to be read in a build log.
type freezeResponse struct {
	Reason string    `json:"reason"`
	Until  time.Time `json:"until"`
}

// identityResponse is the caller's own identity, as the hub parsed it.
//
// Echoed back because the commonest authorization failure is a policy naming a
// subject in a format the issuer does not actually produce, and the caller
// cannot see the difference from their side: the refusal carries a reason and
// nothing else, and only the hub's audit record names what was presented.
//
// It discloses nothing new. These are the caller's own claims, out of the token
// the caller just sent, and they are exactly the three fields audit.Record
// already carries and logs. That classification is the allowlist: anything
// added here has to be a field TestRecordHasNoFieldThatCouldHoldAToken has
// already ruled on. Policy contents are deliberately not here, because a
// PlacementPolicy is not the caller's to read.
type identityResponse struct {
	Issuer  string            `json:"issuer"`
	Subject string            `json:"subject"`
	Claims  map[string]string `json:"claims,omitempty"`
}

func identityOf(id *identity.Identity) *identityResponse {
	if id == nil {
		return nil
	}
	return &identityResponse{Issuer: id.Issuer, Subject: id.Subject, Claims: id.Claims}
}

type placementResponse struct {
	Cell     string `json:"cell"`
	Policy   string `json:"policy"`
	Strategy string `json:"strategy"`
	// Confidence says how much of the permitted fleet the hub could see when it
	// decided. Always sent, because a recommendation that does not state its
	// own confidence is being read as a command.
	Confidence string `json:"confidence"`
	// PreviousCell is where this workload was last placed under the same
	// policy. Equal to Cell when the placement kept it there, different when
	// that cell could no longer take it, and absent when nothing was
	// remembered.
	PreviousCell string `json:"previousCell,omitempty"`
	// DecidedFor is the subject the hub resolved the caller's token to. It
	// answers "who did the hub think I was", and it is what lets a cached
	// decision record whose decision it was.
	DecidedFor   string              `json:"decidedFor"`
	TargetedDark bool                `json:"targetedDark,omitempty"`
	DryRun       bool                `json:"dryRun,omitempty"`
	Credential   *credentialResponse `json:"credential,omitempty"`
	TTL          *ttlResponse        `json:"ttl,omitempty"`
	Candidates   []candidateResponse `json:"candidates,omitempty"`
	// Identity is the caller as the hub read them, on success as well as on
	// a refusal: a placement that succeeded under the wrong policy is the same
	// question asked the other way round.
	Identity *identityResponse `json:"identity,omitempty"`
}

// handlePlacement serves POST /api/v1/placement.
//
// The whole request in one handler: authenticate, filter by permission, filter
// by eligibility, score, mint. The order is the security control and the engine
// enforces it, not this function. What this function owns is turning each
// outcome into a status and a reason a client can act on.
func (s *Server) handlePlacement(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// rec accumulates the audit record as the request works its way through the
	// handler, so that whichever exit is taken has already gathered everything
	// known at that point.
	rec := audit.Record{Event: audit.EventPlacement, RequestID: requestIDFrom(ctx)}

	// Latency is measured over the whole handler, mint included, because that
	// is the number added to a deploy. Labelled from rec at return time, so a
	// request refused in three milliseconds is not averaged in with one that
	// waited on a spoke.
	start := time.Now()
	defer func() { s.metrics.ObservePlacement(string(rec.Outcome), time.Since(start)) }()

	// refuse audits the refusal and then writes it. Every early return below
	// goes through it, which is what makes "no refusal leaves the hub
	// unrecorded" a property of the code rather than of remembering.
	var freeze *freezeResponse
	refuse := func(status int, reason refusal.Reason, msg string, cause error) {
		rec.Outcome = audit.OutcomeRefused
		rec.Reason = reason
		if cause != nil {
			rec.Error = cause.Error()
		}
		s.audit.Record(ctx, rec)
		// From rec rather than from the identity variable, which is not in
		// scope for the refusals above authentication. rec is empty then, and
		// an empty block is omitted rather than reported as a caller with no
		// subject.
		var echo *identityResponse
		if rec.Issuer != "" || rec.Subject != "" {
			echo = &identityResponse{Issuer: rec.Issuer, Subject: rec.Subject, Claims: rec.Claims}
		}
		writeRefusal(w, status, reason, msg, echo, freeze)
	}

	id, ok := IdentityFrom(ctx)
	if !ok {
		// Unreachable: the middleware rejects an unauthenticated request before
		// any handler runs. Guarded because a nil identity must never be read
		// as a caller who matches every policy.
		refuse(http.StatusUnauthorized, refusal.NoPolicy, "unauthenticated", nil)
		return
	}
	rec.Issuer, rec.Subject, rec.Claims = id.Issuer, id.Subject, id.Claims

	// After authentication, because the bucket is keyed on who is asking, and
	// before any other work, because not doing the work is the point. A
	// limited request is a refusal like any other: audited, counted under its
	// reason, and it names the caller back (docs/threat-model.md T-06).
	if ok, wait := s.limiter.allow(id.Issuer, id.Subject, time.Now()); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(wait.Seconds())))))
		refuse(http.StatusTooManyRequests, refusal.RateLimited, "too many placement requests from this caller", nil)
		return
	}

	if s.placer == nil {
		// Distinct from MintUnavailable, which looks identical on the wire and
		// is not. A hub that cannot decide may be answered by the caller's
		// fallback stance; a hub that cannot mint may never be, because a
		// cached placement is never a cached credential (ADR-006).
		refuse(http.StatusServiceUnavailable, refusal.PlacementUnavailable, "placement unavailable", nil)
		return
	}

	if !s.warm.Load() {
		// Fail closed rather than score an empty index. Every cell would be
		// Unknown, so the engine would refuse anyway; refusing here says why in
		// terms an operator can act on, and keeps a replica that went ready on
		// its warmup deadline from reporting the fleet as uniformly dead.
		//
		// PlacementUnavailable rather than CapacityUnknown because the two
		// resolve differently: this one is a property of the hub replica the
		// caller happened to reach and clears itself, so a retry is worth
		// making (ADR-006).
		refuse(http.StatusServiceUnavailable, refusal.PlacementUnavailable,
			"hub is still warming up", nil)
		return
	}

	var req placementRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPlacementBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		// The decode error itself is not audited: it is derived from the body,
		// and the body of a placement request is the one thing on this route
		// that is caller-controlled prose.
		refuse(http.StatusBadRequest, refusal.InvalidRequest, decodeRefusalMessage(err), nil)
		return
	}
	rec.Workload, rec.TargetedDark = req.Workload, req.TargetDark

	if req.Workload == "" {
		refuse(http.StatusBadRequest, refusal.InvalidRequest, "workload must be set", nil)
		return
	}

	var requested time.Duration
	if req.TTL != "" {
		d, err := time.ParseDuration(req.TTL)
		if err != nil || d <= 0 {
			refuse(http.StatusBadRequest, refusal.InvalidRequest, "ttl must be a positive Go duration, for example 15m", nil)
			return
		}
		requested = d
		rec.RequestedTTL = requested
	}

	resources, err := parseResources(req.Resources)
	if err != nil {
		refuse(http.StatusBadRequest, refusal.InvalidRequest, err.Error(), nil)
		return
	}

	// Timing only. What was decided reaches the trace through the audit record
	// below, like every other attribute the hub exports.
	placeCtx, placeSpan := startSpan(ctx, "place")
	decision, err := s.placer.Place(placeCtx, id, placement.Request{
		Workload:   req.Workload,
		TargetDark: req.TargetDark,
		Resources:  resources,
	})
	placeSpan.End()
	if err != nil {
		status, reason := placementRefusal(err)
		var refused *placement.RefusedError
		if errors.As(err, &refused) {
			rec.Policy = refused.Policy
			rec.Candidates = auditCandidates(refused.Candidates)
			if refused.Freeze != nil {
				rec.FreezeReason, rec.FrozenUntil = refused.Freeze.Reason, refused.Freeze.Until
				freeze = &freezeResponse{Reason: refused.Freeze.Reason, Until: refused.Freeze.Until}
			}
		}
		s.log.InfoContext(ctx, "placement refused",
			slog.String("request_id", requestIDFrom(ctx)),
			slog.String("workload", req.Workload),
			slog.String("subject", id.Subject),
			slog.String("reason", string(reason)),
		)
		refuse(status, reason, refusalMessage(reason), err)
		return
	}

	rec.Cell = decision.Cell
	rec.PreviousCell = decision.Previous
	rec.Policy = decision.Policy
	rec.Strategy = string(decision.Strategy)
	rec.Confidence = string(decision.Confidence())
	rec.Candidates = auditCandidates(decision.Candidates)
	rec.Outcome = audit.OutcomeGranted
	if req.DryRun {
		rec.Outcome = audit.OutcomeDryRun
	}
	s.audit.Record(ctx, rec)

	resp := placementResponse{
		Cell:         decision.Cell,
		Policy:       decision.Policy,
		Strategy:     string(decision.Strategy),
		Confidence:   string(decision.Confidence()),
		PreviousCell: decision.Previous,
		DecidedFor:   id.Subject,
		TargetedDark: decision.TargetedDark,
		DryRun:       req.DryRun,
		Identity:     identityOf(id),
	}
	if req.Explain {
		resp.Candidates = explain(decision)
	}

	if req.DryRun {
		// Stops before minting, and after everything else. A dry run
		// that skipped the policy or capacity lookups would answer a different
		// question from the one the real call asks.
		writeJSON(w, http.StatusOK, resp)
		return
	}

	// The mint is a second audited fact about the same request, tied to the
	// first by request_id. The candidate table belongs to the decision and is
	// dropped here: repeating it would double the size of the trail and say
	// nothing the placement record did not already say.
	rec.Event = audit.EventMint
	rec.Outcome, rec.Reason, rec.Error = "", "", ""
	rec.Candidates = nil

	// The one step that leaves the process: reading the cell, reading its trust
	// configuration and the TokenRequest round trip to the spoke all happen
	// inside it. ctx is reassigned rather than shadowed, so that refuse and the
	// audit record below land on this span rather than on the request's.
	ctx, span := startSpan(ctx, "mint")
	defer span.End()

	if s.minter == nil {
		// A cell name with no way to reach it looks like success and is not.
		refuse(http.StatusServiceUnavailable, refusal.MintUnavailable, "credential broker unavailable", nil)
		return
	}

	cluster, err := s.clusterByName(ctx, decision.Cell)
	if err != nil {
		s.log.ErrorContext(ctx, "reading the chosen cell failed",
			slog.String("request_id", requestIDFrom(ctx)),
			slog.String("cell", decision.Cell),
			slog.Any("error", err),
		)
		refuse(http.StatusInternalServerError, refusal.MintFailed, "internal error", err)
		return
	}

	// Recorded before the mint is attempted so that a failure is still audited
	// and counted against the provider that could not issue.
	rec.Provider = string(cluster.Spec.Provider)
	rec.Env = cluster.Labels[broker.EnvLabel]

	cred, ttl, err := s.minter.Mint(ctx, cluster, decision.TokenTTL, decision.MintAs, requested, id.Subject)
	if err != nil {
		// The detail goes to the operator's log, not to the caller: a minting
		// failure names service accounts and namespaces in the target cell.
		s.log.ErrorContext(ctx, "minting failed",
			slog.String("request_id", requestIDFrom(ctx)),
			slog.String("cell", decision.Cell),
			slog.String("subject", id.Subject),
			slog.Any("error", err),
		)
		// The trust configuration changed between the decision and the mint.
		// The same authorization refusal placement would have given, so a
		// client does not retry what an operator has to fix (ADR-016).
		if errors.Is(err, broker.ErrServiceAccountNotPermitted) {
			refuse(http.StatusForbidden, refusal.ServiceAccountNotPermitted,
				refusalMessage(refusal.ServiceAccountNotPermitted), err)
			return
		}
		refuse(http.StatusServiceUnavailable, refusal.MintFailed, "could not mint a credential for the chosen cell", err)
		return
	}

	// Audited before the response is written. A token that exists and was not
	// recorded is the one outcome this trail may never produce, and a client
	// that hangs up mid-response still holds a working credential.
	rec.Outcome = audit.OutcomeGranted
	rec.Namespace = cred.Namespace
	rec.ServiceAccount = cred.ServiceAccount
	rec.GrantedTTL = ttl.Granted
	rec.ExpiresAt = cred.ExpiresAt
	rec.TokenSHA256 = audit.HashToken(cred.Token)
	s.audit.Record(ctx, rec)

	// After the mint, so that a cell which could not issue a credential is not
	// where the workload is kept, and on this path only, so that a dry run
	// changes nothing. A write that fails costs the next placement its memory
	// and costs this one nothing (docs/architecture.md ADR-012).
	if err := s.placer.Remember(ctx, decision); err != nil {
		logWorkload := strings.ReplaceAll(req.Workload, "\n", "")
		logWorkload = strings.ReplaceAll(logWorkload, "\r", "")
		s.log.WarnContext(ctx, "the placement was not remembered; the workload's next placement is decided afresh",
			slog.String("request_id", requestIDFrom(ctx)),
			slog.String("workload", logWorkload),
			slog.String("policy", decision.Policy),
			slog.String("cell", decision.Cell),
			slog.Any("error", err),
		)
	}

	resp.Credential = &credentialResponse{
		Server:         cred.Server,
		Namespace:      cred.Namespace,
		ServiceAccount: cred.ServiceAccount,
		Token:          cred.Token,
		ExpiresAt:      cred.ExpiresAt,
	}
	if len(cred.CABundle) > 0 {
		resp.Credential.CertificateAuthorityData = base64.StdEncoding.EncodeToString(cred.CABundle)
	}
	resp.TTL = &ttlResponse{
		Granted: ttl.Granted.String(),
		Default: ttl.Default.String(),
		Max:     ttl.Max.String(),
		Clamped: ttl.Clamped,
	}
	if ttl.Requested > 0 {
		resp.TTL.Requested = ttl.Requested.String()
	}

	writeJSON(w, http.StatusOK, resp)
}

// explain renders the candidate table, marking the winner.
//
// Every registered cell appears, including ones the caller's policy refused.
// That is a disclosure, and an accepted one: the same caller can already list
// the fleet through GET /api/v1/clusters, so withholding it here would hide the
// answer to "why did my deploy not land where I expected" without withholding
// anything an attacker could not already read.
func explain(d *placement.Decision) []candidateResponse {
	out := make([]candidateResponse, 0, len(d.Candidates))
	for _, c := range d.Candidates {
		row := candidateResponse{
			Cell:        c.Cell,
			Admitted:    c.Admitted,
			Stage:       c.Stage,
			Reason:      c.Reason,
			Utilisation: c.Utilisation,
			Chosen:      c.Cell == d.Cell,
		}
		// A kept cell was not chosen on its score, and a row showing only its
		// utilisation would say it was. When the workload moved instead, the
		// cell it left already carries the stage that refused it.
		if row.Chosen && d.Kept() {
			row.Stage, row.Reason = placement.StageStickiness, "placed here last time, and still eligible"
		}
		out = append(out, row)
	}
	return out
}

// auditCandidates renders the candidate table for the audit trail.
//
// A separate rendering from explain: that one answers the caller and marks the
// winner, this one is the operator's record of what was considered and is kept
// whether or not the caller asked to be told.
func auditCandidates(candidates []placement.Candidate) []audit.Candidate {
	if len(candidates) == 0 {
		return nil
	}
	out := make([]audit.Candidate, 0, len(candidates))
	for _, c := range candidates {
		out = append(out, audit.Candidate{
			Cell:        c.Cell,
			Admitted:    c.Admitted,
			Stage:       c.Stage,
			Reason:      c.Reason,
			Utilisation: c.Utilisation,
		})
	}
	return out
}

// placementRefusal maps an engine refusal to a status and a reason code.
//
// The split that matters is retryable against not. A caller refused on
// authorization must not retry; one refused because every permitted cell is
// draining should.
func placementRefusal(err error) (int, refusal.Reason) {
	switch {
	case errors.Is(err, placement.ErrNoPolicy):
		return http.StatusForbidden, refusal.NoPolicy
	case errors.Is(err, placement.ErrDarkNotPermitted):
		return http.StatusForbidden, refusal.DarkNotPermitted
	case errors.Is(err, placement.ErrServiceAccountNotPermitted):
		return http.StatusForbidden, refusal.ServiceAccountNotPermitted
	case errors.Is(err, placement.ErrNoPermittedCells):
		// Not 503: retrying cannot fix a selector that matches nothing, and
		// reporting it as unavailable would send a client into a backoff loop
		// waiting for an operator to edit a policy.
		return http.StatusConflict, refusal.NoPermittedCells
	case errors.Is(err, placement.ErrFrozen):
		// 403 with the other policy refusals. It lifts on its own, unlike
		// them, and the body says when; but until then the answer is no, and
		// a 503 would read as the hub failing to decide.
		return http.StatusForbidden, refusal.Frozen
	case errors.Is(err, placement.ErrNoEligibleCells):
		return http.StatusServiceUnavailable, refusal.NoEligibleCells
	case errors.Is(err, placement.ErrCapacityUnknown):
		return http.StatusServiceUnavailable, refusal.CapacityUnknown
	case errors.Is(err, placement.ErrInsufficientCapacity):
		// 503 like the two above: it clears as the fleet changes, and the
		// caller is permitted.
		return http.StatusServiceUnavailable, refusal.InsufficientCapacity
	default:
		return http.StatusInternalServerError, refusal.MintFailed
	}
}

// refusalMessage is the prose half of a refusal.
//
// Coarse. A caller learns that it was refused and whether retrying
// could help; which cells exist and which policy was consulted go to the hub
// log, which the operator reads and the caller does not.
func refusalMessage(reason refusal.Reason) string {
	switch reason {
	case refusal.NoPolicy:
		return "no placement policy permits this caller"
	case refusal.DarkNotPermitted:
		return "this caller may not target dark cells"
	case refusal.ServiceAccountNotPermitted:
		return "no permitted cell allows the service account the matching policy mints as"
	case refusal.NoPermittedCells:
		return "the matching policy permits no registered cell"
	case refusal.Frozen:
		return "placement under the matching policy is frozen"
	case refusal.NoEligibleCells:
		return "no permitted cell is currently accepting placements"
	case refusal.CapacityUnknown:
		return "no permitted cell has usable capacity"
	case refusal.InsufficientCapacity:
		return "the requested resources fit in no permitted cell"
	default:
		return "internal error"
	}
}

// writeRefusal writes a refusal carrying both a machine-readable reason and a
// human one.
func writeRefusal(w http.ResponseWriter, status int, reason refusal.Reason, msg string, id *identityResponse, freeze *freezeResponse) {
	body := struct {
		Reason   string            `json:"reason"`
		Error    string            `json:"error"`
		Identity *identityResponse `json:"identity,omitempty"`
		Freeze   *freezeResponse   `json:"freeze,omitempty"`
	}{Reason: string(reason), Error: msg, Identity: id, Freeze: freeze}
	writeJSON(w, status, body)
}

// clusterByName reads one registered cell.
func (s *Server) clusterByName(ctx context.Context, name string) (*cellcastv1beta1.Cluster, error) {
	if s.k8s == nil {
		return nil, fmt.Errorf("registry unavailable")
	}
	var cl cellcastv1beta1.Cluster
	key := client.ObjectKey{Namespace: s.cfg.Namespace, Name: name}
	if err := s.k8s.Get(ctx, key, &cl); err != nil {
		return nil, fmt.Errorf("reading cell %s: %w", name, err)
	}
	return &cl, nil
}

// decodeRefusalMessage says why a placement body did not decode.
//
// An unknown field is called out because between two cellcast components it
// is almost always a client newer than the hub, and "not valid JSON" sends the
// reader looking at a body that is perfectly valid. The field name goes back to
// the caller who sent it and nowhere else: the audit record never sees it.
func decodeRefusalMessage(err error) string {
	if field, ok := unknownField(err); ok {
		return fmt.Sprintf("request has a field this hub does not know: %s "+
			"(hub version %s; a client newer than the hub sends fields the hub cannot read)",
			field, version.Get().Version)
	}
	return "request body is not valid placement JSON"
}

// unknownField extracts the field name from DisallowUnknownFields' error.
// encoding/json has no typed error for it, so the message is the contract;
// TestUnknownFieldNamesTheSkew fails if the standard library changes it.
func unknownField(err error) (string, bool) {
	return strings.CutPrefix(err.Error(), "json: unknown field ")
}
