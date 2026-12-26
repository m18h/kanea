package main

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/m18h/kanea/internal/provision"
	"github.com/m18h/kanea/internal/runtime"
)

// The rest of §5.2.11's cgroup layout (PRD v1.136): kanead's half and
// doctor's.
//
// v1.135 applied the ceiling and recorded what was still applied by nothing.
// This is that list. Two of its lines are kanead's, because they sit on a
// cgroup systemd does not manage or on processes it did not start: the swap
// limit on the workload cgroup, and the OOM score of allocs created before
// the spec carried one. The others are unit lines `kanea init` writes, and a
// node installed by an older release has none of them until init is run
// again, so doctor reads the live values and says which are missing.

// applyWorkloadSwapLimit bars the workloads from swap at start.
//
// Never fatal, never silent, as the ceiling is. A kernel with no swap limit
// is only a finding on a node that has swap: with none there is nothing a
// workload could be pushed into.
func applyWorkloadSwapLimit(log *slog.Logger, apply func() (bool, error), swapTotal func() (uint64, error)) {
	changed, err := apply()
	switch {
	case errors.Is(err, runtime.ErrNoSwapControl) && noSwap(swapTotal):
		log.Info("workloads cannot be barred from swap by this kernel, and this node has none to bar them from")
	case err != nil:
		log.Warn("workloads are not barred from swap: at the ceiling they are swapped out before anything is killed",
			"error", err)
	case changed:
		log.Info("workloads barred from swap")
	default:
		log.Info("workloads already barred from swap")
	}
}

// noSwap reports a node that certainly has no swap. An unreadable answer is
// not that one.
func noSwap(swapTotal func() (uint64, error)) bool {
	total, err := swapTotal()
	return err == nil && total == 0
}

// hostWorkloadSwapLimit bars the workload cgroup on this host from swap.
func hostWorkloadSwapLimit() (bool, error) {
	return runtime.ApplyWorkloadSwapLimit(runtime.DefaultCgroupRoot)
}

// hostSwapTotal reads this host's swap.
func hostSwapTotal() (uint64, error) { return runtime.SwapTotal(runtime.DefaultProcRoot) }

// rescoreWorkloads gives running allocs the OOM score new ones are created
// with. Quiet when there was nothing to move, which is every start but the
// first after an upgrade.
func rescoreWorkloads(log *slog.Logger, rescore func() (int, error)) {
	moved, err := rescore()
	if err != nil {
		log.Warn("not every alloc process could be given the default OOM score: a node out of memory may kill the host's own processes before those workloads",
			"moved", moved, "error", err)
		return
	}
	if moved > 0 {
		log.Info("alloc processes given the default OOM score", "processes", moved)
	}
}

// hostRescoreWorkloads rescores the allocs on this host.
func hostRescoreWorkloads() (int, error) {
	return runtime.RescoreWorkloads(runtime.DefaultCgroupRoot, runtime.DefaultProcRoot)
}

// The fixes doctor names. Two hands apply this layout, so there are two.
const (
	fixByInit = "`sudo kanea init` (idempotent) rewrites the units and has systemd apply them; " +
		"no daemon is restarted and running allocs are not touched"
	fixByRestart = "sudo systemctl restart kanead: it applies this at startup, and running allocs are not touched"
)

// buildCgroup is where the build daemon and its build steps run.
var buildCgroup = filepath.Join(runtime.ControlSlice, "kanea-buildkit.service")

// controlPlaneUnits are the units that carry provision.ControlPlaneCPUWeight.
// containerd.service is an adopted one (`--containerd external`), which gets
// the weight from Kanea's drop-in.
var controlPlaneUnits = []string{kaneadUnit, edgeUnit, "kanea-containerd.service", "containerd.service"}

// isolationProbe is what the three checks read. Each is a host read in
// doctor and a fixture in tests.
type isolationProbe struct {
	// swapBarred is runtime.SwapBarred for one cgroup.
	swapBarred func(cgroup string) (barred, present bool, err error)
	swapTotal  func() (uint64, error)
	// cpuWeight is a control-plane unit's live `cpu.weight`. present is
	// false for a unit that is not running on this node.
	cpuWeight func(unit string) (weight string, present bool, err error)
	// protected counts the processes under a cgroup that run at a
	// protected OOM score.
	protected func(cgroup string) (int, error)
}

// hostIsolationProbe reads this host.
func hostIsolationProbe() isolationProbe {
	return isolationProbe{
		swapBarred: func(cgroup string) (bool, bool, error) {
			return runtime.SwapBarred(runtime.DefaultCgroupRoot, cgroup)
		},
		swapTotal: hostSwapTotal,
		cpuWeight: func(unit string) (string, bool, error) {
			path := filepath.Join(runtime.DefaultCgroupRoot, runtime.ControlSlice, unit, "cpu.weight")
			raw, err := os.ReadFile(path) // #nosec G304: a cgroup interface file of a unit named above
			switch {
			case errors.Is(err, fs.ErrNotExist):
				return "", false, nil
			case err != nil:
				return "", false, err
			}
			return strings.TrimSpace(string(raw)), true, nil
		},
		protected: func(cgroup string) (int, error) {
			return runtime.ProtectedProcesses(runtime.DefaultCgroupRoot, runtime.DefaultProcRoot, cgroup)
		},
	}
}

// checkIsolation reports the three parts of §5.2.11's layout v1.136 applies.
//
// Doctor's alone and only where kanead's unit is installed, for the reason
// checkWorkloadCeiling gives. Every finding is a warning: the memory floor
// and the ceiling hold without any of these, and what each one names is the
// case it leaves open.
func checkIsolation(unitDir string, probe isolationProbe) []checkResult {
	if _, err := os.Stat(filepath.Join(unitDir, kaneadUnit)); err != nil {
		return nil
	}
	results := []checkResult{checkSwapLimit(probe)}
	if r := checkCPUPriority(probe); r != nil {
		results = append(results, *r)
	}
	return append(results, checkOOMOrder(probe))
}

// checkSwapLimit reports whether either slice can be swapped out.
func checkSwapLimit(probe isolationProbe) checkResult {
	const name = "swap limit"
	var open, fixes []string
	for _, slice := range []struct{ cgroup, what, fix string }{
		{runtime.ControlSlice, "the control plane (" + runtime.ControlSlice + ")", fixByInit},
		{runtime.WorkloadSlice, "the workloads", fixByRestart},
	} {
		barred, present, err := probe.swapBarred(slice.cgroup)
		switch {
		case errors.Is(err, runtime.ErrNoSwapControl) && noSwap(probe.swapTotal):
			return pass(name, "this node has no swap, and its kernel no swap limit to set")
		case errors.Is(err, runtime.ErrNoSwapControl):
			return warn(name, "this node has swap and its kernel offers no memory.swap.max: at its ceiling a workload is swapped out before it is killed",
				"a kernel with cgroup swap accounting, or a node without swap")
		case err != nil:
			return warn(name, "cannot be read: "+err.Error(), "")
		case !present, !barred:
			open = append(open, slice.what)
			fixes = append(fixes, slice.fix)
		}
	}
	if len(open) == 0 {
		return pass(name, "neither the control plane nor the workloads can be swapped out")
	}
	who := strings.Join(open, " and ")
	if noSwap(probe.swapTotal) {
		// Not a warning: nothing can be swapped out where there is no swap.
		// Said all the same, because the limit is for the day some is added.
		return pass(name, "this node has no swap; "+who+" would not be kept out of one that was added")
	}
	return warn(name, who+" can be swapped out: the floor and the ceiling count RAM, and swap is beside both",
		strings.Join(fixes, "; "))
}

// checkCPUPriority reports whether the control plane's daemons outweigh a
// build. nil when none of them is running here, which is another check's
// finding.
func checkCPUPriority(probe isolationProbe) *checkResult {
	const name = "cpu priority"
	var running, behind []string
	for _, unit := range controlPlaneUnits {
		weight, present, err := probe.cpuWeight(unit)
		if err != nil {
			r := warn(name, "cannot be read: "+err.Error(), "")
			return &r
		}
		if !present {
			continue
		}
		short := strings.TrimSuffix(unit, ".service")
		running = append(running, short)
		if weight != provision.ControlPlaneCPUWeight {
			behind = append(behind, fmt.Sprintf("%s at %s", short, weight))
		}
	}
	if len(running) == 0 {
		return nil
	}
	r := pass(name, fmt.Sprintf("%s run at CPU weight %s, a build at 100",
		joinAnd(running), provision.ControlPlaneCPUWeight))
	if len(behind) > 0 {
		r = warn(name, fmt.Sprintf("%s, not %s: a build competes with the control plane for CPU as an equal",
			joinAnd(behind), provision.ControlPlaneCPUWeight), fixByInit)
	}
	return &r
}

// checkOOMOrder reports whether a node out of memory would give up the right
// things first.
func checkOOMOrder(probe isolationProbe) checkResult {
	const name = "oom order"
	allocs, err := probe.protected(runtime.WorkloadSlice)
	if err != nil {
		return warn(name, "cannot be read: "+err.Error(), "")
	}
	builds, err := probe.protected(buildCgroup)
	if err != nil {
		return warn(name, "cannot be read: "+err.Error(), "")
	}
	var details, fixes []string
	if allocs > 0 {
		run := "processes run"
		if allocs == 1 {
			run = "process runs"
		}
		details = append(details, strconv.Itoa(allocs)+" alloc "+run+
			" at a protected OOM score, so a node out of memory kills the host's own processes before them")
		fixes = append(fixes, fixByRestart)
	}
	if builds > 0 {
		details = append(details, "the build daemon runs at a protected OOM score, so a node out of memory kills workloads before a runaway build")
		fixes = append(fixes, "`sudo kanea init` writes the unit's new score and `sudo systemctl restart kanea-buildkit` "+
			"applies it: restart when no build is running, because it stops one in progress")
	}
	if len(details) == 0 {
		return pass(name, "a node out of memory gives up builds first, then workloads, and the control plane last")
	}
	return warn(name, strings.Join(details, "; "), strings.Join(fixes, "; "))
}

// joinAnd joins names as prose: "a", "a and b", "a, b and c".
func joinAnd(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}
