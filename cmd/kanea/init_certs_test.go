package main

import (
	"bufio"
	"bytes"
	"net"
	"path/filepath"
	"strings"
	"testing"

	"github.com/m18h/kanea/internal/api"
	"github.com/m18h/kanea/internal/auth"
	"github.com/m18h/kanea/internal/nodeconfig"
)

func flagsOf(pairs ...string) certFlags {
	f := certFlags{explicit: map[string]bool{}}
	for i := 0; i < len(pairs); i += 2 {
		f.explicit[pairs[i]] = true
		switch pairs[i] {
		case "tls-mode":
			f.mode = pairs[i+1]
		case "base-domain":
			f.baseDomain = pairs[i+1]
		case "acme-email":
			f.email = pairs[i+1]
		case "acme-directory":
			f.directory = pairs[i+1]
		}
	}
	return f
}

func TestResolveCerts(t *testing.T) {
	withEmail := &nodeconfig.Config{Path: "/etc/kanea/kanea.hcl", ACME: nodeconfig.ACMEConfig{Email: "ops@example.com"}}
	withDomain := &nodeconfig.Config{Path: "/etc/kanea/kanea.hcl", BaseDomain: "apps.example.com"}

	for _, tc := range []struct {
		name        string
		flags       certFlags
		cfg         *nodeconfig.Config
		interactive bool
		detected    string
		stdin       string
		want        *certDecision
		wantErr     string
		// unread is what must still be on stdin afterwards: a question that
		// was not asked must not eat a line meant for the key ceremony.
		unread string
	}{
		{name: "a piped init with no flags decides nothing", stdin: "the-master-key\n", unread: "the-master-key\n"},
		{name: "the file's own settings are not asked about again", cfg: withDomain, interactive: true,
			stdin: "the-master-key\n", unread: "the-master-key\n"},
		{name: "a flag is never prompted for", interactive: true, stdin: "the-master-key\n", unread: "the-master-key\n",
			flags: flagsOf("tls-mode", "self-signed", "base-domain", "Home.LAN"),
			want:  &certDecision{mode: "self-signed", baseDomain: "home.lan"}},
		{name: "a flag replaces what the file says, and only that", cfg: withDomain,
			flags: flagsOf("acme-email", "ops@example.com"), want: &certDecision{email: "ops@example.com"}},
		{name: "acme with the account typed", flags: flagsOf("tls-mode", "acme", "acme-email", "ops@example.com",
			"acme-directory", "staging"), want: &certDecision{mode: "acme", email: "ops@example.com", directory: "staging"}},
		{name: "acme with the account already in the file", cfg: withEmail,
			flags: flagsOf("tls-mode", "acme"), want: &certDecision{mode: "acme"}},
		// The state init refuses to write: the node looks configured and
		// every service is served over plain HTTP.
		{name: "acme with no account anywhere", flags: flagsOf("tls-mode", "acme"), wantErr: "--acme-email"},
		{name: "a directory with no account", flags: flagsOf("acme-directory", "staging"), wantErr: "--acme-email"},
		{name: "an unknown mode", flags: flagsOf("tls-mode", "letsencrypt"), wantErr: "acme, self-signed"},
		{name: "a URL as the base domain", flags: flagsOf("base-domain", "https://apps.example.com"), wantErr: "looks like a URL"},
		{name: "a wildcard base domain", flags: flagsOf("base-domain", "*.example.com"), wantErr: "wildcard"},
		{name: "a display name around the email", flags: flagsOf("acme-email", "Ops <ops@example.com>"), wantErr: "not an email address"},
		{name: "a plain-http directory", flags: flagsOf("acme-email", "ops@example.com",
			"acme-directory", "http://ca.internal/dir"), wantErr: "https directory URL"},

		{name: "Enter is later", interactive: true, stdin: "\n"},
		{name: "later by number", interactive: true, stdin: "4\n"},
		{name: "acme", interactive: true, stdin: "acme\napps.example.com\nops@example.com\n",
			want: &certDecision{mode: "acme", baseDomain: "apps.example.com", email: "ops@example.com"}},
		{name: "acme with no base domain", interactive: true, stdin: "1\n\nops@example.com\n",
			want: &certDecision{mode: "acme", email: "ops@example.com"}},
		{name: "acme with no email", interactive: true, stdin: "1\napps.example.com\n\n", wantErr: "needs an email"},
		{name: "sslip takes the detected address on Enter", interactive: true, detected: "203.0.113.10",
			stdin: "2\n\nops@example.com\n",
			want:  &certDecision{mode: "acme", baseDomain: "203.0.113.10.sslip.io", email: "ops@example.com"}},
		{name: "sslip with a typed address", interactive: true, detected: "203.0.113.10",
			stdin: "sslip\n198.51.100.7\nops@example.com\n",
			want:  &certDecision{mode: "acme", baseDomain: "198.51.100.7.sslip.io", email: "ops@example.com"}},
		{name: "sslip with nothing detected and nothing typed", interactive: true, stdin: "2\n\n", wantErr: "no public IPv4"},
		{name: "sslip with a private address", interactive: true, stdin: "2\n192.168.1.10\n", wantErr: "choose self-signed"},
		{name: "sslip with a name", interactive: true, stdin: "2\nnode.example.com\n", wantErr: "not an IPv4 address"},
		{name: "self-signed", interactive: true, stdin: "3\nhome.lan\n",
			want: &certDecision{mode: "self-signed", baseDomain: "home.lan"}},
		{name: "self-signed with no base domain", interactive: true, stdin: "self-signed\n\n",
			want: &certDecision{mode: "self-signed"}},
		{name: "an answer that is not a choice", interactive: true, stdin: "letsencrypt\n", wantErr: "not a choice"},
		{name: "stdin closed at the question", interactive: true, stdin: "", wantErr: "read the answer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			if cfg == nil {
				cfg = &nodeconfig.Config{}
			}
			if tc.flags.explicit == nil {
				tc.flags.explicit = map[string]bool{}
			}
			reader := bufio.NewReader(strings.NewReader(tc.stdin))
			var buf bytes.Buffer
			got, err := resolveCerts(&out{w: &buf}, reader, tc.interactive, tc.flags, cfg,
				func() string { return tc.detected })
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want one containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case (got == nil) != (tc.want == nil):
				t.Fatalf("decision = %+v, want %+v", got, tc.want)
			case got != nil && *got != *tc.want:
				t.Fatalf("decision = %+v, want %+v", *got, *tc.want)
			}
			rest, _ := reader.ReadString(0) //nolint:errcheck // EOF is the expected end
			if rest != tc.unread {
				t.Errorf("stdin left %q, want %q", rest, tc.unread)
			}
		})
	}
}

// The sslip caveat is printed where the choice is made: the shared allowance
// is outside the operator's control and they should hear it before the node
// depends on it.
func TestAskCertsPrintsTheSslipCaveat(t *testing.T) {
	var buf bytes.Buffer
	reader := bufio.NewReader(strings.NewReader("2\n\nops@example.com\n"))
	if _, err := askCerts(&out{w: &buf}, reader, func() string { return "203.0.113.10" }); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"[203.0.113.10]", "third-party", "shares"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("output does not say %q:\n%s", want, buf.String())
		}
	}
}

func TestWriteNodeConfigWritesTheCertificateDecision(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kanea.hcl")
	w := initWrite(path, nil)
	w.certs = &certDecision{mode: "acme", baseDomain: "apps.example.com", email: "ops@example.com"}
	if err := writeNodeConfig(newOut(), w); err != nil {
		t.Fatal(err)
	}
	const want = `data_dir      = "/var/lib/kanea"
alloc_log_dir = "/var/log/kanea/allocs"
base_domain   = "apps.example.com"

network {
  node_cidr    = "10.244.0.0/24"
  cluster_cidr = "10.244.0.0/16"
}

edge {
  certs_group = "kanea-edge"
}

bind {
  api_addr = "127.0.0.1:8600"
}

tls {
  default_mode = "acme"
}

acme {
  email = "ops@example.com"
}
`
	if got := string(mustRead(t, path)); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	// What was written is what kanead resolves, with nothing in it unread.
	cfg, err := nodeconfig.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	s := resolveAgentSettings(cfg)
	if len(cfg.Ignored) != 0 || s.baseDomain != "apps.example.com" || s.tlsDefault != "acme" ||
		s.acmeEmail != "ops@example.com" || s.acmeDirectory != DirectoryProduction {
		t.Fatalf("kanead reads base=%q mode=%q email=%q directory=%q ignored=%v",
			s.baseDomain, s.tlsDefault, s.acmeEmail, s.acmeDirectory, cfg.Ignored)
	}
}

// A re-run that decides one thing changes one thing: the operator's comments,
// and every certificate setting the run did not name, stay as written.
func TestWriteNodeConfigLeavesUndecidedCertificateSettingsAlone(t *testing.T) {
	const existing = `data_dir      = "/var/lib/kanea"
alloc_log_dir = "/var/log/kanea/allocs"
base_domain   = "apps.example.com" # the wildcard points here

network {
  node_cidr    = "10.244.0.0/24"
  cluster_cidr = "10.244.0.0/16"
}

edge {
  certs_group = "kanea-edge"
}

acme {
  email     = "ops@example.com"
  directory = "staging" # until DNS is right
}
`
	path := filepath.Join(t.TempDir(), "kanea.hcl")
	w := initWrite(path, []byte(existing))
	w.listener = nil
	w.certs = &certDecision{directory: DirectoryProduction}
	if err := writeNodeConfig(newOut(), w); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(existing, `directory = "staging"`, `directory = "production"`, 1)
	if got := string(mustRead(t, path)); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestCertDecisionChanges(t *testing.T) {
	cfg := &nodeconfig.Config{BaseDomain: "apps.example.com", ACME: nodeconfig.ACMEConfig{Email: "ops@example.com"}}
	for _, tc := range []struct {
		name string
		d    *certDecision
		want bool
	}{
		{"nothing decided", nil, false},
		{"what the file already says", &certDecision{baseDomain: "apps.example.com", email: "ops@example.com"}, false},
		{"a mode the file does not carry", &certDecision{mode: "acme"}, true},
		{"another account", &certDecision{email: "new@example.com"}, true},
	} {
		if got := tc.d.changes(cfg); got != tc.want {
			t.Errorf("%s: changes = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// kanead reads kanea.hcl once. A re-run that decided the certificate settings
// restarts a daemon that was already up, and leaves one it started itself
// alone: that one read the file as written.
func TestBootstrapRestartsARunningDaemonForNewCertificateSettings(t *testing.T) {
	for _, tc := range []struct {
		name         string
		down         bool
		certsChanged bool
		want         int
	}{
		{"already running, settings changed", false, true, 1},
		{"already running, nothing changed", false, false, 0},
		{"started by this run", true, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeAdminAPI{
				health: api.Health{Listen: "127.0.0.1:8600"},
				users:  []auth.User{{Name: "michael", Role: auth.RoleAdmin}},
				down:   tc.down,
			}
			runner := &recordingRunner{}
			var buf bytes.Buffer
			opts := testBootstrapOptions(fake, runner)
			opts.certsChanged = tc.certsChanged
			if err := bootstrapDaemon(&out{w: &buf}, bufio.NewReader(strings.NewReader("")), opts); err != nil {
				t.Fatalf("bootstrap: %v", err)
			}
			if got := runner.restarts(); got != tc.want {
				t.Errorf("restarts = %d, want %d:\n%s", got, tc.want, buf.String())
			}
		})
	}
}

func TestCertSummary(t *testing.T) {
	for _, tc := range []struct {
		name    string
		s       certSummary
		want    []string
		wantNot []string
	}{
		{name: "nothing set up", s: certSummary{mode: "acme"},
			want: []string{"not set up", "plain HTTP", "acme.email"}, wantNot: []string{"kanea cert list"}},
		{name: "acme on a domain", s: certSummary{mode: "acme", baseDomain: "apps.example.com", email: "ops@example.com"},
			want:    []string{"Let's Encrypt, account ops@example.com", "<service>.<project>.apps.example.com", "resolving to this node", "kanea cert list"},
			wantNot: []string{"staging"}},
		{name: "acme on staging", s: certSummary{mode: "acme", email: "ops@example.com", directory: "staging"},
			want: []string{"staging (not trusted by browsers)"}, wantNot: []string{"services are named"}},
		{name: "a private CA", s: certSummary{mode: "acme", email: "ops@example.com", directory: "https://ca.internal/dir"},
			want: []string{"the ACME CA at ca.internal"}},
		// sslip names resolve by themselves: asking for DNS records would
		// send the operator to create some.
		{name: "sslip", s: certSummary{mode: "acme", baseDomain: "203.0.113.10.sslip.io", email: "ops@example.com"},
			want: []string{"203.0.113.10.sslip.io", "ports 80 and 443"}, wantNot: []string{"resolving"}},
		{name: "self-signed", s: certSummary{mode: "self-signed", baseDomain: "home.lan"},
			want: []string{"this node's own CA", "<service>.<project>.home.lan", "kanea ca show"}},
		{name: "provided", s: certSummary{mode: "provided"}, want: []string{"certificate blocks"}},
		{name: "plaintext", s: certSummary{mode: "plaintext"}, want: []string{"none", "plain HTTP"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			tc.s.render(&out{w: &buf})
			for _, want := range tc.want {
				if !strings.Contains(buf.String(), want) {
					t.Errorf("summary does not say %q:\n%s", want, buf.String())
				}
			}
			for _, not := range tc.wantNot {
				if strings.Contains(buf.String(), not) {
					t.Errorf("summary says %q:\n%s", not, buf.String())
				}
			}
		})
	}
}

// The summary reports the node, not the run: a re-run that decided nothing
// still shows what the file holds, and a decision lies over it.
func TestCertSummaryForLaysTheDecisionOverTheFile(t *testing.T) {
	cfg := &nodeconfig.Config{BaseDomain: "apps.example.com", ACME: nodeconfig.ACMEConfig{Email: "ops@example.com"}}
	if got := certSummaryFor(cfg, nil); got != (certSummary{mode: "acme", baseDomain: "apps.example.com", email: "ops@example.com"}) {
		t.Errorf("with no decision: %+v", got)
	}
	got := certSummaryFor(cfg, &certDecision{mode: "self-signed", baseDomain: "home.lan"})
	if got != (certSummary{mode: "self-signed", baseDomain: "home.lan", email: "ops@example.com"}) {
		t.Errorf("with a decision: %+v", got)
	}
}

func TestIsPublicIPv4(t *testing.T) {
	for addr, want := range map[string]bool{
		"203.0.113.10": true,
		"8.8.8.8":      true,
		"10.0.0.5":     false,
		"192.168.1.10": false,
		"172.16.0.1":   false,
		"100.64.1.1":   false, // RFC 6598: a Tailscale address
		"198.19.249.3": false, // RFC 2544: a VM's virtual network
		"240.0.0.1":    false,
		"169.254.1.1":  false,
		"127.0.0.1":    false,
		"0.0.0.0":      false,
		"2001:db8::1":  false,
	} {
		if got := isPublicIPv4(net.ParseIP(addr)); got != want {
			t.Errorf("isPublicIPv4(%s) = %v, want %v", addr, got, want)
		}
	}
}
