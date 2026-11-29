package acme

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// Renewal starts two thirds into the certificate's life, not a fixed number of
// days before expiry: for a 90-day Let's Encrypt certificate that leaves a full
// month of failed passes before anything actually stops working.
func TestRenewAfterIsTwoThirdsOfLife(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cert := Certificate{
		Domains:   []string{"web.example.com"},
		NotBefore: start,
		NotAfter:  start.Add(90 * 24 * time.Hour),
	}

	want := start.Add(60 * 24 * time.Hour)
	if got := cert.RenewAfter(); !got.Equal(want) {
		t.Errorf("RenewAfter = %v, want %v", got, want)
	}

	tests := []struct {
		name string
		now  time.Time
		want bool
	}{
		{"fresh", start.Add(time.Hour), false},
		{"just before", want.Add(-time.Minute), false},
		{"exactly at the threshold", want, true},
		{"overdue", want.Add(24 * time.Hour), true},
		{"expired", cert.NotAfter.Add(time.Hour), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := cert.NeedsRenewal(tc.now); got != tc.want {
				t.Errorf("NeedsRenewal(%v) = %v, want %v", tc.now, got, tc.want)
			}
		})
	}
}

// A certificate with no usable validity window is due immediately. Treating it
// as never-due is how a broken record becomes a silent non-renewal.
func TestRenewAfterHandlesAnEmptyValidityWindow(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cert := Certificate{NotBefore: at, NotAfter: at}
	if !cert.NeedsRenewal(at) {
		t.Error("a zero-length certificate is not due for renewal")
	}
}

// "Covers" is exact, not "at least". A service that gained a domain needs a
// certificate naming it; one that lost a domain should stop asserting it.
func TestCoversIsExact(t *testing.T) {
	cert := Certificate{Domains: []string{"a.example.com", "b.example.com"}}

	tests := []struct {
		name    string
		domains []string
		want    bool
	}{
		{"same set", []string{"a.example.com", "b.example.com"}, true},
		{"a name was added", []string{"a.example.com", "b.example.com", "c.example.com"}, false},
		{"a name was removed", []string{"a.example.com"}, false},
		{"reordered", []string{"b.example.com", "a.example.com"}, false},
		{"unrelated", []string{"z.example.com"}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := cert.Covers(tc.domains); got != tc.want {
				t.Errorf("Covers(%v) = %v, want %v", tc.domains, got, tc.want)
			}
		})
	}
}

func TestNewRequiresItsInputs(t *testing.T) {
	solver := &fakeSolver{}
	base := Config{Email: "ops@example.com", Store: &memStore{}, Solver: solver}

	if _, err := New(Config{Store: base.Store, Solver: solver}); err == nil {
		t.Error("accepted a config with no email")
	}
	if _, err := New(Config{Email: base.Email, Solver: solver}); err == nil {
		t.Error("accepted a config with no store")
	}
	if _, err := New(Config{Email: base.Email, Store: base.Store}); err == nil {
		t.Error("accepted a config with no solver")
	}
	if _, err := New(base); err != nil {
		t.Errorf("New = %v", err)
	}
}

// An operator who has not chosen deliberately should not be spending
// production rate limit.
func TestNewDefaultsToStaging(t *testing.T) {
	m, err := New(Config{Email: "ops@example.com", Store: &memStore{}, Solver: &fakeSolver{}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if m.directory != LetsEncryptStaging {
		t.Errorf("directory = %q, want the staging CA", m.directory)
	}
}

// The account key is generated once and reused: it is the identity the CA rate
// limits, so a node that made a new one on every start would look like a new
// account each time.
func TestAccountKeyIsGeneratedOnceAndReused(t *testing.T) {
	st := &memStore{}
	m, err := New(Config{Email: "ops@example.com", Store: st, Solver: &fakeSolver{}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()

	first, err := m.accountKey(ctx)
	if err != nil {
		t.Fatalf("accountKey: %v", err)
	}
	second, err := m.accountKey(ctx)
	if err != nil {
		t.Fatalf("accountKey: %v", err)
	}

	// Same key material, and only one record written.
	if first == nil || second == nil {
		t.Fatal("accountKey returned nil")
	}
	if len(st.data) != 1 {
		t.Errorf("stored %d records, want just the account key", len(st.data))
	}

	// And a fresh manager over the same store reuses it rather than registering
	// a second account at the CA.
	again, err := New(Config{Email: "ops@example.com", Store: st, Solver: &fakeSolver{}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := again.accountKey(ctx); err != nil {
		t.Fatalf("accountKey after restart: %v", err)
	}
	if len(st.data) != 1 {
		t.Errorf("stored %d records after restart, want 1", len(st.data))
	}
}

// A stored certificate that is still fresh must not be reissued: every
// unnecessary issuance spends a duplicate-certificate slot.
func TestSyncSkipsAFreshCertificate(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	st := &memStore{}
	m, err := New(Config{
		Email: "ops@example.com", Store: st, Solver: &fakeSolver{},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	fresh := Certificate{
		Domains: []string{"web.example.com"},
		CertPEM: "cert", KeyPEM: "key",
		NotBefore: now.Add(-24 * time.Hour),
		NotAfter:  now.Add(60 * 24 * time.Hour),
	}
	if err := m.save(context.Background(), fresh); err != nil {
		t.Fatalf("save: %v", err)
	}

	// No ACME directory is reachable in this test, so any attempt to issue
	// would fail: reaching the end with the stored certificate returned is
	// what proves nothing was requested.
	out, _, err := m.Sync(context.Background(), []Request{
		{Domains: []string{"web.example.com"}, Service: "shop/web"},
	})
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if len(out) != 1 || out[0].CertPEM != "cert" {
		t.Fatalf("Sync = %+v, want the stored certificate", out)
	}
}

// An issuance that fails must leave the existing certificate in place. An
// expiring certificate still works; no certificate does not.
func TestSyncKeepsTheOldCertificateWhenIssuanceFails(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	st := &memStore{}
	m, err := New(Config{
		// An unreachable directory, so issuance is guaranteed to fail.
		Directory: "https://127.0.0.1:1/directory",
		Email:     "ops@example.com", Store: st, Solver: &fakeSolver{},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	stale := Certificate{
		Domains: []string{"web.example.com"},
		CertPEM: "old", KeyPEM: "key",
		NotBefore: now.Add(-89 * 24 * time.Hour),
		NotAfter:  now.Add(24 * time.Hour), // well past the renewal point
	}
	if err := m.save(context.Background(), stale); err != nil {
		t.Fatalf("save: %v", err)
	}
	if !stale.NeedsRenewal(now) {
		t.Fatal("the fixture is not actually due for renewal")
	}

	out, failures, err := m.Sync(context.Background(), []Request{
		{Domains: []string{"web.example.com"}, Service: "shop/web"},
	})
	if err != nil {
		t.Fatalf("Sync = %v, want the failure to be per-request", err)
	}
	if len(out) != 1 || out[0].CertPEM != "old" {
		t.Fatalf("Sync = %+v, want the old certificate kept", out)
	}
	// Returned, not only logged (PRD v1.116): the caller emits cert.failed
	// and retries soon from this, and before it was returned a failed
	// issuance was a twelve-hour wait nobody was told about.
	if len(failures) != 1 || failures[0].Request.Service != "shop/web" || failures[0].Err == nil {
		t.Fatalf("failures = %+v, want the one failed request with its error", failures)
	}
}

// What makes Sync ask the CA for a certificate it already holds and that is
// not due (PRD v1.116): a different issuing directory, or an operator.
//
// The adopted row is the one that protects an upgrade. Every record written
// before v1.116 has no issuer, and treating "unknown" as "somewhere else"
// would reissue every certificate on the node at its first start.
func TestSyncReissuesOnADirectoryChangeOrOnRequest(t *testing.T) {
	const production = "https://ca.example/production"
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	domains := []string{"web.example.com"}

	tests := []struct {
		name     string
		issuer   string // the stored certificate's
		force    bool
		issueErr error
		// wantAsked is whether the CA is asked at all.
		wantAsked bool
		// wantServed is the certificate Sync returns.
		wantServed string
		wantFailed bool
	}{
		{name: "same directory", issuer: production, wantServed: "old"},
		{name: "no issuer recorded is adopted", issuer: "", wantServed: "old"},
		{name: "another directory", issuer: "https://ca.example/staging", wantAsked: true, wantServed: "new"},
		{
			name: "another directory, issuance fails", issuer: "https://ca.example/staging",
			issueErr: errors.New("rate limited"), wantAsked: true, wantServed: "old", wantFailed: true,
		},
		{name: "forced", issuer: production, force: true, wantAsked: true, wantServed: "new"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m, err := New(Config{
				Directory: production, Email: "ops@example.com",
				Store: &memStore{}, Solver: &fakeSolver{},
				Now: func() time.Time { return now },
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			asked := false
			m.issue = func(_ context.Context, req Request) (Certificate, error) {
				asked = true
				if tc.issueErr != nil {
					return Certificate{}, tc.issueErr
				}
				return Certificate{
					Domains: req.Domains, CertPEM: "new", KeyPEM: "key",
					NotBefore: now, NotAfter: now.Add(90 * 24 * time.Hour), IssuedAt: now,
				}, nil
			}
			held := Certificate{
				Domains: domains, CertPEM: "old", KeyPEM: "key", Issuer: tc.issuer,
				NotBefore: now.Add(-24 * time.Hour), NotAfter: now.Add(60 * 24 * time.Hour),
			}
			if err := m.save(context.Background(), held); err != nil {
				t.Fatalf("save: %v", err)
			}

			out, failures, err := m.Sync(context.Background(), []Request{
				{Domains: domains, Service: "shop/web", Force: tc.force},
			})
			if err != nil {
				t.Fatalf("Sync: %v", err)
			}
			if asked != tc.wantAsked {
				t.Errorf("asked the CA = %v, want %v", asked, tc.wantAsked)
			}
			if len(out) != 1 || out[0].CertPEM != tc.wantServed {
				t.Fatalf("Sync served %+v, want the %q certificate", out, tc.wantServed)
			}
			if (len(failures) == 1) != tc.wantFailed {
				t.Errorf("failures = %+v, want failed = %v", failures, tc.wantFailed)
			}

			// A reissued certificate is stored under the directory that
			// issued it, or the next pass would reissue it again.
			stored, err := m.load(context.Background())
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if tc.wantServed == "new" && stored[domains[0]].Issuer != production {
				t.Errorf("stored issuer = %q, want %q", stored[domains[0]].Issuer, production)
			}
		})
	}
}

// Certificates are stored by first name, and the stored set is read once a
// pass. Two requests for one name (the API listener's beside a route's, PRD
// v1.118) must therefore be one order, not two: each is one of the CA's five
// identical certificates a week.
func TestSyncAsksOncePerStoredCertificate(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name       string
		second     []string
		wantFailed bool
	}{
		{name: "the same names again", second: []string{"web.example.com"}},
		{name: "the same first name, other names", second: []string{"web.example.com", "www.example.com"}, wantFailed: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m, err := New(Config{
				Directory: "https://ca.example/directory", Email: "ops@example.com",
				Store: &memStore{}, Solver: &fakeSolver{},
				Now: func() time.Time { return now },
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			orders := 0
			m.issue = func(_ context.Context, req Request) (Certificate, error) {
				orders++
				return Certificate{
					Domains: req.Domains, CertPEM: "cert", KeyPEM: "key",
					NotBefore: now, NotAfter: now.Add(90 * 24 * time.Hour), IssuedAt: now,
				}, nil
			}

			// Forced, because that is the worst case: nothing stored could
			// have satisfied the second request even if it had been re-read.
			out, failures, err := m.Sync(context.Background(), []Request{
				{Domains: []string{"web.example.com"}, Service: "shop/web", Force: true},
				{Domains: tc.second, Service: "kanead/api", Force: true},
			})
			if err != nil {
				t.Fatalf("Sync: %v", err)
			}
			if orders != 1 {
				t.Errorf("orders = %d, want 1", orders)
			}
			if len(out) != 1 || len(out[0].Domains) != 1 {
				t.Errorf("Sync served %+v, want the first request's certificate once", out)
			}
			if (len(failures) == 1) != tc.wantFailed {
				t.Fatalf("failures = %+v, want failed = %v", failures, tc.wantFailed)
			}
			if tc.wantFailed && failures[0].Request.Service != "kanead/api" {
				t.Errorf("the failure names %q, want the second request", failures[0].Request.Service)
			}
		})
	}
}

// ---- fakes ----

type memStore struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (s *memStore) Get(_ context.Context, key string) ([]byte, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data[key]
	return v, ok, nil
}

func (s *memStore) Put(_ context.Context, key string, value []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data == nil {
		s.data = map[string][]byte{}
	}
	s.data[key] = value
	return nil
}

func (s *memStore) List(_ context.Context, prefix string) (map[string][]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string][]byte{}
	for k, v := range s.data {
		if strings.HasPrefix(k, prefix) {
			out[k] = v
		}
	}
	return out, nil
}

type fakeSolver struct{}

func (fakeSolver) Present(context.Context, string, string, string) error { return nil }
func (fakeSolver) CleanUp(context.Context, string, string, string) error { return nil }
