package provision

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// fakeHost is a node as idMapper sees it: which executables exist, and what
// each command does when run. Installing the package makes the tools appear,
// as on a real node.
type fakeHost struct {
	present map[string]bool
	// fail maps a command line to the output it fails with.
	fail map[string]string
	// failOnce is fail for the first run of that command line only.
	failOnce map[string]string
	// auto is what `apt-mark showauto uidmap` prints.
	auto string
	// installsNothing makes a successful install leave the tools missing.
	installsNothing bool
	ran             []string
}

func (h *fakeHost) look(name string) (string, error) {
	if h.present[name] {
		return "/usr/bin/" + name, nil
	}
	return "", errors.New(name + " not found")
}

func (h *fakeHost) run(_ context.Context, path string, args ...string) ([]byte, error) {
	line := strings.TrimPrefix(path, "/usr/bin/") + " " + strings.Join(args, " ")
	h.ran = append(h.ran, line)
	if out, ok := h.failOnce[line]; ok {
		delete(h.failOnce, line)
		return []byte(out), errors.New("exit status 100")
	}
	if out, ok := h.fail[line]; ok {
		return []byte(out), errors.New("exit status 100")
	}
	switch {
	case strings.Contains(line, " install ") && !h.installsNothing:
		h.present["newuidmap"], h.present["newgidmap"] = true, true
	case line == "apt-mark showauto uidmap":
		return []byte(h.auto), nil
	}
	return nil, nil
}

const (
	aptInstall = "apt-get install -y --no-install-recommends -o DPkg::Lock::Timeout=120 uidmap"
	dnfInstall = "dnf install -y shadow-utils"
)

func TestEnsureIDMapTools(t *testing.T) {
	both := func(extra ...string) map[string]bool {
		m := map[string]bool{"newuidmap": true, "newgidmap": true}
		for _, e := range extra {
			m[e] = true
		}
		return m
	}
	only := func(names ...string) map[string]bool {
		m := map[string]bool{}
		for _, n := range names {
			m[n] = true
		}
		return m
	}

	for _, tc := range []struct {
		name    string
		host    fakeHost
		offline bool
		want    IDMapResult
		wantErr []string
		wantRan []string
	}{
		{name: "already there, on a node without apt", host: fakeHost{present: both()}},
		{name: "already there and manually installed",
			host:    fakeHost{present: both("apt-get", "apt-mark")},
			wantRan: []string{"apt-mark showauto uidmap"}},
		// How the tools left a working node: they had come with buildah, and
		// `apt autoremove` took them when it went.
		{name: "already there as another package's dependency",
			host:    fakeHost{present: both("apt-get", "apt-mark"), auto: "uidmap\n"},
			want:    IDMapResult{Kept: "uidmap"},
			wantRan: []string{"apt-mark showauto uidmap", "apt-mark manual uidmap"}},
		{name: "a marking that fails is a warning, not a failed install",
			host: fakeHost{present: both("apt-mark"), auto: "uidmap\n",
				fail: map[string]string{"apt-mark manual uidmap": "E: Could not open extended_states"}},
			want: IDMapResult{Warning: "could not mark the uidmap package as manually installed " +
				"(exit status 100: E: Could not open extended_states); `apt autoremove` may remove it, and builds with it"},
			wantRan: []string{"apt-mark showauto uidmap", "apt-mark manual uidmap"}},

		{name: "missing on Debian",
			host:    fakeHost{present: only("apt-get", "apt-mark")},
			want:    IDMapResult{Installed: "uidmap"},
			wantRan: []string{aptInstall}},
		{name: "one of the two missing is missing",
			host:    fakeHost{present: only("newuidmap", "apt-get")},
			want:    IDMapResult{Installed: "uidmap"},
			wantRan: []string{aptInstall}},
		// A fresh cloud image has no package lists: the install fails, the
		// lists are refreshed once, and the second attempt is the real one.
		{name: "missing on a Debian image with no package lists",
			host: fakeHost{present: only("apt-get"),
				failOnce: map[string]string{aptInstall: "E: Unable to locate package uidmap"}},
			want:    IDMapResult{Installed: "uidmap"},
			wantRan: []string{aptInstall, "apt-get update", aptInstall}},
		{name: "missing on Fedora",
			host:    fakeHost{present: only("dnf")},
			want:    IDMapResult{Installed: "shadow-utils"},
			wantRan: []string{dnfInstall}},

		{name: "the install fails after a refresh",
			host: fakeHost{present: only("apt-get"),
				fail: map[string]string{aptInstall: "Reading package lists...\nE: Unable to locate package uidmap\n"}},
			wantErr: []string{"E: Unable to locate package uidmap", "run `apt-get install uidmap` yourself"},
			wantRan: []string{aptInstall, "apt-get update", aptInstall}},
		{name: "the refresh itself fails",
			host: fakeHost{present: only("apt-get"), fail: map[string]string{
				aptInstall:       "E: Unable to locate package uidmap",
				"apt-get update": "E: Failed to fetch http://deb.debian.org/debian/dists/bookworm/InRelease",
			}},
			wantErr: []string{"E: Failed to fetch", "run `apt-get install uidmap` yourself"},
			wantRan: []string{aptInstall, "apt-get update"}},
		{name: "dnf fails, and nothing is refreshed",
			host:    fakeHost{present: only("dnf"), fail: map[string]string{dnfInstall: "Error: Unable to find a match"}},
			wantErr: []string{"Error: Unable to find a match", "run `dnf install shadow-utils` yourself"},
			wantRan: []string{dnfInstall}},
		{name: "the package installs and the tool is still not there",
			host:    fakeHost{present: only("apt-get"), installsNothing: true},
			wantErr: []string{"apt-get installed the uidmap package and newuidmap is still not found"},
			wantRan: []string{aptInstall}},
		{name: "no package manager this knows",
			host:    fakeHost{present: only("zypper")},
			wantErr: []string{"newuidmap is not installed", "neither apt-get nor dnf", IDMapFix}},
		// A bundle downloads nothing, and that includes a package.
		{name: "missing on an install from a bundle",
			host: fakeHost{present: only("apt-get")}, offline: true,
			wantErr: []string{"newuidmap is not installed", "downloads nothing", IDMapFix}},
		{name: "present on an install from a bundle",
			host: fakeHost{present: both("apt-mark"), auto: "uidmap\n"}, offline: true,
			want:    IDMapResult{Kept: "uidmap"},
			wantRan: []string{"apt-mark showauto uidmap", "apt-mark manual uidmap"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := tc.host
			got, err := idMapper{look: host.look, run: host.run}.ensure(context.Background(), tc.offline)
			if len(tc.wantErr) > 0 {
				if err == nil {
					t.Fatalf("no error, want one saying %q", tc.wantErr)
				}
				for _, want := range tc.wantErr {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error does not say %q:\n%v", want, err)
					}
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("result = %+v, want %+v", got, tc.want)
			}
			if strings.Join(host.ran, "\n") != strings.Join(tc.wantRan, "\n") {
				t.Errorf("ran:\n  %s\nwant:\n  %s", strings.Join(host.ran, "\n  "), strings.Join(tc.wantRan, "\n  "))
			}
		})
	}
}
