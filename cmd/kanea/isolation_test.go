package main

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/m18h/kanea/internal/provision"
	"github.com/m18h/kanea/internal/runtime"
)

// nodeProbe is a node as doctor reads it. The zero value is one installed
// by a release before v1.136 and upgraded: kanead has applied its half, and
// no unit line has been written.
type nodeProbe struct {
	swap      uint64
	noControl bool
	// sliceBarred and workloadsBarred are each cgroup's memory.swap.max == 0.
	sliceBarred, workloadsBarred bool
	// weights maps a running unit to its cpu.weight.
	weights map[string]string
	// allocs and builds are the protected processes under each.
	allocs, builds int
}

func (n nodeProbe) probe() isolationProbe {
	return isolationProbe{
		swapBarred: func(cgroup string) (bool, bool, error) {
			if n.noControl {
				return false, true, runtime.ErrNoSwapControl
			}
			if cgroup == runtime.ControlSlice {
				return n.sliceBarred, true, nil
			}
			return n.workloadsBarred, true, nil
		},
		swapTotal: func() (uint64, error) { return n.swap, nil },
		cpuWeight: func(unit string) (string, bool, error) {
			weight, running := n.weights[unit]
			return weight, running, nil
		},
		protected: func(cgroup string) (int, error) {
			if cgroup == runtime.WorkloadSlice {
				return n.allocs, nil
			}
			return n.builds, nil
		},
	}
}

func TestCheckSwapLimit(t *testing.T) {
	const swap = 2 * testGiB
	cases := []struct {
		name     string
		node     nodeProbe
		warn     bool
		detail   string
		fixNames []string
	}{
		{"both barred", nodeProbe{swap: swap, sliceBarred: true, workloadsBarred: true}, false,
			"neither the control plane nor the workloads", nil},
		// An upgraded node: kanead barred the workloads when it restarted, and
		// the slice unit is still the old one.
		{"the slice unit predates the limit", nodeProbe{swap: swap, workloadsBarred: true}, true,
			"the control plane (kanea.slice) can be swapped out", []string{"kanea init"}},
		{"kanead has not applied its half", nodeProbe{swap: swap, sliceBarred: true}, true,
			"the workloads can be swapped out", []string{"restart kanead"}},
		{"neither", nodeProbe{swap: swap}, true,
			"the control plane (kanea.slice) and the workloads can be swapped out",
			[]string{"kanea init", "restart kanead"}},
		// A measured zero, not an absence: nothing can be swapped out, so it
		// is not a warning, and it still says the limit is missing.
		{"no swap on the node and no limit", nodeProbe{workloadsBarred: true}, false,
			"this node has no swap; the control plane (kanea.slice) would not be kept out", nil},
		{"a kernel with no control and no swap", nodeProbe{noControl: true}, false,
			"no swap, and its kernel no swap limit", nil},
		// The one that cannot be enforced is said, never dropped (rule 4).
		{"a kernel with no control and swap", nodeProbe{noControl: true, swap: swap}, true,
			"offers no memory.swap.max", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := checkSwapLimit(tc.node.probe())
			if !r.OK {
				t.Error("a swap finding failed the node; the floor and the ceiling hold without it")
			}
			if r.Warn != tc.warn {
				t.Errorf("Warn = %v, want %v (%s)", r.Warn, tc.warn, r.Detail)
			}
			if !strings.Contains(r.Detail, tc.detail) {
				t.Errorf("detail %q does not say %q", r.Detail, tc.detail)
			}
			for _, fix := range tc.fixNames {
				if !strings.Contains(r.Fix, fix) {
					t.Errorf("fix %q does not name %q", r.Fix, fix)
				}
			}
		})
	}
}

func TestCheckCPUPriority(t *testing.T) {
	weight := provision.ControlPlaneCPUWeight
	cases := []struct {
		name    string
		weights map[string]string
		absent  bool
		warn    bool
		detail  string
	}{
		{"every daemon carries it", map[string]string{
			kaneadUnit: weight, edgeUnit: weight, "kanea-containerd.service": weight,
		}, false, false, "kanead, kanea-edge and kanea-containerd run at CPU weight 10000"},
		{"units from before v1.136", map[string]string{
			kaneadUnit: "100", edgeUnit: "100", "kanea-containerd.service": "100",
		}, false, true, "kanead at 100, kanea-edge at 100 and kanea-containerd at 100, not 10000"},
		// Only the one that is behind is named.
		{"one unit edited by hand", map[string]string{
			kaneadUnit: weight, edgeUnit: "100", "kanea-containerd.service": weight,
		}, false, true, "kanea-edge at 100, not 10000"},
		// An adopted containerd is the distribution's unit under Kanea's drop-in.
		{"an adopted containerd", map[string]string{
			kaneadUnit: weight, edgeUnit: weight, "containerd.service": "100",
		}, false, true, "containerd at 100, not 10000"},
		// Nothing running is not "nothing is behind", and not this check's to say.
		{"no daemon is running", nil, true, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := checkCPUPriority(nodeProbe{weights: tc.weights}.probe())
			if tc.absent {
				if r != nil {
					t.Fatalf("reported %q with no daemon to read", r.Detail)
				}
				return
			}
			if r == nil {
				t.Fatal("no result")
			}
			if !r.OK || r.Warn != tc.warn {
				t.Errorf("OK, Warn = %v, %v; want true, %v (%s)", r.OK, r.Warn, tc.warn, r.Detail)
			}
			if !strings.Contains(r.Detail, tc.detail) {
				t.Errorf("detail %q does not say %q", r.Detail, tc.detail)
			}
			if tc.warn && !strings.Contains(r.Fix, "kanea init") {
				t.Errorf("fix %q does not name the command that rewrites the units", r.Fix)
			}
		})
	}
}

func TestCheckOOMOrder(t *testing.T) {
	cases := []struct {
		name   string
		node   nodeProbe
		warn   bool
		detail []string
		fix    []string
	}{
		{"the order holds", nodeProbe{}, false, []string{"builds first, then workloads, and the control plane last"}, nil},
		{"allocs still at the shim's score", nodeProbe{allocs: 267}, true,
			[]string{"267 alloc processes run at a protected OOM score"}, []string{"restart kanead"}},
		{"one process", nodeProbe{allocs: 1}, true, []string{"1 alloc process runs at"}, nil},
		// The daemon keeps the score it started with until it is restarted.
		{"a build daemon started before v1.136", nodeProbe{builds: 3}, true,
			[]string{"the build daemon runs at a protected OOM score"}, []string{"kanea init", "restart kanea-buildkit"}},
		{"both", nodeProbe{allocs: 2, builds: 3}, true,
			[]string{"2 alloc processes run", "the build daemon runs"}, []string{"restart kanead", "restart kanea-buildkit"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := checkOOMOrder(tc.node.probe())
			if !r.OK || r.Warn != tc.warn {
				t.Errorf("OK, Warn = %v, %v; want true, %v (%s)", r.OK, r.Warn, tc.warn, r.Detail)
			}
			for _, want := range tc.detail {
				if !strings.Contains(r.Detail, want) {
					t.Errorf("detail %q does not say %q", r.Detail, want)
				}
			}
			for _, want := range tc.fix {
				if !strings.Contains(r.Fix, want) {
					t.Errorf("fix %q does not name %q", r.Fix, want)
				}
			}
			if strings.Contains(r.Detail, "\n") || strings.Contains(r.Fix, "\n") {
				t.Error("a doctor line carries a newline, which breaks its indentation")
			}
		})
	}
}

// A probe that cannot read is a finding about the probe, never a clean line.
func TestAnIsolationCheckThatCannotReadSaysSo(t *testing.T) {
	broken := errors.New("permission denied")
	probe := isolationProbe{
		swapBarred: func(string) (bool, bool, error) { return false, false, broken },
		swapTotal:  func() (uint64, error) { return 0, broken },
		cpuWeight:  func(string) (string, bool, error) { return "", false, broken },
		protected:  func(string) (int, error) { return 0, broken },
	}
	results := []checkResult{checkSwapLimit(probe), *checkCPUPriority(probe), checkOOMOrder(probe)}
	for _, r := range results {
		if !r.Warn || !strings.Contains(r.Detail, "permission denied") {
			t.Errorf("%s: Warn = %v, detail %q; want a warning that carries the error", r.Name, r.Warn, r.Detail)
		}
	}
}

func TestCheckIsolationIsSilentWithoutKaneadsUnit(t *testing.T) {
	if got := checkIsolation(unitDirWith(t, false), nodeProbe{}.probe()); got != nil {
		t.Errorf("reported %d lines on a machine with no kanead unit", len(got))
	}
	got := checkIsolation(unitDirWith(t, true), nodeProbe{
		weights: map[string]string{kaneadUnit: provision.ControlPlaneCPUWeight},
	}.probe())
	var names []string
	for _, r := range got {
		names = append(names, r.Name)
	}
	if strings.Join(names, ",") != "swap limit,cpu priority,oom order" {
		t.Errorf("lines = %v", names)
	}
}

func TestApplyWorkloadSwapLimitAtStart(t *testing.T) {
	cases := []struct {
		name    string
		changed bool
		err     error
		swap    uint64
		level   string
		says    string
	}{
		{"applied", true, nil, 0, "INFO", "workloads barred from swap"},
		{"already there", false, nil, 0, "INFO", "already barred"},
		// Not enforceable and it matters: a warning that says what it costs.
		{"no control on a node with swap", false, runtime.ErrNoSwapControl, 2 * testGiB, "WARN", "swapped out before anything is killed"},
		// Not enforceable and nothing to enforce it against.
		{"no control and no swap", false, runtime.ErrNoSwapControl, 0, "INFO", "has none to bar them from"},
		{"a write that failed", false, errors.New("read-only file system"), 0, "WARN", "not barred from swap"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			log := slog.New(slog.NewTextHandler(&buf, nil))
			applyWorkloadSwapLimit(log,
				func() (bool, error) { return tc.changed, tc.err },
				func() (uint64, error) { return tc.swap, nil })
			line := buf.String()
			if !strings.Contains(line, "level="+tc.level) || !strings.Contains(line, tc.says) {
				t.Errorf("logged %q; want level %s saying %q", line, tc.level, tc.says)
			}
		})
	}
}

func TestRescoreWorkloadsAtStart(t *testing.T) {
	logged := func(moved int, err error) string {
		var buf bytes.Buffer
		rescoreWorkloads(slog.New(slog.NewTextHandler(&buf, nil)), func() (int, error) { return moved, err })
		return buf.String()
	}
	if line := logged(267, nil); !strings.Contains(line, "level=INFO") || !strings.Contains(line, "processes=267") {
		t.Errorf("a pass that moved 267 logged %q", line)
	}
	// Every start but the first after an upgrade: steady state says nothing.
	if line := logged(0, nil); line != "" {
		t.Errorf("a pass with nothing to move logged %q", line)
	}
	if line := logged(3, errors.New("permission denied")); !strings.Contains(line, "level=WARN") ||
		!strings.Contains(line, "permission denied") {
		t.Errorf("a pass that failed logged %q", line)
	}
}

// A re-run of init is how a node picks up new unit lines, so it must keep
// the one line an operator is told to edit.
func TestInstalledReserve(t *testing.T) {
	dir := t.TempDir()
	if got := installedReserve(dir); got != "" {
		t.Errorf("a fresh node has a reserve of %q to keep", got)
	}
	if err := writeUnits(newOut(), unitOptions{dir: dir, reserve: "768M", binary: "/usr/local/bin/kanea"}); err != nil {
		t.Fatal(err)
	}
	if got := installedReserve(dir); got != "768M" {
		t.Errorf("installedReserve = %q, want 768M", got)
	}
	// A slice someone emptied has nothing to keep, and init falls back to
	// its flag.
	if err := os.WriteFile(filepath.Join(dir, "kanea.slice"), []byte("[Slice]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := installedReserve(dir); got != "" {
		t.Errorf("installedReserve = %q from a slice with no MemoryMin", got)
	}
}

// The unit lines v1.136 adds, and the one it must never add: a weight on the
// slice is a weight on every build.
func TestUnitsCarryTheIsolationLayout(t *testing.T) {
	dir := t.TempDir()
	if err := writeUnits(newOut(), unitOptions{dir: dir, reserve: "256M", binary: "/usr/local/bin/kanea"}); err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		t.Helper()
		body, err := os.ReadFile(filepath.Join(dir, name)) // #nosec G304; a test path
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	directive := func(body, key string) bool {
		for _, line := range strings.Split(body, "\n") {
			if strings.HasPrefix(line, key) {
				return true
			}
		}
		return false
	}
	slice := read("kanea.slice")
	if !directive(slice, "MemorySwapMax=0") {
		t.Errorf("kanea.slice does not bar the control plane from swap:\n%s", slice)
	}
	if directive(slice, "CPUWeight=") {
		t.Errorf("kanea.slice carries a CPU weight, which every build in it inherits:\n%s", slice)
	}
	for _, unit := range []string{"kanead.service", "kanea-edge.service"} {
		if !directive(read(unit), "CPUWeight="+provision.ControlPlaneCPUWeight) {
			t.Errorf("%s does not carry the control plane's CPU weight", unit)
		}
	}
	// systemd does not manage the cgroup allocs are in: a limit on this unit
	// would land on a cgroup no alloc is in and read as applied.
	for _, key := range []string{"MemoryMax=", "MemorySwapMax=", "CPUWeight="} {
		if directive(read("kanea-workloads.slice"), key) {
			t.Errorf("kanea-workloads.slice sets %s on a cgroup no alloc is in", key)
		}
	}
}
