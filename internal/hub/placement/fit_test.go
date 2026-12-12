package placement

import (
	"errors"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
	"github.com/ethan-kane-ops/cellcast/internal/hub/capacity"
)

// reported returns a capacity index holding exactly the given reports.
func reported(t *testing.T, reports ...capacity.Report) *capacity.Registry {
	t.Helper()
	index := capacity.New(capacity.Options{Staleness: time.Hour})
	for _, r := range reports {
		if err := index.Report(r); err != nil {
			t.Fatalf("Report(%s) = %v, want nil", r.Cell, err)
		}
	}
	return index
}

// TestFitRefusesCellsTheWorkloadCannotFit covers the arithmetic of the fit
// check through the engine, one boundary per row.
func TestFitRefusesCellsTheWorkloadCannotFit(t *testing.T) {
	// 4000m and 8000 bytes allocatable, 1000m and 2000 bytes committed: 3000m
	// and 6000 bytes free.
	half := capacity.Report{
		Cell: "c1", Nodes: 2,
		CPUMilliAllocatable: 4000, CPUMilliCommitted: 1000,
		MemoryBytesAllocatable: 8000, MemoryBytesCommitted: 2000,
	}
	noCPU := capacity.Report{
		Cell: "c1", Nodes: 1,
		CPUMilliAllocatable: 0, CPUMilliCommitted: 0,
		MemoryBytesAllocatable: 8000, MemoryBytesCommitted: 0,
	}
	overcommitted := capacity.Report{
		Cell: "c1", Nodes: 1,
		CPUMilliAllocatable: 4000, CPUMilliCommitted: 5000,
		MemoryBytesAllocatable: 8000, MemoryBytesCommitted: 9000,
	}

	tests := []struct {
		name     string
		report   *capacity.Report
		headroom int
		res      Resources
		// wantFit is whether c1 is admitted. When it is not, the refusal must
		// be at wantStage and its reason must contain every one of wantReason.
		wantFit    bool
		wantStage  string
		wantReason []string
	}{
		{
			name: "no resources requested", report: &overcommitted,
			res: Resources{}, wantFit: true,
		},
		{
			name: "exact fit on cpu", report: &half,
			res: Resources{CPUMilli: 3000, Replicas: 1}, wantFit: true,
		},
		{
			name: "one millicore over", report: &half,
			res: Resources{CPUMilli: 3001, Replicas: 1}, wantStage: StageFit,
			wantReason: []string{"cpu does not fit", "3001m", "3000m free"},
		},
		{
			name: "exact fit on memory", report: &half,
			res: Resources{MemoryBytes: 6000, Replicas: 1}, wantFit: true,
		},
		{
			name: "one byte over on memory", report: &half,
			res: Resources{MemoryBytes: 6001, Replicas: 1}, wantStage: StageFit,
			wantReason: []string{"memory does not fit", "6001", "6000 free"},
		},
		{
			name: "replicas multiply to an exact fit", report: &half,
			res: Resources{CPUMilli: 1000, Replicas: 3}, wantFit: true,
		},
		{
			name: "replicas multiply past it", report: &half,
			res: Resources{CPUMilli: 1001, Replicas: 3}, wantStage: StageFit,
			wantReason: []string{"3 x 1001m", "3003m"},
		},
		{
			name: "both dimensions checked, memory is the one short", report: &half,
			res: Resources{CPUMilli: 100, MemoryBytes: 7000, Replicas: 1}, wantStage: StageFit,
			wantReason: []string{"memory does not fit"},
		},
		{
			name: "missing report", report: nil,
			res: Resources{CPUMilli: 1, Replicas: 1}, wantStage: StageCapacity,
			wantReason: []string{"ever been reported"},
		},
		{
			name: "zero allocatable cpu refuses any cpu request", report: &noCPU,
			res: Resources{CPUMilli: 1, Replicas: 1}, wantStage: StageFit,
			wantReason: []string{"cpu", "0m allocatable"},
		},
		{
			name: "zero allocatable cpu is not consulted for a memory-only request", report: &noCPU,
			res: Resources{MemoryBytes: 8000, Replicas: 1}, wantFit: true,
		},
		{
			name: "an overcommitted dimension refuses even a tiny request", report: &overcommitted,
			res: Resources{CPUMilli: 1, Replicas: 1}, wantStage: StageFit,
			wantReason: []string{"0m free"},
		},
		{
			name: "headroom holds back a share of allocatable", report: &half, headroom: 25,
			// 25% of 4000m is 1000m, leaving 3000m usable and 2000m free.
			res: Resources{CPUMilli: 2000, Replicas: 1}, wantFit: true,
		},
		{
			name: "headroom refuses what would otherwise fit", report: &half, headroom: 25,
			res: Resources{CPUMilli: 2001, Replicas: 1}, wantStage: StageFit,
			wantReason: []string{"2000m free", "25% headroom"},
		},
		{
			name: "a request that overflows int64 is refused, not wrapped", report: &half,
			res: Resources{CPUMilli: 1 << 62, Replicas: 4}, wantStage: StageFit,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var reports []capacity.Report
			if tt.report != nil {
				reports = append(reports, *tt.report)
			}
			k8s := []client.Object{
				cell("c1", cellcastv1beta1.ClusterStateLive, map[string]string{"env": "dev"}),
				policy("p", []cellcastv1beta1.SubjectSelector{subject(nil)}, map[string]string{"env": "dev"}),
			}
			engine := newEngine(t, reported(t, reports...), k8s...)
			engine.headroom = tt.headroom

			decision, err := engine.Place(t.Context(), caller(nil), Request{Workload: "api", Resources: tt.res})

			if tt.wantFit {
				if err != nil {
					t.Fatalf("Place() = %v, want c1 admitted", err)
				}
				if decision.Cell != "c1" {
					t.Fatalf("placed on %q, want c1", decision.Cell)
				}
				return
			}

			var refused *RefusedError
			if !errors.As(err, &refused) {
				t.Fatalf("Place() = %v, %v; want a refusal", decision, err)
			}
			if len(refused.Candidates) != 1 {
				t.Fatalf("refusal carries %d candidates, want 1", len(refused.Candidates))
			}
			c := refused.Candidates[0]
			if c.Stage != tt.wantStage {
				t.Errorf("refused at stage %q, want %q (reason %q)", c.Stage, tt.wantStage, c.Reason)
			}
			for _, want := range tt.wantReason {
				if !strings.Contains(c.Reason, want) {
					t.Errorf("reason %q does not mention %q", c.Reason, want)
				}
			}
		})
	}
}

// TestLeastLoadedSkipsACellTheWorkloadCannotFit is the bug this check exists
// for. The emptiest cell by utilisation is a small one, and the workload does
// not fit in it.
func TestLeastLoadedSkipsACellTheWorkloadCannotFit(t *testing.T) {
	index := reported(t,
		// 10% committed, 900m free.
		capacity.Report{Cell: "small", CPUMilliAllocatable: 1000, CPUMilliCommitted: 100, MemoryBytesAllocatable: 1 << 30},
		// 50% committed, 32000m free.
		capacity.Report{Cell: "large", CPUMilliAllocatable: 64000, CPUMilliCommitted: 32000, MemoryBytesAllocatable: 1 << 30},
	)
	engine := newEngine(t, index,
		cell("small", cellcastv1beta1.ClusterStateLive, map[string]string{"env": "dev"}),
		cell("large", cellcastv1beta1.ClusterStateLive, map[string]string{"env": "dev"}),
		policy("p", []cellcastv1beta1.SubjectSelector{subject(nil)}, map[string]string{"env": "dev"}),
	)

	without, err := engine.Place(t.Context(), caller(nil), Request{Workload: "api"})
	if err != nil {
		t.Fatalf("Place() without resources = %v, want a placement", err)
	}
	if without.Cell != "small" {
		t.Fatalf("without resources placed on %q, want small; the fixture no longer shows the bug", without.Cell)
	}

	with, err := engine.Place(t.Context(), caller(nil), Request{
		Workload:  "api",
		Resources: Resources{CPUMilli: 500, Replicas: 2},
	})
	if err != nil {
		t.Fatalf("Place() with resources = %v, want a placement", err)
	}
	if with.Cell != "large" {
		t.Fatalf("placed on %q, want large; 2 x 500m does not fit in 900m", with.Cell)
	}
	if got := candidateFor(t, with, "small").Stage; got != StageFit {
		t.Errorf("small refused at stage %q, want %q", got, StageFit)
	}
	// The hub saw every cell. Refusing one on fit is a finding, not a gap.
	if got := with.Confidence(); got != ConfidenceHigh {
		t.Errorf("Confidence() = %q, want %q; a fit refusal is not missing capacity", got, ConfidenceHigh)
	}
}

// TestFitRefusalIsDistinguishable pins which error an empty candidate set maps
// to once fit is in play.
func TestFitRefusalIsDistinguishable(t *testing.T) {
	full := capacity.Report{Cell: "c1", CPUMilliAllocatable: 1000, CPUMilliCommitted: 1000, MemoryBytesAllocatable: 1000}

	tests := []struct {
		name    string
		reports []capacity.Report
		want    error
	}{
		{
			name:    "every reporting cell is too full",
			reports: []capacity.Report{full},
			want:    ErrInsufficientCapacity,
		},
		{
			// c2 never reported, so the hub cannot say it would not fit. The
			// answer is that it could not see, not that nothing fits.
			name:    "one too full and one silent",
			reports: []capacity.Report{full},
			want:    ErrCapacityUnknown,
		},
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objs := []client.Object{
				cell("c1", cellcastv1beta1.ClusterStateLive, map[string]string{"env": "dev"}),
				policy("p", []cellcastv1beta1.SubjectSelector{subject(nil)}, map[string]string{"env": "dev"}),
			}
			if i == 1 {
				objs = append(objs, cell("c2", cellcastv1beta1.ClusterStateLive, map[string]string{"env": "dev"}))
			}
			engine := newEngine(t, reported(t, tt.reports...), objs...)

			_, err := engine.Place(t.Context(), caller(nil), Request{
				Workload:  "api",
				Resources: Resources{CPUMilli: 1, Replicas: 1},
			})
			if !errors.Is(err, tt.want) {
				t.Fatalf("Place() = %v, want %v", err, tt.want)
			}
		})
	}
}

// TestRequestWithoutResourcesIsUnchanged pins that the fit stage is inert for a
// caller that sends no resources, however full the fleet is and whatever the
// headroom.
func TestRequestWithoutResourcesIsUnchanged(t *testing.T) {
	index := reported(t,
		capacity.Report{Cell: "c1", CPUMilliAllocatable: 1000, CPUMilliCommitted: 2000, MemoryBytesAllocatable: 1000, MemoryBytesCommitted: 2000},
		capacity.Report{Cell: "c2", CPUMilliAllocatable: 1000, CPUMilliCommitted: 3000, MemoryBytesAllocatable: 1000},
	)
	objs := []client.Object{
		cell("c1", cellcastv1beta1.ClusterStateLive, map[string]string{"env": "dev"}),
		cell("c2", cellcastv1beta1.ClusterStateLive, map[string]string{"env": "dev"}),
		policy("p", []cellcastv1beta1.SubjectSelector{subject(nil)}, map[string]string{"env": "dev"}),
	}

	plain := newEngine(t, index, objs...)
	strict := newEngine(t, index, objs...)
	strict.headroom = 50

	a, err := plain.Place(t.Context(), caller(nil), Request{Workload: "api"})
	if err != nil {
		t.Fatalf("Place() = %v", err)
	}
	b, err := strict.Place(t.Context(), caller(nil), Request{Workload: "api"})
	if err != nil {
		t.Fatalf("Place() with headroom = %v", err)
	}
	if a.Cell != b.Cell {
		t.Errorf("headroom changed a request without resources: %q against %q", a.Cell, b.Cell)
	}
	for _, c := range b.Candidates {
		if !c.Admitted {
			t.Errorf("%s refused at %q without resources requested: %s", c.Cell, c.Stage, c.Reason)
		}
	}
}

// TestWithHeadroomSetsTheEngine covers the option the hub binary wires.
func TestWithHeadroomSetsTheEngine(t *testing.T) {
	e := NewEngine(nil, nil, testNamespace, discardLogger(), WithHeadroom(10))
	if e.headroom != 10 {
		t.Fatalf("headroom = %d, want 10", e.headroom)
	}
}
