package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/m18h/kanea/internal/provision"
)

// dryRunOutput runs `kanea install --dry-run --only buildkit` against a prefix
// and returns what it printed. Only the image component, so nothing is fetched:
// a dry run verifies an artefact by downloading it, and an image by nothing.
func dryRunOutput(t *testing.T, prefix string, extra ...string) string {
	t.Helper()
	captured, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = captured
	t.Cleanup(func() { os.Stdout = stdout })

	args := append([]string{"--dry-run", "--only", "buildkit", "--prefix", prefix}, extra...)
	runErr := runInstall(args)
	os.Stdout = stdout
	if err := captured.Close(); err != nil {
		t.Fatal(err)
	}
	if runErr != nil {
		t.Fatalf("kanea install %s: %v", strings.Join(args, " "), runErr)
	}
	printed, err := os.ReadFile(captured.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(printed)
}

// installedImage leaves a prefix the way an install of the pinned buildkit
// does: its files in place and its receipt beside them. The receipt is written
// out by hand because its shape is a contract with every node already
// installed, and a dry run on one of those is what this is about.
func installedImage(t *testing.T, prefix string) {
	t.Helper()
	manifest, err := provision.Load()
	if err != nil {
		t.Fatal(err)
	}
	selected, err := manifest.Select([]string{"buildkit"})
	if err != nil || len(selected) != 1 {
		t.Fatalf("select buildkit: %v (%d components)", err, len(selected))
	}
	c := selected[0]
	arch := provision.HostArch()
	for _, f := range c.ResolveFiles(arch) {
		if f.To == "" || f.From == "." {
			continue
		}
		path := filepath.Join(prefix, f.To)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("installed"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	receipt, err := json.Marshal(map[string]string{
		"name": c.Name, "version": c.Version, "kind": string(c.Kind), "arch": arch, "pin": c.Digest,
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(prefix, ".receipts")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, c.Name+".json"), receipt, 0o600); err != nil {
		t.Fatal(err)
	}
}

// `kanea upgrade` ends by sending the operator to `kanea install --dry-run` to
// see "whether one needs to move". For the build daemon the answer was "would
// install" on every node, installed or not, beside a doctor reporting it at
// its pin.
func TestADryRunSaysWhetherAnImageComponentWouldMove(t *testing.T) {
	if !provision.SupportedArch(provision.HostArch()) {
		t.Skipf("Kanea publishes nothing for %s", provision.HostArch())
	}

	// The closing line is a claim about the rows above it. It said every
	// artefact had resolved on runs where every row was "up-to-date" and
	// nothing had been asked for.
	const (
		wouldMove = "Dry run: every artefact that would be installed resolved and matched its pinned hash. Nothing was written.\n"
		atThePin  = "Dry run: every component is already at its pinned version. Nothing was written.\n"
	)

	t.Run("not installed", func(t *testing.T) {
		got := dryRunOutput(t, t.TempDir())
		if !strings.Contains(got, string(provision.ActionPlanned)) {
			t.Errorf("an empty prefix was not told the image would be installed:\n%s", got)
		}
		if !strings.HasSuffix(got, wouldMove) {
			t.Errorf("a run with something to install did not end on %q:\n%s", wouldMove, got)
		}
	})

	t.Run("installed at the pin", func(t *testing.T) {
		prefix := t.TempDir()
		installedImage(t, prefix)
		got := dryRunOutput(t, prefix)
		if strings.Contains(got, string(provision.ActionPlanned)) || !strings.Contains(got, string(provision.ActionCurrent)) {
			t.Errorf("an image at its pinned digest was not reported as up to date:\n%s", got)
		}
		if !strings.HasSuffix(got, atThePin) {
			t.Errorf("a run with nothing to install did not end on %q:\n%s", atThePin, got)
		}
	})

	t.Run("installed at the pin, with --force", func(t *testing.T) {
		prefix := t.TempDir()
		installedImage(t, prefix)
		got := dryRunOutput(t, prefix, "--force")
		if !strings.Contains(got, string(provision.ActionPlanned)) {
			t.Errorf("--force reinstalls, and the dry run did not say so:\n%s", got)
		}
	})

	t.Run("installed, then removed from the prefix", func(t *testing.T) {
		prefix := t.TempDir()
		installedImage(t, prefix)
		if err := os.RemoveAll(filepath.Join(prefix, "bin")); err != nil {
			t.Fatal(err)
		}
		got := dryRunOutput(t, prefix)
		if !strings.Contains(got, string(provision.ActionPlanned)) {
			t.Errorf("a receipt with no files behind it was believed:\n%s", got)
		}
	})
}
