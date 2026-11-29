package main

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"os"
	"slices"
	"testing"

	"github.com/m18h/kanea/internal/certsource"
	"github.com/m18h/kanea/internal/edge"
)

// A dashboard on :8600 of the host a service is published on (PRD v1.118):
// bind.api_domain and a route name the same host. One certificate is asked
// for, the edge serves it and so does the listener. Until v1.118 the listener
// took it and the edge got nothing, so the website had no TLS.
func TestSyncCertificatesSharesTheListenerNameWithARoute(t *testing.T) {
	const host = "host.example.com"
	h := newCertHarness(t)
	h.c.listener = &listenerCertificate{mode: certsource.ModeSelfSigned, domains: []string{host}}
	h.expose(t, "web", host)
	h.expose(t, "api", "api.example.com")

	if err := h.pass(t, certsource.ModeSelfSigned); err != nil {
		t.Fatalf("pass: %v", err)
	}

	pair, err := h.c.listener.GetCertificate(nil)
	if err != nil {
		t.Fatalf("the listener was not handed the route's certificate: %v", err)
	}

	published := h.published(t)
	var served *edge.Certificate
	for i, cert := range published {
		if slices.Contains(cert.Domains, host) {
			if served != nil {
				t.Fatalf("the edge bundle holds two certificates for %s", host)
			}
			served = &published[i]
		}
	}
	if served == nil {
		t.Fatalf("the edge bundle has no certificate for %s: the route is served without TLS", host)
	}
	block, _ := pem.Decode([]byte(served.CertPEM))
	if block == nil || !bytes.Equal(block.Bytes, pair.Certificate[0]) {
		t.Error("the listener and the edge serve different certificates for one name")
	}
	if len(published) != 2 {
		t.Errorf("the edge bundle holds %d certificates, want the two the routes asked for", len(published))
	}

	// One name is one row: the listener added no request of its own.
	rows := 0
	for _, row := range h.c.Certificates() {
		if slices.Contains(row.Names, host) {
			rows++
		}
	}
	if rows != 1 {
		t.Errorf("kanea cert list shows %d rows for %s, want 1", rows, host)
	}
}

// published reads the bundle the edge would.
func (h *certHarness) published(t *testing.T) []edge.Certificate {
	t.Helper()
	body, err := os.ReadFile(h.bundle)
	if err != nil {
		t.Fatal(err)
	}
	var bundle edge.Bundle
	if err := json.Unmarshal(body, &bundle); err != nil {
		t.Fatalf("bundle: %v", err)
	}
	return bundle.Certificates
}
