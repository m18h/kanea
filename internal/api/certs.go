package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// PathCerts is the certificate surface (PRD §16.1).
//
// The CA certificate, the list of what the node holds, and the request to
// renew (v1.116). There is no route that returns a private key, for the same
// reason §16.3 gives no tool a secrets `get`: the safe design is not one that
// guards the verb, it is one where the verb does not exist.
const PathCerts = "/v1/certs"

// CertificateAuthority hands out this node's self-signed CA certificate, so an
// operator can install it once and have every service on the node be trusted
// (PRD §7.3).
//
// Defined here rather than imported so this package does not depend on
// internal/certsource. There is deliberately no method that returns the key.
type CertificateAuthority interface {
	CACertificate(ctx context.Context) ([]byte, error)
}

// errNoCA is the answer when nothing on this node uses a self-signed
// certificate, so no CA has ever been generated.
//
// A 404 rather than a 503: the resource genuinely does not exist, and the
// message says what would bring it into being.
var errNoCA = errors.New(
	"no service on this node uses tls { mode = \"self-signed\" }, so no CA has been generated")

// handleCACertificate serves the CA certificate an operator installs on their
// devices.
//
// Authenticated like every other route (constraint #7) but not admin-only: this
// certificate is presented in every handshake to every client that trusts it.
// It is public by construction, and treating it as privileged would only make
// the one workflow it exists for harder than it is.
func (s *Server) handleCACertificate(w http.ResponseWriter, r *http.Request) {
	if s.ca == nil {
		writeError(w, http.StatusNotFound, errNoCA)
		return
	}
	pem, err := s.ca.CACertificate(r.Context())
	if err != nil {
		// Any failure to produce one reads the same to a caller: there is no
		// CA to install. The detail is in the daemon's log.
		writeError(w, http.StatusNotFound, errNoCA)
		return
	}
	w.Header().Set("Content-Type", "application/x-pem-file")
	w.Header().Set("Content-Disposition", `attachment; filename="kanea-ca.crt"`)
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(pem); err != nil {
		// The response is already committed; there is nowhere left to report.
		_ = err
	}
}

// Certificate status values (PRD §7.3, v1.116).
//
// A row that holds a certificate is one of the first three whatever its last
// attempt did: a renewal that failed leaves a certificate that still works,
// and calling that row "failed" would send an operator looking for an outage
// that is not happening. The error rides beside it in LastError.
const (
	CertStatusValid      = "valid"
	CertStatusRenewalDue = "renewal_due"
	CertStatusExpired    = "expired"
	// CertStatusFailed is a request that holds nothing: never issued, or no
	// source on this node can serve it.
	CertStatusFailed = "failed"
)

// CertificateInfo is one certificate the node is asked to hold.
//
// Its own type, with no field for a key and no embedding of the stored
// record: the list route cannot leak a private key by a struct somebody
// widened elsewhere. Every time is a pointer because absent and zero are
// different answers here: a request that never produced a certificate has no
// expiry, and "0001-01-01" is not one.
type CertificateInfo struct {
	// Names are the names it covers, primary first. The primary is the name
	// a renewal is asked for by.
	Names []string `json:"names"`
	// Source is the mode that owns it: acme, self-signed or provided.
	Source string `json:"source"`
	// Services are the "project/service" claims it serves; "kanead/api" is
	// the dashboard listener.
	Services []string `json:"services,omitempty"`
	Status   string   `json:"status"`
	// IssuerName is the issuer the leaf itself names: what a browser shows.
	IssuerName string `json:"issuer_name,omitempty"`
	// Issuer is the ACME directory the record says it came from. Empty for
	// the other sources and for a certificate older than v1.116.
	Issuer      string     `json:"issuer,omitempty"`
	NotBefore   *time.Time `json:"not_before,omitempty"`
	NotAfter    *time.Time `json:"not_after,omitempty"`
	RenewAfter  *time.Time `json:"renew_after,omitempty"`
	IssuedAt    *time.Time `json:"issued_at,omitempty"`
	LastError   string     `json:"last_error,omitempty"`
	LastAttempt *time.Time `json:"last_attempt,omitempty"`
	NextAttempt *time.Time `json:"next_attempt,omitempty"`
}

// CertificatesResponse is GET /v1/certs.
type CertificatesResponse struct {
	Certificates []CertificateInfo `json:"certificates"`
}

// RenewCertificatesRequest is POST /v1/certs/renew: the primary names to
// reissue, or all of them. Exactly one of the two.
type RenewCertificatesRequest struct {
	Names []string `json:"names,omitempty"`
	All   bool     `json:"all,omitempty"`
}

// RenewRefusal is one certificate a renewal was not queued for, and why.
type RenewRefusal struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// RenewCertificatesResponse says what was queued. Queued is not issued: the
// certificate loop does the work, and GET /v1/certs is where the result shows.
type RenewCertificatesResponse struct {
	Accepted []string       `json:"accepted"`
	Refused  []RenewRefusal `json:"refused,omitempty"`
}

// CertificateManager is the slice of the certificate subsystem the API needs
// (PRD §7.3, v1.116). Nil answers 503, like every optional daemon dependency.
//
// Renew queues and returns; it never issues. The loop that owns issuance is
// the only thing that talks to a CA, so a request cannot race a scheduled
// pass into a second order for the same names.
type CertificateManager interface {
	Certificates() []CertificateInfo
	Renew(names []string, all bool) (RenewCertificatesResponse, error)
}

// ErrUnknownCertificate marks a renewal that named something this node holds
// no certificate request for. ErrNothingToRenew marks one where every named
// certificate was refused, so nothing was queued.
var (
	ErrUnknownCertificate = errors.New("no such certificate")
	ErrNothingToRenew     = errors.New("nothing to renew")
)

var errNoCertificates = errors.New("api: this daemon has no certificate subsystem wired")

// maxRenewNames bounds one renewal request. A node holds tens of
// certificates; a request naming thousands is not a renewal.
const maxRenewNames = 256

// handleListCertificates reports every certificate the node is asked to hold.
//
// An ordinary authenticated read: the names are the routes a viewer can
// already list, and an expiry date is in every handshake.
func (s *Server) handleListCertificates(w http.ResponseWriter, _ *http.Request) {
	if s.certs == nil {
		writeError(w, http.StatusServiceUnavailable, errNoCertificates)
		return
	}
	rows := s.certs.Certificates()
	if rows == nil {
		rows = []CertificateInfo{}
	}
	writeJSON(w, http.StatusOK, CertificatesResponse{Certificates: rows})
}

// handleRenewCertificates queues a reissue.
//
// 202, not 200: nothing has been issued when this returns. An ACME renewal
// spends the CA's duplicate-certificate allowance, which is why this is a
// mutation (admin, CSRF, audited) although it writes nothing itself.
func (s *Server) handleRenewCertificates(w http.ResponseWriter, r *http.Request) {
	if s.certs == nil {
		writeError(w, http.StatusServiceUnavailable, errNoCertificates)
		return
	}
	var req RenewCertificatesRequest
	if err := decodeBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if req.All == (len(req.Names) > 0) {
		writeError(w, http.StatusBadRequest,
			errors.New("name the certificates to renew, or set all; exactly one of the two"))
		return
	}
	if len(req.Names) > maxRenewNames {
		writeError(w, http.StatusBadRequest,
			fmt.Errorf("%d names in one renewal; the limit is %d", len(req.Names), maxRenewNames))
		return
	}
	auditTarget(r, renewTarget(req))

	resp, err := s.certs.Renew(req.Names, req.All)
	switch {
	case errors.Is(err, ErrUnknownCertificate):
		writeError(w, http.StatusNotFound, err)
		return
	case errors.Is(err, ErrNothingToRenew):
		writeError(w, http.StatusConflict, err)
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusAccepted, resp)
}

// renewTarget is the audit entry's target: what was asked for, kept short.
// The names are a caller's, so the entry carries a few of them and a count
// rather than however many were sent.
func renewTarget(req RenewCertificatesRequest) string {
	if req.All {
		return "all"
	}
	const shown = 3
	if len(req.Names) <= shown {
		return strings.Join(req.Names, ", ")
	}
	return fmt.Sprintf("%s (+%d more)", strings.Join(req.Names[:shown], ", "), len(req.Names)-shown)
}
