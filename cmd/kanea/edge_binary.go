package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// The binary the units name (PRD §5.2.6, v1.133).
//
// Both units used to name whatever binary ran `kanea init`, wherever it was.
// kanead is root and executes it from anywhere. The edge cannot: it is an
// unprivileged user inside a unit that hides the home directories and has a
// /tmp of its own. So a release archive unpacked in a home directory and run
// from there (`sudo ./kanea init`) produced a node whose control plane ran
// and whose edge failed at exec, 203/EXEC, every two seconds for good. A
// Homebrew install on Linux did the same: its binary is under /home/linuxbrew.

// installedBinary is where scripts/install.sh puts the binary, and where init
// puts it when the one it was run from is no place the edge can run it from.
const installedBinary = "/usr/local/bin/kanea"

// edgeHiddenRoots are the trees the kanea-edge unit cannot see: the first
// three are ProtectHome=yes, the last two PrivateTmp=yes (edgeService).
var edgeHiddenRoots = []string{"/home", "/root", "/run/user", "/tmp", "/var/tmp"}

// edgeView is the filesystem as the kanea-edge unit meets it.
//
// A type with a method rather than a function value handed around: gosec's
// taint analysis resolves a call through a `func(string) string` to every
// function of that shape in the package, and reports file reads in ones this
// code never reaches.
type edgeView struct {
	// hidden are the trees the unit cannot see; edgeHiddenRoots on a node.
	hidden []string
	// stat is os.Stat.
	stat func(string) (os.FileInfo, error)
}

// hostEdgeView is the edge's view of this node.
func hostEdgeView() edgeView { return edgeView{hidden: edgeHiddenRoots, stat: os.Stat} }

// cannotRun says why the kanea-edge unit could not execute the binary at
// path, or "" when it can.
//
// The permission half reads the "other" bits alone. The edge's account is a
// system user in no group but its own, so they are what decides; a path it
// could reach through a group it was later given is read as closed, and all
// that costs is a copy.
func (v edgeView) cannotRun(path string) string {
	for _, root := range v.hidden {
		if path == root || strings.HasPrefix(path, root+"/") {
			return "it is under " + root + ", which the kanea-edge unit cannot see"
		}
	}
	info, err := v.stat(path)
	if err != nil {
		return err.Error()
	}
	if info.Mode().Perm()&0o001 == 0 {
		return fmt.Sprintf("its mode is %04o, which lets no other user execute it", info.Mode().Perm())
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		info, err := v.stat(dir)
		if err != nil {
			return err.Error()
		}
		if info.Mode().Perm()&0o001 == 0 {
			return fmt.Sprintf("%s has mode %04o, which lets no other user through", dir, info.Mode().Perm())
		}
		if dir == filepath.Dir(dir) {
			return ""
		}
	}
}

// daemonBinary decides which binary the two units name.
type daemonBinary struct {
	// running is the binary this process is; installed is installedBinary.
	running, installed string
	edge               edgeView
}

// unitBinary is the decision.
type unitBinary struct {
	// path goes into both units' ExecStart.
	path string
	// running and why are set when path is not the running binary: what the
	// edge could not run, and cannotRun's reason.
	running, why string
	// copy is set when the running binary has yet to be placed at path.
	copy bool
}

// choose settles the units' binary without touching anything, so that the one
// thing it refuses is refused before init has created a file.
//
// A different build already at the installed path is that refusal. Replacing
// it would change the installed CLI as a side effect of an init, and naming it
// would start the daemons on a build the operator did not run.
func (d daemonBinary) choose() (unitBinary, error) {
	why := d.edge.cannotRun(d.running)
	if why == "" {
		return unitBinary{path: d.running}, nil
	}
	const cannot = "kanea-edge runs as an unprivileged user and cannot run %s: %s; "
	if d.running == d.installed {
		return unitBinary{}, fmt.Errorf(cannot+"open what it names to other users "+
			"(chmod 0755), then run this again", d.running, why)
	}
	chosen := unitBinary{path: d.installed, running: d.running, why: why}
	if _, err := os.Lstat(d.installed); errors.Is(err, fs.ErrNotExist) {
		chosen.copy = true
		return chosen, nil
	}
	same, err := sameContent(d.running, d.installed)
	if err != nil {
		return unitBinary{}, fmt.Errorf("compare this binary with %s: %w", d.installed, err)
	}
	if !same {
		return unitBinary{}, fmt.Errorf(cannot+"init would install this binary at %s, and a different build "+
			"is already there; run that one (sudo %s init), or replace it with this one first: "+
			"sudo install -m 0755 %s %s", d.running, why, d.installed, d.installed, d.running, d.installed)
	}
	return chosen, nil
}

// place installs the running binary at b.path when choose decided it must be,
// confirms the edge can run what the units are about to name, and says so.
func (b unitBinary) place(o *out, edge edgeView) error {
	if b.why == "" {
		return nil
	}
	if b.copy {
		// Staged beside the destination and renamed, as installOver does, so
		// a half-written binary is never at a path a unit names.
		staged := b.path + ".next"
		err := copyFile(b.running, staged)
		if err == nil {
			// Explicitly: copyFile's 0755 is cut down by the umask, and under
			// a root umask of 077 the copy would be as closed as the original.
			err = os.Chmod(staged, 0o755) // #nosec G302; a binary every user runs
		}
		if err == nil {
			err = os.Rename(staged, b.path)
		}
		if err != nil {
			_ = os.Remove(staged) //nolint:errcheck // cleanup path
			return fmt.Errorf("install this binary at %s: %w", b.path, err)
		}
	}
	if why := edge.cannotRun(b.path); why != "" {
		return fmt.Errorf("kanea-edge runs as an unprivileged user and cannot run %s either: %s; "+
			"open what it names to other users (chmod 0755), then run this again", b.path, why)
	}
	if b.copy {
		o.printf("Installed this binary at %s; both units run that copy.\n", b.path)
	} else {
		o.printf("Both units run %s, which is this same build.\n", b.path)
	}
	o.printf("  kanea-edge runs as an unprivileged user and cannot run %s: %s.\n", b.running, b.why)
	o.printf("  Run %s from here on: `kanea upgrade` replaces the binary it is run from.\n\n", b.path)
	return nil
}

// sameContent reports whether two files hold the same bytes.
func sameContent(a, b string) (bool, error) {
	sumA, err := fileSHA256(a)
	if err != nil {
		return false, err
	}
	sumB, err := fileSHA256(b)
	if err != nil {
		return false, err
	}
	return sumA == sumB, nil
}

// edgeUnitBinary is the binary the installed kanea-edge unit runs, read from
// the unit's text; "" when it names none.
func edgeUnitBinary(unit string) string {
	for _, line := range strings.Split(unit, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "ExecStart="); ok {
			if fields := strings.Fields(rest); len(fields) > 0 {
				return fields[0]
			}
		}
	}
	return ""
}
