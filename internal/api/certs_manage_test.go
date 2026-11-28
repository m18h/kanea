package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/m18h/kanea/internal/api"
	"github.com/m18h/kanea/internal/auth"
)

// fakeCertificates stands in for the daemon's certificate subsystem.
type fakeCertificates struct {
	rows []api.CertificateInfo
	err  error
	// renewed records every call that reached the subsystem.
	renewed []api.RenewCertificatesRequest
}

func (f *fakeCertificates) Certificates() []api.CertificateInfo { return f.rows }

func (f *fakeCertificates) Renew(names []string, all bool) (api.RenewCertificatesResponse, error) {
	f.renewed = append(f.renewed, api.RenewCertificatesRequest{Names: names, All: all})
	if f.err != nil {
		return api.RenewCertificatesResponse{}, f.err
	}
	return api.RenewCertificatesResponse{Accepted: names}, nil
}

func withCertificates(f *fakeCertificates) func(*api.ServerConfig) {
	return func(cfg *api.ServerConfig) { cfg.Certs = f }
}

func TestCertsIs503WithoutASubsystem(t *testing.T) {
	h := newHarness(t)
	if status, _ := h.raw(t, http.MethodGet, api.PathCerts); status != http.StatusServiceUnavailable {
		t.Errorf("list = %d, want 503", status)
	}
	if status, _ := h.raw(t, http.MethodPost, api.PathCerts+"/renew"); status != http.StatusServiceUnavailable {
		t.Errorf("renew = %d, want 503", status)
	}
}

// A viewer may look and may not ask: the names are routes a viewer can
// already list, while a renewal spends a CA's allowance.
func TestCertsListIsAReadAndRenewIsAdminOnly(t *testing.T) {
	expires := time.Date(2027, 2, 20, 0, 0, 0, 0, time.UTC)
	fake := &fakeCertificates{rows: []api.CertificateInfo{{
		Names: []string{"web.shop.example.com"}, Source: "acme",
		Status: api.CertStatusValid, NotAfter: &expires,
	}}}
	h := newAuthHarness(t, withCertificates(fake))
	viewer := "Bearer " + h.token(t, auth.RoleViewer)

	req := h.request(t, http.MethodGet, api.PathCerts, nil)
	req.Header.Set("Authorization", viewer)
	resp, body := h.do(t, req)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list as viewer = %d: %s", resp.StatusCode, body)
	}
	var list api.CertificatesResponse
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(list.Certificates) != 1 || list.Certificates[0].NotAfter == nil ||
		!list.Certificates[0].NotAfter.Equal(expires) {
		t.Errorf("list = %+v, want the subsystem's row with its expiry", list.Certificates)
	}

	req = h.request(t, http.MethodPost, api.PathCerts+"/renew", api.RenewCertificatesRequest{All: true})
	req.Header.Set("Authorization", viewer)
	resp, body = h.do(t, req)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("renew as viewer = %d, want 403: %s", resp.StatusCode, body)
	}
	if len(fake.renewed) != 0 {
		t.Errorf("a viewer's request reached the subsystem: %+v", fake.renewed)
	}
}

// 202, because nothing has been issued when the route answers; and the
// subsystem's two refusals keep their own status so a caller can tell a typo
// from a certificate that cannot be renewed.
func TestCertsRenewStatuses(t *testing.T) {
	tests := []struct {
		name string
		req  api.RenewCertificatesRequest
		err  error
		want int
		// reaches is whether the request gets as far as the subsystem.
		reaches bool
	}{
		{name: "named", req: api.RenewCertificatesRequest{Names: []string{"web.example.com"}}, want: http.StatusAccepted, reaches: true},
		{name: "all", req: api.RenewCertificatesRequest{All: true}, want: http.StatusAccepted, reaches: true},
		{name: "neither names nor all", req: api.RenewCertificatesRequest{}, want: http.StatusBadRequest},
		{
			name: "both names and all",
			req:  api.RenewCertificatesRequest{Names: []string{"web.example.com"}, All: true},
			want: http.StatusBadRequest,
		},
		{
			name: "unknown certificate", req: api.RenewCertificatesRequest{Names: []string{"nope.example.com"}},
			err: fmt.Errorf("%w: nope.example.com", api.ErrUnknownCertificate), want: http.StatusNotFound, reaches: true,
		},
		{
			name: "nothing renewable", req: api.RenewCertificatesRequest{All: true},
			err: fmt.Errorf("%w: provided", api.ErrNothingToRenew), want: http.StatusConflict, reaches: true,
		},
	}
	// One server for every case: an auth harness hashes two passwords, which
	// under the race detector is seconds a status table does not need six of.
	fake := &fakeCertificates{}
	h := newAuthHarness(t, withCertificates(fake))
	admin := "Bearer " + h.token(t, auth.RoleAdmin)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake.err, fake.renewed = tc.err, nil

			req := h.request(t, http.MethodPost, api.PathCerts+"/renew", tc.req)
			req.Header.Set("Authorization", admin)
			resp, body := h.do(t, req)
			if resp.StatusCode != tc.want {
				t.Fatalf("renew = %d, want %d: %s", resp.StatusCode, tc.want, body)
			}
			if (len(fake.renewed) == 1) != tc.reaches {
				t.Fatalf("calls = %+v, want reaches = %v", fake.renewed, tc.reaches)
			}
			if tc.reaches && (fake.renewed[0].All != tc.req.All || !slices.Equal(fake.renewed[0].Names, tc.req.Names)) {
				t.Errorf("the subsystem was asked for %+v, want %+v", fake.renewed[0], tc.req)
			}
		})
	}
}
