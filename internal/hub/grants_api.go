package hub

import (
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
	"github.com/ethan-kane-ops/cellcast/internal/hub/audit"
	"github.com/ethan-kane-ops/cellcast/internal/hub/grants"
	"github.com/ethan-kane-ops/cellcast/internal/refusal"
)

// grantAPI is the agent grant surface (docs/agent-callers.md, ADR-019).
type grantAPI struct {
	svc     *grants.Service
	limiter *callerLimiter
	// slackSecret verifies Slack callbacks. Nil leaves the callback route
	// unmounted, so a hub without Slack configured has no unauthenticated
	// route at all.
	slackSecret []byte
}

// WithGrants mounts the agent grant endpoints.
//
// Without it the routes are not mounted and an agent gets a 404, which is the
// deny-by-default answer for a hub that was never set up for agents. The rate
// limit is per caller identity and separate from the placement limit, so an
// agent cannot spend a pipeline's budget or the reverse.
func WithGrants(svc *grants.Service, perSecond float64, burst int) Option {
	return func(s *Server) {
		if s.grants == nil {
			s.grants = &grantAPI{}
		}
		s.grants.svc = svc
		s.grants.limiter = newCallerLimiter(perSecond, burst)
	}
}

// WithSlackCallbacks accepts approvals from Slack, verified with secret.
func WithSlackCallbacks(secret []byte) Option {
	return func(s *Server) {
		if s.grants == nil {
			s.grants = &grantAPI{}
		}
		s.grants.slackSecret = secret
	}
}

// mountGrants adds the authenticated grant routes to the API mux.
func (s *Server) mountGrants(mux *http.ServeMux) {
	if s.grants == nil || s.grants.svc == nil {
		return
	}
	mux.HandleFunc("POST /api/v1/grants", s.handleGrantRequest)
	mux.HandleFunc("GET /api/v1/grants", s.handleGrantList)
	mux.HandleFunc("GET /api/v1/grants/{id}", s.handleGrantGet)
	mux.HandleFunc("POST /api/v1/grants/{id}/credential", s.handleGrantCredential)
	mux.HandleFunc("POST /api/v1/grants/{id}/approve", s.handleGrantDecision(cellcastv1beta1.GrantApprove))
	mux.HandleFunc("POST /api/v1/grants/{id}/deny", s.handleGrantDecision(cellcastv1beta1.GrantDeny))
	mux.HandleFunc("POST /api/v1/grants/{id}/revoke", s.handleGrantRevoke)
}

// withSlackCallback puts the Slack callback beside the authenticated API.
//
// It cannot sit behind the OIDC middleware, because Slack presents a request
// signature rather than a token. The signature is its authenticator, checked
// before the body is parsed. It shares the API listener and never the probe
// one, and it is not mounted at all unless a signing secret was configured.
func (s *Server) withSlackCallback(api http.Handler) http.Handler {
	if s.grants == nil || s.grants.svc == nil || len(s.grants.slackSecret) == 0 {
		return api
	}
	outer := http.NewServeMux()
	outer.Handle("POST /api/v1/approvals/slack",
		chain(http.HandlerFunc(s.handleSlackCallback), requestID, recoverPanic(s.log), logging(s.log)))
	outer.Handle("/", api)
	return outer
}

// grantCaller is the authenticated caller, after the rate limit.
func (s *Server) grantCaller(w http.ResponseWriter, r *http.Request) (grants.Caller, bool) {
	id, ok := IdentityFrom(r.Context())
	if !ok || id == nil {
		writeRefusal(w, http.StatusUnauthorized, refusal.GrantNotPermitted, "unauthenticated", nil, nil)
		return grants.Caller{}, false
	}
	if ok, wait := s.grants.limiter.allow(id.Issuer, id.Subject, time.Now()); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(wait.Seconds())))))
		writeRefusal(w, http.StatusTooManyRequests, refusal.RateLimited, "too many grant requests from this caller", nil, nil)
		return grants.Caller{}, false
	}
	return grants.Caller{ID: id, RequestID: requestIDFrom(r.Context())}, true
}

func (s *Server) handleGrantRequest(w http.ResponseWriter, r *http.Request) {
	c, ok := s.grantCaller(w, r)
	if !ok {
		return
	}
	parsed, err := grants.ParseRequest(r.Body)
	if err != nil {
		reason, status := refusal.InvalidRequest, http.StatusBadRequest
		var forbidden *grants.ForbiddenError
		if errors.As(err, &forbidden) {
			reason, status = refusal.GrantForbiddenRule, http.StatusForbidden
		}
		// Refused before any policy was read, and recorded like every other
		// refusal: a disallowed verb is exactly the attempt the trail is for.
		s.audit.Record(r.Context(), audit.Record{
			Event: audit.EventGrantRequest, Outcome: audit.OutcomeRefused, RequestID: c.RequestID,
			Issuer: c.ID.Issuer, Subject: c.ID.Subject, Claims: c.ID.Claims,
			Reason: reason, Error: err.Error(),
			Grant: &audit.GrantDetail{RequesterIssuer: c.ID.Issuer, RequesterSubject: c.ID.Subject},
		})
		writeRefusal(w, status, reason, err.Error(), nil, nil)
		return
	}
	g, err := s.grants.svc.Request(r.Context(), c, parsed)
	if err != nil {
		writeGrantError(w, s.log, err)
		return
	}
	status := http.StatusCreated
	if g.Status.Phase == cellcastv1beta1.GrantPending {
		status = http.StatusAccepted
	}
	writeJSON(w, status, grants.ViewOf(g))
}

func (s *Server) handleGrantList(w http.ResponseWriter, r *http.Request) {
	c, ok := s.grantCaller(w, r)
	if !ok {
		return
	}
	phase := cellcastv1beta1.GrantPhase(r.URL.Query().Get("phase"))
	switch phase {
	case "", cellcastv1beta1.GrantPending, cellcastv1beta1.GrantIssued, cellcastv1beta1.GrantDenied,
		cellcastv1beta1.GrantExpired, cellcastv1beta1.GrantRevoked:
	default:
		writeRefusal(w, http.StatusBadRequest, refusal.InvalidRequest, "unknown phase", nil, nil)
		return
	}
	list, err := s.grants.svc.List(r.Context(), c, phase)
	if err != nil {
		writeGrantError(w, s.log, err)
		return
	}
	out := make([]grants.View, 0, len(list))
	for i := range list {
		out = append(out, grants.ViewOf(&list[i]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"grants": out})
}

func (s *Server) handleGrantGet(w http.ResponseWriter, r *http.Request) {
	c, ok := s.grantCaller(w, r)
	if !ok {
		return
	}
	g, err := s.grants.svc.Get(r.Context(), c, r.PathValue("id"))
	if err != nil {
		writeGrantError(w, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, grants.ViewOf(g))
}

func (s *Server) handleGrantCredential(w http.ResponseWriter, r *http.Request) {
	c, ok := s.grantCaller(w, r)
	if !ok {
		return
	}
	cred, err := s.grants.svc.Credential(r.Context(), c, r.PathValue("id"))
	if err != nil {
		writeGrantError(w, s.log, err)
		return
	}
	// The same shape a placement returns, so the client writes it to a
	// kubeconfig the same way and never prints it.
	writeJSON(w, http.StatusOK, credentialResponse{
		Server:                   cred.Server,
		CertificateAuthorityData: base64.StdEncoding.EncodeToString(cred.CABundle),
		Namespace:                cred.Namespace,
		ServiceAccount:           cred.ServiceAccount,
		Token:                    cred.Token,
		ExpiresAt:                cred.ExpiresAt,
	})
}

func (s *Server) handleGrantDecision(kind cellcastv1beta1.GrantDecisionKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, ok := s.grantCaller(w, r)
		if !ok {
			return
		}
		g, err := s.grants.svc.Decide(r.Context(), c, r.PathValue("id"), kind, "api")
		if err != nil {
			writeGrantError(w, s.log, err)
			return
		}
		writeJSON(w, http.StatusOK, grants.ViewOf(g))
	}
}

func (s *Server) handleGrantRevoke(w http.ResponseWriter, r *http.Request) {
	c, ok := s.grantCaller(w, r)
	if !ok {
		return
	}
	g, err := s.grants.svc.Revoke(r.Context(), c, r.PathValue("id"))
	if err != nil {
		writeGrantError(w, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, grants.ViewOf(g))
}

// handleSlackCallback answers a Slack button press.
//
// Slack shows the response text to the person who pressed, and retries on
// anything but a 200, so a refusal is a 200 with the refusal in the text. Only
// an unverifiable request gets a 401, and it gets it before the body is
// parsed.
func (s *Server) handleSlackCallback(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, grants.MaxSlackBody+1))
	if err != nil || len(body) > grants.MaxSlackBody {
		writeError(w, http.StatusRequestEntityTooLarge, "callback too large")
		return
	}
	if err := grants.VerifySlack(s.grants.slackSecret, r.Header.Get("X-Slack-Request-Timestamp"),
		r.Header.Get("X-Slack-Signature"), body, time.Now()); err != nil {
		s.log.WarnContext(r.Context(), "refused an unverifiable slack callback")
		writeError(w, http.StatusUnauthorized, "unverified")
		return
	}
	in, err := grants.ParseInteraction(body)
	if err != nil {
		writeJSON(w, http.StatusOK, slackReply("cellcast could not read that action."))
		return
	}
	g, err := s.grants.svc.DecideFromSlack(r.Context(), requestIDFrom(r.Context()), in)
	if err != nil {
		var ge *grants.Error
		if errors.As(err, &ge) {
			writeJSON(w, http.StatusOK, slackReply("cellcast refused: "+ge.Message))
			return
		}
		writeJSON(w, http.StatusOK, slackReply("cellcast could not record that decision."))
		return
	}
	writeJSON(w, http.StatusOK, slackReply("Grant "+g.Name+" is now "+string(g.Status.Phase)+"."))
}

func slackReply(text string) map[string]any {
	return map[string]any{"response_type": "ephemeral", "replace_original": false, "text": text}
}

// writeGrantError writes a service refusal, or a 500 for anything else. The
// message is the refusal's own; the cause stays in the audit trail.
func writeGrantError(w http.ResponseWriter, log *slog.Logger, err error) {
	var ge *grants.Error
	if errors.As(err, &ge) {
		writeRefusal(w, ge.Status, ge.Reason, ge.Message, nil, nil)
		return
	}
	log.Error("grant request failed", slog.Any("error", err))
	writeRefusal(w, http.StatusInternalServerError, refusal.MintUnavailable, "internal error", nil, nil)
}
