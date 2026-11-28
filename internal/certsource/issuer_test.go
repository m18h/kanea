package certsource

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A record written before v1.116 has no issuer, and reading it and writing
// it back must produce the same bytes: a certificate whose encoding moved
// would be rewritten by the first pass that touched it, and a Store write is
// a CDC change and an S3 upload for every certificate on the node.
func TestACertificateWithoutAnIssuerSerializesAsItDid(t *testing.T) {
	const record = `{"domains":["web.example.com"],"cert_pem":"cert","key_pem":"key",` +
		`"not_before":"2026-06-01T00:00:00Z","not_after":"2026-08-30T00:00:00Z",` +
		`"issued_at":"2026-06-01T00:00:05Z"}`

	var cert Certificate
	if err := json.Unmarshal([]byte(record), &cert); err != nil {
		t.Fatalf("decode: %v", err)
	}
	got, err := json.Marshal(cert)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if string(got) != record {
		t.Fatalf("a pre-v1.116 record changed on a round trip:\n got %s\nwant %s", got, record)
	}
}

// The issuer is a fact about the stored record. The edge selects on SNI and
// has no use for it, and the bundle is the file a less privileged process
// reads: nothing goes into it that the edge does not serve from.
func TestTheIssuerStaysOutOfTheEdgeBundle(t *testing.T) {
	now := func() time.Time { return time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) }
	res, err := newTestSelfSigned(t, now).Ensure(context.Background(), []Request{
		{Domains: []string{"web.example.com"}, Service: "shop/web"},
	})
	if err != nil || len(res.Certificates) != 1 {
		t.Fatalf("Ensure = %+v, %v", res, err)
	}
	cert := res.Certificates[0]
	cert.Issuer = "https://ca.example/production"

	bundle := filepath.Join(t.TempDir(), "certs.json")
	publisher, err := NewPublisher(PublisherConfig{Path: bundle, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatalf("NewPublisher: %v", err)
	}
	if err := publisher.SetCertificates(ModeACME, []Certificate{cert}); err != nil {
		t.Fatalf("SetCertificates: %v", err)
	}
	body, err := os.ReadFile(bundle)
	if err != nil {
		t.Fatalf("read bundle: %v", err)
	}
	if !strings.Contains(string(body), "web.example.com") {
		t.Fatal("the certificate is not in the bundle; this test can no longer see what it guards")
	}
	if strings.Contains(string(body), "ca.example") {
		t.Fatal("the issuing directory leaked into the edge bundle")
	}
}

// `kanea cert renew` on a self-signed certificate mints a new leaf although
// the one held is nowhere near due, and does it once: the pass after it
// keeps what the renewal produced.
func TestSelfSignedReissuesOnRequest(t *testing.T) {
	now := func() time.Time { return time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) }
	src := newTestSelfSigned(t, now)
	req := Request{Domains: []string{"nas.home.lan"}, Service: "home/nas"}

	serial := func(req Request) string {
		t.Helper()
		res, err := src.Ensure(context.Background(), []Request{req})
		if err != nil || len(res.Certificates) != 1 {
			t.Fatalf("Ensure = %+v, %v", res, err)
		}
		return parseLeaf(t, res.Certificates[0].CertPEM).SerialNumber.String()
	}

	first := serial(req)
	forced := req
	forced.Renew = true
	renewed := serial(forced)
	if renewed == first {
		t.Fatal("a renewal that was asked for kept the certificate it held")
	}
	if after := serial(req); after != renewed {
		t.Fatal("the pass after a renewal reissued again; a renewal is one attempt")
	}
}
