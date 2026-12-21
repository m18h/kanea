package provision

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// The id-mapping tools (PRD §5.2.12, v1.132).
//
// rootlesskit execs newuidmap and newgidmap to give the build daemon its
// subordinate id range, and exits when either is missing. Neither is a
// component: they are setuid helpers from the distribution's shadow suite,
// which only the distribution's package manager can place and keep patched.
// A minimal Debian or Ubuntu image does not carry them.
//
// The install used to log one warning about that and report success, which
// left a node with a build daemon restarting every five seconds for good. One
// node did it 330,000 times before anybody looked.

// idMapTools are the two helpers, both from the one package.
var idMapTools = []string{"newuidmap", "newgidmap"}

// idMapPackage is one package manager's way of supplying the tools.
type idMapPackage struct {
	// manager is the executable; pkg is the package that carries the tools.
	manager, pkg string
	// install and refresh are whole argument lists, fixed at compile time.
	// refresh, when set, is run once after a failed install, before a second
	// attempt.
	install, refresh []string
}

// idMapPackages is tried in order; the first manager present decides.
var idMapPackages = []idMapPackage{{
	manager: "apt-get", pkg: "uidmap",
	// The lock timeout is for a cloud image's first minutes, when
	// unattended-upgrades holds dpkg's lock and an install without it fails
	// at once.
	install: []string{"install", "-y", "--no-install-recommends", "-o", "DPkg::Lock::Timeout=120", "uidmap"},
	// A fresh image ships with no package lists, and there the install fails
	// with "unable to locate package". Refreshing only after a failure keeps
	// the common case to one command.
	refresh: []string{"update"},
}, {
	manager: "dnf", pkg: "shadow-utils",
	install: []string{"install", "-y", "shadow-utils"},
}}

// IDMapFix is what an operator runs when the tools are missing. One constant,
// because the install's refusal and `kanea doctor` must name the same thing.
const IDMapFix = "apt-get install uidmap (Debian, Ubuntu) or dnf install shadow-utils (RHEL, Fedora)"

// packageToolTimeout bounds one package-manager command: a lock wait, a
// download of a few hundred kilobytes and a postinst.
const packageToolTimeout = 5 * time.Minute

// IDMapResult is what EnsureIDMapTools did, for the caller to print.
type IDMapResult struct {
	// Installed is the package this call installed; empty when the tools
	// were already there.
	Installed string
	// Kept is the package this call marked as manually installed; empty when
	// it already was, or when the node has no such notion.
	Kept string
	// Warning is a marking that failed. The tools are present either way.
	Warning string
}

// MissingIDMapTool names the first id-mapping tool that is not installed, or
// "" when both are.
func MissingIDMapTool() string {
	return idMapper{look: lookupTool}.missing()
}

// EnsureIDMapTools makes newuidmap and newgidmap available, installing the
// distribution's package when they are not.
//
// offline is an install from a bundle, which downloads nothing: there a
// missing tool is refused with the command to run, before anything is
// unpacked. So is a node with no package manager this knows. Refused rather
// than warned about (R21's rule): an install that goes on produces a build
// daemon that cannot start, on a node that looks finished.
//
// A package that is present but only as another package's dependency is
// marked as manually installed. That is how the tools leave a working node:
// they arrive with podman or buildah, and `apt autoremove` takes them when
// those go.
func EnsureIDMapTools(ctx context.Context, offline bool) (IDMapResult, error) {
	return idMapper{look: lookupTool, run: runPackageTool}.ensure(ctx, offline)
}

// idMapper is EnsureIDMapTools with its two reaches into the host injected.
type idMapper struct {
	look func(name string) (string, error)
	run  func(ctx context.Context, path string, args ...string) ([]byte, error)
}

func (m idMapper) missing() string {
	for _, tool := range idMapTools {
		if _, err := m.look(tool); err != nil {
			return tool
		}
	}
	return ""
}

func (m idMapper) ensure(ctx context.Context, offline bool) (IDMapResult, error) {
	missing := m.missing()
	if missing == "" {
		return m.keep(ctx), nil
	}
	const why = "is not installed, and the rootless build daemon cannot start without it"
	if offline {
		return IDMapResult{}, fmt.Errorf("%s %s; an install from a bundle downloads nothing, "+
			"so install it first: %s", missing, why, IDMapFix)
	}
	for _, p := range idMapPackages {
		path, err := m.look(p.manager)
		if err != nil {
			continue
		}
		if err := m.install(ctx, path, p); err != nil {
			return IDMapResult{}, err
		}
		if still := m.missing(); still != "" {
			return IDMapResult{}, fmt.Errorf("%s installed the %s package and %s is still not found; "+
				"install the package that carries it, then run this again", p.manager, p.pkg, still)
		}
		return IDMapResult{Installed: p.pkg}, nil
	}
	return IDMapResult{}, fmt.Errorf("%s %s; this node has neither apt-get nor dnf to install it with, "+
		"so install the package that carries it (%s), then run this again", missing, why, IDMapFix)
}

// install runs the package manager, refreshing its lists once if the first
// attempt fails.
func (m idMapper) install(ctx context.Context, path string, p idMapPackage) error {
	out, err := m.run(ctx, path, p.install...)
	if err != nil && p.refresh != nil {
		if out, err = m.run(ctx, path, p.refresh...); err == nil {
			out, err = m.run(ctx, path, p.install...)
		}
	}
	if err != nil {
		return fmt.Errorf("install the %s package (newuidmap and newgidmap, for rootless builds): %w: %s; "+
			"run `%s install %s` yourself, then run this again",
			p.pkg, err, lastLine(out), p.manager, p.pkg)
	}
	return nil
}

// keep marks an apt-installed uidmap as manually installed when it is only
// there as a dependency. A node without apt-mark has nothing to mark.
func (m idMapper) keep(ctx context.Context) IDMapResult {
	const pkg = "uidmap"
	mark, err := m.look("apt-mark")
	if err != nil {
		return IDMapResult{}
	}
	out, err := m.run(ctx, mark, "showauto", pkg)
	if err != nil || strings.TrimSpace(string(out)) != pkg {
		return IDMapResult{}
	}
	if out, err := m.run(ctx, mark, "manual", pkg); err != nil {
		return IDMapResult{Warning: fmt.Sprintf("could not mark the %s package as manually installed "+
			"(%v: %s); `apt autoremove` may remove it, and builds with it", pkg, err, lastLine(out))}
	}
	return IDMapResult{Kept: pkg}
}

// runPackageTool runs one package-manager command and returns its output.
func runPackageTool(ctx context.Context, path string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, packageToolTimeout)
	defer cancel()
	// #nosec G204: the path comes from lookupTool, and every argument list is
	// a compile-time constant in this file.
	cmd := exec.CommandContext(ctx, path, args...)
	// A package's configuration step must never stop to ask a question on a
	// terminal `kanea init` is in the middle of using.
	cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
	return cmd.CombinedOutput()
}

// lastLine is the last non-empty line of a command's output: for a package
// manager, the one that says why.
func lastLine(out []byte) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}
