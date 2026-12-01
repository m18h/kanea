package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// migrationCopyPrefix starts the name of every pre-migration copy kanead
// takes (migrateAtStart): the schema version it was migrating to and a
// timestamp follow. `kanea upgrade` finds the copy by it, so the two share it.
const migrationCopyPrefix = stateFile + ".pre-v"

// upgradeHeadline is the first line of `kanea upgrade`: where the node is and
// where the command is about to take it. running is the daemon's version,
// target the binary the daemons will restart onto.
func upgradeHeadline(running, target string, dryRun bool) string {
	verb, would := "Upgrading", "be upgraded"
	if compareReleaseTags(target, running) < 0 {
		verb, would = "Downgrading", "be downgraded"
	}
	switch {
	case dryRun && running == target:
		return fmt.Sprintf("Dry run, nothing changes: kanead already runs %s and would be restarted onto it.", target)
	case dryRun:
		return fmt.Sprintf("Dry run, nothing changes: this node would %s from %s to %s.", would, running, target)
	case running == target:
		// Not an error: the units may still need restarting after a package
		// upgrade that replaced the binary in place, and a restart is harmless.
		return fmt.Sprintf("kanead already runs %s; restarting both daemons onto it is harmless.", target)
	case running == "":
		return fmt.Sprintf("%s this node to %s.", verb, target)
	default:
		return fmt.Sprintf("%s this node from %s to %s.", verb, running, target)
	}
}

// migrationCopies lists the pre-migration copies kanead has written to the
// data directory since a moment the caller chose, which for `kanea upgrade` is
// the restart. kanead takes the copy before it migrates and refuses to start
// when it cannot, so "none" is "no migration ran" and not "nobody looked".
func migrationCopies(dataDir string, since time.Time) ([]string, error) {
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		return nil, err
	}
	// A filesystem may keep modification times to the second.
	since = since.Truncate(time.Second)
	var copies []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), migrationCopyPrefix) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue // removed between the listing and the stat
		}
		if !info.ModTime().Before(since) {
			copies = append(copies, filepath.Join(dataDir, entry.Name()))
		}
	}
	return copies, nil
}

// upgradeReport is what `kanea upgrade` knows once kanead answers again, on
// the version it was restarted onto. It ends the command, so it opens with the
// verdict and states what happened rather than what may have: whether a schema
// migration ran and where its copy is, and what to look at next.
type upgradeReport struct {
	from, to string // the daemon's version before and after the restart
	dataDir  string
	// copies are the pre-migration copies this restart took; copiesErr is why
	// that could not be read, in which case the report says so and guesses
	// nothing.
	copies    []string
	copiesErr error
	notesURL  string // the release's page; empty when `to` names no release
}

func (r upgradeReport) lines() []string {
	var out []string
	moved := r.from != r.to
	switch {
	case !moved:
		out = append(out, fmt.Sprintf("UPGRADE SUCCEEDED: both daemons restarted on %s, the version they already ran.", r.to))
	case r.from == "":
		out = append(out, fmt.Sprintf("UPGRADE SUCCEEDED: this node is on %s.", r.to))
	default:
		out = append(out, fmt.Sprintf("UPGRADE SUCCEEDED: this node went from %s to %s.", r.from, r.to))
	}

	switch {
	case r.copiesErr != nil:
		out = append(out,
			"Running allocs were not touched. Whether a schema migration ran could not",
			fmt.Sprintf("be read from %s (%v): if one did, its", r.dataDir, r.copiesErr),
			"pre-migration copy is there and `journalctl -u kanead` names it.")
	case len(r.copies) == 0:
		out = append(out, "Running allocs were not touched, and no schema migration ran.")
	default:
		out = append(out, "Running allocs were not touched.", "",
			"The state schema was migrated. kanead took a copy of the state first:")
		for _, path := range r.copies {
			out = append(out, "  "+path)
		}
		out = append(out,
			"Delete it once this upgrade is confirmed good. To go back to it instead:",
			fmt.Sprintf("stop kanead, move it over %s and run the", filepath.Join(r.dataDir, stateFile)),
			"previous binary.")
	}

	if !moved {
		return out
	}
	out = append(out, "")
	if r.notesURL != "" {
		out = append(out, "What changed: "+r.notesURL)
	}
	return append(out,
		"Each release pins its host components: `sudo kanea install --dry-run` shows",
		"whether one needs to move, and `sudo kanea doctor` checks the node.")
}

// upgradeStep is where an upgrade stopped.
type upgradeStep int

const (
	stepDownload upgradeStep = iota
	stepBackup
	stepEdge
	stepKanead
	stepVersion
)

// upgradeFailure is an upgrade that stopped part way. The steps leave the node
// in different places - nothing changed, a new binary nobody runs, an edge
// that is down, a control plane that is - and "it failed" without which one is
// the message that sends an operator reading unit files at 2am. So the error
// says where it stopped, why, and what the node is running now.
type upgradeFailure struct {
	during string
	err    error
	state  []string
}

func (f *upgradeFailure) Error() string {
	return "UPGRADE FAILED while " + f.during + ": " + f.err.Error() +
		"\n  " + strings.Join(f.state, "\n  ")
}

func (f *upgradeFailure) Unwrap() error { return f.err }

// upgradeFailed describes a failure at one step. was is the version the
// daemons ran before the command, target the binary it was moving them to.
func upgradeFailed(step upgradeStep, err error, was, target string) *upgradeFailure {
	was = or(was, "the version they ran before")
	f := &upgradeFailure{err: err}
	switch step {
	case stepDownload:
		f.during = "downloading " + target
		f.state = []string{
			fmt.Sprintf("Nothing on this node was changed: both daemons still run %s.", was),
		}
	case stepBackup:
		f.during = "taking the pre-upgrade backup"
		f.state = []string{
			fmt.Sprintf("Nothing was restarted: both daemons still run %s. The installed binary is %s.", was, target),
			"`sudo kanea upgrade --skip-backup` upgrades without the backup; a schema",
			"migration still takes its own local copy.",
		}
	case stepEdge:
		f.during = "restarting kanea-edge"
		f.state = []string{
			"kanea-edge did not restart, so ingress may be down: `systemctl status kanea-edge`",
			"and `journalctl -u kanea-edge -n 50` say why.",
			fmt.Sprintf("kanead was not restarted and still runs %s. Running allocs were not touched.", was),
		}
	case stepKanead:
		f.during = "restarting kanead"
		f.state = []string{
			fmt.Sprintf("kanea-edge runs %s and keeps serving the routes it last read; running allocs", target),
			"were not touched. kanead is not answering: `journalctl -u kanead -n 50` says why,",
			"and names the pre-migration copy if a schema migration failed.",
		}
	case stepVersion:
		// The one outcome that looks like success and is not: systemd started
		// some other binary than the one this command installed or ran from.
		f.during = "confirming the version"
		f.state = []string{
			"kanead is back and answering, but its unit runs a different binary than this",
			"one: `systemctl cat kanead` shows which. Running allocs were not touched.",
		}
	}
	return f
}
