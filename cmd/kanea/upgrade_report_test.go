package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUpgradeHeadlineSaysWhereTheNodeIsGoing(t *testing.T) {
	cases := []struct {
		name            string
		running, target string
		dryRun          bool
		want            string
	}{
		{"an upgrade", "v0.43.0", "v0.44.0", false,
			"Upgrading this node from v0.43.0 to v0.44.0."},
		{"a daemon that reports no version", "", "v0.44.0", false,
			"Upgrading this node to v0.44.0."},
		{"a permitted downgrade is not called an upgrade", "v0.44.0", "v0.43.0", false,
			"Downgrading this node from v0.44.0 to v0.43.0."},
		{"already there", "v0.44.0", "v0.44.0", false,
			"kanead already runs v0.44.0; restarting both daemons onto it is harmless."},
		{"a dry run", "v0.43.0", "v0.44.0", true,
			"Dry run, nothing changes: this node would be upgraded from v0.43.0 to v0.44.0."},
		{"a dry run that is already there", "v0.44.0", "v0.44.0", true,
			"Dry run, nothing changes: kanead already runs v0.44.0 and would be restarted onto it."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := upgradeHeadline(tc.running, tc.target, tc.dryRun); got != tc.want {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}

// Only a copy this restart took is this upgrade's: one left by an earlier
// upgrade must not be reported as a migration that just ran.
func TestMigrationCopiesAreTheOnesThisRestartTook(t *testing.T) {
	dir := t.TempDir()
	restart := time.Now()
	write := func(name string, at time.Time) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write(stateFile, restart.Add(time.Second))
	write(migrationCopyPrefix+"2-20260101T000000Z", restart.Add(-30*24*time.Hour))
	fresh := write(migrationCopyPrefix+"3-20261201T082141Z", restart.Add(2*time.Second))
	if err := os.Mkdir(filepath.Join(dir, migrationCopyPrefix+"dir"), 0o700); err != nil {
		t.Fatal(err)
	}

	got, err := migrationCopies(dir, restart)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != fresh {
		t.Errorf("copies = %q, want only %q", got, fresh)
	}

	if _, err := migrationCopies(filepath.Join(dir, "absent"), restart); err == nil {
		t.Error("a data directory that cannot be read must be an error, not \"no migration ran\"")
	}
}

func TestUpgradeReportStatesWhatHappened(t *testing.T) {
	const notes = "https://github.com/m18h/kanea/releases/tag/v0.44.0"
	const next = "Each release pins its host components: `sudo kanea install --dry-run` shows\n" +
		"whether one needs to move, and `sudo kanea doctor` checks the node."
	cases := []struct {
		name   string
		report upgradeReport
		want   string
	}{
		{
			name:   "an upgrade with no migration",
			report: upgradeReport{from: "v0.43.0", to: "v0.44.0", dataDir: "/var/lib/kanea", notesURL: notes},
			want: "UPGRADE SUCCEEDED: this node went from v0.43.0 to v0.44.0.\n" +
				"Running allocs were not touched, and no schema migration ran.\n" +
				"\n" +
				"What changed: " + notes + "\n" + next,
		},
		{
			name: "a migration names its copy and the way back",
			report: upgradeReport{from: "v0.43.0", to: "v0.44.0", dataDir: "/var/lib/kanea",
				copies: []string{"/var/lib/kanea/state.db.pre-v2-20261201T082141Z"}, notesURL: notes},
			want: "UPGRADE SUCCEEDED: this node went from v0.43.0 to v0.44.0.\n" +
				"Running allocs were not touched.\n" +
				"\n" +
				"The state schema was migrated. kanead took a copy of the state first:\n" +
				"  /var/lib/kanea/state.db.pre-v2-20261201T082141Z\n" +
				"Delete it once this upgrade is confirmed good. To go back to it instead:\n" +
				"stop kanead, move it over /var/lib/kanea/state.db and run the\n" +
				"previous binary.\n" +
				"\n" +
				"What changed: " + notes + "\n" + next,
		},
		{
			name: "a data directory that cannot be read is said, not guessed",
			report: upgradeReport{from: "v0.43.0", to: "v0.44.0", dataDir: "/srv/kanea",
				copiesErr: errors.New("permission denied")},
			want: "UPGRADE SUCCEEDED: this node went from v0.43.0 to v0.44.0.\n" +
				"Running allocs were not touched. Whether a schema migration ran could not\n" +
				"be read from /srv/kanea (permission denied): if one did, its\n" +
				"pre-migration copy is there and `journalctl -u kanead` names it.\n" +
				"\n" + next,
		},
		{
			name:   "a restart onto the same version says that is what it was",
			report: upgradeReport{from: "v0.44.0", to: "v0.44.0", dataDir: "/var/lib/kanea", notesURL: notes},
			want: "UPGRADE SUCCEEDED: both daemons restarted on v0.44.0, the version they already ran.\n" +
				"Running allocs were not touched, and no schema migration ran.",
		},
		{
			name:   "a daemon that reported no version before",
			report: upgradeReport{to: "v0.44.0", dataDir: "/var/lib/kanea"},
			want: "UPGRADE SUCCEEDED: this node is on v0.44.0.\n" +
				"Running allocs were not touched, and no schema migration ran.\n" +
				"\n" + next,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := strings.Join(tc.report.lines(), "\n"); got != tc.want {
				t.Errorf("got:\n%s\n\nwant:\n%s", got, tc.want)
			}
		})
	}
}

// A failure leaves the node somewhere different at every step, and the error
// is the only thing that says where: it must name the step, keep the cause,
// and say what is running now.
func TestUpgradeFailureSaysHowFarItGot(t *testing.T) {
	cause := errors.New("the cause")
	cases := []struct {
		name string
		step upgradeStep
		want []string
	}{
		{"the download", stepDownload, []string{
			"UPGRADE FAILED while downloading v0.44.0: the cause\n",
			"Nothing on this node was changed: both daemons still run v0.43.0.",
		}},
		{"the backup", stepBackup, []string{
			"UPGRADE FAILED while taking the pre-upgrade backup: the cause\n",
			"Nothing was restarted: both daemons still run v0.43.0. The installed binary is v0.44.0.",
			"--skip-backup",
		}},
		{"the edge", stepEdge, []string{
			"UPGRADE FAILED while restarting kanea-edge: the cause\n",
			"ingress may be down", "journalctl -u kanea-edge",
			"kanead was not restarted and still runs v0.43.0.",
		}},
		{"the control plane", stepKanead, []string{
			"UPGRADE FAILED while restarting kanead: the cause\n",
			"kanea-edge runs v0.44.0 and keeps serving the routes it last read",
			"journalctl -u kanead", "pre-migration copy",
		}},
		{"a daemon that came back on another binary", stepVersion, []string{
			"UPGRADE FAILED while confirming the version: the cause\n",
			"its unit runs a different binary", "systemctl cat kanead",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := upgradeFailed(tc.step, cause, "v0.43.0", "v0.44.0")
			if !errors.Is(err, cause) {
				t.Error("the failure does not wrap its cause")
			}
			got := err.Error()
			if !strings.HasPrefix(got, tc.want[0]) {
				t.Errorf("got:\n%s\n\nwant it to open with %q", got, tc.want[0])
			}
			for _, part := range tc.want[1:] {
				if !strings.Contains(got, part) {
					t.Errorf("got:\n%s\n\nwant it to say %q", got, part)
				}
			}
		})
	}
}
