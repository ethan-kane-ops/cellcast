package hub

import (
	"context"
	"time"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
	"github.com/ethan-kane-ops/cellcast/internal/hub/broker"
	"github.com/ethan-kane-ops/cellcast/internal/hub/identity"
	"github.com/ethan-kane-ops/cellcast/internal/hub/placement"
)

// Placer answers a placement request for an authenticated caller.
//
// Satisfied by *placement.Engine. It is an interface so the route can be tested
// against each refusal the engine produces without standing up a registry and a
// capacity index for every case.
type Placer interface {
	Place(ctx context.Context, id *identity.Identity, req placement.Request) (*placement.Decision, error)

	// Remember records the cell a decision chose, so the next placement of the
	// same workload can keep it there. Called once a credential has been
	// minted and never for a dry run. An error is logged, and never fails the
	// placement it describes.
	Remember(ctx context.Context, d *placement.Decision) error
}

// WithPlacer supplies the placement engine.
//
// Absent, the placement route reports that it is unavailable. It does not fall
// back to any other way of choosing a cell, because there is no safe one: every
// alternative to consulting policy is a way of reaching a cell policy would
// have refused.
func WithPlacer(p Placer) Option {
	return func(s *Server) { s.placer = p }
}

// Minter issues a short-lived credential for a cell that placement has already
// chosen.
//
// The seam exists so the placement route can be tested without a spoke cluster
// behind it, and so that the only implementation, the broker, is reachable from
// exactly one place.
//
// There is no route that mints without placing first. A standalone
// mint endpoint would let a caller name its own cell and skip the permission
// filter entirely, which is the confused-deputy path the placement engine
// exists to close (docs/threat-model.md T-03).
type Minter interface {
	Mint(
		ctx context.Context,
		cluster *cellcastv1beta1.Cluster,
		ttlPolicy *cellcastv1beta1.TokenTTLPolicy,
		mintAs *cellcastv1beta1.ServiceAccountReference,
		requested time.Duration,
		subject string,
	) (*broker.Credential, broker.Resolution, error)
}

// WithMinter supplies the credential broker.
//
// Absent, the placement route reports that minting is unavailable rather than
// returning a placement with no credential. A caller that receives a cell name
// and no way to reach it has been given something worse than an error: it looks
// like success.
func WithMinter(m Minter) Option {
	return func(s *Server) { s.minter = m }
}
