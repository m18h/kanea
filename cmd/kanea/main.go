// Command kanea is the single binary of the Kanea platform: control plane
// (agent), ingress (edge), MCP server, and CLI; all subcommands of one
// static binary (PRD §2, G1).
//
// See PRD.md (the project north star) and AGENTS.md before making any
// architectural change. Deviations require a PRD amendment first.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"syscall"
	"text/tabwriter"
)

// version is injected at build time:
//
//	go build -ldflags "-X main.version=vX.Y.Z" ./cmd/kanea
var version = "0.0.0-dev"

type command struct {
	name string
	desc string
	run  func(args []string) error
}

// commands is the CLI surface defined in PRD §16.2, in usage order.
//
// The order here is for whoever reads this file: it runs roughly install →
// deploy → observe → administer, which is the order the commands are learned
// in. printUsage sorts alphabetically for whoever reads the *help*, where a
// narrative order is no help at all: you are looking up a name you half
// remember, and only one of these orders lets you find it. Dispatch scans this
// slice and does not care either way.
var commands = []command{
	{"init", "interactive first-install: config, auth, deps/kernel/NTP checks, key ceremony", runInit},
	{"install", "install the pinned host components: containerd, runc, buildkit", runInstall},
	{"bundle", "author an offline component bundle for an air-gapped node: create", runBundle},
	{"agent", "run the control-plane daemon (kanead)", runAgent},
	{"edge", "run the edge ingress proxy (kanea-edge, separate process)", runEdge},
	{"doctor", "verify node health: deps, versions, disk, clock", runDoctor},
	{"config", "node configuration: migrate (convert a pre-v0.40 unit's flags into /etc/kanea/kanea.hcl)", runConfig},
	{"firewall", "print the host-firewall rules this node's workloads need (it never applies them)", runFirewall},
	{"plan", "dry-run diff of a job spec; selectors (shop, shop/web) scope it", runPlan},
	{"run", "apply a job spec or just the selected services (shop/web …); alias: apply", runRun},
	{"stop", "stop a service (scale to zero; --rm deletes it)", runStop},
	{"remove", "delete a service declaration (asks first; volume data is kept); alias: rm", runRemove},
	{"start", "start a stopped service (one replica unless a count is given)", runStart},
	{"deploy", "point an existing service at a new image, leaving its spec alone", runDeploy},
	{"restart", "roll a service's allocs through its update policy", runRestart},
	{"ps", "list allocations (-a adds stopped and not-yet-created)", runPs},
	{"describe", "one service in full: spec, routes, allocs, stats, events", runDescribe},
	{"status", "service and platform status", runStatus},
	{"logs", "stream service logs", runLogs},
	{"exec", "debug shell into an alloc (admin-only, audited)", runExec},
	{"debug", "debug container beside an alloc, for an image with no shell (admin-only, audited)", runDebug},
	{"scale", "manually scale a service", runScale},
	{"build", "trigger a build pipeline", runBuild},
	{"functions", "wasm functions: list (triggers, invocation rate, status)", runFunctions},
	{"images", "the node's containerd images: size, age, in-use; --clean removes unused ones", runImages},
	{"project", "project operations: sync, builds, remove", runProject},
	{"backup", "backup create|list|verify", runBackup},
	{"restore", "restore state from a snapshot", runRestore},
	{"secret", "manage secrets: put, ls, rm (write-only; there is no get)", runSecret},
	{"volume", "list volumes: storage resources, their mounts, usage and budgets", runVolume},
	{"ca", "this node's self-signed CA, to install on your devices: show, info", runCA},
	{"cert", "the certificates this node serves: list (names, issuer, expiry, status), renew", runCert},
	{"user", "manage accounts: add, ls, rm", runUser},
	{"token", "manage API tokens: create, ls, rm", runToken},
	{"upgrade", "fetch + verify the latest release, drain edge, restart, migrate (--check, --no-fetch)", runUpgrade},
	{"mcp", "stdio MCP server for local AI agents", runMCP},
	{"ui", "open the dashboard URL", runUI},
	{"version", "print version and exit", runVersion},
}

func main() {
	err := run(os.Args[1:])
	if err == nil {
		return
	}
	// A command that ran something else propagates its exit code and says
	// nothing: `kanea exec web -- test -f /x` has to be usable in a script, and
	// printing "kanea: exit status 1" over a program's own output would make it
	// unusable in one.
	var coded interface{ ExitCode() int }
	if errors.As(err, &coded) {
		os.Exit(coded.ExitCode())
	}
	fmt.Fprintln(os.Stderr, "kanea:", err)
	os.Exit(1)
}

// aliases map a second spelling onto a command, resolved before dispatch:
// one table entry, one handler, so the spellings cannot drift (PRD v1.52).
// The usage output deliberately keeps one row per verb; the alias rides the
// target's description instead.
var aliases = map[string]string{"apply": "run", "rm": "remove"}

// installers are the commands that put files on the host for other users to
// read and run (PRD §5.2.12, v1.134): the build daemon's user executes what
// `kanea install` unpacks, and the edge's user executes the binary `kanea
// upgrade` replaces and reads the config `kanea init` writes.
//
// They run under installUmask, not the caller's. Under a root umask of 077
// every 0755 and 0644 these commands asked for came out 0700 and 0600: an
// install whose build daemon could not be executed, and an upgrade that took
// the edge down by replacing its binary with one it could not run. A umask
// only removes bits, so nothing they create closed (the master key at 0600,
// the data directory at 0750) is opened by this.
//
// Every other command leaves the umask alone: `kanea ca export` and `kanea
// bundle create` write the operator's own files, under the operator's umask.
var installers = map[string]bool{"init": true, "install": true, "upgrade": true, "config": true}

// installUmask is the one systemd runs the daemons under, so a file an
// installer writes has the mode the same line would give it in kanead.
const installUmask = 0o022

func run(args []string) error {
	if len(args) == 0 {
		return printUsage(os.Stdout)
	}
	name := args[0]
	if target, ok := aliases[name]; ok {
		name = target
	}
	for _, c := range commands {
		if c.name == name {
			if installers[name] {
				syscall.Umask(installUmask)
			}
			return c.run(args[1:])
		}
	}
	if err := printUsage(os.Stderr); err != nil {
		return err
	}
	// The one unknown command with a known cause: the container image's
	// entrypoint is kanea, and a CI runner that hands its job script to a
	// shell as the container command (GitLab's docker executor does) turns
	// that shell invocation into `kanea sh`.
	if name == "sh" || name == "bash" {
		return fmt.Errorf(`unknown command %q (a CI runner passing its job script through a shell? the image's entrypoint is kanea - in GitLab use image: {name: ..., entrypoint: [""]})`, args[0])
	}
	return fmt.Errorf("unknown command %q", args[0])
}

func runVersion([]string) error {
	_, err := fmt.Fprintln(os.Stdout, "kanea", version)
	return err
}

func printUsage(w io.Writer) error {
	if _, err := fmt.Fprintln(w, "kanea: lightweight container orchestration in one binary"); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(w, "\nUsage: kanea <command> [args]\n\nCommands:"); err != nil {
		return err
	}
	// Alphabetical, not the slice's narrative order. Help is a lookup, and a
	// reader scanning for a name they half remember needs it where the alphabet
	// says it is. Sorted here rather than by reordering `commands` so that file
	// keeps its own useful ordering, and so dispatch is untouched.
	sorted := append([]command(nil), commands...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].name < sorted[j].name })

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, c := range sorted {
		if _, err := fmt.Fprintf(tw, "  %s\t%s\n", c.name, c.desc); err != nil {
			return err
		}
	}
	return tw.Flush()
}
