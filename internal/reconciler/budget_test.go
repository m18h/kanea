package reconciler_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/m18h/kanea/internal/reconciler"
	"github.com/m18h/kanea/internal/runtime"
)

const (
	mib = int64(1) << 20
	gib = int64(1) << 30
)

// nodeBudget is an 8 GiB node with a 512 MiB reserve: 7.5 GiB for workloads.
func nodeBudget() reconciler.MemoryBudget {
	return reconciler.MemoryBudget{
		Known: true, Budget: uint64(8*gib - 512*mib), Total: uint64(8 * gib), Reserve: uint64(512 * mib),
	}
}

func limited(service string, count int, memory int64) reconciler.Desired {
	return reconciler.Desired{
		Project: "shop", Service: service, Count: count, Image: "web:v1",
		Resources: runtime.Resources{MemoryBytes: memory},
	}
}

func TestMemoryBudgetFrom(t *testing.T) {
	reading := runtime.WorkloadCeiling{
		Total: uint64(8 * gib), Reserve: uint64(512 * mib), Want: uint64(8*gib - 512*mib),
	}
	tests := []struct {
		name string
		read func() (runtime.WorkloadCeiling, error)
		want reconciler.MemoryBudget
	}{
		{
			name: "a reading is the budget, and the budget is the ceiling's own arithmetic",
			read: func() (runtime.WorkloadCeiling, error) { return reading, nil },
			want: nodeBudget(),
		},
		{
			// The reading that came with the error is not used: a total with
			// no reserve is half an answer. And the reason is not the error's
			// text: the budget is served to every authenticated caller, and a
			// read error names paths on the node.
			name: "an error is unknown, and its text stays on the node",
			read: func() (runtime.WorkloadCeiling, error) {
				return runtime.WorkloadCeiling{Total: uint64(8 * gib)}, errors.New("read /sys/fs/cgroup/kanea.slice/memory.min: no such file")
			},
			want: reconciler.MemoryBudget{Reason: "the node's memory could not be read; the daemon's log has the cause"},
		},
		{
			name: "no reader is unknown",
			want: reconciler.MemoryBudget{Reason: "this daemon does not read the node's memory"},
		},
		{
			name: "a reading of zero is unknown, never a budget of zero",
			read: func() (runtime.WorkloadCeiling, error) { return runtime.WorkloadCeiling{}, nil },
			want: reconciler.MemoryBudget{Reason: "the node reported no memory for workloads"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := reconciler.MemoryBudgetFrom(tc.read); got != tc.want {
				t.Errorf("budget = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestMemoryBudgetCheck(t *testing.T) {
	budget := nodeBudget()
	atBudget := int64(budget.Budget) // #nosec G115: a test constant
	stored := func(memory int64) *reconciler.Desired {
		d := limited("web", 1, memory)
		return &d
	}
	tests := []struct {
		name    string
		budget  reconciler.MemoryBudget
		limit   int64
		have    *reconciler.Desired
		refused bool
	}{
		{name: "a limit at the budget can be reached", budget: budget, limit: atBudget},
		{name: "one byte over cannot", budget: budget, limit: atBudget + 1, refused: true},
		{name: "no limit is bounded by the budget", budget: budget, limit: 0},
		{
			name:   "an unknown budget refuses nothing",
			budget: reconciler.MemoryBudget{Reason: "no meminfo"}, limit: 64 * gib,
		},
		{
			// The zero value is unknown too: a client that decoded nothing
			// must not refuse everything.
			name: "the zero budget refuses nothing", limit: 64 * gib,
		},
		{
			name:   "a stored record with the same limit is left alone",
			budget: budget, limit: 16 * gib, have: stored(16 * gib),
		},
		{
			name:   "lowering a stored over-budget limit is allowed",
			budget: budget, limit: 12 * gib, have: stored(16 * gib),
		},
		{
			name:   "raising a stored over-budget limit is refused",
			budget: budget, limit: 16 * gib, have: stored(12 * gib), refused: true,
		},
		{
			name:   "a stored record with a smaller limit does not excuse a new one",
			budget: budget, limit: 16 * gib, have: stored(gib), refused: true,
		},
		{
			name:   "a stored record with no limit does not excuse one",
			budget: budget, limit: 16 * gib, have: stored(0), refused: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.budget.Check(limited("web", 1, tc.limit), tc.have)
			if (err != nil) != tc.refused {
				t.Fatalf("Check = %v, want refused = %v", err, tc.refused)
			}
		})
	}
}

// An init step is its own container under the same ceiling, so its limit is
// checked like the task's, by the step's name against the stored step's.
func TestMemoryBudgetCheckCoversInitSteps(t *testing.T) {
	withStep := func(name string, memory int64) reconciler.Desired {
		d := limited("web", 1, 0)
		d.Init = []reconciler.InitContainer{{
			Name: name, Image: "web:v1", Resources: runtime.Resources{MemoryBytes: memory},
		}}
		return d
	}
	stored := withStep("migrate", 16*gib)
	tests := []struct {
		name    string
		want    reconciler.Desired
		have    *reconciler.Desired
		refused bool
	}{
		{"a step within the budget", withStep("migrate", 2*gib), nil, false},
		{"a step with no limit", withStep("migrate", 0), nil, false},
		{"a step above the budget", withStep("migrate", 16*gib), nil, true},
		{"the stored step already declares as much", withStep("migrate", 16*gib), &stored, false},
		{"another step's stored limit does not cover this one", withStep("seed", 16*gib), &stored, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := nodeBudget().Check(tc.want, tc.have)
			if (err != nil) != tc.refused {
				t.Fatalf("Check = %v, want refused=%v", err, tc.refused)
			}
			if err != nil && !strings.Contains(err.Error(), `init step "`+tc.want.Init[0].Name+`"`) {
				t.Errorf("the refusal does not name the step: %v", err)
			}
			if got := reconciler.DeclaresMemoryLimit(tc.want); got != (tc.want.Init[0].Resources.MemoryBytes > 0) {
				t.Errorf("DeclaresMemoryLimit = %v for a step limit of %d", got, tc.want.Init[0].Resources.MemoryBytes)
			}
		})
	}
}

// The wording is the contract: it is what a person reads at `kanea plan`, in
// the pipeline's log and in an agent's transcript.
func TestMemoryBudgetCheckSaysWhyAndWhatToDo(t *testing.T) {
	err := nodeBudget().Check(limited("web", 1, 16*gib), nil)
	const want = "service shop/web declares a memory limit of 16.0GiB, and this node's workload " +
		"budget is 7.5GiB (its 8.0GiB less the 512.0MiB reserve): the limit could never be reached, " +
		"so it is refused rather than accepted and not enforced. Lower resources.memory, or omit it: " +
		"an alloc with no limit is bounded by the budget"
	if err == nil || err.Error() != want {
		t.Errorf("error = %v\n want  %s", err, want)
	}
}

func TestMemoryBudgetCheckApplyUsesTheStoredRecordOfTheSameService(t *testing.T) {
	budget := nodeBudget()
	current := []reconciler.Desired{limited("legacy", 1, 16*gib), limited("web", 1, gib)}

	if err := budget.CheckApply(current, []reconciler.Desired{limited("legacy", 2, 16*gib)}); err != nil {
		t.Errorf("an apply that keeps a stored limit was refused: %v", err)
	}
	// Another service's stored limit excuses nothing.
	if err := budget.CheckApply(current, []reconciler.Desired{limited("web", 1, 16*gib)}); err == nil {
		t.Error("a raised limit was admitted because a different service already had one")
	}
	other := limited("legacy", 1, 16*gib)
	other.Project = "lab"
	if err := budget.CheckApply(current, []reconciler.Desired{other}); err == nil {
		t.Error("a new service was admitted on the strength of another project's record")
	}
}

func TestServicesAfter(t *testing.T) {
	other := limited("db", 1, gib)
	other.Project = "data"
	current := []reconciler.Desired{limited("web", 2, gib), limited("legacy", 1, gib), other}
	desired := []reconciler.Desired{limited("web", 3, 2*gib), limited("api", 1, 0)}

	tests := []struct {
		name  string
		prune []string
		want  []reconciler.Desired
	}{
		{
			name: "an apply replaces what it names and leaves the rest",
			want: []reconciler.Desired{limited("legacy", 1, gib), other, limited("web", 3, 2*gib), limited("api", 1, 0)},
		},
		{
			name:  "a prune removes the undeclared services of its projects only",
			prune: []string{"shop"},
			want:  []reconciler.Desired{other, limited("web", 3, 2*gib), limited("api", 1, 0)},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := reconciler.ServicesAfter(current, desired, tc.prune)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("after = %+v\n want  %+v", got, tc.want)
			}
		})
	}
}

func TestMemoryBudgetRender(t *testing.T) {
	const header = "Memory budget: 7.5GiB for workloads (the node's 8.0GiB less the 512.0MiB reserve)."
	tests := []struct {
		name     string
		budget   reconciler.MemoryBudget
		services []reconciler.Desired
		want     []string
	}{
		{
			name:     "within the budget",
			budget:   nodeBudget(),
			services: []reconciler.Desired{limited("web", 2, 256*mib), limited("api", 3, 0)},
			want: []string{header,
				"Declared limits after this apply: 512.0MiB across 2 allocs, within the budget; " +
					"3 allocs declare no limit."},
		},
		{
			name:     "exactly the budget is within it",
			budget:   nodeBudget(),
			services: []reconciler.Desired{limited("web", 1, 8*gib-512*mib)},
			want: []string{header,
				"Declared limits after this apply: 7.5GiB across 1 alloc, within the budget."},
		},
		{
			// Reported, explained, and not refused.
			name:     "above the budget",
			budget:   nodeBudget(),
			services: []reconciler.Desired{limited("web", 3, 4*gib), limited("api", 2, 4*gib)},
			want: []string{header,
				"Declared limits after this apply: 20.0GiB across 5 allocs, 2.7 times the budget.",
				"Limits are caps, not reservations: together the allocs are held to the budget " +
					"by the workload ceiling."},
		},
		{
			name:     "above the budget, with allocs that declare nothing",
			budget:   nodeBudget(),
			services: []reconciler.Desired{limited("web", 2, 6*gib), limited("api", 1, 0)},
			want: []string{header,
				"Declared limits after this apply: 12.0GiB across 2 allocs, 1.6 times the budget; " +
					"1 alloc declares no limit.",
				"Limits are caps, not reservations: together the allocs are held to the budget " +
					"by the workload ceiling."},
		},
		{
			name:     "the singular forms",
			budget:   nodeBudget(),
			services: []reconciler.Desired{limited("web", 1, 256*mib), limited("api", 1, 0)},
			want: []string{header,
				"Declared limits after this apply: 256.0MiB across 1 alloc, within the budget; " +
					"1 alloc declares no limit."},
		},
		{
			name:     "no alloc declares a limit",
			budget:   nodeBudget(),
			services: []reconciler.Desired{limited("web", 2, 0), limited("api", 1, 0)},
			want:     []string{header, "Declared limits after this apply: none; 3 allocs declare no limit."},
		},
		{
			name:   "no allocs at all",
			budget: nodeBudget(),
			want:   []string{header, "Declared limits after this apply: none."},
		},
		{
			// A stopped service holds no memory and counts for nothing.
			name:     "a service scaled to zero has no allocs",
			budget:   nodeBudget(),
			services: []reconciler.Desired{limited("web", 0, 64*gib), limited("api", 0, 0), limited("db", 1, gib)},
			want: []string{header,
				"Declared limits after this apply: 1.0GiB across 1 alloc, within the budget."},
		},
		{
			name:     "an unknown budget says so and counts nothing against it",
			budget:   reconciler.MemoryBudget{Reason: "read the reserve: no such file"},
			services: []reconciler.Desired{limited("web", 2, 64*gib)},
			want: []string{"Memory budget: unknown on this node (read the reserve: no such file); " +
				"no limit is checked against it."},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.budget.Render(tc.services)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("block =\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
}
