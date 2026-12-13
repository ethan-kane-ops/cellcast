package placement

import (
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
)

var (
	freezeStart = time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	freezeEnd   = time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC)
)

func frozenPolicy(name string, permitted map[string]string, claims map[string]string) *cellcastv1beta1.PlacementPolicy {
	p := policy(name, []cellcastv1beta1.SubjectSelector{subject(claims)}, permitted)
	p.Spec.AllowDarkTargeting = true
	p.Spec.FreezeWindows = []cellcastv1beta1.FreezeWindow{{
		Start:  metav1.NewTime(freezeStart),
		End:    metav1.NewTime(freezeEnd),
		Reason: "holiday freeze",
	}}
	return p
}

func engineAt(t *testing.T, now time.Time, objs ...client.Object) *Engine {
	t.Helper()
	k8s := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objs...).Build()
	index := loaded(t, map[string]float64{"prod-euw1": 0.2, "prod-apse1": 0.1})
	return NewEngine(k8s, index, testNamespace, discardLogger(), WithClock(func() time.Time { return now }))
}

// TestAFreezeRefusesPlacement covers the window edges through the engine, with
// the clock injected. The edge cases of the window arithmetic itself are in
// api/v1beta1; this pins that the engine asks at the right instant and refuses
// with the freeze's own reason.
func TestAFreezeRefusesPlacement(t *testing.T) {
	claims := map[string]string{"repository": "example/app"}
	tests := []struct {
		name       string
		now        time.Time
		wantFrozen bool
	}{
		{name: "before the window", now: freezeStart.Add(-time.Second)},
		{name: "exactly at the start", now: freezeStart, wantFrozen: true},
		{name: "inside the window", now: freezeStart.Add(48 * time.Hour), wantFrozen: true},
		{name: "exactly at the end", now: freezeEnd},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			engine := engineAt(t, tt.now,
				cell("prod-euw1", cellcastv1beta1.ClusterStateLive, map[string]string{"env": "prod"}),
				frozenPolicy("app-prod", map[string]string{"env": "prod"}, claims),
			)

			decision, err := engine.Place(t.Context(), caller(claims), Request{Workload: "api"})
			if !tt.wantFrozen {
				if err != nil {
					t.Fatalf("Place() = %v, want a placement outside the window", err)
				}
				return
			}

			if !errors.Is(err, ErrFrozen) {
				t.Fatalf("Place() = %v, %v; want ErrFrozen", decision, err)
			}
			var refused *RefusedError
			if !errors.As(err, &refused) {
				t.Fatalf("error = %T, want *RefusedError", err)
			}
			if refused.Policy != "app-prod" {
				t.Errorf("policy = %q, want app-prod", refused.Policy)
			}
			if refused.Freeze == nil {
				t.Fatal("the refusal carries no freeze; the caller cannot be told why or until when")
			}
			if refused.Freeze.Reason != "holiday freeze" || !refused.Freeze.Until.Equal(freezeEnd) {
				t.Errorf("freeze = %+v, want holiday freeze until %s", refused.Freeze, freezeEnd)
			}
		})
	}
}

// TestAFreezeCoversDarkTargeting pins that a smoke test is frozen too. A freeze
// is an operator stopping changes, and a dark cell is still a cell somebody
// is about to send traffic to.
func TestAFreezeCoversDarkTargeting(t *testing.T) {
	claims := map[string]string{"repository": "example/app"}
	engine := engineAt(t, freezeStart,
		cell("prod-apse1", cellcastv1beta1.ClusterStateDark, map[string]string{"env": "prod"}),
		frozenPolicy("app-prod", map[string]string{"env": "prod"}, claims),
	)

	_, err := engine.Place(t.Context(), caller(claims), Request{Workload: "api", TargetDark: true})
	if !errors.Is(err, ErrFrozen) {
		t.Fatalf("Place(dark) = %v, want ErrFrozen", err)
	}
}

// TestAFreezeBelongsToItsPolicy pins the scope. A freeze stops the callers its
// policy governs, and a caller governed by another policy is not frozen by it.
func TestAFreezeBelongsToItsPolicy(t *testing.T) {
	prod := map[string]string{"repository": "example/app"}
	other := map[string]string{"repository": "example/other"}
	engine := engineAt(t, freezeStart,
		cell("prod-euw1", cellcastv1beta1.ClusterStateLive, map[string]string{"env": "prod"}),
		frozenPolicy("app-prod", map[string]string{"env": "prod"}, prod),
		policy("other-prod", []cellcastv1beta1.SubjectSelector{subject(other)}, map[string]string{"env": "prod"}),
	)

	if _, err := engine.Place(t.Context(), caller(other), Request{Workload: "api"}); err != nil {
		t.Errorf("Place() under an unfrozen policy = %v, want a placement", err)
	}
}

// TestTheDefaultClockIsTheWallClock guards the production wiring, which passes
// no clock. A zero time would sit before every window and freeze nothing.
func TestTheDefaultClockIsTheWallClock(t *testing.T) {
	claims := map[string]string{"repository": "example/app"}
	p := frozenPolicy("app-prod", map[string]string{"env": "prod"}, claims)
	p.Spec.FreezeWindows[0].Start = metav1.NewTime(time.Now().Add(-time.Hour))
	p.Spec.FreezeWindows[0].End = metav1.NewTime(time.Now().Add(time.Hour))

	engine := newEngine(t, loaded(t, map[string]float64{"prod-euw1": 0.2}),
		cell("prod-euw1", cellcastv1beta1.ClusterStateLive, map[string]string{"env": "prod"}), p)

	if _, err := engine.Place(t.Context(), caller(claims), Request{Workload: "api"}); !errors.Is(err, ErrFrozen) {
		t.Errorf("Place() = %v, want ErrFrozen from a window around the current time", err)
	}
}
