package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/m18h/kanea/internal/runtime"
)

// Making a re-run of init hold on units that are already running (PRD
// §5.2.11, v1.137).
//
// A re-run is how a node gets the cgroup lines a newer release writes into
// its units, and it restarts nothing, so those lines reach the running
// daemons only if systemd applies them on `daemon-reload`. systemd's own
// source says it does, and 252 (Debian 12) does. 257.13 (Debian 13) loads
// the new values, reports them from `systemctl show`, and leaves the cgroup
// as it was until a unit of the slice next starts: the owner's node read a
// CPU weight of 100 on three daemons whose units said 10000, and a second
// reload changed nothing.
//
// So init does not assume. It compares what systemd has loaded with what the
// kernel holds, and where they differ it starts and stops one transient unit
// in kanea.slice, which makes systemd realize that slice and every unit in
// it. Then it compares again and says what is still unapplied. A node where
// the reload was enough runs nothing here, and that is every fresh install.

// settledUnits are the units whose resource-control lines init writes.
// kanea-buildkit is not one: its only line of this kind is an OOM score,
// which is set at exec and never by a cgroup.
var settledUnits = []string{runtime.ControlSlice, kaneadUnit, edgeUnit, "kanea-containerd.service"}

// settledProperties maps the systemd properties those lines set to the
// cgroup file each one lands in. bytes marks a size, which the kernel rounds
// down to a page.
var settledProperties = []struct {
	property, file string
	bytes          bool
}{
	{"MemoryMin", "memory.min", true},
	{"MemorySwapMax", "memory.swap.max", true},
	{"CPUWeight", "cpu.weight", false},
}

// cgroupDrift is one value systemd has loaded and the kernel does not hold.
type cgroupDrift struct {
	unit, property string
	loaded, live   string
}

func (d cgroupDrift) String() string {
	return strings.TrimSuffix(d.unit, ".service") + " " + d.property + "=" + d.loaded
}

// unitCgroups is init's view of systemd and the cgroup tree. Each field is a
// host call in init and a fixture in tests.
type unitCgroups struct {
	// show is `systemctl show <unit>` for ControlGroup and the settled
	// properties, as Key=Value lines.
	show func(ctx context.Context, unit string) ([]byte, error)
	// read is one cgroup interface file under a unit's control group.
	// present is false for a controller the unit's cgroup does not have.
	read func(controlGroup, file string) (value string, present bool, err error)
	// nudge starts and stops a transient unit in kanea.slice.
	nudge func(ctx context.Context) error
	// pageSize is the kernel's, for comparing sizes it rounded.
	pageSize uint64
}

// drift lists every settled value systemd has loaded and not applied. A
// unit with no control group is not running and has nothing to apply to.
func (u unitCgroups) drift(ctx context.Context) ([]cgroupDrift, error) {
	var out []cgroupDrift
	for _, unit := range settledUnits {
		raw, err := u.show(ctx, unit)
		if err != nil {
			return nil, fmt.Errorf("systemctl show %s: %w", unit, err)
		}
		loaded := map[string]string{}
		for line := range strings.SplitSeq(string(raw), "\n") {
			if key, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
				loaded[key] = value
			}
		}
		group := loaded["ControlGroup"]
		if group == "" {
			continue
		}
		for _, p := range settledProperties {
			want, held := kernelValue(loaded[p.property], p.bytes, u.pageSize)
			if !held {
				continue
			}
			live, present, err := u.read(group, p.file)
			if err != nil {
				return nil, fmt.Errorf("read %s of %s: %w", p.file, unit, err)
			}
			if present && live != want {
				out = append(out, cgroupDrift{unit: unit, property: p.property, loaded: loaded[p.property], live: live})
			}
		}
	}
	return out, nil
}

// kernelValue is how the kernel renders a value systemd reports. Only a
// number and "infinity" compare: "[not set]" and its kin name a default
// systemd does not write, so there is nothing to hold the cgroup to.
func kernelValue(loaded string, size bool, pageSize uint64) (string, bool) {
	if loaded == "infinity" {
		return "max", true
	}
	n, err := strconv.ParseUint(loaded, 10, 64)
	if err != nil {
		return "", false
	}
	if size && pageSize > 0 {
		n -= n % pageSize
	}
	return strconv.FormatUint(n, 10), true
}

// settle makes the running units hold what their unit files say, and reports
// it. Never an error: init's work is done by the time it runs, and a value
// systemd will not apply is a thing to say, with the remedy, not a reason to
// fail a run that wrote everything it was asked to.
func (u unitCgroups) settle(ctx context.Context, o *out) {
	before, err := u.drift(ctx)
	if err != nil {
		o.printf("WARN  could not check that systemd applied the units' cgroup settings: %v\n", err)
		o.println("      `sudo kanea doctor` reads the live values.")
		return
	}
	if len(before) == 0 {
		return
	}
	nudgeErr := u.nudge(ctx)
	after, err := u.drift(ctx)
	if err == nil && len(after) == 0 {
		o.printf("Applied to the running units, with no restart: %s.\n", joinDrift(before))
		return
	}
	if err != nil {
		// The first read worked and this one did not: what was unapplied
		// then is the best account there is.
		after = before
	}
	o.printf("WARN  systemd has loaded these settings and not applied them: %s.\n", joinHeld(after))
	if nudgeErr != nil {
		o.printf("      Starting a unit in %s to apply them failed: %v\n", runtime.ControlSlice, nudgeErr)
	}
	o.println("      Each takes effect when its unit next starts, and the slice's when any unit in it does:")
	o.println("      `sudo systemctl restart kanead` leaves running allocs alone. `sudo kanea doctor` reads the live values.")
}

// joinDrift names each drifted setting with the value it should hold.
func joinDrift(drift []cgroupDrift) string {
	names := make([]string, len(drift))
	for i, d := range drift {
		names[i] = d.String()
	}
	return joinAnd(names)
}

// joinHeld is joinDrift with what the cgroup holds instead.
func joinHeld(drift []cgroupDrift) string {
	names := make([]string, len(drift))
	for i, d := range drift {
		names[i] = d.String() + " (the cgroup holds " + d.live + ")"
	}
	return joinAnd(names)
}

// nudgeTimeout bounds the transient unit: it runs `true`.
const nudgeTimeout = 30 * time.Second

// hostUnitCgroups reads and nudges this host's systemd.
func hostUnitCgroups() *unitCgroups {
	show := []string{"show", "", "-p", "ControlGroup"}
	for _, p := range settledProperties {
		show = append(show, "-p", p.property)
	}
	return &unitCgroups{
		show: func(ctx context.Context, unit string) ([]byte, error) {
			args := append([]string(nil), show...)
			args[1] = unit
			return exec.CommandContext(ctx, "systemctl", args...).Output() // #nosec G204: a fixed argv; unit is one of settledUnits
		},
		read: func(controlGroup, file string) (string, bool, error) {
			// #nosec G304: a cgroup interface file named above, under the control group systemd reports for one of settledUnits
			raw, err := os.ReadFile(filepath.Join(runtime.DefaultCgroupRoot, controlGroup, file))
			switch {
			case errors.Is(err, fs.ErrNotExist):
				return "", false, nil
			case err != nil:
				return "", false, err
			}
			return strings.TrimSpace(string(raw)), true, nil
		},
		nudge: func(ctx context.Context) error {
			ctx, cancel := context.WithTimeout(ctx, nudgeTimeout)
			defer cancel()
			// A unit that starts in a slice makes systemd realize the slice
			// and the units in it. `true` is all it has to run; --collect
			// leaves nothing loaded behind it, failed or not.
			cmd := exec.CommandContext(ctx, "systemd-run", // #nosec G204: a fixed argv
				"--slice="+runtime.ControlSlice, "--collect", "--wait", "--quiet",
				"--description=Kanea: apply the units' cgroup settings", "true")
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				if msg := strings.TrimSpace(stderr.String()); msg != "" {
					return fmt.Errorf("systemd-run: %w: %s", err, msg)
				}
				return fmt.Errorf("systemd-run: %w", err)
			}
			return nil
		},
		pageSize: uint64(os.Getpagesize()), // #nosec G115: a page size is positive
	}
}
