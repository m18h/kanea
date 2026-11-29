package acme

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"testing"
	"time"

	legoacme "github.com/go-acme/lego/v4/acme"
)

const (
	testDirectory = "https://ca.example/directory"
	// testSerial is in the shape Boulder gives one: 18 bytes, leading zero.
	testSerial  = "0596f0a5873955b14af3a3403c889f805081"
	testCertURL = "https://ca.example/acme/cert/" + testSerial
)

// notFound is the answer Let's Encrypt gives for a certificate its replica
// has not seen yet, as lego reports it.
func notFound(at string) error {
	return &legoacme.ProblemDetails{
		Type: "urn:ietf:params:acme:error:malformed", Detail: "Certificate not found",
		HTTPStatus: http.StatusNotFound, Method: http.MethodPost, URL: at,
	}
}

// asLegoReports wraps an error the way certificate.Obtain does: per domain,
// joined, under one line of prose. The recovery has to see through all of it.
func asLegoReports(domain string, err error) error {
	return fmt.Errorf("error: one or more domains had a problem:\n%w",
		errors.Join(nil, fmt.Errorf("%s: %w", domain, err)))
}

func TestLostDownloadURL(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "a 404 at the CA, as lego wraps it", err: asLegoReports("web.example.com", notFound(testCertURL)), want: true},
		{name: "a 404 on another host", err: asLegoReports("web.example.com", notFound("https://elsewhere.example/acme/cert/"+testSerial))},
		{name: "a 404 over plain HTTP", err: notFound("http://ca.example/acme/cert/" + testSerial)},
		{name: "a 404 with no URL", err: notFound("")},
		{
			name: "a rate limit",
			err: &legoacme.ProblemDetails{
				Type: legoacme.RateLimitedErr, HTTPStatus: http.StatusTooManyRequests, URL: testCertURL,
			},
		},
		{name: "not a CA answer", err: errors.New("dial tcp: connection refused")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, lost := lostDownloadURL(tc.err, testDirectory)
			if lost != tc.want {
				t.Fatalf("lost = %v, want %v", lost, tc.want)
			}
			if lost && got != testCertURL {
				t.Errorf("url = %q, want %q", got, testCertURL)
			}
		})
	}
}

func TestRecoverDownload(t *testing.T) {
	key := newTestKey(t)
	domains := []string{"web.example.com", "api.example.com"}
	issued := testChain(t, key, testSerial, domains)

	tests := []struct {
		name string
		// answers is what each fetch returns, in order: an error or a chain.
		answers   []any
		url       string
		wantCalls int
		wantOK    bool
	}{
		{
			name:    "the certificate arrives on the third try",
			answers: []any{notFound(testCertURL), notFound(testCertURL), issued}, wantCalls: 3, wantOK: true,
		},
		{
			name:    "it never arrives",
			answers: []any{notFound(testCertURL), notFound(testCertURL), notFound(testCertURL)}, wantCalls: 3,
		},
		{
			name:    "a failure that is not a 404 is not retried",
			answers: []any{&legoacme.ProblemDetails{HTTPStatus: http.StatusInternalServerError}}, wantCalls: 1,
		},
		{
			name:    "a certificate for another key is refused",
			answers: []any{testChain(t, newTestKey(t), testSerial, domains)}, wantCalls: 1,
		},
		{
			name:    "a certificate missing a requested name is refused",
			answers: []any{testChain(t, key, testSerial, domains[:1])}, wantCalls: 1,
		},
		{
			// The same leaf behind an alternate-chain link: right key, right
			// names, and not the chain the CA serves by default.
			name:    "an alternate chain is refused",
			answers: []any{issued}, url: testCertURL + "/1", wantCalls: 1,
		},
		{
			name:    "a body that is not a certificate is refused",
			answers: []any{[]byte(`{"status":"valid"}`)}, wantCalls: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			certURL := tc.url
			if certURL == "" {
				certURL = testCertURL
			}
			calls := 0
			fetch := func(got string) ([]byte, error) {
				if got != certURL {
					t.Errorf("fetched %q, want %q", got, certURL)
				}
				answer := tc.answers[calls]
				calls++
				if err, isErr := answer.(error); isErr {
					return nil, err
				}
				return answer.([]byte), nil
			}
			delays := []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}

			chain, err := recoverDownload(t.Context(), fetch, certURL, key, domains, delays)
			if calls != tc.wantCalls {
				t.Errorf("fetches = %d, want %d", calls, tc.wantCalls)
			}
			if (err == nil) != tc.wantOK {
				t.Fatalf("err = %v, want success = %v", err, tc.wantOK)
			}
			if tc.wantOK && string(chain) != string(issued) {
				t.Error("the recovered chain is not the one the CA served")
			}
		})
	}
}

// A daemon shutting down must not sit out the rest of a thirty-second wait.
func TestRecoverDownloadStopsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	fetch := func(string) ([]byte, error) {
		t.Error("fetched after the context was cancelled")
		return nil, nil
	}
	_, err := recoverDownload(ctx, fetch, testCertURL, newTestKey(t), nil, []time.Duration{time.Hour})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func newTestKey(t *testing.T) crypto.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// testChain is a self-signed leaf for key, PEM-encoded: enough of a
// certificate for everything the recovery checks.
func testChain(t *testing.T, key crypto.PrivateKey, serialHex string, domains []string) []byte {
	t.Helper()
	serial, ok := new(big.Int).SetString(serialHex, 16)
	if !ok {
		t.Fatalf("bad serial %q", serialHex)
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: domains[0]},
		DNSNames:     domains,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	signer := key.(crypto.Signer)
	der, err := x509.CreateCertificate(rand.Reader, template, template, signer.Public(), signer)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}
