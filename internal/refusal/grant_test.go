package refusal_test

import (
	"slices"
	"testing"

	"github.com/ethan-kane-ops/cellcast/internal/refusal"
)

// TestNoGrantReasonIsAnOptimisation pins the grant contract to the closed side
// of the ADR-006 line. A grant has no fallback stance, and a reason that read as
// an optimisation failure could one day be answered by one.
func TestNoGrantReasonIsAnOptimisation(t *testing.T) {
	for _, r := range refusal.Grant() {
		if r == refusal.RateLimited {
			continue // shared with placement, where it is classified already
		}
		if refusal.Optimisation(r) {
			t.Errorf("grant reason %q is classified as an optimisation failure", r)
		}
	}
}

// TestGrantReasonsDoNotCollideWithPlacementOnes keeps the two sets apart, so
// a placement client never meets a grant reason and guesses at it.
func TestGrantReasonsDoNotCollideWithPlacementOnes(t *testing.T) {
	shared := []refusal.Reason{refusal.InvalidRequest, refusal.RateLimited, refusal.MintUnavailable, refusal.MintFailed}
	for _, r := range refusal.Grant() {
		if slices.Contains(shared, r) {
			continue
		}
		if slices.Contains(refusal.All(), r) {
			t.Errorf("grant reason %q is also a placement reason", r)
		}
	}
}
