package main

import (
	"slices"
	"testing"
	"time"

	"github.com/m18h/kanea/internal/acme"
	"github.com/m18h/kanea/internal/certsource"
	"github.com/m18h/kanea/internal/notify"
)

// What a pass announces (PRD v1.121). The defect this pins: a restarted kanead
// sent `cert.issued` for every certificate in the Store, on every restart, for
// certificates nobody had issued.
func TestCertificateEventsSayWhatWasObtained(t *testing.T) {
	started := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	weeksAgo := started.Add(-40 * 24 * time.Hour)
	thisPass := started.Add(time.Second)
	laterPass := started.Add(12 * time.Hour)

	cert := func(name string, issued time.Time) acme.Certificate {
		return acme.Certificate{
			Domains: []string{name}, IssuedAt: issued, NotAfter: issued.Add(90 * 24 * time.Hour),
		}
	}
	type pass struct {
		mode  certsource.Mode
		certs []acme.Certificate
		want  []string
	}

	cases := []struct {
		name   string
		passes []pass
	}{
		{
			"a restart announces nothing it only loaded, and still announces the renewal after it",
			[]pass{
				{certsource.ModeACME, []acme.Certificate{cert("web.example.com", weeksAgo)}, nil},
				{certsource.ModeACME, []acme.Certificate{cert("web.example.com", weeksAgo)}, nil},
				{certsource.ModeACME, []acme.Certificate{cert("web.example.com", laterPass)},
					[]string{"cert.renewed web.example.com"}},
			},
		},
		{
			// Restarting to pick up a new acme stanza issues on the first
			// pass, and that is the event the operator restarted to see.
			"what the first pass obtains is announced beside what it loaded",
			[]pass{
				{certsource.ModeACME, []acme.Certificate{
					cert("old.example.com", weeksAgo), cert("new.example.com", thisPass),
				}, []string{"cert.issued new.example.com"}},
			},
		},
		{
			// A provided certificate just granted, or a kept certificate a
			// restored service reclaimed: old by its dates, new to the node's
			// traffic, and the event is how the operator knows it is in use.
			"a certificate first seen on a later pass is announced whatever its age",
			[]pass{
				{certsource.ModeProvided, []acme.Certificate{cert("web.example.com", weeksAgo)}, nil},
				{certsource.ModeProvided, []acme.Certificate{
					cert("web.example.com", weeksAgo), cert("api.example.com", weeksAgo),
				}, []string{"cert.issued api.example.com"}},
			},
		},
		{
			// The CA was unreachable at start, so the acme source answered
			// nothing on the first pass. Its recovery is its baseline, not a
			// burst one pass late.
			"a source that could not run at start is silent on its first answer too",
			[]pass{
				{certsource.ModeSelfSigned, []acme.Certificate{cert("local.example.com", weeksAgo)}, nil},
				{certsource.ModeACME, []acme.Certificate{cert("web.example.com", weeksAgo)}, nil},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newCertAnnouncer(started)
			for i, p := range tc.passes {
				var got []string
				a.announce(func(e notify.Event) { got = append(got, e.Name+" "+e.Detail) }, p.mode, p.certs)
				if !slices.Equal(got, p.want) {
					t.Errorf("pass %d announced %q, want %q", i+1, got, p.want)
				}
			}
		})
	}
}
