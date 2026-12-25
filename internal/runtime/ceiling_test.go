package runtime

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	mib = uint64(1) << 20
	gib = uint64(1) << 30
)

// fakeNode lays out the three files the ceiling is worked out from. An empty
// string leaves that file, and for the cgroups its directory, absent.
func fakeNode(t *testing.T, meminfo, reserve, ceiling string) (cgroupRoot, procRoot string) {
	t.Helper()
	cgroupRoot, procRoot = t.TempDir(), t.TempDir()
	put := func(path, content string) {
		t.Helper()
		if content == "" {
			return
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put(filepath.Join(procRoot, "meminfo"), meminfo)
	put(filepath.Join(cgroupRoot, ControlSlice, "memory.min"), reserve)
	put(filepath.Join(cgroupRoot, WorkloadSlice, "memory.max"), ceiling)
	return cgroupRoot, procRoot
}

func meminfoOf(totalBytes uint64) string {
	return "MemFree:  1024 kB\nMemTotal:       " + strconv.FormatUint(totalBytes/1024, 10) + " kB\nMemAvailable: 2048 kB\n"
}

func bytesOf(n uint64) string { return strconv.FormatUint(n, 10) + "\n" }

func heldCeiling(t *testing.T, cgroupRoot string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(cgroupRoot, WorkloadSlice, "memory.max"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(raw))
}

func TestApplyWorkloadCeiling(t *testing.T) {
	want := 8*gib - 256*mib
	cases := []struct {
		name    string
		ceiling string
		changed bool
	}{
		// The state every node was in before v1.135.
		{"an unbounded cgroup is bounded", "max\n", true},
		// No alloc has run since boot: the cgroup is made, so the ceiling is
		// there before the first one starts.
		{"an absent cgroup is created with it", "", true},
		// RAM or the reserve changed since it was last set.
		{"a stale value is replaced", bytesOf(4 * gib), true},
		{"the right value is not rewritten", bytesOf(want), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cgroupRoot, procRoot := fakeNode(t, meminfoOf(8*gib), bytesOf(256*mib), tc.ceiling)
			// A file dated in the past: a write of any kind moves it to now.
			past := time.Now().Add(-time.Hour).Truncate(time.Second)
			if !tc.changed {
				if err := os.Chtimes(filepath.Join(cgroupRoot, WorkloadSlice, "memory.max"), past, past); err != nil {
					t.Fatal(err)
				}
			}

			c, changed, err := ApplyWorkloadCeiling(cgroupRoot, procRoot)
			if err != nil {
				t.Fatalf("ApplyWorkloadCeiling: %v", err)
			}
			if changed != tc.changed {
				t.Errorf("changed = %v, want %v", changed, tc.changed)
			}
			if c.Total != 8*gib || c.Reserve != 256*mib || c.Want != want || !c.InForce() {
				t.Errorf("ceiling = %+v, want total 8 GiB, reserve 256 MiB, %d in force", c, want)
			}
			if got := heldCeiling(t, cgroupRoot); got != strconv.FormatUint(want, 10) {
				t.Errorf("memory.max holds %q, want %d", got, want)
			}
			if !tc.changed {
				after, err := os.Stat(filepath.Join(cgroupRoot, WorkloadSlice, "memory.max"))
				if err != nil {
					t.Fatal(err)
				}
				if !after.ModTime().Equal(past) {
					t.Error("a ceiling already in force was written again")
				}
			}
		})
	}
}

// The kernel stores memory.max in whole pages and reads it back rounded down.
// A ceiling compared unrounded would never be "in force" and would be written
// at every start.
func TestTheCeilingIsAWholeNumberOfPages(t *testing.T) {
	page := uint64(os.Getpagesize())
	total := 8*gib + 1024 // one KiB past a page boundary on every page size
	cgroupRoot, procRoot := fakeNode(t, meminfoOf(total), bytesOf(256*mib), "max\n")

	c, _, err := ApplyWorkloadCeiling(cgroupRoot, procRoot)
	if err != nil {
		t.Fatalf("ApplyWorkloadCeiling: %v", err)
	}
	if c.Want%page != 0 || c.Want != 8*gib-256*mib {
		t.Errorf("Want = %d, want %d (a multiple of the %d-byte page)", c.Want, 8*gib-256*mib, page)
	}
}

// Every one of these is a ceiling that cannot be worked out. None may be
// written as some other number, and none may reach the cgroup.
func TestACeilingThatCannotBeWorkedOutIsNotApplied(t *testing.T) {
	cases := []struct {
		name, meminfo, reserve, wantErr string
	}{
		{"no kanea.slice", meminfoOf(8 * gib), "", "read the reserve"},
		{"a reserve of everything", meminfoOf(8 * gib), "max\n", `holds "max"`},
		{"a reserve equal to the node's memory", meminfoOf(8 * gib), bytesOf(8 * gib), "leaves none"},
		{"a reserve above the node's memory", meminfoOf(8 * gib), bytesOf(9 * gib), "leaves none"},
		{"no procfs", "", bytesOf(256 * mib), "read the node's memory"},
		{"a meminfo with no MemTotal", "MemFree: 12 kB\n", bytesOf(256 * mib), "no MemTotal"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cgroupRoot, procRoot := fakeNode(t, tc.meminfo, tc.reserve, "max\n")

			_, changed, err := ApplyWorkloadCeiling(cgroupRoot, procRoot)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want one containing %q", err, tc.wantErr)
			}
			if changed {
				t.Error("changed = true beside an error")
			}
			if got := heldCeiling(t, cgroupRoot); got != "max" {
				t.Errorf("memory.max was written (%q) although no ceiling could be worked out", got)
			}
		})
	}
}

// A reserve of zero is a number, not an absence: an operator who set no floor
// still gets a ceiling, and it is the node's memory.
func TestAZeroReserveStillBoundsWorkloads(t *testing.T) {
	cgroupRoot, procRoot := fakeNode(t, meminfoOf(8*gib), "0\n", "max\n")

	c, changed, err := ApplyWorkloadCeiling(cgroupRoot, procRoot)
	if err != nil || !changed {
		t.Fatalf("ApplyWorkloadCeiling: changed=%v err=%v", changed, err)
	}
	if c.Want != 8*gib || !c.InForce() {
		t.Errorf("ceiling = %+v, want 8 GiB in force", c)
	}
}

// Reading is what doctor does, and it must leave the node as it found it:
// an absent cgroup stays absent, and is reported as absent rather than as
// unbounded.
func TestReadingTheCeilingWritesNothing(t *testing.T) {
	cgroupRoot, procRoot := fakeNode(t, meminfoOf(8*gib), bytesOf(256*mib), "")

	c, err := ReadWorkloadCeiling(cgroupRoot, procRoot)
	if err != nil {
		t.Fatalf("ReadWorkloadCeiling: %v", err)
	}
	if c.Present || c.InForce() || c.Want != 8*gib-256*mib {
		t.Errorf("ceiling = %+v, want an absent cgroup and %d wanted", c, 8*gib-256*mib)
	}
	if _, err := os.Stat(filepath.Join(cgroupRoot, WorkloadSlice)); !os.IsNotExist(err) {
		t.Errorf("reading created the workload cgroup (stat err = %v)", err)
	}
}
