package main

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// modeInfo is a FileInfo that carries a mode and nothing else.
type modeInfo struct{ mode fs.FileMode }

func (m modeInfo) Name() string       { return "" }
func (m modeInfo) Size() int64        { return 0 }
func (m modeInfo) Mode() fs.FileMode  { return m.mode }
func (m modeInfo) ModTime() time.Time { return time.Time{} }
func (m modeInfo) IsDir() bool        { return m.mode.IsDir() }
func (m modeInfo) Sys() any           { return nil }

// statFrom answers os.Stat from a table: a listed path has that mode, every
// other path is a directory open to everyone.
func statFrom(modes map[string]fs.FileMode) func(string) (os.FileInfo, error) {
	return func(path string) (os.FileInfo, error) {
		if mode, ok := modes[path]; ok {
			if mode == 0 {
				return nil, &fs.PathError{Op: "stat", Path: path, Err: fs.ErrNotExist}
			}
			return modeInfo{mode}, nil
		}
		return modeInfo{fs.ModeDir | 0o755}, nil
	}
}

func TestEdgeViewCannotRun(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		modes      map[string]fs.FileMode
		// want is a fragment of the reason; "" means the edge can run it.
		want string
	}{
		{name: "where install.sh puts it", path: "/usr/local/bin/kanea",
			modes: map[string]fs.FileMode{"/usr/local/bin/kanea": 0o755}},
		{name: "a package's path", path: "/usr/bin/kanea",
			modes: map[string]fs.FileMode{"/usr/bin/kanea": 0o755}},
		{name: "root's home, where an archive was unpacked", path: "/root/kanea",
			modes: map[string]fs.FileMode{"/root/kanea": 0o755}, want: "under /root"},
		{name: "Homebrew on Linux", path: "/home/linuxbrew/.linuxbrew/Cellar/kanea/0.45.2/bin/kanea",
			modes: map[string]fs.FileMode{}, want: "under /home"},
		{name: "a download left in /tmp", path: "/tmp/kanea",
			modes: map[string]fs.FileMode{"/tmp/kanea": 0o755}, want: "under /tmp"},
		// A prefix match on the string would hide /homestead with /home.
		{name: "a sibling of a hidden root", path: "/homestead/kanea",
			modes: map[string]fs.FileMode{"/homestead/kanea": 0o755}},
		{name: "installed under a root umask of 077", path: "/usr/local/bin/kanea",
			modes: map[string]fs.FileMode{"/usr/local/bin/kanea": 0o700}, want: "its mode is 0700"},
		{name: "a closed directory on the way", path: "/srv/private/bin/kanea",
			modes: map[string]fs.FileMode{"/srv/private/bin/kanea": 0o755, "/srv/private": fs.ModeDir | 0o750},
			want:  "/srv/private has mode 0750"},
		{name: "not there", path: "/opt/kanea",
			modes: map[string]fs.FileMode{"/opt/kanea": 0}, want: "/opt/kanea"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := edgeView{hidden: edgeHiddenRoots, stat: statFrom(tc.modes)}.cannotRun(tc.path)
			if tc.want == "" && got != "" {
				t.Errorf("the edge can run %s, got %q", tc.path, got)
			}
			if tc.want != "" && !strings.Contains(got, tc.want) {
				t.Errorf("got %q, want a reason containing %q", got, tc.want)
			}
		})
	}
}

// The roots a node's edgeView treats as hidden are these two directives' doing.
// A unit that drops one, or gains another, changes what the edge can run.
func TestEdgeHiddenRootsFollowTheUnit(t *testing.T) {
	unit := edgeService(unitOptions{binary: installedBinary})
	for _, directive := range []string{"ProtectHome=yes", "PrivateTmp=yes"} {
		if !strings.Contains(unit, directive) {
			t.Errorf("kanea-edge.service no longer sets %s; edgeHiddenRoots lists what it hid", directive)
		}
	}
}

func TestUnitBinary(t *testing.T) {
	const thisBuild, otherBuild = "this build", "another build"
	for _, tc := range []struct {
		name string
		// installed is what is already at the installed path; "" is nothing.
		installed string
		// closed is what the edge cannot run: "running", "both" or "".
		closed string
		// wantPath is "running" or "installed"; wantErr a fragment of the
		// refusal, from choose or from place.
		wantPath, wantErr string
		wantCopied        bool
	}{
		{name: "the edge can run it where it is", wantPath: "running"},
		{name: "run from a home directory on a fresh node", closed: "running",
			wantPath: "installed", wantCopied: true},
		{name: "run from a home directory, the same build installed", closed: "running",
			installed: thisBuild, wantPath: "installed"},
		{name: "run from a home directory, another build installed", closed: "running",
			installed: otherBuild, wantErr: "a different build is already there"},
		{name: "the copy is no more runnable than the original", closed: "both",
			wantErr: "cannot run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			running, installed := filepath.Join(dir, "home", "kanea"), filepath.Join(dir, "bin", "kanea")
			for _, path := range []string{running, installed} {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(running, []byte(thisBuild), 0o700); err != nil {
				t.Fatal(err)
			}
			if tc.installed != "" {
				if err := os.WriteFile(installed, []byte(tc.installed), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			// The files are real, for the copy; what the edge can see of them
			// is this view's to say, since a test's own directory is closed.
			edge := edgeView{stat: statFrom(nil)}
			switch tc.closed {
			case "running":
				edge.hidden = []string{filepath.Dir(running)}
			case "both":
				edge.hidden = []string{dir}
			}
			// The mode an operator's shell leaves behind must not decide the
			// copy's: under 077 an unfixed copy is as closed as the original.
			defer syscall.Umask(syscall.Umask(0o077))

			var printed bytes.Buffer
			chosen, err := daemonBinary{running: running, installed: installed, edge: edge}.choose()
			if err == nil {
				err = chosen.place(&out{w: &printed}, edge)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got error %v, want one containing %q", err, tc.wantErr)
				}
				if tc.installed != "" {
					// Refused means untouched: the installed build is the
					// operator's, and init is not an upgrade.
					if got, _ := os.ReadFile(installed); string(got) != tc.installed {
						t.Errorf("the installed binary now holds %q", got)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]string{"running": running, "installed": installed}[tc.wantPath]
			if chosen.path != want {
				t.Errorf("the units would name %s, want %s", chosen.path, want)
			}
			if chosen.copy != tc.wantCopied {
				t.Errorf("copy = %v, want %v", chosen.copy, tc.wantCopied)
			}
			if tc.wantPath == "running" {
				if _, err := os.Stat(installed); err == nil {
					t.Error("a binary the edge can run was copied anyway")
				}
				if printed.Len() != 0 {
					t.Errorf("nothing changed and init printed %q", printed.String())
				}
				return
			}
			info, err := os.Stat(installed)
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := os.ReadFile(installed); string(got) != thisBuild {
				t.Errorf("the installed binary holds %q, want this build", got)
			}
			if tc.wantCopied && info.Mode().Perm() != 0o755 {
				t.Errorf("the copy has mode %04o under a umask of 077, want 0755", info.Mode().Perm())
			}
			// The operator is told which binary the daemons run and why,
			// because the next `kanea upgrade` has to be run from it.
			for _, part := range []string{installed, running, "cannot run"} {
				if !strings.Contains(printed.String(), part) {
					t.Errorf("init printed %q, which does not mention %q", printed.String(), part)
				}
			}
		})
	}
}

// The installed path itself can be the closed one (mode 0700 from a root
// umask of 077). There is nowhere better to copy it to, so it is refused
// with what to change.
func TestUnitBinaryRefusesAClosedInstalledPath(t *testing.T) {
	_, err := daemonBinary{
		running: installedBinary, installed: installedBinary,
		edge: edgeView{stat: statFrom(map[string]fs.FileMode{installedBinary: 0o700})},
	}.choose()
	if err == nil || !strings.Contains(err.Error(), "chmod 0755") || !strings.Contains(err.Error(), "its mode is 0700") {
		t.Fatalf("got %v, want a refusal that names the mode and the chmod", err)
	}
}
