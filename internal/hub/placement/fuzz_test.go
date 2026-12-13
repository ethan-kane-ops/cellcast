package placement

import (
	"math"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
	"github.com/ethan-kane-ops/cellcast/internal/hub/capacity"
)

// filterBudget is the time one filter pass over a small fleet may take.
//
// Absurdly generous: it is not a performance assertion, it
// is a tripwire for a selector whose evaluation is superlinear in something an
// operator can write. A real pass over ten cells is microseconds, so nothing
// short of a genuine blowup comes near this, and it cannot flake on a loaded
// machine the way a tight bound would.
const filterBudget = 2 * time.Second

// FuzzFilter covers the permission, service account, eligibility and fit
// stages against a selector expression and a resource request.
//
// The selector comes from a PlacementPolicy, so it is operator-authored rather
// than caller-supplied, which makes this the least attacker-facing of the fuzz
// targets and still worth having: the filter is what stands between a dev
// pipeline and a prod cell, and a selector nobody meant to write is the way
// that stops being true.
func FuzzFilter(f *testing.F) {
	f.Add("env=prod", "env=prod", false, false, int64(0), int64(0), int64(0), uint8(0))
	f.Add("env in (prod,staging)", "env=staging", false, false, int64(0), int64(0), int64(0), uint8(0))
	f.Add("env notin (dev)", "env=prod", true, false, int64(0), int64(0), int64(0), uint8(0))
	f.Add("!env", "region=euw1", false, false, int64(0), int64(0), int64(0), uint8(0))
	f.Add("", "env=prod", false, false, int64(0), int64(0), int64(0), uint8(0))
	f.Add("env=prod,region=euw1", "env=prod,region=euw1", false, false, int64(0), int64(0), int64(0), uint8(0))
	f.Add(strings.Repeat("a", 300)+"=b", "env=prod", false, false, int64(0), int64(0), int64(0), uint8(0))
	f.Add("env in ("+strings.Repeat("x,", 500)+"prod)", "env=prod", false, false, int64(0), int64(0), int64(0), uint8(0))
	f.Add("env==\x00", "env=\x00", false, false, int64(0), int64(0), int64(0), uint8(0))
	f.Add("env=prod", "env=prod", false, true, int64(0), int64(0), int64(0), uint8(0))
	f.Add("env=dev", "env=prod", false, true, int64(0), int64(0), int64(0), uint8(0))
	f.Add("env=prod", "env=prod", false, false, int64(2000), int64(0), int64(1), uint8(0))
	f.Add("env=prod", "env=prod", false, false, int64(2001), int64(0), int64(1), uint8(0))
	f.Add("env=prod", "env=prod", false, false, int64(500), int64(1<<30), int64(4), uint8(10))
	f.Add("env=prod", "env=prod", false, false, int64(math.MaxInt64), int64(math.MaxInt64), int64(math.MaxInt64), uint8(99))
	f.Add("env=prod", "env=prod", false, true, int64(500), int64(0), int64(1), uint8(0))

	f.Fuzz(func(t *testing.T, expression, cellLabels string, wantDark, namesAccount bool, cpu, mem, replicas int64, headroom uint8) {
		// The hub never passes a negative request or a headroom of 100 or more.
		if cpu < 0 || mem < 0 || replicas < 0 || headroom > MaxHeadroom {
			return
		}
		req := Request{TargetDark: wantDark, Resources: Resources{CPUMilli: cpu, MemoryBytes: mem, Replicas: replicas}}

		selector, err := labels.Parse(expression)
		if err != nil {
			return
		}
		parsed, err := labels.ConvertSelectorToLabelsMap(cellLabels)
		if err != nil {
			return
		}

		clusters := []cellcastv1beta1.Cluster{
			*cell("prod-euw1", cellcastv1beta1.ClusterStateLive, parsed),
			*cell("prod-euw2", cellcastv1beta1.ClusterStateDraining, parsed),
			*cell("dark-euw1", cellcastv1beta1.ClusterStateDark, parsed),
			*cell("never-reported", cellcastv1beta1.ClusterStateLive, parsed),
		}
		snapshot := map[string]capacity.Entry{
			"prod-euw1": {Health: capacity.HealthFresh, Utilisation: 0.42, Report: capacity.Report{
				CPUMilliAllocatable: 4000, CPUMilliCommitted: 1000,
				MemoryBytesAllocatable: 4 << 30, MemoryBytesCommitted: 1 << 30,
			}},
			"prod-euw2": {Health: capacity.HealthFresh, Utilisation: 0.10},
			"dark-euw1": {Health: capacity.HealthUnknown},
		}

		// A policy naming a service account that only prod-euw2's TrustConfig
		// lists. Nil is a policy naming none, which skips the stage.
		var mintable func(*cellcastv1beta1.Cluster) string
		if namesAccount {
			mintable = func(cl *cellcastv1beta1.Cluster) string {
				if cl.Name == "prod-euw2" {
					return ""
				}
				return "does not list the account"
			}
		}

		start := time.Now()
		got := filter(clusters, selector, mintable, req, int(headroom), snapshot)
		if elapsed := time.Since(start); elapsed > filterBudget {
			t.Fatalf("filtering %d cells against %q took %s", len(clusters), expression, elapsed)
		}

		// Every registered cell appears exactly once, whatever the selector
		// says. `--explain` and the audit trail both rely on that: a cell
		// missing from the table is one nobody can ask about.
		if len(got) != len(clusters) {
			t.Fatalf("filter returned %d candidates for %d cells", len(got), len(clusters))
		}
		if !slices.IsSortedFunc(got, func(a, b Candidate) int { return strings.Compare(a.Cell, b.Cell) }) {
			t.Fatalf("filter returned an unsorted table: %+v", got)
		}

		seen := map[string]bool{}
		for _, c := range got {
			if seen[c.Cell] {
				t.Fatalf("filter returned %s twice", c.Cell)
			}
			seen[c.Cell] = true

			// A refusal must say which stage refused it and why. A candidate
			// with a stage and no reason is one an operator cannot act on, and
			// one with a reason and no stage cannot be grouped.
			if c.Admitted {
				if c.Stage != "" || c.Reason != "" {
					t.Fatalf("admitted %s still carries stage=%q reason=%q", c.Cell, c.Stage, c.Reason)
				}
			} else if c.Stage == "" || c.Reason == "" {
				t.Fatalf("refused %s carries stage=%q reason=%q", c.Cell, c.Stage, c.Reason)
			}

			// The score is compared against other cells' scores, so a NaN would
			// make every comparison false and hand the placement to whichever
			// cell happened to be first.
			if math.IsNaN(c.Utilisation) || math.IsInf(c.Utilisation, 0) {
				t.Fatalf("%s scored %v", c.Cell, c.Utilisation)
			}
			if c.Admitted && (c.Utilisation < 0 || c.Utilisation > 1) {
				t.Fatalf("%s was admitted with utilisation %v, outside [0,1]", c.Cell, c.Utilisation)
			}

			// The fit check, recomputed in arbitrary precision. An admitted cell
			// must hold every replica within allocatable, whatever overflow the
			// int64 arithmetic had to avoid.
			if c.Admitted && !req.Resources.IsZero() {
				e := snapshot[c.Cell]
				for _, d := range [][3]int64{
					{cpu, e.CPUMilliAllocatable, e.CPUMilliCommitted},
					{mem, e.MemoryBytesAllocatable, e.MemoryBytesCommitted},
				} {
					if d[0] == 0 {
						continue
					}
					need := new(big.Int).Mul(big.NewInt(d[0]), big.NewInt(replicas))
					need.Add(need, big.NewInt(d[2]))
					if need.Cmp(big.NewInt(d[1])) > 0 {
						t.Fatalf("%s admitted %d x %d against %d allocatable, %d committed", c.Cell, replicas, d[0], d[1], d[2])
					}
				}
			}

			// Permission is the first stage for a reason: a cell the caller may
			// not reach must never be refused on state or capacity instead,
			// because the reason is disclosed by --explain.
			if !c.Admitted && c.Stage != StagePermission && !selector.Matches(labels.Set(parsed)) {
				t.Fatalf("%s is not permitted but was refused at the %s stage", c.Cell, c.Stage)
			}

			// A cell that cannot mint the policy's account is never admitted,
			// and the stage never runs for a policy that names none.
			if c.Admitted && mintable != nil && mintable(&clusters[slices.IndexFunc(clusters,
				func(cl cellcastv1beta1.Cluster) bool { return cl.Name == c.Cell })]) != "" {
				t.Fatalf("%s was admitted without listing the policy's service account", c.Cell)
			}
			if c.Stage == StageServiceAccount && mintable == nil {
				t.Fatalf("%s was refused at the service account stage for a policy naming no account", c.Cell)
			}
		}
	})
}

// FuzzLabelSelectorConversion covers the step before the filter: turning the
// CRD's structured selector into one that can match.
//
// A conversion that succeeded on a selector nobody intended would be a policy
// permitting cells nobody meant to permit, which is the failure this whole
// package exists to prevent.
func FuzzLabelSelectorConversion(f *testing.F) {
	f.Add("env", "prod", "In", "prod")
	f.Add("env", "prod", "NotIn", "dev")
	f.Add("env", "prod", "Exists", "")
	f.Add("env", "prod", "DoesNotExist", "")
	f.Add("env", "prod", "Nonsense", "x")
	f.Add("", "", "In", "")
	f.Add(strings.Repeat("a", 300), "v", "In", "v")

	f.Fuzz(func(t *testing.T, matchKey, matchValue, operator, exprValue string) {
		spec := metav1.LabelSelector{
			MatchLabels: map[string]string{matchKey: matchValue},
			MatchExpressions: []metav1.LabelSelectorRequirement{{
				Key:      matchKey,
				Operator: metav1.LabelSelectorOperator(operator),
				Values:   []string{exprValue},
			}},
		}

		selector, err := metav1.LabelSelectorAsSelector(&spec)
		if err != nil {
			return
		}
		if selector == nil {
			t.Fatal("conversion succeeded and returned a nil selector")
		}

		// A converted selector must not be Everything(): a policy whose
		// permittedCells matched every registered cell would grant a caller the
		// whole fleet, and the operator who wrote a malformed selector would
		// have no way to tell.
		if selector.Empty() {
			t.Fatalf("selector %+v converted to one matching every cell", spec)
		}
		// Whatever it matches, it must answer without panicking for any labels.
		_ = selector.Matches(labels.Set{matchKey: matchValue})
		_ = selector.Matches(labels.Set{})
	})
}
