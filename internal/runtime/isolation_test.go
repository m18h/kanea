package runtime

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// putFile writes one fixture file, creating its directory.
func putFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func heldSwapLimit(t *testing.T, cgroupRoot string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(cgroupRoot, WorkloadSlice, "memory.swap.max"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(raw))
}

func TestApplyWorkloadSwapLimit(t *testing.T) {
	cases := []struct {
		name    string
		held    string
		changed bool
	}{
		// The state every node was in before v1.136.
		{"an open cgroup is barred", "max\n", true},
		{"a partial limit is not a bar", "1073741824\n", true},
		{"a barred cgroup is not rewritten", "0\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cgroupRoot := t.TempDir()
			path := filepath.Join(cgroupRoot, WorkloadSlice, "memory.swap.max")
			putFile(t, path, tc.held)
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}

			changed, err := ApplyWorkloadSwapLimit(cgroupRoot)
			if err != nil {
				t.Fatalf("ApplyWorkloadSwapLimit: %v", err)
			}
			if changed != tc.changed {
				t.Errorf("changed = %v, want %v", changed, tc.changed)
			}
			if got := heldSwapLimit(t, cgroupRoot); got != "0" {
				t.Errorf("memory.swap.max holds %q, want 0", got)
			}
			// Steady state writes nothing (rule 10).
			after, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.changed && !after.ModTime().Equal(before.ModTime()) {
				t.Error("a cgroup that already held 0 was rewritten")
			}
		})
	}
}

// A kernel without swap accounting has no file to write. That is reported as
// what it is, so the caller can say whether it matters on this node, and the
// cgroup is still created: the ceiling needs it either way.
func TestASwapLimitTheKernelDoesNotOfferIsNamed(t *testing.T) {
	cgroupRoot := t.TempDir()
	changed, err := ApplyWorkloadSwapLimit(cgroupRoot)
	if !errors.Is(err, ErrNoSwapControl) {
		t.Fatalf("err = %v, want ErrNoSwapControl", err)
	}
	if changed {
		t.Error("reported a write with nothing to write to")
	}
	if _, err := os.Stat(filepath.Join(cgroupRoot, WorkloadSlice, "memory.swap.max")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a regular file was created where the kernel offers no control: %v", err)
	}
}

func TestSwapBarred(t *testing.T) {
	cgroupRoot := t.TempDir()
	putFile(t, filepath.Join(cgroupRoot, "barred.slice", "memory.swap.max"), "0\n")
	putFile(t, filepath.Join(cgroupRoot, "open.slice", "memory.swap.max"), "max\n")
	putFile(t, filepath.Join(cgroupRoot, "nocontrol.slice", "memory.max"), "max\n")

	cases := []struct {
		cgroup          string
		barred, present bool
		err             error
	}{
		{"barred.slice", true, true, nil},
		{"open.slice", false, true, nil},
		{"nocontrol.slice", false, true, ErrNoSwapControl},
		// No cgroup is no answer: not "open", and not an error.
		{"absent.slice", false, false, nil},
	}
	for _, tc := range cases {
		t.Run(tc.cgroup, func(t *testing.T) {
			barred, present, err := SwapBarred(cgroupRoot, tc.cgroup)
			if !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if barred != tc.barred || present != tc.present {
				t.Errorf("barred, present = %v, %v, want %v, %v", barred, present, tc.barred, tc.present)
			}
		})
	}
}

func TestSwapTotal(t *testing.T) {
	cases := []struct {
		name    string
		meminfo string
		want    uint64
		wantErr bool
	}{
		{"a node with swap", "MemTotal: 8388608 kB\nSwapTotal:       2097152 kB\n", 2 * gib, false},
		// Zero is a measurement, and the one that makes a missing swap
		// control harmless.
		{"a node with none", "MemTotal: 8388608 kB\nSwapTotal:             0 kB\n", 0, false},
		// Absence is not zero.
		{"a meminfo that does not say", "MemTotal: 8388608 kB\n", 0, true},
		{"a field that is not a number", "SwapTotal: lots kB\n", 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			procRoot := t.TempDir()
			putFile(t, filepath.Join(procRoot, "meminfo"), tc.meminfo)
			got, err := SwapTotal(procRoot)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("SwapTotal = %d, want %d", got, tc.want)
			}
		})
	}
}

// fakeProcs lays out alloc cgroups with their processes and each process's
// score. A pid mapped to "" is listed by its cgroup and gone from procfs: it
// exited between the two reads.
func fakeProcs(t *testing.T, allocs map[string]map[int]string) (cgroupRoot, procRoot string) {
	t.Helper()
	cgroupRoot, procRoot = t.TempDir(), t.TempDir()
	for cgroup, procs := range allocs {
		var listing strings.Builder
		for pid, score := range procs {
			listing.WriteString(strconv.Itoa(pid) + "\n")
			if score != "" {
				putFile(t, filepath.Join(procRoot, strconv.Itoa(pid), "oom_score_adj"), score+"\n")
			}
		}
		putFile(t, filepath.Join(cgroupRoot, cgroup, "cgroup.procs"), listing.String())
	}
	return cgroupRoot, procRoot
}

func scoreOf(t *testing.T, procRoot string, pid int) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "oom_score_adj"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(raw))
}

func TestRescoreWorkloads(t *testing.T) {
	cgroupRoot, procRoot := fakeProcs(t, map[string]map[int]string{
		// An alloc created before v1.136: every process at the shim's score.
		WorkloadSlice + "/web-0": {101: "-899", 102: "-899"},
		// One that raised a child's score itself, as browsers do. It keeps it.
		WorkloadSlice + "/render-0": {201: "-899", 202: "300"},
		// One created since: nothing to move.
		WorkloadSlice + "/api-0": {301: "0"},
		// A nested cgroup is still the workload's.
		WorkloadSlice + "/db-0/child": {401: "-899"},
		// A process that exited between the listing and the read.
		WorkloadSlice + "/job-0": {501: ""},
		// The control plane is not a workload, at any score.
		ControlSlice + "/kanead.service": {900: "-900"},
	})

	before, err := ProtectedProcesses(cgroupRoot, procRoot, WorkloadSlice)
	if err != nil {
		t.Fatalf("ProtectedProcesses: %v", err)
	}
	if before != 4 {
		t.Errorf("counted %d protected processes, want 4", before)
	}
	// Counting moves nothing: doctor counts.
	if got := scoreOf(t, procRoot, 101); got != "-899" {
		t.Errorf("counting changed pid 101's score to %s", got)
	}

	moved, err := RescoreWorkloads(cgroupRoot, procRoot)
	if err != nil {
		t.Fatalf("RescoreWorkloads: %v", err)
	}
	if moved != 4 {
		t.Errorf("moved %d processes, want 4", moved)
	}
	for pid, want := range map[int]string{
		101: "0", 102: "0", 201: "0", 401: "0",
		202: "300", 301: "0",
		900: "-900",
	} {
		if got := scoreOf(t, procRoot, pid); got != want {
			t.Errorf("pid %d runs at %s, want %s", pid, got, want)
		}
	}

	// The second start after an upgrade finds nothing to do.
	again, err := RescoreWorkloads(cgroupRoot, procRoot)
	if err != nil || again != 0 {
		t.Errorf("a second pass moved %d (err %v), want 0", again, err)
	}
}

// No alloc has run since boot: there is nothing to rescore and nothing wrong.
func TestRescoringWithNoWorkloadCgroupIsNotAnError(t *testing.T) {
	moved, err := RescoreWorkloads(t.TempDir(), t.TempDir())
	if err != nil || moved != 0 {
		t.Errorf("moved %d, err %v; want 0, nil", moved, err)
	}
}

// A score that cannot be parsed is reported, not skipped: a pass that says
// it moved everything must have read everything.
func TestAnUnreadableScoreIsAnError(t *testing.T) {
	cgroupRoot, procRoot := fakeProcs(t, map[string]map[int]string{
		WorkloadSlice + "/web-0": {101: "protected"},
	})
	if _, err := RescoreWorkloads(cgroupRoot, procRoot); err == nil {
		t.Error("a score of \"protected\" was accepted")
	}
}
