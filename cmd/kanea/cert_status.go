package main

import (
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/m18h/kanea/internal/api"
	"github.com/m18h/kanea/internal/certsource"
	"github.com/m18h/kanea/internal/nodeconfig"
)

// certState is what `kanea cert list` reads and `kanea cert renew` writes
// (PRD §7.3, v1.116): the last pass's view of every certificate, and the
// renewals an operator has asked for since.
//
// In memory, and deliberately so. The rows are derived from the Store and
// the sources on every pass, so persisting them would be a write per pass
// for something a restart rebuilds in seconds (steady state writes nothing);
// a queued renewal lost to a restart is a command somebody runs again. Both
// are bounded by what the specs ask for: a renewal is only ever queued for a
// certificate the last pass saw.
type certState struct {
	mu sync.Mutex
	// rows is the last pass's snapshot, sorted by primary name. Replaced
	// whole, never edited, so a reader may keep the slice it was handed.
	rows []api.CertificateInfo
	// renew is the primary names queued for a forced reissue. The next pass
	// takes the whole set: each is attempted once.
	renew map[string]bool
	// next is when the next scheduled pass runs. Zero until the first pass
	// has finished.
	next time.Time
	// asked is the requests the last pass ran with, in requestsKey's form,
	// and passed says a pass has recorded one: no request at all is a real
	// answer and an empty key (PRD v1.122).
	asked  string
	passed bool
	// wake tells the loop a renewal was queued. Nil outside the daemon (a
	// certificates value built by a test), where queueing still works and
	// the caller runs the pass itself.
	wake chan struct{}
}

// setRows replaces the snapshot.
func (s *certState) setRows(rows []api.CertificateInfo) {
	sort.SliceStable(rows, func(i, j int) bool { return primaryDomain(rows[i].Names) < primaryDomain(rows[j].Names) })
	s.mu.Lock()
	s.rows = rows
	s.mu.Unlock()
}

// setNext records when the next scheduled pass runs.
func (s *certState) setNext(at time.Time) {
	s.mu.Lock()
	s.next = at
	s.mu.Unlock()
}

// setAsked records what the running pass was asked for.
func (s *certState) setAsked(key string) {
	s.mu.Lock()
	s.asked, s.passed = key, true
	s.mu.Unlock()
}

// askedSame reports whether the last pass ran with exactly these requests.
// False before any pass: nothing has been asked for yet.
func (s *certState) askedSame(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.passed && s.asked == key
}

// takeRenewals hands the queued renewals to a pass and empties the queue.
func (s *certState) takeRenewals() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	taken := s.renew
	s.renew = nil
	return taken
}

// Certificates implements api.CertificateManager: the last pass's rows, with
// the two fields that depend on the moment of asking filled in.
//
// Status is computed here rather than stored because it moves without a
// pass: a certificate crosses its renewal point, or its expiry, between two
// passes twelve hours apart, and a row that still read "valid" would be the
// snapshot lying about the present.
func (c *certificates) Certificates() []api.CertificateInfo {
	c.state.mu.Lock()
	rows := append([]api.CertificateInfo(nil), c.state.rows...)
	next := c.state.next
	c.state.mu.Unlock()

	now := time.Now()
	for i := range rows {
		row := &rows[i]
		switch {
		case row.NotAfter == nil:
			row.Status = api.CertStatusFailed
		case now.After(*row.NotAfter):
			row.Status = api.CertStatusExpired
		case row.RenewAfter != nil && !now.Before(*row.RenewAfter):
			row.Status = api.CertStatusRenewalDue
		default:
			row.Status = api.CertStatusValid
		}
		// Only a row whose last attempt failed has a retry to announce: the
		// next pass is when it is tried again. A request no source can serve
		// was never attempted, and no pass will change that.
		if row.LastAttempt != nil && !next.IsZero() {
			at := next
			row.NextAttempt = &at
		}
	}
	return rows
}

// Renew implements api.CertificateManager: it queues a forced reissue and
// wakes the certificate loop.
//
// It never issues. The loop is the only thing that talks to a CA, so a
// renewal asked for while a scheduled pass is running joins the next pass
// rather than racing this one into a second order for the same names.
//
// A name is matched against what the last pass saw, which is what bounds the
// queue: nothing a caller types is stored unless the node already holds a
// request for it.
func (c *certificates) Renew(names []string, all bool) (api.RenewCertificatesResponse, error) {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	var targets []api.CertificateInfo
	if all {
		targets = c.state.rows
	} else {
		picked := map[string]bool{}
		for _, name := range names {
			name = strings.ToLower(strings.TrimSpace(name))
			row, ok := rowNamed(c.state.rows, name)
			if !ok {
				return api.RenewCertificatesResponse{}, fmt.Errorf(
					"%w: %q; `kanea cert list` shows what this node holds", api.ErrUnknownCertificate, name)
			}
			if key := primaryDomain(row.Names); !picked[key] {
				picked[key] = true
				targets = append(targets, row)
			}
		}
	}

	resp := api.RenewCertificatesResponse{Accepted: []string{}}
	for _, row := range targets {
		key := primaryDomain(row.Names)
		if reason := c.renewRefusal(row); reason != "" {
			resp.Refused = append(resp.Refused, api.RenewRefusal{Name: key, Reason: reason})
			continue
		}
		resp.Accepted = append(resp.Accepted, key)
	}
	if len(resp.Accepted) == 0 {
		if len(resp.Refused) == 0 {
			return resp, fmt.Errorf("%w: this node holds no certificates", api.ErrNothingToRenew)
		}
		reasons := make([]string, 0, len(resp.Refused))
		for _, r := range resp.Refused {
			reasons = append(reasons, r.Name+": "+r.Reason)
		}
		return resp, fmt.Errorf("%w: %s", api.ErrNothingToRenew, strings.Join(reasons, "; "))
	}

	if c.state.renew == nil {
		c.state.renew = map[string]bool{}
	}
	for _, key := range resp.Accepted {
		c.state.renew[key] = true
	}
	// Non-blocking: one pending wake is enough, a second renewal queued
	// before the loop gets to it rides the same pass.
	select {
	case c.state.wake <- struct{}{}:
	default:
	}
	return resp, nil
}

// renewRefusal says why a certificate cannot be renewed on request, or "".
//
// A control that cannot act is refused rather than accepted and dropped
// (R21's rule): Kanea did not issue a provided certificate and has nothing
// to ask for a new one, so saying "queued" would be a lie the operator
// discovers by waiting.
func (c *certificates) renewRefusal(row api.CertificateInfo) string {
	switch certsource.Mode(row.Source) {
	case certsource.ModeProvided:
		return "a provided certificate is renewed by replacing its files; kanead picks the new pair up within a minute"
	case certsource.ModeACME:
		if !c.hasACME {
			return noSourceReason(certsource.ModeACME)
		}
	}
	return ""
}

// rowNamed finds the row a name belongs to: its primary, or any other name
// the certificate lists.
func rowNamed(rows []api.CertificateInfo, name string) (api.CertificateInfo, bool) {
	for _, row := range rows {
		for _, n := range row.Names {
			if n == name {
				return row, true
			}
		}
	}
	return api.CertificateInfo{}, false
}

// noSourceReason is the error on a request whose mode has no source on this
// node. ACME is the one that happens: tls.default_mode resolves to acme and
// nobody set an account email, which until v1.116 showed only as plain HTTP.
func noSourceReason(mode certsource.Mode) string {
	if mode == certsource.ModeACME {
		return "this node has no ACME account: set acme.email in " + nodeconfig.DefaultPath
	}
	return "this node has no " + string(mode) + " certificate source"
}

// markRenewals sets Renew on every request a queued renewal covers.
//
// A queued name is a certificate's primary, which for a collapsed project is
// the wildcard: the requests it covers are the services underneath it, so
// the match is "this certificate would serve that name", not equality.
func markRenewals(reqs []certsource.Request, forced map[string]bool) {
	if len(forced) == 0 {
		return
	}
	for i := range reqs {
		for key := range forced {
			if nameServes(key, primaryDomain(reqs[i].Domains)) {
				reqs[i].Renew = true
				break
			}
		}
	}
}

// nameServes reports whether a certificate name covers a host: the same
// name, or a wildcard one label above it.
func nameServes(certName, host string) bool {
	if certName == host {
		return true
	}
	suffix, ok := strings.CutPrefix(certName, "*")
	if !ok || !strings.HasSuffix(host, suffix) {
		return false
	}
	label := strings.TrimSuffix(host, suffix)
	return label != "" && !strings.Contains(label, ".")
}

// certificateRows is one source's contribution to the snapshot: a row per
// certificate it holds, and a row per request it could not serve.
func certificateRows(mode certsource.Mode, reqs []certsource.Request, res certsource.Result, now time.Time) []api.CertificateInfo {
	rows := make([]api.CertificateInfo, 0, len(res.Certificates)+len(res.Failures))
	for _, cert := range res.Certificates {
		if len(cert.Domains) == 0 {
			continue
		}
		row := api.CertificateInfo{
			Names:      cert.Domains,
			Source:     string(mode),
			IssuerName: leafIssuerName(cert.CertPEM),
			Issuer:     cert.Issuer,
			NotBefore:  timePtr(cert.NotBefore),
			NotAfter:   timePtr(cert.NotAfter),
			IssuedAt:   timePtr(cert.IssuedAt),
		}
		if !cert.NotAfter.IsZero() {
			row.RenewAfter = timePtr(cert.RenewAfter())
		}
		for _, req := range reqs {
			if servesAny(cert.Domains, primaryDomain(req.Domains)) && req.Service != "" {
				row.Services = appendUnique(row.Services, req.Service)
			}
		}
		rows = append(rows, row)
	}
	for _, f := range res.Failures {
		key := primaryDomain(f.Request.Domains)
		if key == "" {
			continue
		}
		at := now
		// A failure beside a certificate is a renewal that did not happen:
		// one row, still serving, carrying the error.
		if i := rowIndex(rows, key); i >= 0 {
			rows[i].LastError = f.Err.Error()
			rows[i].LastAttempt = &at
			continue
		}
		row := api.CertificateInfo{
			Names:       f.Request.Domains,
			Source:      string(mode),
			LastError:   f.Err.Error(),
			LastAttempt: &at,
		}
		if f.Request.Service != "" {
			row.Services = []string{f.Request.Service}
		}
		rows = append(rows, row)
	}
	return rows
}

// unservedRows is the snapshot of a mode whose requests nothing answered:
// either the source failed outright this pass, or the node has none.
//
// A source that failed keeps what it published last pass, so its previous
// rows are carried over with the error on them rather than replaced by a
// list of requests that would read as "nothing is being served".
func unservedRows(mode certsource.Mode, reqs []certsource.Request, previous []api.CertificateInfo,
	reason string, attempted *time.Time,
) []api.CertificateInfo {
	var rows []api.CertificateInfo
	for _, row := range previous {
		if row.Source != string(mode) {
			continue
		}
		row.LastError, row.LastAttempt = reason, attempted
		rows = append(rows, row)
	}
	for _, req := range reqs {
		key := primaryDomain(req.Domains)
		if key == "" || servedBy(rows, key) {
			continue
		}
		row := api.CertificateInfo{
			Names: req.Domains, Source: string(mode),
			LastError: reason, LastAttempt: attempted,
		}
		if req.Service != "" {
			row.Services = []string{req.Service}
		}
		rows = append(rows, row)
	}
	return rows
}

// servedBy reports whether any row's certificate covers host.
func servedBy(rows []api.CertificateInfo, host string) bool {
	for _, row := range rows {
		if servesAny(row.Names, host) {
			return true
		}
	}
	return false
}

// servesAny reports whether any of a certificate's names covers host.
func servesAny(certNames []string, host string) bool {
	for _, name := range certNames {
		if nameServes(name, host) {
			return true
		}
	}
	return false
}

// rowIndex finds the row whose primary name is key, or -1.
func rowIndex(rows []api.CertificateInfo, key string) int {
	for i, row := range rows {
		if primaryDomain(row.Names) == key {
			return i
		}
	}
	return -1
}

func appendUnique(list []string, value string) []string {
	for _, have := range list {
		if have == value {
			return list
		}
	}
	return append(list, value)
}

// timePtr is a time for a field where absent and zero differ: a zero time is
// "not known" and becomes nil, never 0001-01-01 on the wire.
func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// leafIssuerName is who the leaf says signed it: what a browser shows, and
// the one answer to "is this a staging certificate" that does not depend on
// a record older than v1.116 having written its issuer down.
func leafIssuerName(certPEM string) string {
	block, _ := pem.Decode([]byte(certPEM))
	if block == nil {
		return ""
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return ""
	}
	if leaf.Issuer.CommonName != "" {
		return leaf.Issuer.CommonName
	}
	if len(leaf.Issuer.Organization) > 0 {
		return leaf.Issuer.Organization[0]
	}
	return ""
}

// certRetryDelay is how long after the nth consecutive failed pass the next
// one runs (PRD §7.3, v1.116): fifteen minutes, doubling to the ordinary
// twelve-hour check.
//
// The doubling is for the CA as much as the operator. Let's Encrypt allows
// five failed validations per name per hour, and a fixed fifteen-minute
// retry against a name that will never validate spends four of them, every
// hour, for as long as nobody is looking.
func certRetryDelay(failures int) time.Duration {
	delay := certRetryInterval
	for i := 1; i < failures && delay < certCheckInterval; i++ {
		delay *= 2
	}
	return min(delay, certCheckInterval)
}
