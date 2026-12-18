package metrics

import (
	"context"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ethan-kane-ops/cellcast/internal/hub/audit"
)

// Grants counts the agent grant lifecycle from the audit trail, the same way
// Metrics counts placements: one instrumentation point, so a refused grant
// that is audited is also counted (docs/agent-callers.md).
type Grants struct {
	events *prometheus.CounterVec
	waited prometheus.Histogram
	stale  prometheus.Gauge
}

// NewGrants builds the grant collectors and registers them with reg.
func NewGrants(reg prometheus.Registerer) (*Grants, error) {
	g := &Grants{
		events: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cellcast_grant_events_total",
			Help: "Agent grant lifecycle records, by event, outcome and refusal reason.",
		}, []string{"event", "outcome", "reason"}),
		waited: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "cellcast_grant_approval_wait_seconds",
			Help: "How long a grant waited for an approver's decision.",
			// From a human answering at once to one answering at the edge of
			// a fifteen-minute pending window.
			Buckets: []float64{5, 15, 30, 60, 120, 300, 600, 900, 1800},
		}),
		stale: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "cellcast_grant_stale_spoke_accounts",
			Help: "Grant accounts the last sweep found in cells past their expiry. Anything above zero means the reaper is not keeping up.",
		}),
	}
	for _, c := range []prometheus.Collector{g.events, g.waited, g.stale} {
		if err := reg.Register(c); err != nil {
			return nil, err
		}
	}
	return g, nil
}

// Notify counts one grant record. It satisfies audit.Notifier and ignores
// every record that is not about a grant.
func (g *Grants) Notify(_ context.Context, rec audit.Record) {
	if g == nil || rec.Grant == nil {
		return
	}
	g.events.WithLabelValues(string(rec.Event), string(rec.Outcome), string(rec.Reason)).Inc()
	if rec.Event == audit.EventGrantDecision && rec.Outcome == audit.OutcomeGranted && rec.Grant.Waited > 0 {
		g.waited.Observe(rec.Grant.Waited.Seconds())
	}
}

// SetStale records what the last sweep found.
func (g *Grants) SetStale(n int) {
	if g == nil {
		return
	}
	g.stale.Set(float64(n))
}
