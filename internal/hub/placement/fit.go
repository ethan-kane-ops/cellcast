package placement

import (
	"fmt"
	"math"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/ethan-kane-ops/cellcast/internal/hub/capacity"
)

// Resources is what each replica of a workload requests, and how many
// replicas there are.
//
// The zero value asks for no fit check, which is how a request that names no
// resources keeps behaving exactly as it did before the check existed.
type Resources struct {
	// CPUMilli is one replica's CPU request, in millicores.
	CPUMilli int64
	// MemoryBytes is one replica's memory request, in bytes.
	MemoryBytes int64
	// Replicas multiplies both. The hub sets it to 1 when a caller names
	// resources and no count.
	Replicas int64
}

// IsZero reports whether no fit check was asked for.
func (r Resources) IsZero() bool {
	return r.CPUMilli == 0 && r.MemoryBytes == 0
}

// MaxHeadroom is the largest headroom the hub accepts, as a percentage. At 100
// every request naming resources would be refused.
const MaxHeadroom = 99

// fitReason returns why a workload does not fit a cell, or "" when it does.
//
// The check is against the cell's sums, because that is what the agent
// reports: committed plus requested must not exceed allocatable less the
// headroom, on every dimension the request names. Passing it is necessary for
// the scheduler to place every replica and not sufficient, since the free
// capacity may be spread over nodes that are each too small for one replica.
// Failing it is conclusive: no arrangement of the replicas fits.
//
// A dimension the request leaves at zero is not consulted, so a memory-only
// request is not refused by a cell that reports no allocatable CPU.
func fitReason(r Resources, e capacity.Entry, headroom int) string {
	dims := []struct {
		name                  string
		per, alloc, committed int64
		format                func(int64) string
	}{
		{"cpu", r.CPUMilli, e.CPUMilliAllocatable, e.CPUMilliCommitted, formatMilli},
		{"memory", r.MemoryBytes, e.MemoryBytesAllocatable, e.MemoryBytesCommitted, formatBytes},
	}

	for _, d := range dims {
		if d.per == 0 {
			continue
		}
		usable := d.alloc - reserve(d.alloc, headroom)
		free := max(usable-d.committed, 0)

		// per*replicas is compared without being computed when it would
		// overflow: a product past int64 fits nowhere.
		need, overflow := multiply(d.per, r.Replicas)
		if !overflow && need <= free {
			continue
		}

		needText := d.format(d.per)
		if r.Replicas != 1 {
			needText = fmt.Sprintf("%d x %s", r.Replicas, needText)
			if !overflow {
				needText += " = " + d.format(need)
			}
		}
		of := d.format(d.alloc) + " allocatable"
		if headroom > 0 {
			of += fmt.Sprintf(" less %d%% headroom", headroom)
		}
		return fmt.Sprintf("%s does not fit: needs %s, %s free of %s", d.name, needText, d.format(free), of)
	}
	return ""
}

// reserve is headroom percent of alloc, rounded down, without overflowing.
func reserve(alloc int64, headroom int) int64 {
	h := int64(headroom)
	return alloc/100*h + alloc%100*h/100
}

// multiply returns a*b and whether it overflowed. Both are non-negative.
func multiply(a, b int64) (int64, bool) {
	if a != 0 && b > math.MaxInt64/a {
		return 0, true
	}
	return a * b, false
}

// formatMilli always prints millicores. A Quantity would print 3000m as 3, and a
// reason comparing 3001m against 3 reads as a units mistake.
func formatMilli(v int64) string {
	return fmt.Sprintf("%dm", v)
}

func formatBytes(v int64) string {
	return resource.NewQuantity(v, resource.BinarySI).String()
}
