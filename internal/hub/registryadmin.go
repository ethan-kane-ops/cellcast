package hub

import (
	"context"
	"net/http"
	"slices"

	"github.com/ethan-kane-ops/cellcast/internal/hub/audit"
)

// errNotRegistryAdmin is the audited cause of a refused registry write.
const errNotRegistryAdmin = "caller is not a configured registry admin"

// authorizeRegistryWrite reports whether the caller may write the registry,
// and refuses the request if not.
//
// Called before the body is read, so a caller who may not write learns nothing
// about the registry from a validation message or a 404. The refusal is
// audited under the caller's identity; cell is the name from the path, empty
// for a registration.
func (s *Server) authorizeRegistryWrite(w http.ResponseWriter, r *http.Request, event audit.Event, cell string) bool {
	id, _ := IdentityFrom(r.Context())
	if id != nil && slices.Contains(s.cfg.RegistryAdmins, RegistryAdmin{Issuer: id.Issuer, Subject: id.Subject}) {
		return true
	}
	s.recordRegistryWrite(r.Context(), event, audit.OutcomeRefused, cell)
	writeError(w, http.StatusForbidden, "not authorized to change the registry")
	return false
}

// recordRegistryWrite puts a registry write, or its refusal, on the audit
// trail. The hub writes with its own ServiceAccount, so the API server's audit
// log cannot say who asked; this record is the only place that does.
func (s *Server) recordRegistryWrite(ctx context.Context, event audit.Event, outcome audit.Outcome, cell string) {
	rec := audit.Record{
		Event:     event,
		Outcome:   outcome,
		RequestID: requestIDFrom(ctx),
		Cell:      cell,
	}
	if id, ok := IdentityFrom(ctx); ok && id != nil {
		rec.Issuer, rec.Subject, rec.Claims = id.Issuer, id.Subject, id.Claims
	}
	if outcome == audit.OutcomeRefused {
		rec.Error = errNotRegistryAdmin
	}
	s.audit.Record(ctx, rec)
}
