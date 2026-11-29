package acme

import (
	"context"
	"crypto"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	legoacme "github.com/go-acme/lego/v4/acme"
	"github.com/go-acme/lego/v4/certcrypto"
)

// This file recovers a certificate the CA issued and then could not serve
// (PRD v1.117, §7.3).
//
// Let's Encrypt can finalize an order, name the certificate's URL, and answer
// 404 at that URL for a moment: the download reaches a replica the certificate
// has not reached yet (letsencrypt/boulder#6549). lego returns that first 404
// as the order's failure (go-acme/lego#3254) and nothing in it retries. The
// certificate exists and has been counted against the limit of five identical
// certificates a week, so the fix is to fetch it, never to order another.

// certificateKeyType is the key every issued certificate gets. One constant,
// because the key is generated here and lego is configured with the same type
// for anything it still generates itself.
const certificateKeyType = certcrypto.EC256

// lostDownloadURL reports the URL an issuance failed to download from: a 404,
// from the CA, on the configured directory's own host.
//
// The host is compared because the URL is fetched again with a request the
// account key signs, and the only place such a request belongs is the CA this
// manager was configured with.
func lostDownloadURL(err error, directory string) (string, bool) {
	var problem *legoacme.ProblemDetails
	if !errors.As(err, &problem) || problem.HTTPStatus != http.StatusNotFound || problem.URL == "" {
		return "", false
	}
	at, atErr := url.Parse(problem.URL)
	dir, dirErr := url.Parse(directory)
	if atErr != nil || dirErr != nil || at.Scheme != dir.Scheme || at.Host != dir.Host {
		return "", false
	}
	return problem.URL, true
}

// recoverDownload fetches certURL again after each delay, for as long as the
// answer is still a 404, and returns the chain once it is the certificate
// that was asked for.
//
// Only a 404 is retried. Any other answer is a different failure, and a body
// that is not the expected certificate will not become it by asking again.
func recoverDownload(
	ctx context.Context, fetch func(string) ([]byte, error),
	certURL string, key crypto.PrivateKey, domains []string, delays []time.Duration,
) ([]byte, error) {
	last := errors.New("no retry was allowed")
	for _, delay := range delays {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
		chain, err := fetch(certURL)
		if err != nil {
			var problem *legoacme.ProblemDetails
			if !errors.As(err, &problem) || problem.HTTPStatus != http.StatusNotFound {
				return nil, err
			}
			last = err
			continue
		}
		if err := checkRecovered(chain, certURL, key, domains); err != nil {
			return nil, err
		}
		return chain, nil
	}
	return nil, fmt.Errorf("still not found after %d retries: %w", len(delays), last)
}

// checkRecovered refuses anything but the default chain of the certificate
// this order asked for.
//
// A lost download hands back a URL, not an order, so what the URL serves is
// checked rather than trusted: the leaf carries the key generated for this
// order, it names every requested domain, and the URL ends in the leaf's own
// serial number. That last check is how Boulder names a certificate's default
// chain (`/acme/cert/<serial>`, alternates at `/acme/cert/<serial>/<n>`). An
// alternate link can 404 the same way, and retrying one would store a chain
// the CA did not offer as its default. A CA that names its certificates some
// other way fails the check and keeps the behaviour it had: the order fails.
func checkRecovered(chain []byte, certURL string, key crypto.PrivateKey, domains []string) error {
	leaf, err := leafOf(chain)
	if err != nil {
		return err
	}

	signer, ok := key.(crypto.Signer)
	if !ok {
		return errors.New("the certificate key cannot sign")
	}
	leafKey, ok := leaf.PublicKey.(interface{ Equal(crypto.PublicKey) bool })
	if !ok || !leafKey.Equal(signer.Public()) {
		return errors.New("the downloaded certificate is for a different key")
	}

	for _, domain := range domains {
		named := false
		for _, name := range leaf.DNSNames {
			if strings.EqualFold(name, domain) {
				named = true
				break
			}
		}
		if !named {
			return fmt.Errorf("the downloaded certificate does not name %s", domain)
		}
	}

	at, err := url.Parse(certURL)
	if err != nil {
		return fmt.Errorf("certificate URL: %w", err)
	}
	serial, ok := new(big.Int).SetString(path.Base(at.Path), 16)
	if !ok || serial.Cmp(leaf.SerialNumber) != 0 {
		return errors.New("the URL does not name the downloaded certificate's default chain")
	}
	return nil
}
