package main

// The end of `kanea init` (PRD v1.45): start the daemon, create the first
// admin, and summarise what was built. §13.1 has promised since v1.18 that
// init creates the first account "through the same API everything else uses:
// over the local unix socket"; this is that promise kept, instead of printed.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/m18h/kanea/internal/api"
	"github.com/m18h/kanea/internal/auth"
	"github.com/m18h/kanea/internal/certsource"
	"github.com/m18h/kanea/internal/network"
	"github.com/m18h/kanea/internal/nodeconfig"
	"github.com/m18h/kanea/internal/provision"
)

// adminAPI is the slice of the API client the bootstrap needs: a seam so the
// flow is testable without a daemon on the other end of a socket.
type adminAPI interface {
	Health(ctx context.Context) (api.Health, error)
	Users(ctx context.Context) ([]auth.User, error)
	PutUser(ctx context.Context, name, password string, role auth.Role) error
	Settings(ctx context.Context) (api.SettingsResponse, error)
}

// systemdAvailable reports whether this host can be asked to start units at
// all. Not a check that systemd is pid 1 (LookPath is as far as a CLI can
// honestly see) but it cleanly excludes macOS builds and containers.
func systemdAvailable() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	_, err := exec.LookPath("systemctl")
	return err == nil
}

// systemctl runs one systemctl verb with a bounded context, passing output
// through so the operator sees what systemd said.
func systemctl(ctx context.Context, timeout time.Duration, args ...string) error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("systemd is Linux-only (this is %s)", runtime.GOOS)
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		return errors.New("systemctl not found")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "systemctl", args...) // #nosec G204; every call site passes literals
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("systemctl %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

// listenDecision is resolveListen's answer: where the API/dashboard binds,
// and which certificate secures it.
type listenDecision struct {
	addr string // the effective address; "" is socket-only
	// cert/key are the explicit --listen-cert/--listen-key pair, or empty.
	cert, key string
	// provisionPair means the address is public and no explicit pair was
	// given: init provisions the default 10-year self-signed pair (PRD v1.80)
	// and writes it into the bind stanza as api_cert/api_key. A bind.api_addr
	// already in kanea.hcl owns the listener instead, and this decision is
	// never made.
	provisionPair bool
}

// resolveListen settles the API/dashboard listen address before anything else
// runs, so a refusal costs nothing. Prompted only on a terminal and only when
// the flag was not given: a script that passes --listen consumes no stdin, and
// a piped init with no flag gets the loopback default rather than a prompt
// that would eat a line meant for the key ceremony.
//
// A public address with no certificate pair is no longer refused (v1.80):
// init provisions a default self-signed pair instead of demanding one
// (§13.1/§14 A05's rule is "TLS beyond loopback", and the provisioned pair
// satisfies it). The one refusal left is the unspecified host, because a SAN
// needs something to name.
func resolveListen(o *out, reader *bufio.Reader, explicit bool, value, cert, key string) (listenDecision, error) {
	addr := value
	if !explicit && term.IsTerminal(int(os.Stdin.Fd())) {
		var err error
		addr, err = askListenAddress(o, reader)
		if err != nil {
			return listenDecision{}, err
		}
	}
	if addr == "none" || addr == "off" {
		return listenDecision{}, nil
	}

	if (cert == "") != (key == "") {
		return listenDecision{}, errors.New("--listen-cert and --listen-key go together")
	}
	public, err := api.IsPublicAddr(addr)
	if err != nil {
		return listenDecision{}, err
	}
	if !public || cert != "" {
		return listenDecision{addr: addr, cert: cert, key: key}, nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return listenDecision{}, fmt.Errorf("bad listen address %q: %w", addr, err)
	}
	if unspecifiedListenHost(host) {
		// validateBind's v1.61 rule, applied to the provisioned pair: a
		// certificate needs a name, and every-interface has none.
		return listenDecision{}, fmt.Errorf("%s binds every interface, and a certificate's SAN needs a "+
			"host to name; bind a specific address, or set bind.api_tls and bind.api_domain in %s",
			addr, nodeconfig.DefaultPath)
	}
	return listenDecision{addr: addr, provisionPair: true}, nil
}

// askListenAddress is the prompt itself. An empty answer keeps loopback.
func askListenAddress(o *out, reader *bufio.Reader) (string, error) {
	o.printf("API/dashboard listen address [%s] (\"none\" for socket-only): ", api.DefaultListenAddr)
	if err := o.Err(); err != nil {
		return "", err
	}
	line, err := reader.ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		return "", fmt.Errorf("read listen address: %w", err)
	}
	if answer := strings.TrimSpace(line); answer != "" {
		return answer, nil
	}
	return api.DefaultListenAddr, nil
}

// The static pair init provisions as the default listener certificate
// (PRD v1.80): a public listen address gets HTTPS with a SAN matching its
// host, and kanea.hcl's bind stanza (or explicit --listen-cert/--listen-key)
// is the override.
var (
	provisionedAPICertPath = filepath.Join(provision.DefaultConfDir, "api.crt")
	provisionedAPIKeyPath  = filepath.Join(provision.DefaultConfDir, "api.key")
)

// unspecifiedListenHost reports whether host names every interface: the empty
// host (":8600") or the unspecified address of either family. Mirrors
// nodeconfig's unexported check (the deliberate-duplication precedent): the
// daemon's parser stays the authority; this is init's early refusal.
func unspecifiedListenHost(host string) bool {
	if host == "" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsUnspecified()
}

// ensureAPIPair provisions the default listener certificate (PRD v1.80): a
// static, ten-year self-signed pair minted once, which init writes into the
// bind stanza as api_cert/api_key. Existing files are left alone: re-minting
// would flip the fingerprint operators have already accepted, which is the
// master key's "never regenerated" rule at a smaller stake. Half a pair is an
// error, never a guess: something edited these files by hand, and init does
// not overwrite what it cannot explain.
func ensureAPIPair(o *out, addr, certPath, keyPath string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("bad listen address %q: %w", addr, err)
	}
	if unspecifiedListenHost(host) {
		return fmt.Errorf("%s binds every interface, and a certificate's SAN needs a "+
			"host to name; bind a specific address, or set bind.api_tls and bind.api_domain in %s",
			addr, nodeconfig.DefaultPath)
	}

	_, certErr := os.Stat(certPath)
	_, keyErr := os.Stat(keyPath)
	certExists, keyExists := certErr == nil, keyErr == nil
	switch {
	case certExists && keyExists:
		o.printf("Listener certificate already present at %s; leaving it alone.\n", certPath)
		return nil
	case certExists != keyExists:
		return fmt.Errorf("half a certificate pair at %s and %s; remove or complete it", certPath, keyPath)
	}

	certPEM, keyPEM, err := certsource.StandalonePairPEM(host, time.Now())
	if err != nil {
		return err
	}
	// #nosec G301; createLayout's mode for the same directory: /etc/kanea is
	// policy, not a secret, and the key beside the certificate is 0600.
	if err := os.MkdirAll(filepath.Dir(certPath), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(certPath), err)
	}
	// Cert 0644 (public material), key 0600: certsource's own warning for
	// provided keys fires on anything wider, and the key is a credential.
	if err := os.WriteFile(certPath, certPEM, 0o644); err != nil { // #nosec G306; a public certificate
		return fmt.Errorf("write %s: %w", certPath, err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", keyPath, err)
	}
	o.printf("Provisioned a 10-year self-signed listener certificate for %s:\n", host)
	o.printf("  %s\n", certPath)
	o.println("  Override it any time in the bind stanza of /etc/kanea/kanea.hcl")
	o.println("  (bind.api_tls: acme, self-signed, provided or plaintext).")
	return o.Err()
}

// listenFromNodeConfig decides whether kanea.hcl already owns the API
// listener for this init run (PRD §15.1, v1.61): a bind.api_addr with no
// explicit --listen. When it does, init skips the prompt and leaves the
// stanza exactly as written. The beyond-loopback refusal is resolveListen's,
// made at the file's coordinates: a daemon that fails on its first boot is a
// refusal in a journal nobody is watching yet.
func listenFromNodeConfig(cfg *nodeconfig.Config, explicitListen bool) (addr string, owned bool, err error) {
	if explicitListen || cfg.Bind == nil || cfg.Bind.APIAddr == "" {
		return "", false, nil
	}
	public, err := api.IsPublicAddr(cfg.Bind.APIAddr)
	if err != nil {
		return "", false, fmt.Errorf("%s: bind.api_addr: %w", cfg.Path, err)
	}
	// A declared api_tls mode is a TLS story (or, for plaintext, a typed
	// decision); parse already refused its contradictions. Only the unset
	// mode with no pair meets the beyond-loopback refusal.
	if public && cfg.Bind.APITLS == "" && cfg.Bind.APICert == "" {
		return "", false, fmt.Errorf("%s: bind.api_addr %s is beyond loopback and would carry "+
			"credentials in clear text; set bind.api_tls (acme, self-signed, provided or "+
			"plaintext), bind loopback, or remove the stanza", cfg.Path, cfg.Bind.APIAddr)
	}
	return cfg.Bind.APIAddr, true, nil
}

// printManualNext is the pre-v1.45 ending: the steps init could not run, on
// nodes where it cannot run them (--skip-units, --no-start, no systemd) or
// when a bootstrap step failed partway and the operator has to finish by hand.
func printManualNext(o *out) {
	o.println()
	o.println("Next:")
	o.println("  1. sudo systemctl daemon-reload && sudo systemctl enable --now kanead kanea-edge")
	o.println("  2. sudo kanea user add --role admin <name>   # the first account")
	o.println("  3. kanea run <spec.hcl>                      # deploy something")
	o.println()
	// Conditional because nothing here can know: this ending is printed when
	// there is no daemon to ask, and a node that already replicates somewhere
	// was being told to configure a destination.
	o.println("If this node has no backup destination yet, configure one before you need it: see docs/DR_RUNBOOK.md.")
}

// bootstrapOptions is everything bootstrapDaemon needs, with the two effects
// (the API and systemctl) injected so the flow is testable.
type bootstrapOptions struct {
	listen                                string // the effective listen address; "" is socket-only
	adminUser                             string // --admin-user; empty means prompt
	timeout                               time.Duration
	nodeCIDR                              string
	clusterCIDR, serviceCIDR              string
	nodeCIDR6, clusterCIDR6, serviceCIDR6 string
	// certs is the node's certificate setup, for the summary. certsChanged
	// says this run wrote certificate settings the file did not hold, which a
	// kanead that was already running has not read.
	certs        certSummary
	certsChanged bool
	client       adminAPI
	run          func(ctx context.Context, args ...string) error
	// cgroups makes the running units hold the cgroup lines this run wrote
	// (v1.137). Nil skips the step, which is a test's choice and never init's.
	cgroups *unitCgroups
}

// bootstrapDaemon starts kanead, creates the first admin over the socket,
// starts the edge, and prints the summary. Every failure path before the edge
// prints the manual steps first: an operator whose init died halfway still has
// the recipe the old init printed.
func bootstrapDaemon(o *out, reader *bufio.Reader, opts bootstrapOptions) error {
	ctx := context.Background()

	// Asked before anything is started: a kanead that answers now read
	// kanea.hcl before this run wrote it.
	_, healthErr := opts.client.Health(ctx)
	alreadyRunning := healthErr == nil

	o.println("Starting kanead:")
	for _, args := range [][]string{{"daemon-reload"}, {"enable", "--now", "kanead"}} {
		if err := opts.run(ctx, args...); err != nil {
			printManualNext(o)
			return fmt.Errorf("start kanead: %w", err)
		}
	}
	o.println("  waiting for the control plane…")
	health, err := waitForDaemon(ctx, opts.client, opts.timeout)
	if err != nil {
		o.println("  kanead did not answer; check `journalctl -u kanead`.")
		printManualNext(o)
		return err
	}

	// The first admin, idempotently: an account that exists is skipped, never
	// re-prompted; PutUser is an upsert, and a re-run of init must not
	// replace a password nobody asked it to.
	users, err := opts.client.Users(ctx)
	if err != nil {
		printManualNext(o)
		return fmt.Errorf("list accounts: %w", err)
	}
	created := false
	adminName := ""
	if len(users) > 0 {
		o.println("An account already exists; skipping the first-admin step.")
	} else {
		adminName = opts.adminUser
		if adminName == "" {
			o.printf("First admin username: ")
			if err := o.Err(); err != nil {
				return err
			}
			line, err := reader.ReadString('\n')
			if err != nil && strings.TrimSpace(line) == "" {
				printManualNext(o)
				return fmt.Errorf("read username: %w", err)
			}
			adminName = strings.TrimSpace(line)
		}
		if adminName == "" {
			printManualNext(o)
			return errors.New("an admin username is required (or pass --admin-user)")
		}
		password, err := readPasswordFrom(reader, fmt.Sprintf("password for %s: ", adminName))
		if err != nil {
			printManualNext(o)
			return err
		}
		// Name and password rules are the server's; its refusal comes back
		// with the reason and is not duplicated here.
		if err := opts.client.PutUser(ctx, adminName, password, auth.RoleAdmin); err != nil {
			printManualNext(o)
			return fmt.Errorf("create account %s: %w", adminName, err)
		}
		o.printf("Created admin account %q.\n", adminName)
		created = true
	}

	// §13.1 refuses a network listener on a daemon that booted with no
	// account, and its refusal message prescribes exactly this: create the
	// account, then restart. The comparison beside it covers a re-run whose
	// listener changed in either direction - a new --listen, a new bind
	// stanza (v1.80), or a "none" that retires one: `enable --now` does not
	// re-exec a running unit, so without the restart the daemon keeps serving
	// whatever the previous run settled. health.Listen is the daemon's
	// *configured* address, reported verbatim, so an unchanged re-run
	// compares equal and nothing restarts.
	//
	// The certificate settings are the other reason (v1.131): kanead reads
	// kanea.hcl once, so a re-run that decided them restarts a daemon that
	// was already up. A daemon this run started read the file as written.
	listenerMoved := (created && opts.listen != "") || opts.listen != health.Listen
	if listenerMoved || (opts.certsChanged && alreadyRunning) {
		if listenerMoved {
			o.println("Restarting kanead so the settled listener takes effect…")
		} else {
			o.println("Restarting kanead so the certificate settings take effect…")
		}
		if err := opts.run(ctx, "restart", "kanead"); err != nil {
			printManualNext(o)
			return fmt.Errorf("restart kanead: %w", err)
		}
		health, err = waitForDaemon(ctx, opts.client, opts.timeout)
		if err != nil {
			printManualNext(o)
			return err
		}
		if opts.listen != "" && health.Listen != opts.listen {
			// A warning, not a failure: the node works over the socket, and
			// the journal has the listener's own refusal with its reason.
			o.println("Warning: the network listener did not open; check `journalctl -u kanead`.")
			o.println("The API still answers on the local socket.")
		}
	}

	if err := startEdge(ctx, o, opts.run); err != nil {
		return err
	}
	// After every unit is up, so each has a cgroup to compare: a unit this
	// run started was realized with the values it was started under.
	if opts.cgroups != nil {
		opts.cgroups.settle(ctx, o)
	}

	initSummary(o, summaryInfo{
		backup:          backupFor(ctx, opts.client),
		dashboard:       dashboardFor(health),
		admin:           adminName,
		accountsExisted: !created,
		dnsAddr:         dnsAddrFor(opts.nodeCIDR),
		nodeCIDR:        opts.nodeCIDR, clusterCIDR: opts.clusterCIDR, serviceCIDR: opts.serviceCIDR,
		nodeCIDR6: opts.nodeCIDR6, clusterCIDR6: opts.clusterCIDR6, serviceCIDR6: opts.serviceCIDR6,
		certs: opts.certs,
	})
	return o.Err()
}

// startEdge enables and starts kanea-edge (PRD §5.2.6, v1.130). Until v1.130
// init wrote the unit and never started it, so a fresh node answered on no
// HTTP(S) port and nothing said so.
//
// Its own step, after everything kanead's: the edge is a separate process
// that depends on nothing here, and a unit that will not start (no kanea-edge
// account is the usual reason) must not cost the node its first admin. It is
// a failure all the same, not a warning: a summary reading "Kanea is running"
// over a node that serves no traffic is the thing init refuses to print.
// `enable --now` is a no-op on a unit already enabled and running, so a
// re-run never bounces public traffic.
func startEdge(ctx context.Context, o *out, run func(ctx context.Context, args ...string) error) error {
	o.println("Starting kanea-edge:")
	if err := run(ctx, "enable", "--now", "kanea-edge"); err != nil {
		o.println("  kanea-edge did not start. kanead is running and the accounts stand;")
		o.println("  nothing from outside reaches a service until the edge is up.")
		o.println("  `systemctl status kanea-edge` and `journalctl -u kanea-edge -n 50` say why.")
		o.println("  Then: sudo systemctl enable --now kanea-edge")
		return fmt.Errorf("start kanea-edge: %w", err)
	}
	return nil
}

// dashboardFor derives the summary's URL from what the daemon actually bound:
// never from what init asked for, because those differing is the failure the
// summary must not paper over.
func dashboardFor(health api.Health) string {
	if health.Listen == "" {
		return ""
	}
	return dashboardURL(health.Listen, health.Domain, health.TLS)
}

// backupSummary is what the summary knows about this node's backups. The
// zero value is "could not be asked", which is not "none configured": the
// summary says nothing rather than tell a node with a destination to
// configure one.
type backupSummary struct {
	known bool
	// configured is a destination from either source, kanea.hcl or the
	// Store. sink is where replication is writing, once it runs.
	configured bool
	sink       string
}

// backupFor asks the daemon, because a destination can live in the Store
// where kanea.hcl does not show it.
func backupFor(ctx context.Context, client adminAPI) backupSummary {
	resp, err := client.Settings(ctx)
	if err != nil {
		return backupSummary{}
	}
	s := backupSummary{known: true, configured: resp.Backup.Source != "" && resp.Backup.Source != "none"}
	if resp.Backup.Status != nil {
		s.sink = resp.Backup.Status.Sink
	}
	return s
}

// dnsAddrFor is the internal resolver's address: the node CIDR's .1, exactly
// as kanead's buildDNS derives it. Empty for a CIDR that does not parse.
func dnsAddrFor(nodeCIDR string) string {
	prefix, err := netip.ParsePrefix(nodeCIDR)
	if err != nil {
		return ""
	}
	host := prefix.Masked().Addr().Next()
	return net.JoinHostPort(host.String(), strconv.Itoa(network.DefaultDNSPort))
}

// summaryInfo is what the end-of-init summary renders. It deliberately has no
// field a password could travel in.
type summaryInfo struct {
	dashboard                             string // URL, or "" when the API is socket-only
	admin                                 string // the account created this run, or ""
	accountsExisted                       bool
	dnsAddr                               string // "" when the internal DNS is not running
	nodeCIDR, clusterCIDR, serviceCIDR    string
	nodeCIDR6, clusterCIDR6, serviceCIDR6 string
	certs                                 certSummary
	backup                                backupSummary
}

// initSummary is a pure renderer over summaryInfo, so a test can pin every
// variant without a daemon.
func initSummary(o *out, s summaryInfo) {
	o.println()
	o.println("───────────────────────────────────────────────────────────────")
	o.println("Kanea is running.")
	o.println()
	switch {
	case s.dashboard != "" && s.admin != "":
		o.printf("  Dashboard      %s   (log in as %q)\n", s.dashboard, s.admin)
	case s.dashboard != "" && s.accountsExisted:
		o.printf("  Dashboard      %s   (accounts already existed)\n", s.dashboard)
	case s.dashboard != "":
		o.printf("  Dashboard      %s\n", s.dashboard)
	default:
		o.printf("  Dashboard      not exposed; the API answers only on %s\n", api.DefaultSocket)
		o.println("                 (set bind.api_addr in /etc/kanea/kanea.hcl to serve it)")
	}
	if s.dnsAddr != "" {
		o.printf("  Internal DNS   %s   (allocs resolve <service>.<project> here)\n", s.dnsAddr)
	}
	s.certs.render(o)
	switch {
	case s.backup.configured && s.backup.sink != "":
		o.printf("  Backups        replicating to %s\n", s.backup.sink)
	case s.backup.configured:
		o.println("  Backups        a destination is configured; `kanea backup list` says how replication is doing")
	}
	o.println()
	o.println("  Addressing")
	o.printf("    node CIDR      %-18s this node's allocs\n", s.nodeCIDR)
	o.printf("    cluster CIDR   %-18s routed, masqueraded as internal\n", s.clusterCIDR)
	o.printf("    service CIDR   %-18s service VIPs\n", s.serviceCIDR)
	if s.nodeCIDR6 != "" {
		o.printf("    node CIDR v6      %s\n", s.nodeCIDR6)
		o.printf("    cluster CIDR v6   %s\n", s.clusterCIDR6)
		o.printf("    service CIDR v6   %s\n", s.serviceCIDR6)
	}
	o.println()
	o.println("Deploy something:  kanea run <spec.hcl>")
	o.println("CLI without sudo:  sudo usermod -aG kanea <user>   # root-equivalent; log in again")
	// Advice for a node with no destination, and only for one known to have
	// none: printed over a configured one it reads as a finding.
	if s.backup.known && !s.backup.configured {
		o.println("Configure a backup destination before you need one; see docs/DR_RUNBOOK.md.")
	}
}
