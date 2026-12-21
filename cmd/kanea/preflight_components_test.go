package main

import (
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"

	"github.com/m18h/kanea/internal/provision"
)

func scratchLayout(t *testing.T) provision.Layout {
	t.Helper()
	base := t.TempDir()
	return provision.Layout{
		Prefix:  filepath.Join(base, "lib"),
		ConfDir: filepath.Join(base, "etc"),
		DataDir: filepath.Join(base, "data"),
		RunDir:  filepath.Join(base, "run"),
		UnitDir: filepath.Join(base, "units"),
	}
}

// Enabled and running are reported apart: `kanea upgrade` restarts the edge,
// which starts a never-enabled unit and leaves it to vanish at the next
// reboot, and that node must not read as healthy.
func TestCheckEdgeUnit(t *testing.T) {
	unitDir := t.TempDir()
	state := func(enabled, active bool) func(string) bool {
		return func(verb string) bool {
			if verb == "is-enabled" {
				return enabled
			}
			return active
		}
	}
	// Two views of one filesystem: everything open, and a unit that hides
	// /root, which is where the unit below says its binary is.
	open := edgeView{stat: statFrom(nil)}
	closed := edgeView{hidden: []string{"/root"}, stat: statFrom(nil)}
	if r := checkEdgeUnit(unitDir, state(false, false), open); r != nil {
		t.Errorf("a node with no edge unit got a finding: %+v", *r)
	}
	unit := "[Service]\nExecStart=/root/kanea edge\nUser=kanea-edge\n"
	if err := os.WriteFile(filepath.Join(unitDir, edgeUnit), []byte(unit), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name            string
		enabled, active bool
		// hidden is set when the unit cannot see its own binary.
		hidden bool
		warn   bool
		fix    string
	}{
		{name: "enabled and running", enabled: true, active: true},
		{name: "never started", warn: true, fix: "sudo systemctl enable --now kanea-edge"},
		{name: "started by an upgrade, not enabled", active: true, warn: true, fix: "sudo systemctl enable kanea-edge"},
		{name: "enabled, not running", enabled: true, warn: true, fix: "journalctl -u kanea-edge"},
		// The cause, not the journal: 203/EXEC says "Permission denied" and
		// nothing about where init was run from.
		{name: "enabled, its binary where the edge cannot run it", enabled: true, hidden: true,
			warn: true, fix: "kanea init"},
		// A running edge is running, whatever a stat of its path suggests.
		{name: "running from a path that looks closed", enabled: true, active: true, hidden: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			edge := open
			if tc.hidden {
				edge = closed
			}
			r := checkEdgeUnit(unitDir, state(tc.enabled, tc.active), edge)
			if r == nil {
				t.Fatal("no result for an installed unit")
			}
			if tc.hidden && !tc.active && !strings.Contains(r.Detail, "/root/kanea") {
				t.Errorf("the finding does not name the binary the unit runs: %+v", *r)
			}
			// Never a failure: doctor's exit code is about kanead.
			if !r.OK || r.Warn != tc.warn || !strings.Contains(r.Fix, tc.fix) {
				t.Errorf("got %+v, want OK, warn=%v and a fix containing %q", *r, tc.warn, tc.fix)
			}
		})
	}
}

// The split is the point: platform checks gate `kanea init` before anything is
// installed, so none of them may be about software the installer places. A
// component check in that set would fail every fresh node on the absence of
// exactly what the next step exists to install.
func TestPlatformChecksDoNotDependOnComponents(t *testing.T) {
	layout := scratchLayout(t)
	results := platformChecks(preflightOptions{
		dataDir: t.TempDir(), layout: layout,
		containerdSocket: filepath.Join(layout.RunDir, "containerd.sock"),
	})

	componentNames := map[string]bool{
		"containerd": true, "buildkit": true, "bpf": true,
		"version matrix": true, "upstream": true, "wasm shim": true,
	}
	for _, r := range results {
		if componentNames[r.Name] {
			t.Errorf("%q is a component check but runs in the platform gate", r.Name)
		}
	}
	if len(results) == 0 {
		t.Fatal("there are no platform checks")
	}
}

// PRD §5.2.11 has said since v1.1 that `kanea doctor` verifies the build
// socket answers, and it never did. §15.4 and §22 R1 say the same about the
// version matrix.
func TestComponentChecksCoverWhatThePRDPromises(t *testing.T) {
	layout := scratchLayout(t)
	results := componentChecks(preflightOptions{
		dataDir: t.TempDir(), layout: layout,
		containerdSocket: filepath.Join(layout.RunDir, "containerd.sock"),
		buildkitSocket:   provision.BuildkitSocket(layout),
		offline:          true,
	})

	got := map[string]bool{}
	for _, r := range results {
		got[r.Name] = true
	}
	for _, want := range []string{
		"containerd",       // §5.2.4
		"bpf",              // §5.2.5: bpffs, cgroup2, and the pin directory
		"buildkit",         // §5.2.11: "that the build socket answers"
		"id mapping",       // §5.2.12 (v1.132): what the build daemon cannot start without
		"version matrix",   // §15.4, §22 R1
		"container subnet", // network.node_cidr/cluster_cidr against network.service_cidr
		"fuse",             // §8
		"wasm shim",        // §6.2 R25 (v1.39): functions need the wasmtime shim
	} {
		if !got[want] {
			t.Errorf("component checks do not cover %q", want)
		}
	}
}

func TestBuildkitOffSkipsTheBuildCheck(t *testing.T) {
	results := componentChecks(preflightOptions{
		dataDir: t.TempDir(), layout: scratchLayout(t),
		buildkitSocket: "off", offline: true,
	})
	for _, r := range results {
		if r.Name == "buildkit" || r.Name == "id mapping" {
			t.Errorf("builds.buildkit_addr = \"off\" still runs the %s check", r.Name)
		}
	}
}

// The missing tool is a warning that names the package: a node that never
// builds runs without it, and one that does needs the command, not a socket
// that is not there.
func TestCheckIDMap(t *testing.T) {
	if r := checkIDMap(""); !r.OK || r.Warn {
		t.Errorf("both tools present: %+v", r)
	}
	r := checkIDMap("newgidmap")
	if !r.OK || !r.Warn {
		t.Errorf("a missing tool must be a warning: %+v", r)
	}
	if !strings.Contains(r.Detail, "newgidmap") || !strings.Contains(r.Fix, "apt-get install uidmap") ||
		!strings.Contains(r.Fix, "dnf install shadow-utils") {
		t.Errorf("the finding does not name the tool and both packages: %+v", r)
	}
}

// The one check that touches the network, and the reason --offline exists.
func TestOfflineSkipsTheOnlyNetworkCheck(t *testing.T) {
	opts := preflightOptions{
		dataDir: t.TempDir(), layout: scratchLayout(t),
		buildkitSocket: "off", offline: true,
	}
	for _, r := range componentChecks(opts) {
		if r.Name == "upstream" {
			t.Fatal("--offline still probes upstream")
		}
	}
}

// A node where Kanea installed nothing should say so plainly rather than
// listing six failures: the operator has one action to take, not six.
func TestVersionMatrixOnAnEmptyPrefix(t *testing.T) {
	got := checkVersionMatrix(scratchLayout(t))
	if !got.OK || !got.Warn {
		t.Errorf("an uninstalled node reports OK=%v Warn=%v; it should warn, not fail", got.OK, got.Warn)
	}
	if !strings.Contains(got.Fix, "kanea install") {
		t.Errorf("the fix %q does not name the command that resolves it", got.Fix)
	}
}

// A component at a version this build does not pin is a finding: the flag sets
// in §5.2.5 and the file interfaces the spikes found are version-specific.
func TestVersionMatrixDetectsDrift(t *testing.T) {
	layout := scratchLayout(t)
	manifest := provision.MustLoad()
	receipts := filepath.Join(layout.Prefix, ".receipts")
	if err := os.MkdirAll(receipts, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range manifest.All() {
		body := `{"name":"` + c.Name + `","version":"0.0.1-wrong","kind":"` + string(c.Kind) + `","arch":"amd64","pin":"x"}`
		if err := os.WriteFile(filepath.Join(receipts, c.Name+".json"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	got := checkVersionMatrix(layout)
	if got.OK {
		t.Error("a node running unpinned component versions passed the matrix check")
	}
	if !strings.Contains(got.Detail, "0.0.1-wrong") {
		t.Errorf("detail %q does not name the drifted version", got.Detail)
	}
}

// Every distribution ships fuse.conf with the option commented out, and
// treating that as set leaves every S3 volume failing at deploy time.
func TestFuseCheckReportsAProblemWithAFix(t *testing.T) {
	if goruntime.GOOS != "linux" {
		// On anything else the check reports "not checked", which is the one
		// warning with nothing to suggest.
		t.Skip("FUSE is a Linux concern")
	}
	got := checkFUSE()
	if got.Warn && got.Fix == "" {
		t.Error("the fuse check warns without saying what to do about it")
	}
	// Never a hard failure: a node that mounts no S3 volume is fine without it.
	if !got.OK {
		t.Error("a missing FUSE setup failed the node; it should warn")
	}
}
