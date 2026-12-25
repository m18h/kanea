package main

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/m18h/kanea/internal/runtime"
)

const (
	testGiB = uint64(1) << 30
	testMiB = uint64(1) << 20
)

// unitDirWith is a unit directory holding kanead's unit, or none.
func unitDirWith(t *testing.T, installed bool) string {
	t.Helper()
	dir := t.TempDir()
	if installed {
		if err := os.WriteFile(filepath.Join(dir, kaneadUnit), []byte("[Service]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestCheckWorkloadCeiling(t *testing.T) {
	want := 8*testGiB - 256*testMiB
	node := runtime.WorkloadCeiling{Total: 8 * testGiB, Reserve: 256 * testMiB, Want: want}
	with := func(applied uint64, present bool) runtime.WorkloadCeiling {
		c := node
		c.Applied, c.Present = applied, present
		return c
	}
	cases := []struct {
		name    string
		ceiling runtime.WorkloadCeiling
		err     error
		warn    bool
		detail  []string
		fix     string
	}{
		{name: "in force", ceiling: with(want, true),
			detail: []string{"7.8GiB", "8.0GiB", "256.0MiB reserve"}},
		// Every node before v1.135.
		{name: "unbounded", ceiling: with(0, true), warn: true,
			detail: []string{"memory.max is max, not 7.8GiB"}, fix: "systemctl restart kanead"},
		// Absent is not unbounded: there is nothing to bound yet, and the
		// line must not claim a ceiling of "max" it never read.
		{name: "no workload cgroup yet", ceiling: with(0, false), warn: true,
			detail: []string{"does not exist yet"}, fix: "systemctl restart kanead"},
		{name: "stale after the reserve moved", ceiling: with(4*testGiB, true), warn: true,
			detail: []string{"memory.max is 4.0GiB, not 7.8GiB"}, fix: "systemctl restart kanead"},
		{name: "no reserve to subtract", err: errors.New("read the reserve: no such file"), warn: true,
			detail: []string{"cannot be worked out", "read the reserve"}, fix: "kanea init"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := checkWorkloadCeiling(unitDirWith(t, true), func() (runtime.WorkloadCeiling, error) {
				return tc.ceiling, tc.err
			})
			if r == nil {
				t.Fatal("no finding on a node with kanead's unit installed")
			}
			// A finding is a warning, never a failure: the floor holds either way.
			if !r.OK || r.Warn != tc.warn {
				t.Errorf("OK=%v Warn=%v, want OK=true Warn=%v: %+v", r.OK, r.Warn, tc.warn, *r)
			}
			for _, want := range tc.detail {
				if !strings.Contains(r.Detail, want) {
					t.Errorf("detail %q does not say %q", r.Detail, want)
				}
			}
			if !strings.Contains(r.Fix, tc.fix) {
				t.Errorf("fix %q does not name %q", r.Fix, tc.fix)
			}
		})
	}
}

// Doctor runs on machines that are not nodes, and init runs its checks before
// any unit exists: no line there, and the cgroup tree is not even read.
func TestCheckWorkloadCeilingIsSilentWithoutKaneadsUnit(t *testing.T) {
	r := checkWorkloadCeiling(unitDirWith(t, false), func() (runtime.WorkloadCeiling, error) {
		t.Error("the ceiling was read on a machine with no kanead unit")
		return runtime.WorkloadCeiling{}, nil
	})
	if r != nil {
		t.Errorf("a finding without kanead's unit: %+v", *r)
	}
}

// A ceiling that is not in force must be said, at a level an operator reads,
// with what it leaves unbounded; and kanead must not treat it as fatal.
func TestApplyWorkloadCeilingAtStart(t *testing.T) {
	cases := []struct {
		name    string
		changed bool
		err     error
		level   string
		says    string
	}{
		{"applied", true, nil, "level=INFO", "workload memory ceiling applied"},
		{"already in force", false, nil, "level=INFO", "already in force"},
		{"not in force", false, errors.New("read the reserve: no such file"), "level=WARN",
			"bounded only by the node's memory"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			applyWorkloadCeiling(slog.New(slog.NewTextHandler(&buf, nil)), func() (runtime.WorkloadCeiling, bool, error) {
				return runtime.WorkloadCeiling{Total: 8 * testGiB, Reserve: 256 * testMiB, Want: 8*testGiB - 256*testMiB}, tc.changed, tc.err
			})
			out := buf.String()
			if !strings.Contains(out, tc.level) || !strings.Contains(out, tc.says) {
				t.Errorf("log = %q, want %s saying %q", out, tc.level, tc.says)
			}
			if tc.err != nil && !strings.Contains(out, tc.err.Error()) {
				t.Errorf("log = %q, does not carry the cause %q", out, tc.err)
			}
		})
	}
}
