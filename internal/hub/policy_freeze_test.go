package hub

import (
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
)

// TestPolicyReportsAFreeze pins the Frozen condition and the requeue that keeps
// it true. Nothing about a policy changes when a window opens or closes, so
// without a requeue at the boundary the condition would report the freeze as
// it was at the last edit.
//
// Reasons are asserted as literals: they are what an operator reads out of
// `kubectl get placementpolicy -o json`.
func TestPolicyReportsAFreeze(t *testing.T) {
	start := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	end := time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC)
	holiday := []cellcastv1beta1.FreezeWindow{{
		Start: metav1.NewTime(start), End: metav1.NewTime(end), Reason: "holiday freeze",
	}}

	tests := []struct {
		name        string
		windows     []cellcastv1beta1.FreezeWindow
		now         time.Time
		wantStatus  metav1.ConditionStatus
		wantReason  string
		wantMessage []string
		wantRequeue time.Duration
	}{
		{
			name:       "no windows",
			now:        start,
			wantStatus: metav1.ConditionFalse, wantReason: "NoActiveFreeze",
		},
		{
			name:    "before the window",
			windows: holiday, now: start.Add(-time.Hour),
			wantStatus: metav1.ConditionFalse, wantReason: "NoActiveFreeze",
			wantMessage: []string{"2026-12-20T00:00:00Z", "holiday freeze"},
			wantRequeue: time.Hour,
		},
		{
			name:    "exactly at the start",
			windows: holiday, now: start,
			wantStatus: metav1.ConditionTrue, wantReason: "FreezeActive",
			wantMessage: []string{"2027-01-04T00:00:00Z", "holiday freeze"},
			wantRequeue: end.Sub(start),
		},
		{
			name:    "exactly at the end",
			windows: holiday, now: end,
			wantStatus: metav1.ConditionFalse, wantReason: "NoActiveFreeze",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pol := policyFixture("p", map[string]string{"env": "dev"})
			pol.Spec.FreezeWindows = tt.windows
			k8s := policyClient(t, pol)
			r := &PlacementPolicyReconciler{Client: k8s, Now: func() time.Time { return tt.now }}
			key := types.NamespacedName{Namespace: testNamespace, Name: "p"}

			// Twice: the second reconcile writes nothing, and must still
			// requeue, or the boundary is only honoured when status changed.
			for i := range 2 {
				res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
				if err != nil {
					t.Fatalf("Reconcile() = %v, want nil", err)
				}
				if res.RequeueAfter != tt.wantRequeue {
					t.Errorf("reconcile %d: RequeueAfter = %s, want %s", i+1, res.RequeueAfter, tt.wantRequeue)
				}
			}

			var got cellcastv1beta1.PlacementPolicy
			if err := k8s.Get(t.Context(), client.ObjectKey(key), &got); err != nil {
				t.Fatalf("Get() = %v, want nil", err)
			}
			cond := meta.FindStatusCondition(got.Status.Conditions, "Frozen")
			if cond == nil {
				t.Fatalf("conditions = %+v, want a Frozen condition", got.Status.Conditions)
			}
			if cond.Status != tt.wantStatus || cond.Reason != tt.wantReason {
				t.Errorf("Frozen = %s/%s, want %s/%s", cond.Status, cond.Reason, tt.wantStatus, tt.wantReason)
			}
			for _, want := range tt.wantMessage {
				if !strings.Contains(cond.Message, want) {
					t.Errorf("message = %q, want it to contain %q", cond.Message, want)
				}
			}
		})
	}
}
