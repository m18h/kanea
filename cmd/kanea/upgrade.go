package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/m18h/kanea/internal/api"
	"github.com/m18h/kanea/internal/nodeconfig"
)

// runUpgrade is `kanea upgrade` (PRD §15.4).
//
// Since v1.59 it fetches the release it is about to become: resolve latest
// (or --version), verify sha256 + cosign-when-present against the signed
// checksums.txt, and install atomically over its own path. The fetch is
// idempotent (already at the target version means nothing to download) so
// the command is safe to run twice, which is what unblocked folding the two
// halves together. --no-fetch keeps the pre-v1.59 behaviour for a node whose
// binary a package manager owns.
//
// The restart order it has always owned: back up, drain the edge and restart
// it, then restart kanead. The edge goes first because it is the thing
// carrying traffic and it comes back in seconds; kanead goes last because it
// is the thing that will migrate the schema, and a migration should happen
// once every other moving part has already settled. Running allocs are
// untouched throughout: that is what KillMode=process in the unit is for.
// The orchestration runs under the old process image while the daemons
// restart into the new one; if a future release changes the order, its own
// release notes win.
func runUpgrade(args []string) error {
	fs := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	ep := endpointFlags(fs)
	skipBackup := fs.Bool("skip-backup", false,
		"do not take a backup first (the schema migration takes its own local copy either way)")
	dryRun := fs.Bool("dry-run", false, "print what would run and stop")
	timeout := fs.Duration("timeout", 2*time.Minute, "how long to wait for each service")
	check := fs.Bool("check", false, "report the running, installed and latest versions and stop")
	pin := fs.String("version", "", "upgrade to this release instead of the latest (vX.Y.Z)")
	allowDowngrade := fs.Bool("allow-downgrade", false,
		"permit a target older than the running daemon (the Store's schema may not support it; see docs/DR_RUNBOOK.md)")
	noFetch := fs.Bool("no-fetch", false,
		"do not download anything; restart onto whatever binary is already installed")
	requireSig := fs.Bool("require-signature", false,
		"refuse the release unless its cosign signature verifies: a missing cosign binary, "+
			"or a release published without a signature, becomes fatal instead of a note "+
			"(upgrade.require_signature in the node config sets it for good)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *pin != "" && !releaseTag.MatchString(*pin) {
		return fmt.Errorf("--version %q is not a release tag (vX.Y.Z)", *pin)
	}
	// The node's own upgrade stanza: this command and the dashboard's upgrade
	// are one mechanism, so they must agree on where releases come from. A
	// file that does not load stops here, because the daemons this is about
	// to restart would refuse it too.
	nodeCfg, err := nodeconfig.Probe(nodeconfig.DefaultPath)
	if err != nil {
		return err
	}
	upgradeFrom := resolveAgentSettings(nodeCfg)
	if upgradeFrom.upgradeRequireSignature {
		*requireSig = true
	}

	o := newOut()
	ctx := context.Background()
	if err := ep.local("upgrade",
		"it restarts this machine's kanead and kanea-edge units and installs a binary over "+
			"this machine's"); err != nil {
		return err
	}
	client, err := ep.client()
	if err != nil {
		return err
	}

	installed, err := client.Health(ctx)
	if err != nil {
		return fmt.Errorf("cannot reach kanead: %w", err)
	}
	binaryVersion := version
	source := newReleaseSource(upgradeFrom.upgradeRepo)

	if *check {
		latest, err := source.latest(ctx)
		if err != nil {
			return err
		}
		o.printf("Running version: %s\n", installed.Version)
		o.printf("Binary version:  %s\n", binaryVersion)
		o.printf("Latest release:  %s\n", latest)
		if installed.Version != latest {
			o.println("\nRun `sudo kanea upgrade` to move to it.")
		}
		return o.Err()
	}

	// target is the version the daemons are about to restart onto: the release
	// this fetches, or with --no-fetch the binary that is already installed.
	target := binaryVersion
	if !*noFetch {
		target = *pin
		if target == "" {
			if target, err = source.latest(ctx); err != nil {
				return err
			}
		}
		// A downgrade is refused by default (K-41): the Store's schema moves
		// forward-only, so the only signal a silent downgrade would produce is
		// a daemon refusing its own database at next start. The daemon's
		// version is the one that matters; the CLI binary's is the fallback.
		running := installed.Version
		if running == "" || running == "dev" {
			running = binaryVersion
		}
		if !*allowDowngrade && compareReleaseTags(target, running) < 0 {
			return fmt.Errorf("%s is older than the running daemon (%s); a downgrade can leave the "+
				"Store's schema newer than the binary. Pass --allow-downgrade if you mean it",
				target, running)
		}
	}

	// From here on the command has started, and a failure says how far it got.
	fail := func(step upgradeStep, err error) error {
		o.println()
		return upgradeFailed(step, err, installed.Version, target)
	}

	o.println(upgradeHeadline(installed.Version, target, *dryRun))
	o.println()
	switch {
	case *noFetch:
		o.printf("Using the binary that is already installed (%s); nothing is downloaded.\n", binaryVersion)
	case target == binaryVersion:
		o.printf("The installed binary is already %s; nothing to download.\n", target)
	case *dryRun:
		o.printf("would download and install %s over the %s binary\n", target, binaryVersion)
	default:
		o.printf("Downloading %s…\n", target)
		notes, err := fetchRelease(ctx, source, target, *requireSig)
		for _, note := range notes {
			o.printf("  %s\n", note)
		}
		if err != nil {
			return fail(stepDownload, err)
		}
	}

	// A dry run changes nothing, and an archive in the bucket is a change.
	if *dryRun {
		if !*skipBackup {
			o.println("would take a pre-upgrade backup")
		}
		o.println("would run: systemctl restart kanea-edge")
		o.println("would run: systemctl restart kanead")
		return o.Err()
	}

	if !*skipBackup {
		o.println("Taking a pre-upgrade backup…")
		manifest, err := client.CreateBackup(ctx, "pre-upgrade")
		switch {
		case err == nil:
			o.printf("  archive %s at index %d\n", manifest.ID, manifest.Index)
		case isNotConfigured(err):
			// Said clearly rather than swallowed. The schema migration takes its
			// own local copy, so this is not fatal, but an operator upgrading a
			// node with no backup destination should know that is what they are
			// doing.
			o.println("  no backup destination is configured on this daemon.")
			o.println("  The schema migration still takes a local copy before it runs,")
			o.println("  but nothing is leaving this node. See docs/DR_RUNBOOK.md.")
		default:
			return fail(stepBackup, err)
		}
	}

	// The edge first, and on its own: it drains and comes back in seconds,
	// and it must be current before the control plane starts publishing
	// route projections a newer format might describe differently.
	o.println("Restarting the edge proxy (kanea-edge)…")
	began := time.Now()
	if err := restartUnit(ctx, "kanea-edge", *timeout); err != nil {
		return fail(stepEdge, err)
	}
	o.printf("  restarted in %s\n", time.Since(began).Round(100*time.Millisecond))

	// kanead last. It runs the schema migration at startup, and that should
	// happen when everything else has settled.
	o.println("Restarting the control plane (kanead)…")
	began = time.Now()
	if err := restartUnit(ctx, "kanead", *timeout); err != nil {
		return fail(stepKanead, err)
	}
	// Confirmed rather than assumed. "systemctl restart returned 0" and "the
	// daemon is answering" are different facts, and only the second one means
	// the upgrade worked.
	health, err := waitForDaemon(ctx, client, *timeout)
	if err != nil {
		return fail(stepKanead, err)
	}
	o.printf("  answering at %s after %s\n", health.Version, time.Since(began).Round(100*time.Millisecond))
	if health.Version != target {
		return fail(stepVersion, fmt.Errorf("kanead answers at %s, not %s", health.Version, target))
	}

	report := upgradeReport{from: installed.Version, to: health.Version, dataDir: upgradeFrom.dataDir}
	report.copies, report.copiesErr = migrationCopies(upgradeFrom.dataDir, began)
	if releaseTag.MatchString(health.Version) {
		report.notesURL = source.base + "/releases/tag/" + health.Version
	}
	o.println()
	for _, line := range report.lines() {
		o.println(line)
	}
	return o.Err()
}

// fetchRelease downloads, verifies and installs target over this binary.
func fetchRelease(ctx context.Context, source *releaseSource, target string, requireSig bool) ([]string, error) {
	asset, err := assetName(target)
	if err != nil {
		return nil, err
	}
	binPath, err := runningBinaryPath()
	if err != nil {
		return nil, err
	}
	return source.selfUpdate(ctx, target, asset, binPath, requireSig)
}

// restartUnit restarts a systemd unit.
func restartUnit(ctx context.Context, unit string, timeout time.Duration) error {
	return systemctl(ctx, timeout, "restart", unit)
}

// healthAPI is the one call waitForDaemon needs; `kanea init`'s bootstrap
// passes its own client seam through it.
type healthAPI interface {
	Health(ctx context.Context) (api.Health, error)
}

// waitForDaemon polls health until the daemon answers or the deadline passes.
func waitForDaemon(ctx context.Context, client healthAPI, timeout time.Duration) (api.Health, error) {
	deadline := time.Now().Add(timeout)
	var last error
	for time.Now().Before(deadline) {
		health, err := client.Health(ctx)
		if err == nil {
			return health, nil
		}
		last = err
		select {
		case <-ctx.Done():
			return api.Health{}, ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return api.Health{}, fmt.Errorf("kanead did not come back within %s: %w", timeout, last)
}

// isNotConfigured reports a 503 from a subsystem that is simply absent, which
// is different from one that failed.
func isNotConfigured(err error) bool {
	var status *api.StatusError
	return errors.As(err, &status) && status.Status == 503
}

// runUI prints (and optionally opens) the dashboard URL.
//
// It prints by default rather than opening. `kanea ui` is most often run over
// SSH on the node itself, where "open a browser" means either nothing or an
// error, and a command whose useful output is a URL should print the URL.
func runUI(args []string) error {
	fs := flag.NewFlagSet("ui", flag.ContinueOnError)
	ep := endpointFlags(fs)
	addr := fs.String("addr", "", "dashboard address (default: ask the daemon)")
	open := fs.Bool("open", false, "open it in a browser")
	if err := fs.Parse(args); err != nil {
		return err
	}

	target := *addr
	if target == "" {
		client, err := ep.client()
		if err != nil {
			return err
		}
		health, err := client.Health(context.Background())
		if err != nil {
			return fmt.Errorf("cannot reach kanead to ask where the dashboard is: %w", err)
		}
		if health.Listen == "" {
			return errors.New("this daemon has no network listener, so the dashboard is not " +
				"reachable: set bind.api_addr (and dashboard.enabled) in /etc/kanea/kanea.hcl, or pass --addr")
		}
		target = dashboardURL(health.Listen, health.Domain, health.TLS)
	}

	o := newOut()
	o.println(target)
	if !*open {
		return o.Err()
	}
	if err := openBrowser(target); err != nil {
		return err
	}
	return o.Err()
}

// dashboardURL turns a listen address into something a browser accepts.
func dashboardURL(listen, domain string, secure bool) string {
	scheme := "http"
	if secure {
		scheme = "https"
	}
	// The listener's certificate names a domain (bind.api_domain): that is
	// the only host a browser accepts the certificate for, whatever address
	// the socket is bound to (v1.137).
	if domain != "" {
		if _, port, err := net.SplitHostPort(listen); err == nil {
			return scheme + "://" + net.JoinHostPort(domain, port)
		}
	}
	// A wildcard bind is not an address anyone can visit. Rewritten to
	// localhost, which is where the person running this command is.
	host := listen
	if strings.HasPrefix(host, ":") {
		host = "localhost" + host
	}
	host = strings.Replace(host, "0.0.0.0:", "localhost:", 1)
	host = strings.Replace(host, "[::]:", "localhost:", 1)
	return scheme + "://" + host
}

// openBrowser hands a URL to the desktop.
func openBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url) // #nosec G204; a URL this process built
	case "linux":
		cmd = exec.Command("xdg-open", url) // #nosec G204; same
	default:
		return fmt.Errorf("cannot open a browser on %s; the URL is above", runtime.GOOS)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("open a browser: %w (the URL is above)", err)
	}
	return nil
}
