package grants

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
	"github.com/ethan-kane-ops/cellcast/internal/hub/audit"
	"github.com/ethan-kane-ops/cellcast/internal/hub/broker"
	"github.com/ethan-kane-ops/cellcast/internal/hub/identity"
	"github.com/ethan-kane-ops/cellcast/internal/refusal"
)

const (
	// finalizer holds a grant record until its objects are gone from the cell.
	finalizer = "cellcast.io/spoke-cleanup"
	// labelRequester is a digest of the requester's issuer and subject, so the
	// pending cap is a label query rather than a scan.
	labelRequester = "cellcast.io/requester"
	labelPolicy    = "cellcast.io/agent-policy"
)

// Connector reaches a cell as the hub, from its trust configuration. The
// broker's SecretConnector is the implementation, so a grant reaches a cell
// exactly the way a placement mint does (docs/threat-model.md T-08).
type Connector func(ctx context.Context, cluster *cellcastv1beta1.Cluster, trust *cellcastv1beta1.TrustConfig) (kubernetes.Interface, error)

// Approver is a channel through which humans learn a grant is waiting.
//
// Answers come back through Service.Decide, whichever channel carried the
// question; the checks that an approver is listed and is not the requester
// are made there, once, and never by a channel.
type Approver interface {
	// Name identifies the channel in logs.
	Name() string
	// Ask tells the channel's humans that a grant is pending. Best-effort: a
	// failure is logged and the grant still waits, because an approver can
	// always find it with `cellcast grant list --pending`.
	Ask(ctx context.Context, g *cellcastv1beta1.CredentialGrant, p *cellcastv1beta1.AgentPolicy) error
}

// Config bounds the service.
type Config struct {
	// Namespace is the hub namespace holding policies, cells and grants.
	Namespace string
	// TokenCeiling is the hub's --token-max-ttl. It bounds a grant's lifetime
	// and every token minted for one.
	TokenCeiling time.Duration
	// ReapInterval is how often the reaper runs.
	ReapInterval time.Duration
	// SweepEvery is how many reaper runs pass between sweeps of each cell.
	SweepEvery int
	// Retention is how long a finished grant record is kept for reading.
	Retention time.Duration
}

// DefaultConfig is what the hub runs with unless told otherwise.
func DefaultConfig() Config {
	return Config{
		ReapInterval: 10 * time.Second,
		SweepEvery:   6,
		Retention:    24 * time.Hour,
	}
}

// Caller is who is asking, and the request id their records carry.
type Caller struct {
	ID        *identity.Identity
	RequestID string
}

// Error is a refusal with its wire reason and status.
type Error struct {
	Reason  refusal.Reason
	Status  int
	Message string
	cause   error
}

func (e *Error) Error() string {
	if e.cause != nil {
		return e.Message + ": " + e.cause.Error()
	}
	return e.Message
}

func (e *Error) Unwrap() error { return e.cause }

func refuse(reason refusal.Reason, status int, msg string, cause error) *Error {
	return &Error{Reason: reason, Status: status, Message: msg, cause: cause}
}

// Service runs the grant lifecycle.
type Service struct {
	hub       client.Client
	live      client.Reader
	cfg       Config
	connect   Connector
	audit     *audit.Auditor
	approvers []Approver
	log       *slog.Logger
	now       func() time.Time
	onSweep   func(stale int)
	notifiers []audit.Notifier
	// asking tracks questions still in flight to approvers.
	asking sync.WaitGroup
}

// Wait blocks until every question already sent to an approver has finished.
func (s *Service) Wait() { s.asking.Wait() }

// Option configures a Service.
type Option func(*Service)

// WithApprovers adds channels that are asked about pending grants.
func WithApprovers(a ...Approver) Option {
	return func(s *Service) { s.approvers = append(s.approvers, a...) }
}

// WithNotifiers adds audit notifiers that see grant records, such as the
// grant metrics. They are attached to whichever auditor the service is given.
func WithNotifiers(n ...audit.Notifier) Option {
	return func(s *Service) { s.notifiers = append(s.notifiers, n...) }
}

// SetAuditor replaces the auditor, keeping the service's own notifiers. The
// hub calls it with the server's auditor, so grant records reach the same log,
// spans and views as every other record.
func (s *Service) SetAuditor(a *audit.Auditor) { s.audit = a.With(s.notifiers...) }

// WithClock replaces the wall clock, for tests.
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// WithSweepObserver is told how many grant accounts each sweep found past
// their expiry. The hub points it at a gauge.
func WithSweepObserver(fn func(stale int)) Option { return func(s *Service) { s.onSweep = fn } }

// New builds the service.
//
// hub serves policies, cells and trust configuration from the manager's cache
// and takes every write. live reads grants straight from the API server: a
// decision made against a cached grant is a decision made against a phase that
// may already have changed.
func New(hub client.Client, live client.Reader, connect Connector, a *audit.Auditor, cfg Config, log *slog.Logger, opts ...Option) *Service {
	s := &Service{hub: hub, live: live, cfg: cfg, connect: connect, audit: a, log: log, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	if a != nil {
		s.SetAuditor(a)
	}
	return s
}

// Request creates a grant for an agent.
//
// The request was parsed and its rules checked by ParseRequest before this is
// called, so nothing here can be asked to grant a forbidden rule.
func (s *Service) Request(ctx context.Context, c Caller, req *Parsed) (*cellcastv1beta1.CredentialGrant, error) {
	detail := &audit.GrantDetail{
		RequesterIssuer: c.ID.Issuer, RequesterSubject: c.ID.Subject,
		Rules: renderRules(req.Rules), AgentReason: req.Reason, IncidentRef: req.IncidentRef,
	}
	rec := func(outcome audit.Outcome, policy string, e *Error) {
		r := s.base(c, audit.EventGrantRequest, outcome, detail)
		r.Cell, r.Namespace, r.Policy = req.Cell, req.Namespace, policy
		if e != nil {
			r.Reason, r.Error = e.Reason, e.Error()
		}
		s.audit.Record(ctx, r)
	}

	policy, cell, trust, adm, e := s.evaluate(ctx, c.ID, req)
	if e != nil {
		name := ""
		if policy != nil {
			name = policy.Name
		}
		rec(audit.OutcomeRefused, name, e)
		return nil, e
	}

	if adm.needsApproval {
		pending, err := s.countPending(ctx, c.ID)
		if err != nil {
			e := refuse(refusal.MintUnavailable, http.StatusServiceUnavailable, "could not read existing grants", err)
			rec(audit.OutcomeRefused, policy.Name, e)
			return nil, e
		}
		if pending >= int(int32Or(policy.Spec.MaxPendingPerSubject, defaultMaxPending)) {
			e := refuse(refusal.GrantPendingLimit, http.StatusTooManyRequests, "too many grants are already waiting for approval", nil)
			rec(audit.OutcomeRefused, policy.Name, e)
			return nil, e
		}
	}

	g, err := s.create(ctx, c.ID, policy, req, adm)
	if err != nil {
		e := refuse(refusal.MintUnavailable, http.StatusServiceUnavailable, "could not record the grant", err)
		rec(audit.OutcomeRefused, policy.Name, e)
		return nil, e
	}
	detail.ID = g.Name

	if adm.needsApproval {
		until := metav1.NewTime(s.now().Add(durationOr(policy.Spec.PendingTTL, defaultPendingTTL)))
		g, err = s.updateStatus(ctx, g.Name, func(g *cellcastv1beta1.CredentialGrant) error {
			g.Status.Phase = cellcastv1beta1.GrantPending
			g.Status.PendingUntil = &until
			return nil
		})
		if err != nil {
			e := refuse(refusal.MintUnavailable, http.StatusServiceUnavailable, "could not record the grant", err)
			rec(audit.OutcomeRefused, policy.Name, e)
			return nil, e
		}
		detail.Phase = string(g.Status.Phase)
		rec(audit.OutcomePending, policy.Name, nil)
		s.ask(ctx, g, policy)
		return g, nil
	}

	g, e = s.issue(ctx, g, cell, trust, nil)
	if e != nil {
		detail.Phase = string(cellcastv1beta1.GrantRevoked)
		rec(audit.OutcomeRefused, policy.Name, e)
		return nil, e
	}
	detail.Phase = string(g.Status.Phase)
	rec(audit.OutcomeGranted, policy.Name, nil)
	return g, nil
}

// evaluate resolves the policy, cell and trust for a request and admits it.
// Called on request, again on approval, and again on every fetch, so a policy
// narrowed after a grant was made stops it from being used.
func (s *Service) evaluate(ctx context.Context, id *identity.Identity, req *Parsed) (
	*cellcastv1beta1.AgentPolicy, *cellcastv1beta1.Cluster, *cellcastv1beta1.TrustConfig, *admission, *Error,
) {
	var policies cellcastv1beta1.AgentPolicyList
	if err := s.hub.List(ctx, &policies, client.InNamespace(s.cfg.Namespace)); err != nil {
		return nil, nil, nil, nil, refuse(refusal.MintUnavailable, http.StatusServiceUnavailable, "could not read agent policies", err)
	}
	policy, err := selectPolicy(policies.Items, id)
	if err != nil {
		return nil, nil, nil, nil, refuse(refusal.GrantNotPermitted, http.StatusForbidden, "no agent policy admits this caller", err)
	}
	return s.evaluateUnder(ctx, policy, req)
}

func (s *Service) evaluateUnder(ctx context.Context, policy *cellcastv1beta1.AgentPolicy, req *Parsed) (
	*cellcastv1beta1.AgentPolicy, *cellcastv1beta1.Cluster, *cellcastv1beta1.TrustConfig, *admission, *Error,
) {
	if err := validatePolicy(policy); err != nil {
		s.log.WarnContext(ctx, "agent policy admits nothing", slog.String("policy", policy.Name), slog.Any("error", err))
		return policy, nil, nil, nil, refuse(refusal.GrantNotPermitted, http.StatusForbidden, "the agent policy is invalid and admits nothing", err)
	}

	// A cell that does not exist is refused in the same words as one outside
	// the policy, so a caller cannot use the grant API to list the registry.
	outside := refuse(refusal.GrantNotPermitted, http.StatusForbidden, "the cell is outside the policy", nil)
	var cell cellcastv1beta1.Cluster
	if err := s.hub.Get(ctx, client.ObjectKey{Namespace: s.cfg.Namespace, Name: req.Cell}, &cell); err != nil {
		if apierrors.IsNotFound(err) {
			return policy, nil, nil, nil, outside
		}
		return policy, nil, nil, nil, refuse(refusal.MintUnavailable, http.StatusServiceUnavailable, "could not read the cell", err)
	}

	adm, err := admit(policy, &cell, req, s.cfg.TokenCeiling)
	if err != nil {
		var forbidden *ForbiddenError
		if errors.As(err, &forbidden) {
			return policy, nil, nil, nil, refuse(refusal.GrantForbiddenRule, http.StatusForbidden, forbidden.Error(), nil)
		}
		var np *NotPermittedError
		if errors.As(err, &np) {
			return policy, nil, nil, nil, refuse(refusal.GrantNotPermitted, http.StatusForbidden, np.Error(), nil)
		}
		return policy, nil, nil, nil, refuse(refusal.GrantNotPermitted, http.StatusForbidden, "the agent policy admits nothing", err)
	}

	var trust cellcastv1beta1.TrustConfig
	key := client.ObjectKey{Namespace: s.cfg.Namespace, Name: cell.Spec.TrustConfigRef.Name}
	if err := s.hub.Get(ctx, key, &trust); err != nil {
		return policy, nil, nil, nil, refuse(refusal.MintUnavailable, http.StatusServiceUnavailable, "could not read the cell's trust configuration", err)
	}
	if trust.Spec.Kubernetes == nil || trust.Spec.Kubernetes.Grants == nil || trust.Spec.Kubernetes.Grants.Namespace == "" {
		// The cell's owner has not consented. An AgentPolicy alone is the
		// policy author's word, and a cell is not theirs to open.
		return policy, nil, nil, nil, refuse(refusal.GrantNotPermitted, http.StatusForbidden, "the cell does not accept agent grants", nil)
	}
	return policy, &cell, &trust, adm, nil
}

func (s *Service) create(ctx context.Context, id *identity.Identity, policy *cellcastv1beta1.AgentPolicy, req *Parsed, adm *admission) (*cellcastv1beta1.CredentialGrant, error) {
	name, err := newGrantName()
	if err != nil {
		return nil, err
	}
	g := &cellcastv1beta1.CredentialGrant{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  s.cfg.Namespace,
			Labels:     map[string]string{labelRequester: requesterKey(id.Issuer, id.Subject), labelPolicy: policy.Name},
			Finalizers: []string{finalizer},
		},
		Spec: cellcastv1beta1.CredentialGrantSpec{
			Requester:     cellcastv1beta1.ApproverIdentity{Issuer: id.Issuer, Subject: id.Subject},
			Policy:        policy.Name,
			Cell:          req.Cell,
			Namespace:     req.Namespace,
			Rules:         req.Rules,
			TTL:           metav1.Duration{Duration: adm.ttl},
			NeedsApproval: adm.needsApproval,
			Sensitive:     req.Sensitive,
			Reason:        req.Reason,
			IncidentRef:   req.IncidentRef,
		},
	}
	if err := s.hub.Create(ctx, g); err != nil {
		return nil, err
	}
	return g, nil
}

// issue creates the grant's objects in the cell and marks it Issued. A
// decision, when there is one, is recorded in the same status write, so a
// grant is never Issued without the approval that issued it.
func (s *Service) issue(ctx context.Context, g *cellcastv1beta1.CredentialGrant, cell *cellcastv1beta1.Cluster,
	trust *cellcastv1beta1.TrustConfig, decision *cellcastv1beta1.GrantDecision,
) (*cellcastv1beta1.CredentialGrant, *Error) {
	saNS := trust.Spec.Kubernetes.Grants.Namespace
	now := s.now()
	expires := now.Add(g.Spec.TTL.Duration)

	cs, err := s.connect(ctx, cell, trust)
	if err == nil {
		err = provision(ctx, cs, g, saNS, expires)
	}
	if err != nil {
		s.log.ErrorContext(ctx, "issuing a grant failed", slog.String("grant", g.Name), slog.Any("error", err))
		if decision == nil {
			// An auto-issued grant that could not be issued ends here, and the
			// reaper removes whatever part of it reached the cell.
			_, _ = s.updateStatus(ctx, g.Name, func(g *cellcastv1beta1.CredentialGrant) error {
				g.Status.Phase = cellcastv1beta1.GrantRevoked
				g.Status.ServiceAccountNamespace = saNS
				return nil
			})
		}
		return nil, refuse(refusal.MintFailed, http.StatusBadGateway, "could not create the grant's identity in the cell", err)
	}

	issued, expiresAt := metav1.NewTime(now), metav1.NewTime(expires)
	out, err := s.updateStatus(ctx, g.Name, func(g *cellcastv1beta1.CredentialGrant) error {
		if decision != nil && g.Status.Phase != cellcastv1beta1.GrantPending {
			return errAlreadyDecided
		}
		if decision != nil {
			g.Status.Decisions = append(g.Status.Decisions, *decision)
		}
		g.Status.Phase = cellcastv1beta1.GrantIssued
		g.Status.IssuedAt, g.Status.ExpiresAt = &issued, &expiresAt
		g.Status.ServiceAccount = accountName(g.Name)
		g.Status.ServiceAccountNamespace = saNS
		return nil
	})
	if err != nil {
		s.undoProvision(ctx, cs, g, saNS)
		return nil, decisionError(err)
	}
	return out, nil
}

// undoProvision runs when the objects for a grant reached the cell but the
// decision that put them there lost the race to record itself. If the grant
// ended in any phase but Issued, nothing will ever use those objects, and the
// winner's own cleanup may already have run before they existed. If it is
// Issued, another approval won, and the objects are that grant's.
func (s *Service) undoProvision(ctx context.Context, cs kubernetes.Interface, g *cellcastv1beta1.CredentialGrant, saNS string) {
	var now cellcastv1beta1.CredentialGrant
	if err := s.live.Get(ctx, client.ObjectKeyFromObject(g), &now); err != nil && !apierrors.IsNotFound(err) {
		s.log.WarnContext(ctx, "could not read a grant after a lost decision; the sweep will remove its objects",
			slog.String("grant", g.Name), slog.Any("error", err))
		return
	}
	if now.Status.Phase == cellcastv1beta1.GrantIssued {
		return
	}
	if err := cleanup(ctx, cs, g.Name, saNS, g.Spec.Namespace); err != nil {
		s.log.WarnContext(ctx, "could not remove a lost decision's objects; the sweep will",
			slog.String("grant", g.Name), slog.Any("error", err))
	}
}

var errAlreadyDecided = errors.New("the grant is no longer pending")

func decisionError(err error) *Error {
	if errors.Is(err, errAlreadyDecided) || apierrors.IsConflict(err) {
		return refuse(refusal.GrantAlreadyDecided, http.StatusConflict, "the grant is no longer pending", nil)
	}
	return refuse(refusal.MintUnavailable, http.StatusServiceUnavailable, "could not record the decision", err)
}

// Decide records an approver's answer.
//
// The checks are in a fixed order and each names its own reason: a requester
// deciding their own grant is SelfApproval even though they are also not an
// approver, because that is the attempt worth seeing in the trail.
func (s *Service) Decide(ctx context.Context, c Caller, name string, kind cellcastv1beta1.GrantDecisionKind, via string) (*cellcastv1beta1.CredentialGrant, error) {
	detail := &audit.GrantDetail{ID: name, Decision: string(kind), Via: via}
	rec := func(outcome audit.Outcome, g *cellcastv1beta1.CredentialGrant, e *Error) {
		r := s.base(c, audit.EventGrantDecision, outcome, detail)
		if g != nil {
			fill(&r, detail, g)
			if !g.CreationTimestamp.IsZero() {
				detail.Waited = s.now().Sub(g.CreationTimestamp.Time)
			}
		}
		if e != nil {
			r.Reason, r.Error = e.Reason, e.Error()
		}
		s.audit.Record(ctx, r)
	}

	g, policy, e := s.load(ctx, name)
	if e != nil {
		rec(audit.OutcomeRefused, nil, e)
		return nil, e
	}
	if g.Spec.Requester.Issuer == c.ID.Issuer && g.Spec.Requester.Subject == c.ID.Subject {
		e := refuse(refusal.SelfApproval, http.StatusForbidden, "a requester cannot decide their own grant", nil)
		rec(audit.OutcomeRefused, g, e)
		return nil, e
	}
	if policy == nil || !isApprover(policy, c.ID.Issuer, c.ID.Subject) {
		e := refuse(refusal.NotAnApprover, http.StatusForbidden, "the caller is not an approver for this grant's policy", nil)
		rec(audit.OutcomeRefused, g, e)
		return nil, e
	}
	if via == "slack" && g.Spec.Sensitive && (policy.Spec.Slack == nil || !policy.Spec.Slack.AllowSensitive) {
		e := refuse(refusal.NotAnApprover, http.StatusForbidden, "a sensitive grant is decided with `cellcast approve`, not from Slack", nil)
		rec(audit.OutcomeRefused, g, e)
		return nil, e
	}
	if g.Status.Phase != cellcastv1beta1.GrantPending || s.pendingExpired(g) {
		e := refuse(refusal.GrantAlreadyDecided, http.StatusConflict, "the grant is no longer pending", nil)
		rec(audit.OutcomeRefused, g, e)
		return nil, e
	}

	decision := &cellcastv1beta1.GrantDecision{
		Approver: cellcastv1beta1.ApproverIdentity{Issuer: c.ID.Issuer, Subject: c.ID.Subject},
		Decision: kind, Via: via, At: metav1.NewTime(s.now()),
	}

	if kind == cellcastv1beta1.GrantDeny {
		out, err := s.updateStatus(ctx, name, func(g *cellcastv1beta1.CredentialGrant) error {
			if g.Status.Phase != cellcastv1beta1.GrantPending {
				return errAlreadyDecided
			}
			g.Status.Phase = cellcastv1beta1.GrantDenied
			g.Status.Decisions = append(g.Status.Decisions, *decision)
			return nil
		})
		if err != nil {
			e := decisionError(err)
			rec(audit.OutcomeRefused, g, e)
			return nil, e
		}
		rec(audit.OutcomeGranted, out, nil)
		return out, nil
	}

	// The request is admitted again under the policy as it stands now. A
	// policy narrowed while the grant waited must not be bypassed by an
	// approval given against the old one.
	_, cell, trust, _, e := s.evaluateUnder(ctx, policy, parsedFrom(g))
	if e != nil {
		rec(audit.OutcomeRefused, g, e)
		return nil, e
	}
	out, e := s.issue(ctx, g, cell, trust, decision)
	if e != nil {
		rec(audit.OutcomeRefused, g, e)
		return nil, e
	}
	rec(audit.OutcomeGranted, out, nil)
	return out, nil
}

// Credential mints a token for an issued grant. Only the requester may.
func (s *Service) Credential(ctx context.Context, c Caller, name string) (*broker.Credential, error) {
	detail := &audit.GrantDetail{ID: name}
	var cell *cellcastv1beta1.Cluster
	rec := func(outcome audit.Outcome, g *cellcastv1beta1.CredentialGrant, cred *broker.Credential, e *Error) {
		r := s.base(c, audit.EventGrantCredential, outcome, detail)
		if g != nil {
			fill(&r, detail, g)
			r.ServiceAccount = g.Status.ServiceAccount
		}
		if cell != nil {
			r.Provider, r.Env = string(cell.Spec.Provider), cell.Labels["env"]
		}
		if cred != nil {
			r.TokenSHA256 = audit.HashToken(cred.Token)
			r.ExpiresAt = cred.ExpiresAt
		}
		if e != nil {
			r.Reason, r.Error = e.Reason, e.Error()
		}
		s.audit.Record(ctx, r)
	}

	g, policy, e := s.load(ctx, name)
	if e == nil && !requestedBy(g, c.ID) {
		e = notFound()
	}
	if e != nil {
		rec(audit.OutcomeRefused, nil, nil, e)
		return nil, e
	}

	now := s.now()
	notIssued := func(msg string) (*broker.Credential, error) {
		e := refuse(refusal.GrantNotIssued, http.StatusConflict, msg, nil)
		rec(audit.OutcomeRefused, g, nil, e)
		return nil, e
	}
	switch {
	case g.Status.Phase != cellcastv1beta1.GrantIssued:
		return notIssued("the grant is " + phaseOf(g))
	case g.Status.ExpiresAt == nil || !now.Before(g.Status.ExpiresAt.Time):
		return notIssued("the grant has expired")
	case policy == nil:
		return notIssued("the grant's policy no longer exists")
	case g.Status.Fetches >= int32Or(policy.Spec.MaxFetches, defaultMaxFetches):
		return notIssued("the grant has no fetches left")
	}

	_, cl, trust, _, e := s.evaluateUnder(ctx, policy, parsedFrom(g))
	if e != nil {
		e = refuse(refusal.GrantNotIssued, http.StatusConflict, "the grant's policy no longer admits it", e)
		rec(audit.OutcomeRefused, g, nil, e)
		return nil, e
	}
	cell = cl

	// The fetch is counted before the token is minted, so a mint that fails
	// still costs one. Erring that way keeps the cap a cap.
	if _, err := s.updateStatusRetry(ctx, name, func(g *cellcastv1beta1.CredentialGrant) error {
		if g.Status.Phase != cellcastv1beta1.GrantIssued {
			return errAlreadyDecided
		}
		g.Status.Fetches++
		return nil
	}); err != nil {
		return notIssued("the grant changed while fetching")
	}

	ttl, err := tokenTTL(g.Status.ExpiresAt.Sub(now), s.cfg.TokenCeiling)
	if err != nil {
		e := refuse(refusal.MintFailed, http.StatusBadGateway, "the hub's token ceiling is below what the cell can issue", err)
		rec(audit.OutcomeRefused, g, nil, e)
		return nil, e
	}
	cs, err := s.connect(ctx, cell, trust)
	var token string
	var tokenExp time.Time
	if err == nil {
		token, tokenExp, err = mintToken(ctx, cs, g.Status.ServiceAccountNamespace, g.Status.ServiceAccount, ttl, trust.Spec.Kubernetes.Audiences)
	}
	if err == nil && s.cfg.TokenCeiling > 0 && tokenExp.Sub(now) > s.cfg.TokenCeiling+time.Minute {
		token, err = "", fmt.Errorf("the cell issued a token lasting %s, past the %s ceiling", tokenExp.Sub(now).Round(time.Second), s.cfg.TokenCeiling)
	}
	if err != nil {
		e := refuse(refusal.MintFailed, http.StatusBadGateway, "could not mint a token for the grant", err)
		rec(audit.OutcomeRefused, g, nil, e)
		return nil, e
	}

	// The credential stops working when the grant's account is deleted, which
	// is before the token's own expiry whenever the grant has less than the
	// TokenRequest floor left. The earlier time is the honest one.
	cred := &broker.Credential{
		Token:          token,
		ExpiresAt:      minTime(tokenExp, g.Status.ExpiresAt.Time),
		Server:         cell.Spec.Endpoint,
		CABundle:       cell.Spec.CABundle,
		Namespace:      g.Spec.Namespace,
		ServiceAccount: g.Status.ServiceAccount,
	}
	rec(audit.OutcomeGranted, g, cred, nil)
	return cred, nil
}

// tokenTTL is the lifetime asked of the cell: what is left of the grant,
// raised to the TokenRequest floor, and never past the hub's ceiling.
func tokenTTL(remaining, ceiling time.Duration) (time.Duration, error) {
	if ceiling > 0 && ceiling < broker.KubernetesMinTTL {
		return 0, fmt.Errorf("ceiling %s is below the %s floor", ceiling, broker.KubernetesMinTTL)
	}
	ttl := max(remaining, broker.KubernetesMinTTL)
	if ceiling > 0 {
		ttl = min(ttl, ceiling)
	}
	return ttl, nil
}

// Revoke ends a pending or issued grant now. The requester or any of the
// policy's approvers may.
func (s *Service) Revoke(ctx context.Context, c Caller, name string) (*cellcastv1beta1.CredentialGrant, error) {
	detail := &audit.GrantDetail{ID: name}
	rec := func(outcome audit.Outcome, g *cellcastv1beta1.CredentialGrant, e *Error) {
		r := s.base(c, audit.EventGrantRevoke, outcome, detail)
		if g != nil {
			fill(&r, detail, g)
		}
		if e != nil {
			r.Reason, r.Error = e.Reason, e.Error()
		}
		s.audit.Record(ctx, r)
	}

	g, policy, e := s.load(ctx, name)
	if e == nil && !visible(g, policy, c.ID) {
		e = notFound()
	}
	if e != nil {
		rec(audit.OutcomeRefused, nil, e)
		return nil, e
	}
	if g.Status.Phase.Terminal() {
		e := refuse(refusal.GrantNotIssued, http.StatusConflict, "the grant is already "+phaseOf(g), nil)
		rec(audit.OutcomeRefused, g, e)
		return nil, e
	}
	out, err := s.updateStatusRetry(ctx, name, func(g *cellcastv1beta1.CredentialGrant) error {
		if g.Status.Phase.Terminal() {
			return errAlreadyDecided
		}
		g.Status.Phase = cellcastv1beta1.GrantRevoked
		return nil
	})
	if err != nil {
		e := decisionError(err)
		rec(audit.OutcomeRefused, g, e)
		return nil, e
	}
	rec(audit.OutcomeGranted, out, nil)
	// Removed now rather than at the next reaper run, so revoking is
	// immediate. A failure here is retried by the reaper.
	s.finish(ctx, out)
	return out, nil
}

// Get returns a grant the caller may see: their own, or one under a policy
// they approve for.
func (s *Service) Get(ctx context.Context, c Caller, name string) (*cellcastv1beta1.CredentialGrant, error) {
	g, policy, e := s.load(ctx, name)
	if e != nil {
		return nil, e
	}
	if !visible(g, policy, c.ID) {
		return nil, notFound()
	}
	return g, nil
}

// List returns the grants the caller may see, optionally in one phase.
func (s *Service) List(ctx context.Context, c Caller, phase cellcastv1beta1.GrantPhase) ([]cellcastv1beta1.CredentialGrant, error) {
	var grants cellcastv1beta1.CredentialGrantList
	if err := s.live.List(ctx, &grants, client.InNamespace(s.cfg.Namespace)); err != nil {
		return nil, refuse(refusal.MintUnavailable, http.StatusServiceUnavailable, "could not read grants", err)
	}
	var policies cellcastv1beta1.AgentPolicyList
	if err := s.hub.List(ctx, &policies, client.InNamespace(s.cfg.Namespace)); err != nil {
		return nil, refuse(refusal.MintUnavailable, http.StatusServiceUnavailable, "could not read agent policies", err)
	}
	byName := make(map[string]*cellcastv1beta1.AgentPolicy, len(policies.Items))
	for i := range policies.Items {
		byName[policies.Items[i].Name] = &policies.Items[i]
	}
	out := make([]cellcastv1beta1.CredentialGrant, 0)
	for _, g := range grants.Items {
		if phase != "" && g.Status.Phase != phase {
			continue
		}
		if visible(&g, byName[g.Spec.Policy], c.ID) {
			out = append(out, g)
		}
	}
	return out, nil
}

// load reads a grant uncached, and its policy from the cache. A missing policy
// is not an error here; each caller decides what it means.
func (s *Service) load(ctx context.Context, name string) (*cellcastv1beta1.CredentialGrant, *cellcastv1beta1.AgentPolicy, *Error) {
	if !grantNamePattern.MatchString(name) {
		return nil, nil, notFound()
	}
	var g cellcastv1beta1.CredentialGrant
	if err := s.live.Get(ctx, client.ObjectKey{Namespace: s.cfg.Namespace, Name: name}, &g); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, notFound()
		}
		return nil, nil, refuse(refusal.MintUnavailable, http.StatusServiceUnavailable, "could not read the grant", err)
	}
	var p cellcastv1beta1.AgentPolicy
	if err := s.hub.Get(ctx, client.ObjectKey{Namespace: s.cfg.Namespace, Name: g.Spec.Policy}, &p); err != nil {
		if apierrors.IsNotFound(err) {
			return &g, nil, nil
		}
		return nil, nil, refuse(refusal.MintUnavailable, http.StatusServiceUnavailable, "could not read the grant's policy", err)
	}
	return &g, &p, nil
}

func notFound() *Error {
	return refuse(refusal.GrantNotFound, http.StatusNotFound, "no such grant", nil)
}

func requestedBy(g *cellcastv1beta1.CredentialGrant, id *identity.Identity) bool {
	return g.Spec.Requester.Issuer == id.Issuer && g.Spec.Requester.Subject == id.Subject
}

func visible(g *cellcastv1beta1.CredentialGrant, p *cellcastv1beta1.AgentPolicy, id *identity.Identity) bool {
	return requestedBy(g, id) || (p != nil && isApprover(p, id.Issuer, id.Subject))
}

func (s *Service) pendingExpired(g *cellcastv1beta1.CredentialGrant) bool {
	return g.Status.PendingUntil != nil && !s.now().Before(g.Status.PendingUntil.Time)
}

func (s *Service) countPending(ctx context.Context, id *identity.Identity) (int, error) {
	var grants cellcastv1beta1.CredentialGrantList
	if err := s.live.List(ctx, &grants, client.InNamespace(s.cfg.Namespace),
		client.MatchingLabels{labelRequester: requesterKey(id.Issuer, id.Subject)}); err != nil {
		return 0, err
	}
	n := 0
	for _, g := range grants.Items {
		// A grant created a moment ago has no phase yet; it is about to be
		// pending or issued, and counting it errs toward the cap.
		if g.Status.Phase == cellcastv1beta1.GrantPending || g.Status.Phase == "" {
			n++
		}
	}
	return n, nil
}

func (s *Service) ask(ctx context.Context, g *cellcastv1beta1.CredentialGrant, p *cellcastv1beta1.AgentPolicy) {
	if len(s.approvers) == 0 {
		return
	}
	// Detached from the request: an agent is not kept waiting on Slack, and a
	// cancelled request does not cancel the question.
	ctx = context.WithoutCancel(ctx)
	g, p = g.DeepCopy(), p.DeepCopy()
	s.asking.Add(1)
	go func() {
		defer s.asking.Done()
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		for _, a := range s.approvers {
			if err := a.Ask(ctx, g, p); err != nil {
				s.log.WarnContext(ctx, "asking approvers failed", slog.String("channel", a.Name()),
					slog.String("grant", g.Name), slog.Any("error", err))
			}
		}
	}()
}

// updateStatus applies fn to the grant as the API server holds it and writes
// the status back conditionally on its resourceVersion. A concurrent change
// is a conflict, which the caller treats as "someone else decided first".
func (s *Service) updateStatus(ctx context.Context, name string, fn func(*cellcastv1beta1.CredentialGrant) error) (*cellcastv1beta1.CredentialGrant, error) {
	var g cellcastv1beta1.CredentialGrant
	if err := s.live.Get(ctx, client.ObjectKey{Namespace: s.cfg.Namespace, Name: name}, &g); err != nil {
		return nil, err
	}
	if err := fn(&g); err != nil {
		return nil, err
	}
	if err := s.hub.Status().Update(ctx, &g); err != nil {
		return nil, err
	}
	return &g, nil
}

// updateStatusRetry is updateStatus for changes that are not decisions, which
// may simply be reapplied to the newer object.
func (s *Service) updateStatusRetry(ctx context.Context, name string, fn func(*cellcastv1beta1.CredentialGrant) error) (*cellcastv1beta1.CredentialGrant, error) {
	var err error
	for range 3 {
		var g *cellcastv1beta1.CredentialGrant
		if g, err = s.updateStatus(ctx, name, fn); err == nil {
			return g, nil
		}
		if !apierrors.IsConflict(err) {
			return nil, err
		}
	}
	return nil, err
}

func (s *Service) base(c Caller, event audit.Event, outcome audit.Outcome, d *audit.GrantDetail) audit.Record {
	r := audit.Record{Event: event, Outcome: outcome, RequestID: c.RequestID, Grant: d}
	if c.ID != nil {
		r.Issuer, r.Subject, r.Claims = c.ID.Issuer, c.ID.Subject, c.ID.Claims
	}
	return r
}

// fill copies what a record says about a grant from the grant itself.
func fill(r *audit.Record, d *audit.GrantDetail, g *cellcastv1beta1.CredentialGrant) {
	r.Cell, r.Namespace, r.Policy = g.Spec.Cell, g.Spec.Namespace, g.Spec.Policy
	r.GrantedTTL = g.Spec.TTL.Duration
	d.ID, d.Phase = g.Name, string(g.Status.Phase)
	d.RequesterIssuer, d.RequesterSubject = g.Spec.Requester.Issuer, g.Spec.Requester.Subject
	d.Rules = renderRules(g.Spec.Rules)
	d.AgentReason, d.IncidentRef = g.Spec.Reason, g.Spec.IncidentRef
}

func parsedFrom(g *cellcastv1beta1.CredentialGrant) *Parsed {
	return &Parsed{
		Request: Request{
			Cell: g.Spec.Cell, Namespace: g.Spec.Namespace, Rules: g.Spec.Rules,
			Reason: g.Spec.Reason, IncidentRef: g.Spec.IncidentRef,
		},
		TTL:       g.Spec.TTL.Duration,
		Sensitive: g.Spec.Sensitive,
	}
}

func phaseOf(g *cellcastv1beta1.CredentialGrant) string {
	if g.Status.Phase == "" {
		return "not yet decided"
	}
	return strings.ToLower(string(g.Status.Phase))
}

// renderRules writes rules as "verbs group/resources", the core group as
// "core", for the audit trail and for approvers.
func renderRules(rules []cellcastv1beta1.ResourceRule) []string {
	out := make([]string, 0, len(rules))
	for _, r := range rules {
		verbs := make([]string, len(r.Verbs))
		for i, v := range r.Verbs {
			verbs[i] = string(v)
		}
		groups := slices.Clone(r.APIGroups)
		for i, g := range groups {
			if g == "" {
				groups[i] = "core"
			}
		}
		out = append(out, fmt.Sprintf("%s %s/%s",
			strings.Join(verbs, ","), strings.Join(groups, ","), strings.Join(r.Resources, ",")))
	}
	return out
}

// requesterKey is a label-safe digest of an identity.
func requesterKey(issuer, subject string) string {
	sum := sha256.Sum256([]byte(issuer + "\n" + subject))
	return hex.EncodeToString(sum[:16])
}

var grantEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// newGrantName is 100 random bits. Unguessable, though nothing relies on
// that: every read and write checks the caller against the grant.
func newGrantName() (string, error) {
	b := make([]byte, 13)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generating a grant id: %w", err)
	}
	return "g-" + grantEncoding.EncodeToString(b)[:20], nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// hasFinalizer is used by the reaper.
func hasFinalizer(g *cellcastv1beta1.CredentialGrant) bool {
	return controllerutil.ContainsFinalizer(g, finalizer)
}
