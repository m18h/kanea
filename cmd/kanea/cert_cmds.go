package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/m18h/kanea/internal/acme"
	"github.com/m18h/kanea/internal/api"
	"github.com/m18h/kanea/internal/certsource"
)

// runCert is `kanea cert` (PRD v1.116, §16.2): every certificate this node is
// asked to hold, and the request to reissue one.
//
// Separate from `kanea ca`, which is about one certificate an operator
// installs on their devices. These are the certificates the edge serves, and
// the two questions an operator has about them are "why is this not HTTPS"
// and "give me a new one".
func runCert(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: kanea cert <list|renew>")
	}
	switch args[0] {
	case "list", "ls":
		return runCertList(args[1:])
	case "renew":
		return runCertRenew(args[1:])
	default:
		return fmt.Errorf("unknown cert command %q: want list or renew", args[0])
	}
}

// runCertList prints one row per certificate, then the full text of every
// error. The table carries a shortened reason so it stays a table; an ACME
// problem document is several lines, and it is the part the operator needs.
func runCertList(args []string) error {
	fs := flag.NewFlagSet("cert list", flag.ContinueOnError)
	ep := endpointFlags(fs)
	asJSON := fs.Bool("json", false, "machine-readable output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("kanea cert list takes no arguments (got %q)", fs.Arg(0))
	}
	client, err := ep.client()
	if err != nil {
		return err
	}
	resp, err := client.Certificates(context.Background())
	if err != nil {
		return err
	}

	o := newOut()
	if *asJSON {
		body, err := json.MarshalIndent(resp, "", "  ")
		if err != nil {
			return err
		}
		o.println(string(body))
		return o.Err()
	}
	if len(resp.Certificates) == 0 {
		o.println("No certificates: no exposed service on this node asks for one.")
		return o.Err()
	}

	now := time.Now()
	o.table()
	o.println("NAMES\tSOURCE\tISSUER\tEXPIRES\tSTATUS")
	for _, row := range resp.Certificates {
		o.printf("%s\t%s\t%s\t%s\t%s\n",
			certNames(row), row.Source, certIssuer(row), certExpiry(row, now), certStatus(row, now))
	}
	o.endTable()

	for _, row := range resp.Certificates {
		if row.LastError == "" {
			continue
		}
		o.printf("\n%s:\n  %s\n", primaryDomain(row.Names),
			strings.ReplaceAll(strings.TrimSpace(row.LastError), "\n", "\n  "))
	}
	return o.Err()
}

// certNames is the primary name, with a count of the others: a wildcard's
// second name or a service's extra domains are in --json for whoever needs
// them, and a row is found by its first.
func certNames(row api.CertificateInfo) string {
	if len(row.Names) == 0 {
		return "-"
	}
	if extra := len(row.Names) - 1; extra > 0 {
		return fmt.Sprintf("%s (+%d)", row.Names[0], extra)
	}
	return row.Names[0]
}

// certIssuer is who signed the leaf, and for an ACME certificate which
// directory the record says it came from.
//
// The leaf's own issuer comes first because it is the one answer that is
// true for a certificate older than v1.116, whose record names no directory:
// a staging certificate says "(STAGING)" in its issuer whatever Kanea wrote
// down.
func certIssuer(row api.CertificateInfo) string {
	directory := directoryLabel(row.Issuer)
	switch {
	case row.IssuerName != "" && directory != "":
		return fmt.Sprintf("%s (%s)", row.IssuerName, directory)
	case row.IssuerName != "":
		return row.IssuerName
	case directory != "":
		return directory
	default:
		return "-"
	}
}

// directoryLabel is resolveDirectory backwards: the alias an operator wrote
// in kanea.hcl for the two well-known directories, the host for any other.
func directoryLabel(directory string) string {
	switch directory {
	case "":
		return ""
	case acme.LetsEncryptProduction:
		return DirectoryProduction
	case acme.LetsEncryptStaging:
		return DirectoryStaging
	}
	if u, err := url.Parse(directory); err == nil && u.Host != "" {
		return u.Host
	}
	return directory
}

// certExpiry is the expiry date and how far away it is. A row with no
// certificate has no date, and says so rather than printing a zero one.
func certExpiry(row api.CertificateInfo, now time.Time) string {
	if row.NotAfter == nil {
		return "-"
	}
	date := row.NotAfter.Format(time.DateOnly)
	if left := row.NotAfter.Sub(now); left > 0 {
		return fmt.Sprintf("%s (%s)", date, shortDuration(left))
	}
	return date
}

// certStatus is the status column: the state, then what the last attempt did
// and when the next one is.
func certStatus(row api.CertificateInfo, now time.Time) string {
	status := strings.ReplaceAll(row.Status, "_", " ")
	if row.LastError == "" {
		return status
	}
	reason := errorCell(row.LastError, 72)
	if row.Status != api.CertStatusFailed {
		// Still serving: the error is a renewal that did not happen.
		reason = "renewal failed: " + reason
	}
	if row.NextAttempt != nil {
		if wait := row.NextAttempt.Sub(now); wait > 0 {
			return fmt.Sprintf("%s: %s (retry in %s)", status, reason, shortDuration(wait))
		}
	}
	return status + ": " + reason
}

// errorCell is an error cut down to fit a table cell: its first line, and no
// more of that than fits.
func errorCell(s string, limit int) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	if runes := []rune(s); len(runes) > limit {
		return string(runes[:limit-1]) + "…"
	}
	return s
}

// certRenewPoll is how often a waiting renewal re-reads the list. The pass
// that does the work takes seconds for a self-signed leaf and tens of
// seconds for an ACME order, so anything finer is noise on the socket.
const certRenewPoll = 2 * time.Second

// renewResult is `kanea cert renew --json`: what was queued, what was
// refused, and (unless --no-wait) the rows as they stood when the wait ended.
type renewResult struct {
	Accepted     []string                `json:"accepted"`
	Refused      []api.RenewRefusal      `json:"refused,omitempty"`
	Certificates []api.CertificateInfo   `json:"certificates,omitempty"`
	Outcome      map[string]renewOutcome `json:"outcome,omitempty"`
}

// renewOutcome is how one queued renewal ended.
type renewOutcome string

const (
	renewPending renewOutcome = "pending"
	renewRenewed renewOutcome = "renewed"
	renewFailed  renewOutcome = "failed"
)

// runCertRenew asks the node to reissue certificates and waits for the
// answer.
//
// The request only queues: the certificate loop on the node does the work,
// so the wait is a poll of the list for a certificate that changed or an
// attempt that failed. The comparison is against the rows as they stood
// before the request, both read from the node, so a clock that disagrees
// between this machine and the node cannot make a renewal look finished.
func runCertRenew(args []string) error {
	fs := flag.NewFlagSet("cert renew", flag.ContinueOnError)
	ep := endpointFlags(fs)
	all := fs.Bool("all", false, "renew every certificate this node issues itself (acme, self-signed)")
	yes := fs.Bool("yes", false, "renew without asking; implied when stdin is not a terminal")
	yesShort := fs.Bool("y", false, "alias for --yes")
	noWait := fs.Bool("no-wait", false, "queue the renewal and return; `kanea cert list` shows the result")
	timeout := fs.Duration("timeout", 5*time.Minute, "how long to wait for the result")
	asJSON := fs.Bool("json", false, "machine-readable output")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	names := fs.Args()
	if *all == (len(names) > 0) {
		return errors.New("usage: kanea cert renew [--yes] [--no-wait] <name>... | --all")
	}

	client, err := ep.client()
	if err != nil {
		return err
	}
	ctx := context.Background()
	before, err := client.Certificates(ctx)
	if err != nil {
		return err
	}

	// Resolved before the prompt, so a typo'd name is a not-found error
	// rather than a question about renewing something that does not exist.
	targets, err := renewTargets(before.Certificates, names, *all)
	if err != nil {
		return err
	}

	o := newOut()
	interactive := !*yes && !*yesShort && term.IsTerminal(int(os.Stdin.Fd()))
	ok, err := confirmRenew(o, bufio.NewReader(os.Stdin), targets, interactive)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("aborted; nothing was renewed")
	}

	resp, err := client.RenewCertificates(ctx, api.RenewCertificatesRequest{Names: names, All: *all})
	if err != nil {
		return err
	}
	result := renewResult{Accepted: resp.Accepted, Refused: resp.Refused}
	if !*asJSON {
		for _, r := range resp.Refused {
			o.printf("skipped %s: %s\n", r.Name, r.Reason)
		}
	}

	if *noWait {
		if *asJSON {
			return printJSON(o, result)
		}
		o.printf("queued %d renewal(s); `kanea cert list` shows the result\n", len(resp.Accepted))
		return o.Err()
	}
	if !*asJSON {
		o.printf("renewing %d certificate(s)…\n", len(resp.Accepted))
		if err := o.Err(); err != nil {
			return err
		}
	}

	result.Outcome, result.Certificates, err = waitForRenewal(ctx, client, before.Certificates, resp.Accepted, *timeout)
	if err != nil {
		return err
	}
	if *asJSON {
		if err := printJSON(o, result); err != nil {
			return err
		}
	} else {
		printRenewOutcome(o, result)
		if err := o.Err(); err != nil {
			return err
		}
	}

	var failed, pending int
	for _, outcome := range result.Outcome {
		switch outcome {
		case renewFailed:
			failed++
		case renewPending:
			pending++
		}
	}
	switch {
	case failed > 0:
		return fmt.Errorf("%d of %d renewal(s) failed; the certificates in service are unchanged", failed, len(resp.Accepted))
	case pending > 0:
		return fmt.Errorf("%d renewal(s) had not finished after %s; `kanea cert list` shows where they stand", pending, *timeout)
	}
	return nil
}

// renewTargets is what a renewal will be asked for: the named rows, or every
// row the node issues itself.
//
// The node decides again when the request arrives; this is the preview the
// confirmation shows. `--all` leaves provided certificates out rather than
// listing them to be refused: the flag's own help says which sources it means.
func renewTargets(rows []api.CertificateInfo, names []string, all bool) ([]api.CertificateInfo, error) {
	var targets []api.CertificateInfo
	if all {
		for _, row := range rows {
			if row.Source != string(certsource.ModeProvided) {
				targets = append(targets, row)
			}
		}
		if len(targets) == 0 {
			return nil, errors.New("nothing to renew: this node holds no certificate it issued itself")
		}
		return targets, nil
	}
	seen := map[string]bool{}
	for _, name := range names {
		name = strings.ToLower(strings.TrimSpace(name))
		row, ok := rowNamed(rows, name)
		if !ok {
			return nil, fmt.Errorf("no certificate for %q; `kanea cert list` shows what this node holds", name)
		}
		if key := primaryDomain(row.Names); !seen[key] {
			seen[key] = true
			targets = append(targets, row)
		}
	}
	return targets, nil
}

// confirmRenew asks before a renewal is queued, and answers yes for anything
// that is not a person.
//
// confirmRemove's family (default no, only y or yes proceeds) through its own
// helper, per v1.100's rule that confirm families never share one. What this
// one gates is not destruction but a budget: an ACME CA counts identical
// certificates, and the fifth renewal in a week is the last one it grants.
func confirmRenew(o *out, in *bufio.Reader, targets []api.CertificateInfo, interactive bool) (bool, error) {
	if !interactive {
		return true, nil
	}
	o.printf("Renew %d certificate(s)?\n", len(targets))
	spendsAllowance := false
	for _, row := range targets {
		o.printf("  %s  (%s)\n", certNames(row), row.Source)
		spendsAllowance = spendsAllowance || row.Source == string(certsource.ModeACME)
	}
	if spendsAllowance {
		o.println("An ACME renewal counts against the CA's duplicate-certificate limit")
		o.println("(Let's Encrypt: 5 a week for the same set of names).")
	}
	o.printf("Proceed? [y/N] ")
	// Flushed before the read: an unflushed prompt is a question nobody can see.
	if err := o.Err(); err != nil {
		return false, err
	}
	line, err := in.ReadString('\n')
	answer := strings.ToLower(strings.TrimSpace(line))
	if err != nil && answer == "" {
		// EOF with nothing typed is an abort, not an error: the default is no.
		return false, nil
	}
	return answer == "y" || answer == "yes", nil
}

// waitForRenewal polls the list until every queued renewal has renewed or
// failed, or the timeout passes. A timeout is not an error here: the rows
// and the outcomes read so far are the answer, and the caller reports what
// is still pending.
func waitForRenewal(ctx context.Context, client *api.Client, before []api.CertificateInfo,
	accepted []string, timeout time.Duration,
) (map[string]renewOutcome, []api.CertificateInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(certRenewPoll)
	defer ticker.Stop()

	outcome := make(map[string]renewOutcome, len(accepted))
	var rows []api.CertificateInfo
	for {
		select {
		case <-ctx.Done():
			return outcome, rows, nil
		case <-ticker.C:
		}
		resp, err := client.Certificates(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return outcome, rows, nil
			}
			return nil, nil, err
		}
		rows = rows[:0]
		done := true
		for _, key := range accepted {
			was, _ := rowNamed(before, key)
			now, ok := rowNamed(resp.Certificates, key)
			if ok {
				rows = append(rows, now)
			}
			outcome[key] = renewalOutcome(was, now)
			done = done && outcome[key] != renewPending
		}
		if done {
			return outcome, rows, nil
		}
	}
}

// renewalOutcome compares a certificate's row before the request with its
// row now.
//
// Renewed is checked first: a pass that reissued a certificate clears the
// error an earlier attempt left on the row, and a row that both changed and
// carries a newer failure cannot happen within one pass.
func renewalOutcome(was, now api.CertificateInfo) renewOutcome {
	switch {
	case timeMoved(was.IssuedAt, now.IssuedAt) || timeMoved(was.NotAfter, now.NotAfter):
		return renewRenewed
	case now.LastError != "" && timeMoved(was.LastAttempt, now.LastAttempt):
		return renewFailed
	default:
		return renewPending
	}
}

// timeMoved reports whether a time that may be absent is now later than it
// was. Absent then and present now is a move; present then and absent now
// is not one this command caused.
func timeMoved(was, now *time.Time) bool {
	if now == nil {
		return false
	}
	return was == nil || now.After(*was)
}

// printRenewOutcome is the human ending of a waited renewal: one line per
// certificate, and the full error for the ones that failed.
func printRenewOutcome(o *out, result renewResult) {
	for _, key := range result.Accepted {
		row, _ := rowNamed(result.Certificates, key)
		switch result.Outcome[key] {
		case renewRenewed:
			o.printf("renewed %s: %s, valid until %s\n", key, certIssuer(row), certExpiry(row, time.Now()))
		case renewFailed:
			o.printf("failed  %s:\n  %s\n", key,
				strings.ReplaceAll(strings.TrimSpace(row.LastError), "\n", "\n  "))
		default:
			o.printf("pending %s\n", key)
		}
	}
}

// printJSON writes one indented JSON document.
func printJSON(o *out, v any) error {
	body, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	o.println(string(body))
	return o.Err()
}
