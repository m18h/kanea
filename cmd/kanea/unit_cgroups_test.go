package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"github.com/m18h/kanea/internal/auth"
)

// fakeUnits is a systemd and a cgroup tree: what each unit's file says
// (loaded), what the kernel holds (live), and whether a transient unit in
// the slice makes systemd apply the one to the other.
type fakeUnits struct {
	// loaded is `systemctl show` per unit, property to value. A unit absent
	// here is not running: it has no ControlGroup.
	loaded map[string]map[string]string
	// live is cgroup file contents, "<control group>/<file>" to value.
	live map[string]string
	// realizes says the nudge works, as systemd 257 does; nudgeErr fails it.
	realizes bool
	nudgeErr error
	nudges   int
	showErr  error
}

func (f *fakeUnits) view() *unitCgroups {
	return &unitCgroups{
		pageSize: 4096,
		show: func(_ context.Context, unit string) ([]byte, error) {
			if f.showErr != nil {
				return nil, f.showErr
			}
			props, running := f.loaded[unit]
			if !running {
				return []byte("ControlGroup=\nMemoryMin=0\nMemorySwapMax=infinity\nCPUWeight=[not set]\n"), nil
			}
			var b strings.Builder
			b.WriteString("ControlGroup=" + fakeGroup(unit) + "\n")
			for key, value := range props {
				b.WriteString(key + "=" + value + "\n")
			}
			return []byte(b.String()), nil
		},
		read: func(group, file string) (string, bool, error) {
			value, present := f.live[group+"/"+file]
			return value, present, nil
		},
		nudge: func(context.Context) error {
			f.nudges++
			if f.nudgeErr != nil {
				return f.nudgeErr
			}
			if f.realizes {
				for unit, props := range f.loaded {
					for _, p := range settledProperties {
						if want, ok := kernelValue(props[p.property], p.bytes, 4096); ok {
							f.live[fakeGroup(unit)+"/"+p.file] = want
						}
					}
				}
			}
			return nil
		},
	}
}

func fakeGroup(unit string) string {
	if unit == "kanea.slice" {
		return "/kanea.slice"
	}
	return "/kanea.slice/" + unit
}

// upgradedNode is the owner's node after `kanea init` rewrote its units and
// reloaded systemd 257: every new line loaded, none applied.
func upgradedNode() *fakeUnits {
	return &fakeUnits{
		loaded: map[string]map[string]string{
			"kanea.slice":              {"MemoryMin": "268435456", "MemorySwapMax": "0", "CPUWeight": "[not set]"},
			"kanead.service":           {"MemoryMin": "0", "MemorySwapMax": "infinity", "CPUWeight": "10000"},
			"kanea-edge.service":       {"MemoryMin": "0", "MemorySwapMax": "infinity", "CPUWeight": "10000"},
			"kanea-containerd.service": {"MemoryMin": "0", "MemorySwapMax": "infinity", "CPUWeight": "10000"},
		},
		live: map[string]string{
			"/kanea.slice/memory.min": "268435456", "/kanea.slice/memory.swap.max": "max", "/kanea.slice/cpu.weight": "100",
			"/kanea.slice/kanead.service/memory.min": "0", "/kanea.slice/kanead.service/memory.swap.max": "max",
			"/kanea.slice/kanead.service/cpu.weight":     "100",
			"/kanea.slice/kanea-edge.service/memory.min": "0", "/kanea.slice/kanea-edge.service/memory.swap.max": "max",
			"/kanea.slice/kanea-edge.service/cpu.weight":       "100",
			"/kanea.slice/kanea-containerd.service/memory.min": "0", "/kanea.slice/kanea-containerd.service/memory.swap.max": "max",
			"/kanea.slice/kanea-containerd.service/cpu.weight": "100",
		},
	}
}

func TestDriftIsWhatSystemdLoadedAndTheKernelDoesNotHold(t *testing.T) {
	cases := []struct {
		name string
		edit func(*fakeUnits)
		want []string
	}{
		{"a reload that applied nothing", func(*fakeUnits) {}, []string{
			"kanea.slice MemorySwapMax=0", "kanead CPUWeight=10000",
			"kanea-edge CPUWeight=10000", "kanea-containerd CPUWeight=10000",
		}},
		{"a reload that applied everything", func(f *fakeUnits) {
			f.realizes = true
			_ = f.view().nudge(context.Background())
		}, nil},
		{"a raised reserve the slice does not hold yet", func(f *fakeUnits) {
			f.realizes = true
			_ = f.view().nudge(context.Background())
			f.loaded["kanea.slice"]["MemoryMin"] = "734003200"
		}, []string{"kanea.slice MemoryMin=734003200"}},
		// The kernel rounds a size down to a page. 1,000,000 bytes is held
		// as 999,424, and that is the value applied, not a stale one: without
		// the rounding init would nudge and warn on every run of such a node.
		{"a size the kernel rounded", func(f *fakeUnits) {
			f.realizes = true
			_ = f.view().nudge(context.Background())
			f.loaded["kanea.slice"]["MemoryMin"] = "1000000"
			f.live["/kanea.slice/memory.min"] = "999424"
		}, nil},
		// "[not set]" names a default systemd does not write, so a weight
		// left over on such a unit is not something it failed to apply.
		{"a property the unit does not set", func(f *fakeUnits) {
			f.realizes = true
			_ = f.view().nudge(context.Background())
			f.live["/kanea.slice/cpu.weight"] = "300"
		}, nil},
		{"a unit that is not running", func(f *fakeUnits) {
			f.realizes = true
			_ = f.view().nudge(context.Background())
			delete(f.loaded, "kanea-containerd.service")
			f.live["/kanea.slice/kanea-containerd.service/cpu.weight"] = "100"
		}, nil},
		// A cgroup with no cpu controller has no cpu.weight to hold.
		{"a controller the cgroup does not have", func(f *fakeUnits) {
			f.realizes = true
			_ = f.view().nudge(context.Background())
			delete(f.live, "/kanea.slice/kanead.service/cpu.weight")
			f.loaded["kanead.service"]["CPUWeight"] = "500"
		}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := upgradedNode()
			tc.edit(f)
			drift, err := f.view().drift(context.Background())
			if err != nil {
				t.Fatalf("drift: %v", err)
			}
			var got []string
			for _, d := range drift {
				got = append(got, d.String())
			}
			if strings.Join(got, "; ") != strings.Join(tc.want, "; ") {
				t.Errorf("drift = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSettleAppliesWhatAReloadLeft(t *testing.T) {
	cases := []struct {
		name       string
		edit       func(*fakeUnits)
		wantNudges int
		want       []string
		never      []string
	}{
		// systemd 252, and every fresh install: nothing to say or do.
		{"nothing is stale", func(f *fakeUnits) {
			f.realizes = true
			_ = f.view().nudge(context.Background())
			f.nudges = 0
		}, 0, nil, []string{"WARN", "Applied"}},
		{"the nudge applies it", func(f *fakeUnits) { f.realizes = true }, 1, []string{
			"Applied to the running units, with no restart:",
			"kanea.slice MemorySwapMax=0, kanead CPUWeight=10000, kanea-edge CPUWeight=10000 and kanea-containerd CPUWeight=10000",
		}, []string{"WARN"}},
		// Said with the value the cgroup holds and with what does apply it:
		// a summary reading "Kanea is running" over a layout that is not in
		// force is the silence this step exists to end.
		{"the nudge changes nothing", func(*fakeUnits) {}, 1, []string{
			"WARN  systemd has loaded these settings and not applied them:",
			"kanead CPUWeight=10000 (the cgroup holds 100)",
			"kanea.slice MemorySwapMax=0 (the cgroup holds max)",
			"sudo systemctl restart kanead", "kanea doctor",
		}, []string{"Applied"}},
		{"the nudge cannot run", func(f *fakeUnits) { f.nudgeErr = errors.New("systemd-run: executable file not found") }, 1, []string{
			"WARN  systemd has loaded these settings and not applied them:",
			"Starting a unit in kanea.slice to apply them failed: systemd-run: executable file not found",
		}, []string{"Applied"}},
		{"systemd cannot be asked", func(f *fakeUnits) { f.showErr = errors.New("exit status 1") }, 0, []string{
			"WARN  could not check that systemd applied the units' cgroup settings: systemctl show kanea.slice: exit status 1",
			"kanea doctor",
		}, []string{"Applied"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := upgradedNode()
			tc.edit(f)
			var buf bytes.Buffer
			f.view().settle(context.Background(), &out{w: &buf})
			if f.nudges != tc.wantNudges {
				t.Errorf("transient units started = %d, want %d", f.nudges, tc.wantNudges)
			}
			for _, want := range tc.want {
				if !strings.Contains(buf.String(), want) {
					t.Errorf("output is missing %q:\n%s", want, buf.String())
				}
			}
			for _, never := range tc.never {
				if strings.Contains(buf.String(), never) {
					t.Errorf("output says %q:\n%s", never, buf.String())
				}
			}
		})
	}
}

// The step runs inside a re-run, after the units are up and before the
// summary, and it restarts nothing: that is the whole promise of a re-run.
func TestAReRunOfInitSettlesTheUnitsWithoutARestart(t *testing.T) {
	fake := &fakeAdminAPI{
		health: apiHealthAt("127.0.0.1:8600"),
		users:  []auth.User{{Name: "michael", Role: auth.RoleAdmin}},
	}
	runner := &recordingRunner{}
	units := upgradedNode()
	units.realizes = true
	opts := testBootstrapOptions(fake, runner)
	opts.cgroups = units.view()

	var buf bytes.Buffer
	if err := bootstrapDaemon(&out{w: &buf}, bufio.NewReader(strings.NewReader("")), opts); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if units.nudges != 1 {
		t.Errorf("transient units started = %d, want 1", units.nudges)
	}
	if got := runner.restarts(); got != 0 {
		t.Errorf("restarts = %d, want 0: a re-run that restarts a daemon to apply a cgroup value is not a re-run", got)
	}
	applied := strings.Index(buf.String(), "Applied to the running units")
	summary := strings.Index(buf.String(), "Kanea is running.")
	if applied < 0 || summary < 0 || applied > summary {
		t.Errorf("the settle step did not report before the summary:\n%s", buf.String())
	}
}

// Rule 15's shape, for init: bootstrapDaemon skips the step on a nil view so
// its tests need no systemd, which is exactly how a missing wire would hide.
func TestInitWiresTheUnitCgroups(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "init.go", nil, 0)
	if err != nil {
		t.Fatalf("parse init.go: %v", err)
	}
	var seen, wired bool
	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		if typ, ok := lit.Type.(*ast.Ident); !ok || typ.Name != "bootstrapOptions" {
			return true
		}
		seen = true
		for _, elt := range lit.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "cgroups" {
					wired = true
				}
			}
		}
		return false
	})
	if !seen {
		t.Fatal("no bootstrapOptions literal in init.go; this test can no longer see what it guards")
	}
	if !wired {
		t.Error("init.go builds bootstrapOptions without cgroups: on systemd 257 a re-run writes the units' cgroup lines and applies none (PRD v1.137)")
	}
}
