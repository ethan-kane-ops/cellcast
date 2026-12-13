package v1beta1

import "time"

// The freeze semantics live here, beside the field, for the reason
// clusterstate.go gives: the placement engine refuses on them and the policy
// controller reports them, and two readings of one window would disagree at
// exactly the edges a freeze is about.

// PlacementPolicy status condition type reporting whether a freeze window is in
// force, and its reasons.
const (
	PolicyConditionFrozen = "Frozen"

	PolicyReasonFreezeActive   = "FreezeActive"
	PolicyReasonNoActiveFreeze = "NoActiveFreeze"
)

// active reports whether now falls inside the window.
func (w FreezeWindow) active(now time.Time) bool {
	return !now.Before(w.Start.Time) && now.Before(w.End.Time)
}

// FreezeAt reports whether placement under the policy is frozen at now, and if
// so why and until when.
//
// until is where the freeze actually lifts, which is not always the end of the
// window now falls in. Windows that overlap or meet are one freeze, and a
// pipeline told to wait for the earlier end would retry into the later window.
// reason is the window in force at now that ends last.
func (s *PlacementPolicySpec) FreezeAt(now time.Time) (reason string, until time.Time, frozen bool) {
	for _, w := range s.FreezeWindows {
		if w.active(now) && (!frozen || w.End.After(until)) {
			reason, until, frozen = w.Reason, w.End.Time, true
		}
	}
	if !frozen {
		return "", time.Time{}, false
	}

	// Extend through every window that starts before the freeze lifts. Each
	// pass either extends until or stops, and there are at most MaxItems
	// windows, so this ends.
	for extended := true; extended; {
		extended = false
		for _, w := range s.FreezeWindows {
			if !w.Start.After(until) && w.End.After(until) {
				until, extended = w.End.Time, true
			}
		}
	}
	return reason, until, true
}

// NextFreezeBoundary returns the first window start or end after now, which is
// the next instant FreezeAt can change its answer. ok is false when no window
// starts or ends after now.
func (s *PlacementPolicySpec) NextFreezeBoundary(now time.Time) (next time.Time, ok bool) {
	for _, w := range s.FreezeWindows {
		for _, edge := range []time.Time{w.Start.Time, w.End.Time} {
			if edge.After(now) && (!ok || edge.Before(next)) {
				next, ok = edge, true
			}
		}
	}
	return next, ok
}
