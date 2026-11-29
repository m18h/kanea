package main

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/m18h/kanea/internal/acme"
	"github.com/m18h/kanea/internal/api"
	"github.com/m18h/kanea/internal/certsource"
	"github.com/m18h/kanea/internal/notify"
	"github.com/m18h/kanea/internal/reconciler"
	"github.com/m18h/kanea/internal/store"
)

// certHarness is a certificate subsystem over a real Store and a real bundle
// file, with only the self-signed source: the one that issues without a
// network.
type certHarness struct {
	c      *certificates
	st     store.Store
	events []notify.Event
	// bundle is the file the edge reads.
	bundle string
}

func newCertHarness(t *testing.T) *certHarness {
	t.Helper()
	st, err := store.Open(store.Options{Path: filepath.Join(t.TempDir(), "state.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	discard := slog.New(slog.DiscardHandler)
	bundle := filepath.Join(t.TempDir(), "certs.json")
	publisher, err := certsource.NewPublisher(certsource.PublisherConfig{Path: bundle, Logger: discard})
	if err != nil {
		t.Fatal(err)
	}
	selfSigned, err := certsource.NewSelfSigned(certsource.SelfSignedConfig{
		Store: certStoreAdapter{store: st}, Logger: discard,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &certHarness{
		st: st, bundle: bundle,
		c: &certificates{
			sources:   []certsource.Source{selfSigned},
			publisher: publisher,
			ca:        selfSigned,
		},
	}
}

// pass runs one certificate pass with the node defaulting to nodeDefault.
func (h *certHarness) pass(t *testing.T, nodeDefault certsource.Mode) error {
	t.Helper()
	emit := func(e notify.Event) { h.events = append(h.events, e) }
	return syncCertificates(context.Background(), h.c, h.st, "", string(nodeDefault),
		slog.New(slog.DiscardHandler), emit, newCertAnnouncer(time.Now()))
}

// expose seeds a service that asks for a certificate for one name, under
// whatever the node's default mode is.
func (h *certHarness) expose(t *testing.T, service, domain string) {
	t.Helper()
	desired := reconciler.Desired{
		Project: "shop", Service: service, Image: "img:1", Count: 1,
		Expose: &reconciler.Expose{Domains: []string{domain}},
	}
	if _, err := store.PutValue(context.Background(), h.st, store.KindService, "shop/"+service, desired); err != nil {
		t.Fatalf("seed service: %v", err)
	}
}

// The schedule PRD §7.3 states, as numbers: fifteen minutes, doubling, never
// past the ordinary check.
func TestCertRetryDelayDoublesToTheCheckInterval(t *testing.T) {
	tests := []struct {
		failures int
		want     time.Duration
	}{
		{1, 15 * time.Minute},
		{2, 30 * time.Minute},
		{3, time.Hour},
		{4, 2 * time.Hour},
		{5, 4 * time.Hour},
		{6, 8 * time.Hour},
		{7, 12 * time.Hour},
		{40, 12 * time.Hour},
	}
	for _, tc := range tests {
		if got := certRetryDelay(tc.failures); got != tc.want {
			t.Errorf("certRetryDelay(%d) = %s, want %s", tc.failures, got, tc.want)
		}
	}
}

// A wildcard covers exactly one label, which is what decides both which
// services a certificate is listed against and which requests a queued
// renewal of a collapsed project reaches.
func TestNameServes(t *testing.T) {
	tests := []struct {
		cert, host string
		want       bool
	}{
		{"web.shop.example.com", "web.shop.example.com", true},
		{"*.shop.example.com", "web.shop.example.com", true},
		{"*.shop.example.com", "shop.example.com", false},
		{"*.shop.example.com", "a.b.shop.example.com", false},
		{"*.shop.example.com", "web.other.example.com", false},
		{"web.shop.example.com", "api.shop.example.com", false},
	}
	for _, tc := range tests {
		if got := nameServes(tc.cert, tc.host); got != tc.want {
			t.Errorf("nameServes(%q, %q) = %v, want %v", tc.cert, tc.host, got, tc.want)
		}
	}
}

// The list is what the pass holds: one row per certificate, with who claims
// it, who signed it and when it stops working.
func TestTheListShowsWhatThePassHolds(t *testing.T) {
	h := newCertHarness(t)
	h.expose(t, "web", "web.home.lan")
	if err := h.pass(t, certsource.ModeSelfSigned); err != nil {
		t.Fatalf("pass: %v", err)
	}

	rows := h.c.Certificates()
	if len(rows) != 1 {
		t.Fatalf("rows = %+v, want the one certificate", rows)
	}
	row := rows[0]
	if primaryDomain(row.Names) != "web.home.lan" || row.Source != string(certsource.ModeSelfSigned) {
		t.Errorf("row = %+v, want web.home.lan from the self-signed source", row)
	}
	if !slices.Equal(row.Services, []string{"shop/web"}) {
		t.Errorf("services = %v, want the service that claims it", row.Services)
	}
	if row.Status != api.CertStatusValid || row.NotAfter == nil || row.RenewAfter == nil {
		t.Errorf("row = %+v, want a valid certificate with its dates", row)
	}
	if row.IssuerName == "" {
		t.Error("the row does not say who signed the leaf")
	}
	if row.LastError != "" || row.LastAttempt != nil || row.NextAttempt != nil {
		t.Errorf("row = %+v; a certificate that issued cleanly has no failed attempt to report", row)
	}
}

// tls.default_mode resolving to acme on a node with no acme.email was the
// commonest first-install mistake and its only symptom was plain HTTP. It is
// a row with the reason, and it is not a failed pass: no retry will fix a
// node that has no account.
func TestARequestNoSourceServesIsARowWithTheReason(t *testing.T) {
	h := newCertHarness(t) // self-signed only: there is no ACME source
	h.expose(t, "web", "web.example.com")
	if err := h.pass(t, certsource.ModeACME); err != nil {
		t.Fatalf("pass = %v; a missing source is configuration, not a transient failure", err)
	}

	rows := h.c.Certificates()
	if len(rows) != 1 {
		t.Fatalf("rows = %+v, want the unserved request", rows)
	}
	row := rows[0]
	if row.Status != api.CertStatusFailed || row.Source != string(certsource.ModeACME) {
		t.Errorf("row = %+v, want a failed acme row", row)
	}
	if !strings.Contains(row.LastError, "acme.email") {
		t.Errorf("last_error = %q, want it to name the attribute to set", row.LastError)
	}
	if row.NotAfter != nil || row.LastAttempt != nil || row.NextAttempt != nil {
		t.Errorf("row = %+v; nothing was attempted, so no time is known", row)
	}
}

// A renewal is queued by the request and performed by the pass, once.
func TestARenewalIsAttemptedOnceOnTheNextPass(t *testing.T) {
	h := newCertHarness(t)
	h.expose(t, "web", "web.home.lan")
	issuedAt := func() time.Time {
		t.Helper()
		if err := h.pass(t, certsource.ModeSelfSigned); err != nil {
			t.Fatalf("pass: %v", err)
		}
		rows := h.c.Certificates()
		if len(rows) != 1 || rows[0].IssuedAt == nil {
			t.Fatalf("rows = %+v, want the one issued certificate", rows)
		}
		return *rows[0].IssuedAt
	}

	first := issuedAt()
	if again := issuedAt(); !again.Equal(first) {
		t.Fatal("an ordinary pass reissued a certificate that was not due")
	}

	resp, err := h.c.Renew([]string{"Web.Home.Lan"}, false)
	if err != nil {
		t.Fatalf("Renew: %v", err)
	}
	if !slices.Equal(resp.Accepted, []string{"web.home.lan"}) {
		t.Fatalf("accepted = %v, want the certificate, matched without regard to case", resp.Accepted)
	}
	renewed := issuedAt()
	if !renewed.After(first) {
		t.Fatal("the pass after a renewal request kept the certificate it held")
	}
	if after := issuedAt(); !after.Equal(renewed) {
		t.Fatal("the renewal was performed again on the following pass")
	}
}

// What a renewal is refused for, and that nothing refused is queued: a
// control that cannot act says so rather than answering "queued".
func TestRenewRefusesWhatItCannotRenew(t *testing.T) {
	rows := []api.CertificateInfo{
		{Names: []string{"shop.example.com"}, Source: string(certsource.ModeProvided)},
		{Names: []string{"web.example.com"}, Source: string(certsource.ModeACME)},
		{Names: []string{"*.apps.home.lan", "apps.home.lan"}, Source: string(certsource.ModeSelfSigned)},
	}
	tests := []struct {
		name    string
		names   []string
		all     bool
		wantErr error
		// wantQueued is what the next pass will force.
		wantQueued []string
		wantReason string
	}{
		{name: "a name the node does not hold", names: []string{"nope.example.com"}, wantErr: api.ErrUnknownCertificate},
		{
			name: "a provided certificate", names: []string{"shop.example.com"},
			wantErr: api.ErrNothingToRenew, wantReason: "replacing its files",
		},
		{
			name: "acme on a node with no account", names: []string{"web.example.com"},
			wantErr: api.ErrNothingToRenew, wantReason: "acme.email",
		},
		{name: "by a secondary name", names: []string{"apps.home.lan"}, wantQueued: []string{"*.apps.home.lan"}},
		{name: "all skips what it cannot renew", all: true, wantQueued: []string{"*.apps.home.lan"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := &certificates{} // hasACME is false: this node has no account
			c.state.setRows(slices.Clone(rows))

			resp, err := c.Renew(tc.names, tc.all)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Renew = %v, want %v", err, tc.wantErr)
			}
			if tc.wantReason != "" && !strings.Contains(err.Error(), tc.wantReason) {
				t.Errorf("error = %q, want it to say %q", err, tc.wantReason)
			}
			if tc.wantErr == nil && !slices.Equal(resp.Accepted, tc.wantQueued) {
				t.Errorf("accepted = %v, want %v", resp.Accepted, tc.wantQueued)
			}
			var queued []string
			for key := range c.state.takeRenewals() {
				queued = append(queued, key)
			}
			slices.Sort(queued)
			if !slices.Equal(queued, tc.wantQueued) {
				t.Errorf("queued = %v, want %v", queued, tc.wantQueued)
			}
		})
	}
}

// The defect PRD v1.116 fixes, end to end: an ACME issuance that fails used
// to be a log line and a successful pass. It is an error the loop backs off
// on, a cert.failed event naming the domain, and a row saying why.
func TestAFailedACMEIssuanceIsAnEventAndARow(t *testing.T) {
	h := newCertHarness(t)
	manager, err := acme.New(acme.Config{
		// An unreachable directory, so issuance is guaranteed to fail.
		Directory: "https://127.0.0.1:1/directory",
		Email:     "ops@example.com",
		Store:     certStoreAdapter{store: h.st},
		Solver:    h.c.publisher,
		Logger:    slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatalf("acme.New: %v", err)
	}
	h.c.sources = []certsource.Source{&acmeSource{manager: manager, log: slog.New(slog.DiscardHandler)}}
	h.c.hasACME = true
	h.expose(t, "web", "web.example.com")

	if err := h.pass(t, certsource.ModeACME); err == nil {
		t.Fatal("the pass reported success, so the loop would wait twelve hours to retry")
	}

	failed := slices.ContainsFunc(h.events, func(e notify.Event) bool {
		return e.Name == notify.EventCertFailed && e.Detail == "web.example.com"
	})
	if !failed {
		t.Errorf("events = %+v, want cert.failed for web.example.com", h.events)
	}

	rows := h.c.Certificates()
	if len(rows) != 1 {
		t.Fatalf("rows = %+v, want the failed request", rows)
	}
	if row := rows[0]; row.Status != api.CertStatusFailed || row.LastError == "" || row.LastAttempt == nil {
		t.Errorf("row = %+v, want a failed row with its error and the time of the attempt", row)
	}
}
