package api

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/m18h/kanea/internal/auth"
	"github.com/m18h/kanea/internal/backup"
	"github.com/m18h/kanea/internal/gitops"
	"github.com/m18h/kanea/internal/imagegc"
	"github.com/m18h/kanea/internal/jobspec"
	"github.com/m18h/kanea/internal/notify"
	"github.com/m18h/kanea/internal/reconciler"
	"github.com/m18h/kanea/internal/secrets"
	"github.com/m18h/kanea/internal/secretsource"
	"github.com/m18h/kanea/internal/settings"
)

// Client talks to a running kanead: over its unix socket, or (since v1.82)
// over a node's network listener with a bearer token. NewClientFor in remote.go
// builds the second kind; everything below is transport-agnostic.
type Client struct {
	http *http.Client
	// socket is the unix socket path, and is empty on a remote client. It is
	// what dialError reads to decide which remedies make sense.
	socket string
	// base is the origin every request URL is built on: the dummy authority the
	// unix transport ignores, or the node's real one.
	base string
}

// localBase is the authority a unix-socket request carries. The transport
// dials the socket and ignores it, but net/http still needs a well-formed URL.
const localBase = "http://kanead"

// NewClient builds a client for the given socket path.
func NewClient(socket string) *Client {
	if socket == "" {
		socket = DefaultSocket
	}
	return &Client{
		socket: socket,
		base:   localBase,
		http: &http.Client{
			Timeout: clientTimeout,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", socket)
				},
			},
		},
	}
}

// Socket reports the path this client talks to, for error messages. Empty on a
// remote client, which has no socket to name.
func (c *Client) Socket() string {
	if c.socket == "" {
		return ""
	}
	return trimSocketPrefix(c.socket)
}

// Target is what this client talks to, for display: the socket path locally,
// the origin remotely.
func (c *Client) Target() string {
	if c.socket == "" {
		return c.base
	}
	return c.Socket()
}

// Remote reports whether this client crosses a network.
func (c *Client) Remote() bool { return c.socket == "" }

// url is the absolute URL for a route.
func (c *Client) url(path string) string {
	if c.base == "" {
		return localBase + path // a zero-value Client, as some tests build
	}
	return c.base + path
}

// wsURL is url with the scheme swapped for its websocket twin.
func (c *Client) wsURL(path string) string {
	base := c.url("")
	if rest, ok := strings.CutPrefix(base, "https"); ok {
		return "wss" + rest + path
	}
	rest, _ := strings.CutPrefix(base, "http")
	return "ws" + rest + path
}

// Health checks that kanead is up. The CLI calls it first so a stopped daemon
// produces "is kanead running?" rather than a bare dial error.
func (c *Client) Health(ctx context.Context) (Health, error) {
	var out Health
	err := c.do(ctx, http.MethodGet, PathHealth, nil, &out)
	return out, err
}

// Functions lists wasm functions (v1.39).
func (c *Client) Functions(ctx context.Context) (FunctionsResponse, error) {
	var out FunctionsResponse
	err := c.do(ctx, http.MethodGet, PathFunctions, nil, &out)
	return out, err
}

// Volumes lists storage resources with the mounts that use them.
func (c *Client) Volumes(ctx context.Context) (VolumesResponse, error) {
	var out VolumesResponse
	err := c.do(ctx, http.MethodGet, PathVolumes, nil, &out)
	return out, err
}

// Images lists the node's containerd images with the collector's in-use
// verdict (PRD v1.111).
func (c *Client) Images(ctx context.Context) (ImagesResponse, error) {
	var out ImagesResponse
	err := c.do(ctx, http.MethodGet, PathImages, nil, &out)
	return out, err
}

// ImagesClean runs one image GC sweep now (PRD v1.111).
func (c *Client) ImagesClean(ctx context.Context) (imagegc.Summary, error) {
	var out imagegc.Summary
	err := c.do(ctx, http.MethodPost, PathImagesGC, nil, &out)
	return out, err
}

// Services lists the declared services.
func (c *Client) Services(ctx context.Context) ([]reconciler.Desired, error) {
	views, err := c.ServiceViews(ctx)
	if err != nil {
		return nil, err
	}
	services := make([]reconciler.Desired, len(views))
	for i, view := range views {
		services[i] = view.Desired
	}
	return services, nil
}

// ServiceViews lists the declared services with the fields the API computes at
// projection time, which is how a caller reaches SpecHash: Services unwraps to
// Desired and drops it, and a client that needs the planner's own staleness
// rule must never recompute the hash from its own copy of the record.
func (c *Client) ServiceViews(ctx context.Context) ([]ServiceView, error) {
	var out ServicesResponse
	if err := c.do(ctx, http.MethodGet, PathServices, nil, &out); err != nil {
		return nil, err
	}
	return out.Services, nil
}

// Apply declares services. Services not named are left alone.
func (c *Client) Apply(
	ctx context.Context, services []reconciler.Desired, pipelines []gitops.Config,
) (ApplyResponse, error) {
	return c.ApplyScoped(ctx, ApplyRequest{Services: services, Pipelines: pipelines})
}

// ApplyScoped is Apply with the whole request, for the callers that need the
// prune scope. Apply stays the shape every existing caller uses, so the
// additive default is what you get unless you go out of your way.
func (c *Client) ApplyScoped(ctx context.Context, req ApplyRequest) (ApplyResponse, error) {
	var out ApplyResponse
	err := c.do(ctx, http.MethodPut, PathServices, req, &out)
	return out, err
}

// Runs lists pipeline runs, newest first. Empty project or service means all.
func (c *Client) Runs(ctx context.Context, project, service string, limit int) ([]gitops.Run, error) {
	q := url.Values{}
	if project != "" {
		q.Set("project", project)
	}
	if service != "" {
		q.Set("service", service)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	path := PathPipelines
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var out RunsResponse
	err := c.do(ctx, http.MethodGet, path, nil, &out)
	return out.Runs, err
}

// Run returns one pipeline run.
func (c *Client) Run(ctx context.Context, project, service, id string) (gitops.Run, error) {
	var out gitops.Run
	path := fmt.Sprintf("%s/%s/%s/%s", PathPipelines,
		url.PathEscape(project), url.PathEscape(service), url.PathEscape(id))
	err := c.do(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

// Build queues a build and returns the queued run.
func (c *Client) Build(ctx context.Context, project, service string, deploy bool) (gitops.Run, error) {
	var out gitops.Run
	path := fmt.Sprintf("%s/%s/%s/build", PathPipelines,
		url.PathEscape(project), url.PathEscape(service))
	err := c.do(ctx, http.MethodPost, path, BuildRequest{Deploy: deploy}, &out)
	return out, err
}

// Sync fetches a project's git source and applies what it finds.
func (c *Client) Sync(ctx context.Context, project string) (SyncResponse, error) {
	var out SyncResponse
	path := fmt.Sprintf("%s/%s/sync", PathProjects, url.PathEscape(project))
	err := c.do(ctx, http.MethodPost, path, nil, &out)
	return out, err
}

// BuildLogs streams a run's log to w, following it while the run is going.
//
// Streamed rather than fetched whole: a build log is written as it happens and
// the reason to watch one is to see it happen.
func (c *Client) BuildLogs(
	ctx context.Context, project, service, id string, follow bool, w io.Writer,
) (err error) {
	path := fmt.Sprintf("%s/%s/%s/%s/logs", PathPipelines,
		url.PathEscape(project), url.PathEscape(service), url.PathEscape(id))
	if follow {
		path += "?follow=true"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url(path), nil)
	if err != nil {
		return err
	}
	// Following has no deadline, like alloc logs: a build takes minutes and the
	// client streams until the run ends or the user stops it.
	client := c.http
	if follow {
		clone := *c.http
		clone.Timeout = 0
		client = &clone
	}

	resp, err := client.Do(req)
	if err != nil {
		return c.dialError(err)
	}
	defer func() { err = errors.Join(err, resp.Body.Close()) }()

	if resp.StatusCode != http.StatusOK {
		return decodeError(resp)
	}
	if _, cerr := io.Copy(w, resp.Body); cerr != nil {
		if ctx.Err() != nil {
			return nil // the user stopped following; not an error
		}
		return cerr
	}
	return nil
}

// DeleteService removes a service and, in turn, its allocs.
func (c *Client) DeleteService(ctx context.Context, project, service string) (ApplyResponse, error) {
	var out ApplyResponse
	path := fmt.Sprintf("%s/%s/%s", PathServices, url.PathEscape(project), url.PathEscape(service))
	err := c.do(ctx, http.MethodDelete, path, nil, &out)
	return out, err
}

// DeleteProject deletes every service in a project and the project's own
// pipeline/notification config, in one batch (PRD v1.104). Volume data,
// secrets and log files survive.
func (c *Client) DeleteProject(ctx context.Context, project string) (DeleteProjectResponse, error) {
	var out DeleteProjectResponse
	path := fmt.Sprintf("%s/%s", PathProjects, url.PathEscape(project))
	err := c.do(ctx, http.MethodDelete, path, nil, &out)
	return out, err
}

// Scale sets a service's replica count.
func (c *Client) Scale(ctx context.Context, project, service string, count int) (ApplyResponse, error) {
	var out ApplyResponse
	path := fmt.Sprintf("%s/%s/%s/scale", PathServices,
		url.PathEscape(project), url.PathEscape(service))
	err := c.do(ctx, http.MethodPost, path, ScaleRequest{Count: count}, &out)
	return out, err
}

// Restart requests a rolling restart. The server bumps the service's
// generation (which is SpecHash material) so the reconciler rolls its
// allocs through the update policy: a restart is a spec change, not a second
// path to the runtime.
func (c *Client) Restart(ctx context.Context, project, service string) (ApplyResponse, error) {
	var out ApplyResponse
	path := fmt.Sprintf("%s/%s/%s/restart", PathServices,
		url.PathEscape(project), url.PathEscape(service))
	err := c.do(ctx, http.MethodPost, path, nil, &out)
	return out, err
}

// Allocs lists alloc records, optionally filtered.
func (c *Client) Allocs(ctx context.Context, project, service string) ([]reconciler.AllocRecord, error) {
	q := url.Values{}
	if project != "" {
		q.Set("project", project)
	}
	if service != "" {
		q.Set("service", service)
	}
	path := PathAllocs
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var out AllocsResponse
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out.Allocs, nil
}

// Stats fetches one service's point-in-time sample, including the edge's
// labelled totals (§9.1.1).
func (c *Client) Stats(ctx context.Context, project, service string) (StatsSample, error) {
	q := url.Values{}
	q.Set("project", project)
	q.Set("service", service)
	var out StatsSample
	err := c.do(ctx, http.MethodGet, PathStats+"?"+q.Encode(), nil, &out)
	return out, err
}

// Events fetches the notification feed (§11), newest first. The server
// filters by project; a service cut is the caller's to make.
func (c *Client) Events(ctx context.Context, project string, limit int) ([]notify.Event, error) {
	q := url.Values{}
	if project != "" {
		q.Set("project", project)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	path := PathEvents
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var out EventsResponse
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out.Events, nil
}

// Logs streams alloc logs to w until the stream ends or the context is
// cancelled. With Follow set it does not return on its own.
func (c *Client) Logs(ctx context.Context, opts LogOptions, w io.Writer) (err error) {
	q := url.Values{}
	if opts.Project != "" {
		q.Set("project", opts.Project)
	}
	if opts.Service != "" {
		q.Set("service", opts.Service)
	}
	if opts.AllocID != "" {
		q.Set("alloc", opts.AllocID)
	}
	if opts.Follow {
		q.Set("follow", "true")
	}
	if opts.Tail > 0 {
		q.Set("tail", strconv.Itoa(opts.Tail))
	}
	if opts.Container != "" {
		q.Set("container", opts.Container)
	}
	if opts.Previous {
		q.Set("previous", "true")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url(PathLogs)+"?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	// Following has no deadline: the client streams until the user stops it.
	client := c.http
	if opts.Follow {
		clone := *c.http
		clone.Timeout = 0
		client = &clone
	}

	resp, err := client.Do(req)
	if err != nil {
		return c.dialError(err)
	}
	defer func() { err = errors.Join(err, resp.Body.Close()) }()

	if resp.StatusCode != http.StatusOK {
		return decodeError(resp)
	}
	if _, cerr := io.Copy(w, resp.Body); cerr != nil {
		if ctx.Err() != nil {
			return nil // the user stopped following; not an error
		}
		return cerr
	}
	return nil
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) (err error) {
	var reader io.Reader
	if body != nil {
		encoded, merr := json.Marshal(body)
		if merr != nil {
			return merr
		}
		reader = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.url(path), reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return c.dialError(err)
	}
	defer func() { err = errors.Join(err, resp.Body.Close()) }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return decodeError(resp)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(out)
}

// dialError turns a connection failure into the question the user actually
// needs answered: "is kanead running?" rather than a bare ENOENT on a socket
// path most people have never seen, and for EACCES, the remedy rather than
// the errno, because "permission denied" on a 0600 socket is working as
// designed and the caller needs to know which door is theirs (§13.1, v1.48).
func (c *Client) dialError(err error) error {
	if c.Remote() {
		return c.remoteDialError(err)
	}
	if errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("permission denied on %s; run with sudo, or join the %s group "+
			"(sudo usermod -aG %s $USER, then log in again): %w",
			c.Socket(), SocketGroup, SocketGroup, err)
	}
	var netErr *net.OpError
	if errors.As(err, &netErr) {
		return fmt.Errorf("cannot reach kanead at %s (is it running? try `kanea agent`): %w",
			c.Socket(), err)
	}
	return err
}

// remoteDialError answers the questions a remote endpoint actually raises.
//
// The socket's remedies are nonsense here: there is no group to join, and
// `kanea agent` would start a daemon on the wrong machine. The two certificate
// branches are the point: a node serves a self-signed or node-CA certificate by
// default, so "certificate signed by unknown authority" is where a first remote
// run stops, and without naming --ca-cert the message gives no way forward.
func (c *Client) remoteDialError(err error) error {
	var unknownCA x509.UnknownAuthorityError
	if errors.As(err, &unknownCA) {
		return fmt.Errorf("%s presented a certificate from an unknown authority; pass the node's "+
			"CA with --ca-cert or KANEA_CA_CERT (`kanea ca show` prints it): %w", c.base, err)
	}
	var wrongName x509.HostnameError
	if errors.As(err, &wrongName) {
		return fmt.Errorf("%s presented a certificate that does not name it; use the address the "+
			"node's certificate was issued for: %w", c.base, err)
	}
	return fmt.Errorf("cannot reach kanead at %s: %w", c.base, err)
}

func decodeError(resp *http.Response) error {
	var body Error
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err == nil && body.Error != "" {
		return &StatusError{Status: resp.StatusCode, Message: body.Error}
	}
	return &StatusError{Status: resp.StatusCode, Message: resp.Status}
}

// StatusError is a refusal from the daemon, with the status it came with.
//
// The status is carried rather than folded into the message because callers act
// on it: a queued build refused with 429 is worth retrying in a moment, and the
// same refusal at 409 (no build block, no git source) never will be. Without
// the code the two are one indistinguishable string.
type StatusError struct {
	Status  int
	Message string
}

func (e *StatusError) Error() string { return "kanead: " + e.Message }

// Retryable reports whether trying the same call again could succeed.
func (e *StatusError) Retryable() bool {
	return e.Status == http.StatusTooManyRequests ||
		e.Status == http.StatusServiceUnavailable ||
		e.Status >= http.StatusInternalServerError
}

// ListSecrets returns metadata for the secrets that exist.
//
// Metadata only: there is no client method to read a value, because there is
// no server route to read one (PRD §13.3).
func (c *Client) ListSecrets(ctx context.Context, prefix string) ([]secrets.Info, error) {
	path := PathSecrets
	if prefix != "" {
		path += "?prefix=" + url.QueryEscape(prefix)
	}
	var resp SecretsResponse
	if err := c.do(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	return resp.Secrets, nil
}

// SecretProviders returns external-provider sync status (PRD §5.2.13):
// metadata only, like everything on this surface.
func (c *Client) SecretProviders(ctx context.Context) ([]secretsource.ProviderStatus, error) {
	var resp SecretProvidersResponse
	if err := c.do(ctx, http.MethodGet, PathSecrets+"/providers", nil, &resp); err != nil {
		return nil, err
	}
	return resp.Providers, nil
}

// PutSecret creates or replaces a secret.
func (c *Client) PutSecret(ctx context.Context, secretPath string, value []byte) error {
	clean, err := secrets.CleanPath(secretPath)
	if err != nil {
		return err
	}
	return c.do(ctx, http.MethodPut, PathSecrets+"/"+clean,
		SecretRequest{Value: string(value)}, nil)
}

// DeleteSecret removes a secret.
func (c *Client) DeleteSecret(ctx context.Context, secretPath string) error {
	clean, err := secrets.CleanPath(secretPath)
	if err != nil {
		return err
	}
	return c.do(ctx, http.MethodDelete, PathSecrets+"/"+clean, nil, nil)
}

// Settings reads the node settings view (v1.46).
func (c *Client) Settings(ctx context.Context) (SettingsResponse, error) {
	var resp SettingsResponse
	err := c.do(ctx, http.MethodGet, PathSettings, nil, &resp)
	return resp, err
}

// PutBackupSettings replaces the backup destination.
func (c *Client) PutBackupSettings(ctx context.Context, rec settings.BackupSettings) (BackupSettingsView, error) {
	var view BackupSettingsView
	err := c.do(ctx, http.MethodPut, PathSettings+"/backup", rec, &view)
	return view, err
}

// ResetBackupSettings deletes the record, reverting to the node's kanea.hcl.
func (c *Client) ResetBackupSettings(ctx context.Context) (BackupSettingsView, error) {
	var view BackupSettingsView
	err := c.do(ctx, http.MethodDelete, PathSettings+"/backup", nil, &view)
	return view, err
}

// PutNotificationSettings replaces the node-level channels.
func (c *Client) PutNotificationSettings(ctx context.Context, rec settings.NotificationSettings) (NotificationSettingsView, error) {
	var view NotificationSettingsView
	err := c.do(ctx, http.MethodPut, PathSettings+"/notifications", rec, &view)
	return view, err
}

// ResetNotificationSettings removes the node-level channels.
func (c *Client) ResetNotificationSettings(ctx context.Context) (NotificationSettingsView, error) {
	var view NotificationSettingsView
	err := c.do(ctx, http.MethodDelete, PathSettings+"/notifications", nil, &view)
	return view, err
}

// ProjectNotifications reads one project's channel config.
func (c *Client) ProjectNotifications(ctx context.Context, project string) (ProjectNotificationsView, error) {
	var view ProjectNotificationsView
	err := c.do(ctx, http.MethodGet, PathProjects+"/"+url.PathEscape(project)+"/notifications", nil, &view)
	return view, err
}

// PutProjectNotifications replaces one project's channel config.
func (c *Client) PutProjectNotifications(
	ctx context.Context, project string, n *jobspec.Notifications,
) (ProjectNotificationsView, error) {
	var view ProjectNotificationsView
	err := c.do(ctx, http.MethodPut, PathProjects+"/"+url.PathEscape(project)+"/notifications",
		map[string]any{"notifications": n}, &view)
	return view, err
}

// Users lists accounts, without password hashes.
func (c *Client) Users(ctx context.Context) ([]auth.User, error) {
	var resp UsersResponse
	if err := c.do(ctx, http.MethodGet, PathUsers, nil, &resp); err != nil {
		return nil, err
	}
	return resp.Users, nil
}

// PutUser creates or replaces an account.
func (c *Client) PutUser(ctx context.Context, name, password string, role auth.Role) error {
	return c.do(ctx, http.MethodPut, PathUsers+"/"+url.PathEscape(name),
		UserRequest{Password: password, Role: role}, nil)
}

// DeleteUser removes an account.
func (c *Client) DeleteUser(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodDelete, PathUsers+"/"+url.PathEscape(name), nil, nil)
}

// RevokeUserSessions ends every session the subject holds (K-13), reporting
// how many there were.
func (c *Client) RevokeUserSessions(ctx context.Context, name string) (int, error) {
	var resp struct {
		Revoked int `json:"revoked"`
	}
	err := c.do(ctx, http.MethodDelete,
		PathUsers+"/"+url.PathEscape(name)+"/sessions", nil, &resp)
	return resp.Revoked, err
}

// Tokens lists tokens, without their hashes.
func (c *Client) Tokens(ctx context.Context) ([]auth.Token, error) {
	var resp TokensResponse
	if err := c.do(ctx, http.MethodGet, PathTokens, nil, &resp); err != nil {
		return nil, err
	}
	return resp.Tokens, nil
}

// CreateToken mints a token and returns it with its one-time secret.
func (c *Client) CreateToken(ctx context.Context, name string, role auth.Role, expiresIn string) (TokenResponse, error) {
	var resp TokenResponse
	err := c.do(ctx, http.MethodPost, PathTokens,
		TokenRequest{Name: name, Role: role, ExpiresIn: expiresIn}, &resp)
	return resp, err
}

// RevokeToken deletes a token by id.
func (c *Client) RevokeToken(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, PathTokens+"/"+url.PathEscape(id), nil, nil)
}

// Backups lists archives and reports replication health.
func (c *Client) Backups(ctx context.Context) (BackupsResponse, error) {
	var out BackupsResponse
	err := c.do(ctx, http.MethodGet, PathBackups, nil, &out)
	return out, err
}

// CreateBackup takes an on-demand archive.
func (c *Client) CreateBackup(ctx context.Context, reason string) (backup.Manifest, error) {
	var out backup.Manifest
	err := c.do(ctx, http.MethodPost, PathBackups, BackupRequest{Reason: reason}, &out)
	return out, err
}

// VerifyBackup checks an archive against its manifest.
func (c *Client) VerifyBackup(ctx context.Context, id string) error {
	path := fmt.Sprintf("%s/%s/verify", PathBackups, url.PathEscape(id))
	return c.do(ctx, http.MethodGet, path, nil, nil)
}

// StageRestore asks the daemon to restore at its next start.
//
// There is no client method that restores in place, because there is no route
// that does: §15.3 puts a restore on a stopped node, and the shape of this API
// is what enforces it.
func (c *Client) StageRestore(ctx context.Context, archive string, skipReplay bool) (RestoreResponse, error) {
	var out RestoreResponse
	err := c.do(ctx, http.MethodPost, PathBackups+"/restore",
		RestoreRequest{Archive: archive, SkipReplay: skipReplay}, &out)
	return out, err
}

// Certificates lists every certificate the node is asked to hold (PRD
// v1.116). No field of the answer is key material.
func (c *Client) Certificates(ctx context.Context) (CertificatesResponse, error) {
	var out CertificatesResponse
	err := c.do(ctx, http.MethodGet, PathCerts, nil, &out)
	return out, err
}

// RenewCertificates queues a reissue (PRD v1.116). What comes back is what
// was queued; Certificates is where the result shows.
func (c *Client) RenewCertificates(ctx context.Context, req RenewCertificatesRequest) (RenewCertificatesResponse, error) {
	var out RenewCertificatesResponse
	err := c.do(ctx, http.MethodPost, PathCerts+"/renew", req, &out)
	return out, err
}

// CACertificate fetches this node's self-signed CA certificate (PRD §7.3).
//
// Raw bytes rather than a JSON envelope: what comes back is a PEM file that an
// operator redirects into `kanea-ca.crt` and hands to a device's trust store.
// Wrapping it would mean every caller has to unwrap it again.
func (c *Client) CACertificate(ctx context.Context) (body []byte, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url(PathCerts+"/ca"), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, c.dialError(err)
	}
	defer func() { err = errors.Join(err, resp.Body.Close()) }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, decodeError(resp)
	}
	// A CA certificate is a couple of kilobytes; the bound is there so a
	// misrouted response cannot be read into memory without limit.
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}

// EdgePolicy is what a node lets a spec publish (R22).
type EdgePolicy struct {
	Enabled  bool   `json:"publish_enabled"`
	Spec     string `json:"publish_ports"`
	Reserved []int  `json:"reserved"`
	Ranges   []struct {
		From int `json:"from"`
		To   int `json:"to"`
	} `json:"ranges"`
}

// Allows reports whether this node permits a spec to bind a node port.
//
// The same rule the server enforces, asked in advance. It is a courtesy, not
// the boundary: the node re-checks at apply, because a GitOps sync never comes
// through here.
func (p EdgePolicy) Allows(port int) bool {
	for _, reserved := range p.Reserved {
		if port == reserved {
			return false
		}
	}
	for _, r := range p.Ranges {
		if port >= r.From && port <= r.To {
			return true
		}
	}
	return false
}

// EdgePolicy reads the node's publishing policy.
func (c *Client) EdgePolicy(ctx context.Context) (EdgePolicy, error) {
	var out EdgePolicy
	err := c.do(ctx, http.MethodGet, PathEdgePolicy, nil, &out)
	return out, err
}
