package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/m18h/kanea/internal/api"
	"github.com/m18h/kanea/internal/backup"
	"github.com/m18h/kanea/internal/gitops"
	"github.com/m18h/kanea/internal/nodeconfig"
	"github.com/m18h/kanea/internal/provision"
	"github.com/m18h/kanea/internal/runtime"
	"github.com/m18h/kanea/internal/secrets"
	"golang.org/x/crypto/chacha20poly1305"
)

// runInit is `kanea init`: first-install checks, the key ceremony, and the
// systemd units (PRD §16.2, §15.3, §5.2.11).
func runInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	dataDir := fs.String("data-dir", defaultDataDir, "state directory")
	logDir := fs.String("log-dir", defaultLogDir, "workload log directory")
	unitDir := fs.String("unit-dir", defaultUnitDir, "where to write systemd units")
	containerdSocket := fs.String("containerd", runtime.DefaultSocket, "containerd socket")
	reserve := fs.String("reserve", defaultReserve,
		"memory reserved for the control plane")
	skipChecks := fs.Bool("skip-checks", false, "run the ceremony without the preflight checks")
	skipUnits := fs.Bool("skip-units", false, "do not write systemd units")
	noInstall := fs.Bool("no-install", false,
		"do not install the host components; assume they are already there")
	bundlePath := fs.String("bundle", "", "install the host components from an offline bundle")
	prefix := fs.String("prefix", provision.DefaultPrefix, "where component binaries are installed")
	nodeCIDR := fs.String("node-cidr", provision.DefaultNodeCIDR,
		"this node's container subnet; also moves the internal DNS address, its .1")
	clusterCIDR := fs.String("cluster-cidr", provision.DefaultClusterCIDR,
		"what the datapath masquerades as internal; it must contain --node-cidr")
	nodeCIDR6 := fs.String("node-cidr6", "",
		"this node's IPv6 container subnet (opt-in); requires the other two *6 flags, ULA recommended")
	clusterCIDR6 := fs.String("cluster-cidr6", "",
		"the routed IPv6 range; must contain --node-cidr6")
	serviceCIDR6 := fs.String("service-cidr6", "",
		"IPv6 pool for service frontend twins")
	buildkitSocket := fs.String("buildkit", gitops.DefaultBuildkitSocket,
		"rootless buildkitd address (\"off\" skips the build daemon)")
	listenFlag := fs.String("listen", api.DefaultListenAddr,
		"API/dashboard network address written to "+nodeconfig.DefaultPath+" (\"none\" keeps it socket-only)")
	listenCert := fs.String("listen-cert", "", "TLS certificate for --listen (required beyond loopback)")
	listenKey := fs.String("listen-key", "", "TLS private key for --listen")
	tlsMode := fs.String("tls-mode", "",
		"where service certificates come from, written to tls.default_mode: "+strings.Join(modeNames(), ", "))
	baseDomain := fs.String("base-domain", "",
		"services are named <service>.<project>.<base-domain>; written to base_domain")
	acmeEmail := fs.String("acme-email", "", "the ACME account's email, written to acme.email")
	acmeDirectory := fs.String("acme-directory", "",
		"the ACME directory, written to acme.directory: production, staging or a URL")
	adminUser := fs.String("admin-user", "", "first admin's username (default: prompt)")
	noStart := fs.Bool("no-start", false,
		"write units but do not start kanead and kanea-edge or create the first account")
	timeout := fs.Duration("timeout", 2*time.Minute, "how long to wait for kanead to come up")
	if err := fs.Parse(args); err != nil {
		return err
	}
	// What was typed, as distinct from what was defaulted: a flag that was
	// passed (to anything, including its default) is this run's decision,
	// and one that was not is the node config's. The listener prompt uses the
	// same test, so a script that sets --listen never consumes a stdin line.
	explicit := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })

	// The node config (PRD §15.1) is read before anything is checked: a
	// re-run with no flags must check, install and start the node as it is
	// configured, not as it would be defaulted. From here on each of these
	// flag variables holds the effective value.
	nodeCfg, err := nodeconfig.Probe(nodeconfig.DefaultPath)
	if err != nil {
		return err
	}
	current := resolveAgentSettings(nodeCfg)
	for _, setting := range []struct {
		flag  string
		value *string
		file  string
	}{
		{"data-dir", dataDir, current.dataDir},
		{"log-dir", logDir, current.logDir},
		{"node-cidr", nodeCIDR, current.nodeCIDR},
		{"cluster-cidr", clusterCIDR, current.clusterCIDR},
		{"node-cidr6", nodeCIDR6, current.nodeCIDR6},
		{"cluster-cidr6", clusterCIDR6, current.clusterCIDR6},
		{"service-cidr6", serviceCIDR6, current.serviceCIDR6},
	} {
		if !explicit[setting.flag] {
			*setting.value = setting.file
		}
	}
	// A refusal names the spelling the operator can act on: the flag when
	// they typed it, the file's attribute when the value came from there.
	label := func(attr string) string {
		if name := flagLabel(attr); explicit[strings.TrimPrefix(name, "--")] {
			return name
		}
		return configLabel(attr)
	}
	// The full six-subnet validation kanead itself performs at startup, run
	// here first so the refusal lands in front of whoever typed the flags
	// rather than in the journal after the file is written.
	if _, err := parseAgentCIDRs(*nodeCIDR, *clusterCIDR, current.serviceCIDR,
		*nodeCIDR6, *clusterCIDR6, *serviceCIDR6, label); err != nil {
		return err
	}

	o := newOut()
	o.printf("kanea init: %s\n\n", version)

	// Which binary the units will name (PRD §5.2.6, v1.133), settled before
	// a question is asked: the case it refuses should cost nothing.
	var binary unitBinary
	if !*skipUnits {
		binary, err = daemonBinary{
			running: executablePath(), installed: installedBinary, edge: hostEdgeView(),
		}.choose()
		if err != nil {
			return err
		}
	}

	// One reader for every prompt in this run. A second bufio.Reader over
	// os.Stdin would buffer ahead and swallow lines meant for a later prompt:
	// invisible on a terminal, fatal for a piped init.
	reader := bufio.NewReader(os.Stdin)

	// Settled first, before any check or install runs: a refused address
	// should cost the operator nothing but the retype.
	//
	// A bind.api_addr already in kanea.hcl with no explicit --listen means
	// the file owns the listener (v1.61): the question is not asked and the
	// stanza is left exactly as written. An explicit --listen replaces the
	// stanza's API settings.
	fileAddr, fileOwned, err := listenFromNodeConfig(nodeCfg, explicit["listen"])
	if err != nil {
		return err
	}
	var listenAddr string
	var listener *listenDecision // nil while the file owns the listener
	if fileOwned {
		listenAddr = fileAddr
		o.printf("API/dashboard listener: %s (from %s)\n\n", listenAddr, nodeCfg.Path)
	} else {
		if nodeCfg.Bind != nil && nodeCfg.Bind.APIAddr != "" {
			o.printf("Note: --listen replaces the bind stanza's API settings in %s.\n\n", nodeCfg.Path)
		}
		decision, err := resolveListen(o, reader, explicit["listen"], *listenFlag, *listenCert, *listenKey)
		if err != nil {
			return err
		}
		listenAddr = decision.addr
		if decision.provisionPair {
			// The default 10-year pair (v1.80): minted once and left alone on
			// re-runs. Provisioned here, before the checks and the install,
			// like the address itself, so a failed re-run still finds it there.
			if err := ensureAPIPair(o, decision.addr, provisionedAPICertPath, provisionedAPIKeyPath); err != nil {
				return err
			}
			decision.cert, decision.key = provisionedAPICertPath, provisionedAPIKeyPath
			o.println()
		}
		listener = &decision
	}

	// Asked second, and for the listener's reason: before anything is
	// checked or installed, so a refused answer costs only the retype.
	certs, err := resolveCerts(o, reader, stdinIsTerminal(), certFlags{
		mode: *tlsMode, baseDomain: *baseDomain, email: *acmeEmail, directory: *acmeDirectory,
		explicit: explicit,
	}, nodeCfg, detectPublicIPv4)
	if err != nil {
		return err
	}

	// `--containerd external` adopts the daemon already on the node instead of
	// installing one. Resolved here so the checks below and the install below
	// agree about which socket this node's runtime lives on.
	adoptContainerd := *containerdSocket == "external"
	effectiveSocket := *containerdSocket
	if adoptContainerd {
		effectiveSocket = provision.DistroContainerdSocket
	}

	layout := componentLayout(*prefix, *nodeCIDR, *clusterCIDR)
	layout.NodeCIDR6, layout.ClusterCIDR6 = *nodeCIDR6, *clusterCIDR6
	opts := preflightOptions{
		dataDir: *dataDir, containerdSocket: effectiveSocket,
		buildkitSocket: *buildkitSocket,
		layout:         layout,
		serviceCIDR:    current.serviceCIDR,
		serviceCIDR6:   *serviceCIDR6,
	}

	// The platform checks gate, and only they do. They are the things no
	// installer can supply (a kernel, cgroups v2, a clock) so failing one
	// means this node cannot run Kanea however much software is placed on it.
	// The component checks come after the install, where they verify rather
	// than admit: running them first would fail every fresh node on the
	// absence of exactly the software the next step exists to install.
	if !*skipChecks {
		o.println("Checking this node:")
		if !renderChecks(o, platformChecks(opts)) {
			o.println()
			// Refused rather than warned about. An init that continues past a
			// failed check produces a node that looks configured and is not,
			// and the operator finds out at the first deploy.
			return errors.New("this node is not ready; fix the failures above " +
				"(or re-run with --skip-checks if you know better)")
		}
		o.println()
	}

	if !*noInstall {
		o.println("Installing the host components:")
		installArgs := []string{
			"--prefix", *prefix, "--unit-dir", *unitDir,
			"--node-cidr", *nodeCIDR, "--cluster-cidr", *clusterCIDR,
		}
		if *nodeCIDR6 != "" {
			installArgs = append(installArgs,
				"--node-cidr6", *nodeCIDR6, "--cluster-cidr6", *clusterCIDR6)
		}
		if *bundlePath != "" {
			installArgs = append(installArgs, "--bundle", *bundlePath)
		}
		if adoptContainerd {
			installArgs = append(installArgs, "--containerd", "external")
		}
		if err := runInstall(installArgs); err != nil {
			return err
		}
		o.println()
	}

	if err := createLayout(o, *dataDir, *logDir, provision.DefaultConfDir); err != nil {
		return err
	}
	// The node config, before anything that reads it exists. It is written
	// whether or not the units are: a node whose units a package manager
	// owns is still configured by this file.
	if err := writeNodeConfig(o, nodeConfigWrite{
		path: nodeconfig.DefaultPath, source: nodeCfg.Source, explicit: explicit,
		dataDir: *dataDir, logDir: *logDir,
		nodeCIDR: *nodeCIDR, clusterCIDR: *clusterCIDR,
		nodeCIDR6: *nodeCIDR6, clusterCIDR6: *clusterCIDR6, serviceCIDR6: *serviceCIDR6,
		listener: listener, certs: certs,
	}); err != nil {
		return err
	}
	// The CLI socket group (PRD v1.48, §13.1), created empty: membership is
	// root-equivalent and granted only by an operator's own usermod, so an
	// empty group changes nothing. kanead applies it to the socket at startup,
	// which is why it exists before the daemon is first enabled below. A
	// warning, not a failure: the CLI works over sudo either way.
	if err := provision.EnsureGroup(context.Background(), api.SocketGroup, nil); err != nil {
		o.printf("WARN  %v\n      (the CLI still works with sudo)\n", err)
	}
	// The edge's own account (PRD §5.2.6): the process split is only a
	// boundary if the edge is not root, and the certificate bundle's 0640
	// group-read half names this user's group. Same warning shape as the
	// socket group: an edge run by hand as root still works, it just is not
	// the boundary the threat model describes.
	if err := provision.EnsureUser(context.Background(), provision.EdgeUser, nil); err != nil {
		o.printf("WARN  %v\n      (the kanea-edge unit will not start until it exists)\n", err)
	}
	if err := keyCeremony(o, filepath.Join(*dataDir, secrets.KeyFileName), reader); err != nil {
		return err
	}
	if !*skipUnits {
		if err := binary.place(o, hostEdgeView()); err != nil {
			return err
		}
		// A re-run is how a node picks up what a newer release writes into
		// the units, so it must not undo what an operator wrote into them:
		// the reserve already in kanea.slice stands unless --reserve was
		// typed. Without this a re-run reset a raised floor to the default.
		floor := *reserve
		if kept := installedReserve(*unitDir); kept != "" && !explicit["reserve"] {
			floor = kept
		}
		if err := writeUnits(o, unitOptions{
			dir: *unitDir, reserve: floor, binary: binary.path, prefix: *prefix,
		}); err != nil {
			return err
		}
	}

	o.println()
	if *skipUnits || *noStart || !systemdAvailable() {
		// The pre-v1.45 ending, kept for the nodes it served: no systemd to
		// drive, or an operator who asked init to stop at the files.
		printManualNext(o)
		return o.Err()
	}
	if err := bootstrapDaemon(o, reader, bootstrapOptions{
		listen: listenAddr, adminUser: *adminUser, timeout: *timeout,
		nodeCIDR: *nodeCIDR, clusterCIDR: *clusterCIDR, serviceCIDR: current.serviceCIDR,
		nodeCIDR6: *nodeCIDR6, clusterCIDR6: *clusterCIDR6, serviceCIDR6: *serviceCIDR6,
		certs: certSummaryFor(nodeCfg, certs), certsChanged: certs.changes(nodeCfg),
		client: api.NewClient(current.socket),
		run: func(ctx context.Context, args ...string) error {
			return systemctl(ctx, *timeout, args...)
		},
		cgroups: hostUnitCgroups(),
	}); err != nil {
		return err
	}
	return o.Err()
}

// defaultUnitDir is where systemd looks for locally-installed units.
const defaultUnitDir = "/etc/systemd/system"

// defaultReserve is the control plane's memory floor (PRD §5.2.11, v1.62).
// It covers a control plane that does not build: a node running pipelines
// raises --reserve, because buildkitd alone holds ~157 MiB resident.
const defaultReserve = "256M"

// createLayout makes the directories, with the modes they need.
func createLayout(o *out, dataDir, logDir, confDir string) error {
	// 0750 on the data directory: it holds the master key, the secrets bucket
	// and every certificate. 0750 on logs: workload output can carry anything a
	// workload printed. 0755 on the config directory: kanea.hcl is policy, not
	// a secret, and the edge's unprivileged user has to read it (PRD §15.1);
	// writeNodeConfig puts the file there right after this.
	for _, dir := range []struct {
		path string
		mode os.FileMode
	}{
		{dataDir, 0o750},
		{filepath.Join(dataDir, volumeSubdir), 0o750},
		{filepath.Join(dataDir, resolvSubdir), 0o755},
		{logDir, 0o750},
		{confDir, 0o755},
	} {
		if err := os.MkdirAll(dir.path, dir.mode); err != nil {
			return fmt.Errorf("create %s: %w", dir.path, err)
		}
		// MkdirAll honours umask, so the mode is set explicitly afterwards.
		if err := os.Chmod(dir.path, dir.mode); err != nil {
			return fmt.Errorf("chmod %s: %w", dir.path, err)
		}
	}
	o.printf("Created %s, %s and %s\n", dataDir, logDir, confDir)
	return nil
}

// keyCeremony generates and escrows the master key (PRD §15.3).
//
// The ceremony exists because of one asymmetry: losing this key costs every
// secret and every backup, and there is no recovery path at all, while the
// cost of writing it down is thirty seconds. Left to a warning in a log nobody
// reads, that trade gets made the wrong way, every time, and the consequence
// arrives months later during an incident.
//
// So the key is printed once and the operator has to type it back. Not a y/n
// prompt: the point is to prove they actually recorded it, and "press y to
// confirm you have done a thing" proves nothing.
//
// The reader is the caller's shared stdin reader: the ceremony must not wrap
// os.Stdin itself, because a private bufio.Reader buffers ahead and would
// swallow the lines a later prompt (the first admin's, v1.45) is waiting for.
func keyCeremony(o *out, path string, reader *bufio.Reader) error {
	if _, err := os.Stat(path); err == nil {
		// Never regenerated. A second key would leave every existing secret and
		// every existing archive unreadable, silently.
		o.printf("Master key already present at %s; leaving it alone.\n", path)
		o.println("  If you have not backed it up, do that now: without it every")
		o.println("  stored secret and every encrypted backup is unrecoverable.")
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("check %s: %w", path, err)
	}

	key := make([]byte, chacha20poly1305.KeySize)
	if _, err := rand.Read(key); err != nil {
		return fmt.Errorf("generate the master key: %w", err)
	}
	encoded := base64.StdEncoding.EncodeToString(key)

	o.println()
	o.println("═══════════════════════════════════════════════════════════════════")
	o.println("  MASTER KEY: write this down now. It is shown once.")
	o.println()
	o.printf("      %s\n", encoded)
	o.println()
	o.println("  This key encrypts every secret in the store and every backup")
	o.println("  archive. If the node dies and you do not have this, the backups")
	o.println("  are unreadable. There is no recovery path, no escrow service and")
	o.println("  nothing Kanea can do about it.")
	o.println()
	o.println("  Put it in a password manager, a sealed envelope, or both.")
	o.println("═══════════════════════════════════════════════════════════════════")
	o.println()
	o.printf("Type the key back to confirm you have recorded it: ")
	if err := o.Err(); err != nil {
		return err
	}

	matched, err := confirm(reader, encoded)
	if err != nil {
		return fmt.Errorf("read confirmation: %w", err)
	}
	if !matched {
		// The key is discarded rather than written. An operator who could not
		// type it back does not have it, and writing it anyway would produce
		// exactly the situation this ceremony exists to prevent, with the
		// added insult of having asked.
		return errors.New("that does not match; nothing was written. " +
			"Re-run `kanea init` when you have somewhere to put the key")
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("key directory: %w", err)
	}
	// O_EXCL: the check above is not a lock, and two inits racing must not each
	// think they wrote the key.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304; operator input
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	if _, err := f.Write(key); err != nil {
		return errors.Join(fmt.Errorf("write %s: %w", path, err), f.Close())
	}
	// Synced before anything is encrypted under it: a key lost to a power cut
	// after the first secret was written makes that secret permanently
	// unreadable.
	if err := f.Sync(); err != nil {
		return errors.Join(fmt.Errorf("sync %s: %w", path, err), f.Close())
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close %s: %w", path, err)
	}

	keys, err := backup.DeriveKeys(key)
	if err != nil {
		return err
	}
	o.println()
	o.printf("Master key written to %s (mode 0600).\n", path)
	o.printf("Its backup fingerprint is %s: every archive manifest carries this,\n", keys.ID)
	o.println("so you can tell which key an archive needs without decrypting it.")
	return nil
}

// executablePath is this binary's absolute path, for the unit files.
func executablePath() string {
	path, err := os.Executable()
	if err != nil {
		return "/usr/local/bin/kanea"
	}
	resolved, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	return resolved
}

// componentLayout locates what `kanea install` placed, given a prefix.
//
// The other three directories are not configurable per command: a node whose
// components live in one prefix but whose configuration lives somewhere
// unrelated is a node nobody can support, and the flag exists for packaging
// rather than for taste.
func componentLayout(prefix string, cidrs ...string) provision.Layout {
	layout := provision.DefaultLayout()
	if prefix != "" {
		layout.Prefix = prefix
	}
	if len(cidrs) == 2 {
		layout.NodeCIDR, layout.ClusterCIDR = cidrs[0], cidrs[1]
	}
	return layout
}

// runDoctor is `kanea doctor`: the preflight checks on their own, against
// the node as /etc/kanea/kanea.hcl configures it.
func runDoctor(args []string) error {
	fset := flag.NewFlagSet("doctor", flag.ContinueOnError)
	prefix := fset.String("prefix", provision.DefaultPrefix, "component install prefix")
	// Exactly one check reaches the network; whether component artefacts are
	// fetchable, which is what tells an operator if an upgrade needs a bundle
	// carried in. On an air-gapped node the answer is known and the probe is
	// just a five-second wait, and a `doctor` that pauses on every run is a
	// `doctor` that stops being run.
	offline := fset.Bool("offline", false, "skip the upstream reachability probe (air-gapped nodes)")
	if err := fset.Parse(args); err != nil {
		return err
	}

	o := newOut()
	o.printf("kanea doctor: %s\n\n", version)

	// The node config is the first check, not a precondition: a file that
	// does not load is the reason kanead is down, and a doctor that stopped
	// there would say nothing about the rest of the node. The remaining
	// checks then run against the defaults, and the line says so.
	nodeCfg, cfgErr := nodeconfig.Probe(nodeconfig.DefaultPath)
	if cfgErr != nil {
		nodeCfg = &nodeconfig.Config{}
	}
	s := resolveAgentSettings(nodeCfg)
	configCheck := checkNodeConfig(nodeCfg, s, cfgErr)
	if !configCheck.OK {
		// Settings that failed their own validation cannot steer the checks
		// below either: a subnet that does not parse fails every check
		// that reads it, and hides the one finding that matters.
		s = resolveAgentSettings(&nodeconfig.Config{})
	}

	layout := componentLayout(*prefix, s.nodeCIDR, s.clusterCIDR)
	layout.NodeCIDR6, layout.ClusterCIDR6 = s.nodeCIDR6, s.clusterCIDR6
	results := append([]checkResult{configCheck}, preflight(preflightOptions{
		dataDir: s.dataDir, containerdSocket: s.containerdSocket,
		buildkitSocket: s.buildkit,
		layout:         layout,
		serviceCIDR:    s.serviceCIDR,
		serviceCIDR6:   s.serviceCIDR6,
		offline:        *offline,
	})...)
	// Doctor's alone, never init's: init runs its checks before the unit is
	// written, and starting it is init's last step.
	if provision.SystemdAvailable() {
		if r := checkEdgeUnit(provision.DefaultUnitDir, func(verb string) bool {
			return systemctl(context.Background(), unitStateTimeout, verb, "--quiet", edgeUnit) == nil
		}, hostEdgeView()); r != nil {
			results = append(results, *r)
		}
		if r := checkWorkloadCeiling(provision.DefaultUnitDir, hostWorkloadCeilingState); r != nil {
			results = append(results, *r)
		}
		results = append(results, checkIsolation(provision.DefaultUnitDir, hostIsolationProbe())...)
	}
	ok, skipped := renderCheckResults(o, results)
	if skipped > 0 {
		// A count, at the end. Each skipped line already says how to resolve
		// it; what this adds is the thing a reader scanning a long list needs
		// to know: how much of the node was actually looked at.
		o.printf("\n%d check(s) were not performed by this user; re-run with sudo for the full picture\n", skipped)
	}
	if err := o.Err(); err != nil {
		return err
	}
	if !ok {
		return errors.New("this node has problems that will stop kanead working")
	}
	return nil
}
