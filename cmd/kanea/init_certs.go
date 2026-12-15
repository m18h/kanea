package main

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/url"
	"os"
	"strings"

	"golang.org/x/term"

	"github.com/m18h/kanea/internal/certsource"
	"github.com/m18h/kanea/internal/jobspec"
	"github.com/m18h/kanea/internal/nodeconfig"
)

// certDecision is what this run of init settled about service certificates
// (PRD §7.3, v1.131): the node's default source, the base domain names are
// generated under, and the ACME account. An empty field was not decided and
// is left as the file has it.
type certDecision struct {
	mode       string // tls.default_mode
	baseDomain string // base_domain
	email      string // acme.email
	directory  string // acme.directory
}

// certFlags are init's four certificate flags; explicit names the ones typed.
type certFlags struct {
	mode, baseDomain, email, directory string
	explicit                           map[string]bool
}

func (f certFlags) any() bool {
	return f.explicit["tls-mode"] || f.explicit["base-domain"] ||
		f.explicit["acme-email"] || f.explicit["acme-directory"]
}

// The interactive choices. sslip is not a mode: it is acme with a base domain
// derived from the node's public address, which is why no flag names it
// (`--base-domain 203.0.113.10.sslip.io` is the scripted spelling).
const (
	certChoiceACME       = "acme"
	certChoiceSslip      = "sslip"
	certChoiceSelfSigned = "self-signed"
	certChoiceLater      = "later"

	sslipSuffix = ".sslip.io"
)

// stdinIsTerminal is the prompt gate the listen question uses: a piped init
// is never asked, so a line meant for the key ceremony is never eaten.
func stdinIsTerminal() bool { return term.IsTerminal(int(os.Stdin.Fd())) }

// resolveCerts settles where this node's service certificates come from,
// before any check or install runs, so a refused answer costs only a retype.
// nil means init decided nothing and writes nothing about certificates.
//
// Three sources, in the listen question's order of precedence: a flag that
// was typed; else the file, when it already says anything about certificates
// (the question is then not asked: a re-run must not re-ask what an operator
// answered or edited); else, on a terminal, the question. A piped init with
// no flags decides nothing, as every init before v1.131 did.
//
// publicIP proposes the node's public IPv4 address for the sslip choice, or
// "" when no interface carries one.
func resolveCerts(o *out, reader *bufio.Reader, interactive bool, f certFlags,
	cfg *nodeconfig.Config, publicIP func() string) (*certDecision, error) {
	if f.any() {
		return certsFromFlags(f, cfg)
	}
	if cfg.BaseDomain != "" || cfg.TLS.DefaultMode != "" || cfg.ACME.Email != "" {
		o.printf("Service certificates: as configured in %s\n\n", cfg.Path)
		return nil, o.Err()
	}
	if !interactive {
		return nil, nil
	}
	return askCerts(o, reader, publicIP)
}

// certsFromFlags validates the typed flags against each other and against
// what the file already holds, and returns exactly what was typed: a flag
// that was not passed stays the file's.
func certsFromFlags(f certFlags, cfg *nodeconfig.Config) (*certDecision, error) {
	var d certDecision
	if f.explicit["tls-mode"] {
		if !certsource.Mode(f.mode).Valid() {
			return nil, fmt.Errorf("--tls-mode %q: use one of %s", f.mode, strings.Join(modeNames(), ", "))
		}
		d.mode = f.mode
	}
	if f.explicit["base-domain"] {
		domain, err := checkBaseDomain(f.baseDomain)
		if err != nil {
			return nil, fmt.Errorf("--base-domain: %w", err)
		}
		d.baseDomain = domain
	}
	if f.explicit["acme-email"] {
		if err := checkACMEEmail(f.email); err != nil {
			return nil, fmt.Errorf("--acme-email: %w", err)
		}
		d.email = f.email
	}
	if f.explicit["acme-directory"] {
		if err := checkACMEDirectory(f.directory); err != nil {
			return nil, fmt.Errorf("--acme-directory: %w", err)
		}
		d.directory = f.directory
	}

	// The account every ACME setting leans on: typed now, or already there.
	email := or(d.email, cfg.ACME.Email)
	if email == "" {
		// Refused rather than written (rule 4): an acme default with no
		// account is the state where every exposed service serves plain HTTP
		// and the node looks configured.
		if d.mode == string(certsource.ModeACME) {
			return nil, errors.New("--tls-mode acme needs --acme-email: without an account kanead " +
				"requests no certificate, and every exposed service is served over plain HTTP")
		}
		if d.directory != "" {
			return nil, errors.New("--acme-directory needs an ACME account: pass --acme-email")
		}
	}
	return &d, nil
}

// askCerts is the question itself and its follow-ups. An empty first answer
// is "later": nothing is decided and nothing is written.
func askCerts(o *out, reader *bufio.Reader, publicIP func() string) (*certDecision, error) {
	o.println("Certificates for the services this node exposes:")
	o.println("  1  acme          Let's Encrypt, for a domain you own")
	o.println("  2  sslip         Let's Encrypt, for this node's public IP address (names under sslip.io)")
	o.println("  3  self-signed   this node's own CA, for a private network")
	o.println("  4  later         decide later; nothing is set up now")
	choice, err := ask(o, reader, "Choice [later]: ")
	if err != nil {
		return nil, err
	}

	var d *certDecision
	switch strings.ToLower(choice) {
	case "", "4", certChoiceLater:
		o.println()
		return nil, o.Err()
	case "1", certChoiceACME:
		d, err = askACME(o, reader)
	case "2", certChoiceSslip:
		d, err = askSslip(o, reader, publicIP())
	case "3", certChoiceSelfSigned:
		d, err = askSelfSigned(o, reader)
	default:
		return nil, fmt.Errorf("%q is not a choice: answer acme, sslip, self-signed or later", choice)
	}
	if err != nil {
		return nil, err
	}
	o.println()
	return d, o.Err()
}

func askACME(o *out, reader *bufio.Reader) (*certDecision, error) {
	domain, err := askBaseDomain(o, reader, "apps.example.com")
	if err != nil {
		return nil, err
	}
	email, err := askACMEEmail(o, reader)
	if err != nil {
		return nil, err
	}
	return &certDecision{mode: string(certsource.ModeACME), baseDomain: domain, email: email}, nil
}

func askSslip(o *out, reader *bufio.Reader, detected string) (*certDecision, error) {
	prompt := "This node's public IPv4 address: "
	if detected != "" {
		prompt = fmt.Sprintf("This node's public IPv4 address [%s]: ", detected)
	}
	answer, err := ask(o, reader, prompt)
	if err != nil {
		return nil, err
	}
	ip := net.ParseIP(or(answer, detected))
	switch {
	case answer == "" && detected == "":
		return nil, errors.New("no public IPv4 address was found on this node's interfaces; " +
			"type the address the internet reaches it at")
	case ip == nil || ip.To4() == nil:
		return nil, fmt.Errorf("%q is not an IPv4 address", answer)
	case !isPublicIPv4(ip):
		return nil, fmt.Errorf("%s is not a public address, so Let's Encrypt cannot reach it; "+
			"for a private network choose self-signed", ip)
	}
	email, err := askACMEEmail(o, reader)
	if err != nil {
		return nil, err
	}
	// The caveat belongs here, at the choice, not in a guide read afterwards.
	o.println("  sslip.io is a free third-party DNS service, and every node using it shares")
	o.println("  one Let's Encrypt allowance. Use it to try Kanea; use a domain you own for")
	o.println("  anything people depend on.")
	return &certDecision{
		mode:       string(certsource.ModeACME),
		baseDomain: ip.To4().String() + sslipSuffix,
		email:      email,
	}, nil
}

func askSelfSigned(o *out, reader *bufio.Reader) (*certDecision, error) {
	domain, err := askBaseDomain(o, reader, "home.lan")
	if err != nil {
		return nil, err
	}
	return &certDecision{mode: string(certsource.ModeSelfSigned), baseDomain: domain}, nil
}

// askBaseDomain may be answered with nothing: a node with no base domain
// generates no names, and its services are reached by the domains their
// specs list.
func askBaseDomain(o *out, reader *bufio.Reader, example string) (string, error) {
	o.println("  Services are named <service>.<project>.<base domain>.")
	answer, err := ask(o, reader, fmt.Sprintf("Base domain, for example %s (Enter for none): ", example))
	if err != nil || answer == "" {
		return "", err
	}
	return checkBaseDomain(answer)
}

func askACMEEmail(o *out, reader *bufio.Reader) (string, error) {
	answer, err := ask(o, reader, "Email for the Let's Encrypt account: ")
	if err != nil {
		return "", err
	}
	if answer == "" {
		return "", errors.New("an ACME account needs an email address")
	}
	return answer, checkACMEEmail(answer)
}

// ask prints one prompt and reads one trimmed line. End of input with nothing
// typed is an error, never an empty answer: an empty answer is a decision.
func ask(o *out, reader *bufio.Reader, prompt string) (string, error) {
	o.printf("%s", prompt)
	if err := o.Err(); err != nil {
		return "", err
	}
	line, err := reader.ReadString('\n')
	if err != nil && line == "" {
		return "", fmt.Errorf("read the answer to %q: %w", strings.TrimSpace(prompt), err)
	}
	return strings.TrimSpace(line), nil
}

// checkBaseDomain applies the route-hostname rules to a base domain, since
// every generated name ends in it. Case is folded first: DNS does not carry
// it, and the label rule is written for the lowercase form.
func checkBaseDomain(domain string) (string, error) {
	domain = strings.ToLower(strings.TrimSpace(domain))
	if err := jobspec.CheckDomain(domain); err != nil {
		return "", fmt.Errorf("base domain %q %w", domain, err)
	}
	return domain, nil
}

// checkACMEEmail accepts a bare address and nothing around it: the value is
// written into kanea.hcl and sent to the CA as the account contact.
func checkACMEEmail(email string) error {
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email {
		return fmt.Errorf("%q is not an email address", email)
	}
	return nil
}

// checkACMEDirectory accepts what resolveDirectory does: the two aliases, or
// a directory URL for a private or test CA.
func checkACMEDirectory(directory string) error {
	if directory == DirectoryProduction || directory == DirectoryStaging {
		return nil
	}
	if u, err := url.Parse(directory); err == nil && u.Scheme == "https" && u.Host != "" {
		return nil
	}
	return fmt.Errorf("%q: use %s, %s or an https directory URL", directory, DirectoryProduction, DirectoryStaging)
}

// changes reports whether writing the decision alters what cfg holds: the
// test for restarting a kanead that already read the file.
func (d *certDecision) changes(cfg *nodeconfig.Config) bool {
	if d == nil {
		return false
	}
	return (d.mode != "" && d.mode != cfg.TLS.DefaultMode) ||
		(d.baseDomain != "" && d.baseDomain != cfg.BaseDomain) ||
		(d.email != "" && d.email != cfg.ACME.Email) ||
		(d.directory != "" && d.directory != cfg.ACME.Directory)
}

// certSummary is the node's certificate setup as the summary reports it: the
// file's settings with this run's decision laid over them.
type certSummary struct {
	mode, baseDomain, email, directory string
}

func certSummaryFor(cfg *nodeconfig.Config, d *certDecision) certSummary {
	s := certSummary{
		mode:       or(cfg.TLS.DefaultMode, string(certsource.ModeACME)),
		baseDomain: cfg.BaseDomain, email: cfg.ACME.Email, directory: cfg.ACME.Directory,
	}
	if d != nil {
		s.mode, s.baseDomain = or(d.mode, s.mode), or(d.baseDomain, s.baseDomain)
		s.email, s.directory = or(d.email, s.email), or(d.directory, s.directory)
	}
	return s
}

// render prints the summary's certificate lines: what issues certificates,
// the names services get, and what still has to be true for it to work.
func (s certSummary) render(o *out) {
	const indent = "                 "
	names := func() {
		if s.baseDomain != "" {
			o.printf("%sservices are named <service>.<project>.%s\n", indent, s.baseDomain)
		}
	}
	switch certsource.Mode(s.mode) {
	case certsource.ModeACME:
		if s.email == "" {
			// The default mode with no account: the state a node that
			// answered "later" is in, said plainly rather than left to be
			// found as plain HTTP at the first deploy.
			o.println("  Certificates   not set up: exposed services are served over plain HTTP")
			o.printf("%s(re-run `sudo kanea init`, or set acme.email in %s)\n", indent, nodeconfig.DefaultPath)
			return
		}
		ca := "Let's Encrypt"
		switch s.directory {
		case "", DirectoryProduction:
		case DirectoryStaging:
			ca = "Let's Encrypt staging (not trusted by browsers)"
		default:
			ca = "the ACME CA at " + directoryLabel(s.directory)
		}
		o.printf("  Certificates   %s, account %s\n", ca, s.email)
		names()
		if strings.HasSuffix(s.baseDomain, sslipSuffix) {
			o.printf("%sneeds ports 80 and 443 open from the internet\n", indent)
		} else {
			o.printf("%sneeds each name resolving to this node, and ports 80 and 443 open from the internet\n", indent)
		}
		o.printf("%scheck with `kanea cert list`\n", indent)
	case certsource.ModeSelfSigned:
		o.println("  Certificates   this node's own CA (self-signed)")
		names()
		o.printf("%sinstall the CA on each device: `kanea ca show`\n", indent)
	case certsource.ModeProvided:
		o.printf("  Certificates   your own, from the certificate blocks in %s\n", nodeconfig.DefaultPath)
		names()
	case certsource.ModePlaintext:
		o.println("  Certificates   none: exposed services are served over plain HTTP (tls.default_mode)")
		names()
	}
}

// unroutable are the IPv4 ranges that pass for global unicast and are not
// reachable from the internet, beyond RFC 1918's (which net.IP.IsPrivate
// knows): shared address space (RFC 6598, where a Tailscale address lives),
// the protocol-assignment and benchmarking ranges a hypervisor's virtual
// network tends to use, and the reserved top of the space.
var unroutable = []net.IPNet{
	{IP: net.IPv4(100, 64, 0, 0).To4(), Mask: net.CIDRMask(10, 32)},
	{IP: net.IPv4(192, 0, 0, 0).To4(), Mask: net.CIDRMask(24, 32)},
	{IP: net.IPv4(198, 18, 0, 0).To4(), Mask: net.CIDRMask(15, 32)},
	{IP: net.IPv4(240, 0, 0, 0).To4(), Mask: net.CIDRMask(4, 32)},
}

// isPublicIPv4 reports whether ip is an IPv4 address the internet could reach.
func isPublicIPv4(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil || !ip4.IsGlobalUnicast() || ip4.IsPrivate() {
		return false
	}
	for _, block := range unroutable {
		if block.Contains(ip4) {
			return false
		}
	}
	return true
}

// detectPublicIPv4 returns the first public IPv4 address on an interface, or
// "". Read from the interfaces and never from a what-is-my-ip service: init
// calls nothing it was not asked to. A node behind its provider's NAT has no
// such address and is asked to type one.
func detectPublicIPv4() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, addr := range addrs {
		if ipnet, ok := addr.(*net.IPNet); ok && isPublicIPv4(ipnet.IP) {
			return ipnet.IP.To4().String()
		}
	}
	return ""
}
