package main

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/m18h/kanea/internal/runtime"
)

// The workload ceiling (PRD §5.2.11, v1.135): kanead's half and doctor's.
//
// §5.2.11 has specified it since v1.4, the slice unit init writes says kanead
// sets it at startup, and until v1.135 nothing did: the cgroup read `max` on
// every node. That is the bug class recurring rule 15 names, a dependency the
// daemon never wired, and it is pinned the same way: a test reads agent.go.

// applyWorkloadCeiling puts the ceiling in force at start.
//
// A ceiling that cannot be worked out or written is a warning that says what
// it leaves unbounded, and kanead starts regardless: a daemon run by hand on
// a machine with no kanea.slice has no reserve to subtract, and refusing to
// start there would protect nothing. It is never silent, and `kanea doctor`
// reports the same state from the same arithmetic.
func applyWorkloadCeiling(log *slog.Logger, apply func() (runtime.WorkloadCeiling, bool, error)) {
	c, changed, err := apply()
	if err != nil {
		log.Warn("the workload memory ceiling is not in force: allocs with no declared limit are bounded only by the node's memory",
			"error", err)
		return
	}
	msg := "workload memory ceiling already in force"
	if changed {
		msg = "workload memory ceiling applied"
	}
	log.Info(msg, "ceiling_bytes", c.Want, "total_bytes", c.Total, "reserve_bytes", c.Reserve)
}

// hostWorkloadCeiling applies the ceiling on this host's cgroup tree.
func hostWorkloadCeiling() (runtime.WorkloadCeiling, bool, error) {
	return runtime.ApplyWorkloadCeiling(runtime.DefaultCgroupRoot, runtime.DefaultProcRoot)
}

// checkWorkloadCeiling reports whether the ceiling is in force (v1.135).
//
// Doctor's alone, and only where kanead's unit is installed: nil without one,
// because a daemon run by hand is a dev topology and init's own checks run
// before any unit exists. read is runtime.ReadWorkloadCeiling on the host, so
// this line and kanead cannot disagree about what the ceiling should be.
//
// Every finding is a warning: the control plane's floor holds either way, and
// what is missing is the bound on workloads that declare no limit.
func checkWorkloadCeiling(unitDir string, read func() (runtime.WorkloadCeiling, error)) *checkResult {
	if _, err := os.Stat(filepath.Join(unitDir, kaneadUnit)); err != nil {
		return nil
	}
	const (
		name    = "workload ceiling"
		restart = "sudo systemctl restart kanead: it sets the ceiling at startup, and running allocs are not touched"
	)
	c, err := read()
	var r checkResult
	switch {
	case err != nil:
		r = warn(name, "cannot be worked out, so nothing bounds the allocs that declare no limit: "+err.Error(),
			"`sudo kanea init` (idempotent) writes "+runtime.ControlSlice+" with the reserve the ceiling is subtracted from")
	case c.InForce():
		r = pass(name, fmt.Sprintf("%s: the node's %s less the %s reserve",
			formatBytes(float64(c.Want)), formatBytes(float64(c.Total)), formatBytes(float64(c.Reserve))))
	case !c.Present:
		r = warn(name, "the workload cgroup does not exist yet, so the first alloc would start unbounded", restart)
	case c.Applied == 0:
		r = warn(name, fmt.Sprintf("memory.max is max, not %s: nothing bounds the allocs that declare no limit",
			formatBytes(float64(c.Want))), restart)
	default:
		r = warn(name, fmt.Sprintf("memory.max is %s, not %s (the node's %s less the %s reserve)",
			formatBytes(float64(c.Applied)), formatBytes(float64(c.Want)),
			formatBytes(float64(c.Total)), formatBytes(float64(c.Reserve))), restart)
	}
	return &r
}

// hostWorkloadCeilingState reads the ceiling on this host's cgroup tree.
func hostWorkloadCeilingState() (runtime.WorkloadCeiling, error) {
	return runtime.ReadWorkloadCeiling(runtime.DefaultCgroupRoot, runtime.DefaultProcRoot)
}
