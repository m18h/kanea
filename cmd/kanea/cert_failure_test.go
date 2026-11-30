package main

import (
	"errors"
	"testing"
	"time"

	"github.com/m18h/kanea/internal/certsource"
)

// What cert.failed says beyond the error (PRD v1.124): when Kanea tries
// again, and whether the name is still being served, which is the urgency.
func TestACertificateFailureSaysWhatIsStillServing(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	req := certsource.Request{Domains: []string{"web.example.com"}, Service: "shop/web"}
	cause := errors.New("acme: rate limited")
	holding := func(notAfter time.Time) []certsource.Certificate {
		return []certsource.Certificate{
			{Domains: []string{"other.example.com"}, NotAfter: now.AddDate(0, 2, 0)},
			{Domains: []string{"web.example.com"}, NotAfter: notAfter},
		}
	}

	cases := []struct {
		name    string
		retryIn time.Duration
		held    []certsource.Certificate
		want    string
	}{
		{
			"a failed first issuance: nothing is serving the name",
			15 * time.Minute, nil,
			"shop/web: acme: rate limited; retrying in 15m; no certificate is held for this name",
		},
		{
			"a failed renewal with time left",
			30 * time.Minute, holding(time.Date(2027, 1, 16, 0, 0, 0, 0, time.UTC)),
			"shop/web: acme: rate limited; retrying in 30m; the certificate in service is valid until 2027-01-16",
		},
		{
			"a failed renewal of a certificate that has run out",
			12 * time.Hour, holding(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)),
			"shop/web: acme: rate limited; retrying in 12h; the certificate in service expired on 2026-11-01",
		},
		{
			"another name's certificate is not this name's",
			0, holding(now.AddDate(0, 2, 0))[:1],
			"shop/web: acme: rate limited; no certificate is held for this name",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := certRequestFailure(req, cause, tc.retryIn, tc.held, now); got != tc.want {
				t.Errorf("message = %q\n   want   %q", got, tc.want)
			}
		})
	}
}

// A source that could not run withdrew nothing, and says so.
func TestASourceFailureSaysNothingWasWithdrawn(t *testing.T) {
	got := certSourceFailure(certsource.ModeACME, errors.New("no account"), 15*time.Minute)
	want := string(certsource.ModeACME) +
		" certificates failed: no account; retrying in 15m; certificates already published stay in service"
	if got != want {
		t.Errorf("message = %q\n   want   %q", got, want)
	}
}
