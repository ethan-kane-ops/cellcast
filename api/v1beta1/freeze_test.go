package v1beta1

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func window(start, end, reason string) FreezeWindow {
	return FreezeWindow{Start: metav1.NewTime(at(start)), End: metav1.NewTime(at(end)), Reason: reason}
}

// TestFreezeAt pins the window edges. A window is half-open: frozen from the
// instant it starts, and open again at the instant it ends, so two windows
// that meet leave no gap and no overlap.
func TestFreezeAt(t *testing.T) {
	holiday := window("2026-12-20T00:00:00Z", "2027-01-04T00:00:00Z", "holiday freeze")
	release := window("2026-12-18T00:00:00Z", "2026-12-22T00:00:00Z", "v3 release")
	adjoining := window("2027-01-04T00:00:00Z", "2027-01-06T00:00:00Z", "post-holiday incident review")
	past := window("2026-11-27T00:00:00Z", "2026-11-30T00:00:00Z", "black friday")

	tests := []struct {
		name       string
		windows    []FreezeWindow
		now        string
		wantFrozen bool
		wantReason string
		wantUntil  string
	}{
		{name: "no windows", now: "2026-12-25T00:00:00Z"},
		{name: "before the window", windows: []FreezeWindow{holiday}, now: "2026-12-19T23:59:59Z"},
		{
			name: "exactly at the start is frozen", windows: []FreezeWindow{holiday}, now: "2026-12-20T00:00:00Z",
			wantFrozen: true, wantReason: "holiday freeze", wantUntil: "2027-01-04T00:00:00Z",
		},
		{
			name: "inside the window", windows: []FreezeWindow{holiday}, now: "2026-12-25T12:00:00Z",
			wantFrozen: true, wantReason: "holiday freeze", wantUntil: "2027-01-04T00:00:00Z",
		},
		{
			name: "one second before the end", windows: []FreezeWindow{holiday}, now: "2027-01-03T23:59:59Z",
			wantFrozen: true, wantReason: "holiday freeze", wantUntil: "2027-01-04T00:00:00Z",
		},
		{name: "exactly at the end is open", windows: []FreezeWindow{holiday}, now: "2027-01-04T00:00:00Z"},
		{name: "a past window freezes nothing", windows: []FreezeWindow{past}, now: "2026-12-12T00:00:00Z"},
		{
			// Inside both. The freeze lasts until the later end, and the reason
			// reported is the window that ends last, since that is the one a
			// pipeline is waiting on.
			name: "overlapping windows report the later end", windows: []FreezeWindow{release, holiday}, now: "2026-12-21T00:00:00Z",
			wantFrozen: true, wantReason: "holiday freeze", wantUntil: "2027-01-04T00:00:00Z",
		},
		{
			// Inside only the release window, which the holiday window overlaps.
			// Reporting the release window's end would tell a pipeline to retry
			// into a freeze that has not ended.
			name: "a chain of overlapping windows reports where the chain ends", windows: []FreezeWindow{holiday, release}, now: "2026-12-19T00:00:00Z",
			wantFrozen: true, wantReason: "v3 release", wantUntil: "2027-01-04T00:00:00Z",
		},
		{
			name: "windows that meet are one freeze", windows: []FreezeWindow{adjoining, holiday}, now: "2026-12-25T00:00:00Z",
			wantFrozen: true, wantReason: "holiday freeze", wantUntil: "2027-01-06T00:00:00Z",
		},
		{
			name: "past windows beside a live one are ignored", windows: []FreezeWindow{past, holiday}, now: "2026-12-25T00:00:00Z",
			wantFrozen: true, wantReason: "holiday freeze", wantUntil: "2027-01-04T00:00:00Z",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := PlacementPolicySpec{FreezeWindows: tt.windows}
			reason, until, frozen := spec.FreezeAt(at(tt.now))
			if frozen != tt.wantFrozen {
				t.Fatalf("FreezeAt(%s) frozen = %v, want %v", tt.now, frozen, tt.wantFrozen)
			}
			if !frozen {
				return
			}
			if reason != tt.wantReason {
				t.Errorf("reason = %q, want %q", reason, tt.wantReason)
			}
			if !until.Equal(at(tt.wantUntil)) {
				t.Errorf("until = %s, want %s", until.Format(time.RFC3339), tt.wantUntil)
			}
		})
	}
}

// TestNextFreezeBoundary is what the controller requeues on, so a missed
// boundary is a status condition that stays wrong until something else
// changes.
func TestNextFreezeBoundary(t *testing.T) {
	holiday := window("2026-12-20T00:00:00Z", "2027-01-04T00:00:00Z", "holiday freeze")
	release := window("2026-12-18T00:00:00Z", "2026-12-22T00:00:00Z", "v3 release")

	tests := []struct {
		name    string
		windows []FreezeWindow
		now     string
		want    string
	}{
		{name: "no windows", now: "2026-12-12T00:00:00Z"},
		{name: "before a window, its start", windows: []FreezeWindow{holiday}, now: "2026-12-12T00:00:00Z", want: "2026-12-20T00:00:00Z"},
		{name: "exactly at the start, its end", windows: []FreezeWindow{holiday}, now: "2026-12-20T00:00:00Z", want: "2027-01-04T00:00:00Z"},
		{name: "inside, its end", windows: []FreezeWindow{holiday}, now: "2026-12-25T00:00:00Z", want: "2027-01-04T00:00:00Z"},
		{name: "exactly at the end, nothing left", windows: []FreezeWindow{holiday}, now: "2027-01-04T00:00:00Z"},
		{name: "the earliest of several", windows: []FreezeWindow{holiday, release}, now: "2026-12-19T00:00:00Z", want: "2026-12-20T00:00:00Z"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := PlacementPolicySpec{FreezeWindows: tt.windows}
			got, ok := spec.NextFreezeBoundary(at(tt.now))
			if tt.want == "" {
				if ok {
					t.Errorf("NextFreezeBoundary(%s) = %s, want none", tt.now, got.Format(time.RFC3339))
				}
				return
			}
			if !ok || !got.Equal(at(tt.want)) {
				t.Errorf("NextFreezeBoundary(%s) = %s, %v, want %s", tt.now, got.Format(time.RFC3339), ok, tt.want)
			}
		})
	}
}
