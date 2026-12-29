package reconciler

import (
	"fmt"

	"github.com/m18h/kanea/internal/runtime"
)

// Memory admission (PRD §5.2.11).
//
// The workload budget is the node's RAM less the control plane's reserve: the
// `memory.max` of the cgroup every alloc lives under. A declared limit is a
// cap, not a reservation, so the sum of the declared limits may exceed the
// budget and is never refused: the ceiling holds the allocs to it together.
// What is refused is a single alloc whose own limit is above the budget. The
// parent's ceiling binds first, so that limit could never be reached, and a
// control that cannot be enforced is refused rather than accepted and dropped.
//
// It lives here, beside Changes, for the same reason Changes does: the API
// refuses with it, and `kanea plan` and MCP's plan_spec pre-check and render
// with it, and three implementations of one sentence drift. internal/mcp does
// not import internal/api, so this is the package all three can reach.

// MemoryBudget is a node's workload budget as the API serves it.
//
// Known false is "could not be worked out", which is never a budget of zero:
// nothing is checked against an unknown budget, and Reason says why.
type MemoryBudget struct {
	Known bool `json:"known"`
	// Budget is the total less the reserve, in bytes.
	Budget uint64 `json:"budget_bytes"`
	// Total is the node's RAM in bytes.
	Total uint64 `json:"total_bytes"`
	// Reserve is the control plane's floor in bytes.
	Reserve uint64 `json:"reserve_bytes"`
	// Reason is why the budget is unknown. Empty when it is known.
	Reason string `json:"reason,omitempty"`
}

// MemoryBudgetFrom turns a reading of the workload ceiling into the budget.
// The arithmetic is the ceiling's own (`Want`), so the budget a limit is
// checked against is the number the kernel is given.
//
// A nil reader is a daemon that was built without one, and a reading of zero
// is no reading: both are unknown.
func MemoryBudgetFrom(read func() (runtime.WorkloadCeiling, error)) MemoryBudget {
	if read == nil {
		return MemoryBudget{Reason: "this daemon does not read the node's memory"}
	}
	c, err := read()
	if err != nil {
		// Not the error's own text: this is served to every authenticated
		// caller, and a read error names paths on the node. The daemon that
		// has the error logs it.
		return MemoryBudget{Reason: "the node's memory could not be read; the daemon's log has the cause"}
	}
	if c.Want == 0 {
		return MemoryBudget{Reason: "the node reported no memory for workloads"}
	}
	return MemoryBudget{Known: true, Budget: c.Want, Total: c.Total, Reserve: c.Reserve}
}

// Check refuses a service whose declared per-alloc memory limit is above the
// budget. have is the stored record of the same service, nil when there is
// none.
//
// A stored record that already declares a limit at least as large is not
// refused: this apply neither introduces the over-budget limit nor raises it,
// and an upgrade must never break a deploy that worked.
//
// An init step is checked the same way (v1.138): it runs as its own container
// under the same ceiling, so its limit is as unreachable as the task's.
func (b MemoryBudget) Check(want Desired, have *Desired) error {
	if !b.Known {
		return nil
	}
	var stored int64
	if have != nil {
		stored = have.Resources.MemoryBytes
	}
	if limit, over := b.over(want.Resources.MemoryBytes, stored); over {
		return fmt.Errorf("service %s/%s declares a memory limit of %s, and this node's workload "+
			"budget is %s (its %s less the %s reserve): the limit could never be reached, so it is "+
			"refused rather than accepted and not enforced. Lower resources.memory, or omit it: an "+
			"alloc with no limit is bounded by the budget",
			want.Project, want.Service, FormatBytes(limit),
			FormatBytes(b.Budget), FormatBytes(b.Total), FormatBytes(b.Reserve))
	}
	for _, step := range want.Init {
		if limit, over := b.over(step.Resources.MemoryBytes, storedInitLimit(have, step.Name)); over {
			return fmt.Errorf("init step %q of service %s/%s declares a memory limit of %s, and this "+
				"node's workload budget is %s (its %s less the %s reserve): the limit could never be "+
				"reached, so it is refused rather than accepted and not enforced. Lower the step's "+
				"resources.memory, or omit it: a step with no limit is bounded by the budget",
				step.Name, want.Project, want.Service, FormatBytes(limit),
				FormatBytes(b.Budget), FormatBytes(b.Total), FormatBytes(b.Reserve))
		}
	}
	return nil
}

// over reports whether a declared limit is above the budget and is not one the
// stored record already carried, and returns that limit in bytes.
func (b MemoryBudget) over(limit, stored int64) (uint64, bool) {
	if limit <= 0 || stored >= limit {
		return 0, false
	}
	declared := uint64(limit)
	return declared, declared > b.Budget
}

// storedInitLimit is the limit the stored record declares for the step of the
// same name, zero when there is no such record or step.
func storedInitLimit(have *Desired, step string) int64 {
	if have == nil {
		return 0
	}
	for _, s := range have.Init {
		if s.Name == step {
			return s.Resources.MemoryBytes
		}
	}
	return 0
}

// DeclaresMemoryLimit reports whether Check has anything to look at: the task
// or one of the init steps names a limit. Callers use it to leave the budget
// unread for an apply that declares none.
func DeclaresMemoryLimit(d Desired) bool {
	if d.Resources.MemoryBytes > 0 {
		return true
	}
	for _, step := range d.Init {
		if step.Resources.MemoryBytes > 0 {
			return true
		}
	}
	return false
}

// CheckApply is Check over a whole apply, for the callers that hold the stored
// listing rather than one record: `kanea plan` and MCP's plan_spec.
func (b MemoryBudget) CheckApply(current, desired []Desired) error {
	if !b.Known {
		return nil
	}
	stored := make(map[string]*Desired, len(current))
	for i := range current {
		stored[current[i].Project+"/"+current[i].Service] = &current[i]
	}
	for _, want := range desired {
		if err := b.Check(want, stored[want.Project+"/"+want.Service]); err != nil {
			return err
		}
	}
	return nil
}

// ServicesAfter is the declared state an apply would leave: the stored
// services, replaced by the ones the spec declares, less what a prune of
// pruneProjects would delete. The same rule as Changes and the API's prune.
func ServicesAfter(current, desired []Desired, pruneProjects []string) []Desired {
	scope := make(map[string]struct{}, len(pruneProjects))
	for _, p := range pruneProjects {
		scope[p] = struct{}{}
	}
	declared := make(map[string]struct{}, len(desired))
	for _, want := range desired {
		declared[want.Project+"/"+want.Service] = struct{}{}
	}
	out := make([]Desired, 0, len(current)+len(desired))
	for _, have := range current {
		if _, replaced := declared[have.Project+"/"+have.Service]; replaced {
			continue
		}
		if _, pruned := scope[have.Project]; pruned {
			continue
		}
		out = append(out, have)
	}
	return append(out, desired...)
}

// Render is the memory block of a plan: the budget, and what the services
// declare against it once the apply has landed. services is ServicesAfter's
// answer.
//
// A total above the budget is reported and not refused, and the block says
// why that is safe, because "2.7 times the budget" with nothing after it reads
// as a node about to fall over.
func (b MemoryBudget) Render(services []Desired) []string {
	if !b.Known {
		return []string{fmt.Sprintf(
			"Memory budget: unknown on this node (%s); no limit is checked against it.", b.Reason)}
	}
	var sum uint64
	var limited, unlimited int
	for _, svc := range services {
		if svc.Count <= 0 {
			continue
		}
		if svc.Resources.MemoryBytes <= 0 {
			unlimited += svc.Count
			continue
		}
		limited += svc.Count
		sum += uint64(svc.Resources.MemoryBytes) * uint64(svc.Count) // #nosec G115: both checked positive above
	}

	lines := []string{fmt.Sprintf(
		"Memory budget: %s for workloads (the node's %s less the %s reserve).",
		FormatBytes(b.Budget), FormatBytes(b.Total), FormatBytes(b.Reserve))}

	declared := "Declared limits after this apply: "
	over := sum > b.Budget
	switch {
	case limited == 0:
		declared += "none"
	case over:
		declared += fmt.Sprintf("%s across %s, %.1f times the budget",
			FormatBytes(sum), allocs(limited), float64(sum)/float64(b.Budget))
	default:
		declared += fmt.Sprintf("%s across %s, within the budget", FormatBytes(sum), allocs(limited))
	}
	if unlimited == 1 {
		declared += "; 1 alloc declares no limit"
	} else if unlimited > 1 {
		declared += fmt.Sprintf("; %d allocs declare no limit", unlimited)
	}
	lines = append(lines, declared+".")
	if over {
		lines = append(lines, "Limits are caps, not reservations: together the allocs "+
			"are held to the budget by the workload ceiling.")
	}
	return lines
}

func allocs(n int) string {
	if n == 1 {
		return "1 alloc"
	}
	return fmt.Sprintf("%d allocs", n)
}

// FormatBytes renders a byte count the way the CLI's tables do (cmd/kanea's
// formatBytes; a test there holds the two together). Duplicated rather than
// imported because the refusal is worded on the node and read in the CLI, and
// a command package cannot be imported from here.
func FormatBytes(n uint64) string {
	const unit = 1024.0
	v := float64(n)
	switch {
	case v < unit:
		return fmt.Sprintf("%.0fB", v)
	case v < unit*unit:
		return fmt.Sprintf("%.1fKiB", v/unit)
	case v < unit*unit*unit:
		return fmt.Sprintf("%.1fMiB", v/(unit*unit))
	default:
		return fmt.Sprintf("%.1fGiB", v/(unit*unit*unit))
	}
}
