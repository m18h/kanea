package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/m18h/kanea/internal/api"
	"github.com/m18h/kanea/internal/gitops"
	"github.com/m18h/kanea/internal/reconciler"
	"github.com/m18h/kanea/internal/store"
)

func TestProjectListIsAssembledFromWhatExists(t *testing.T) {
	// There is no project table: a project is the namespace a service declares
	// itself into, so the list has to be derived. This is the test that says so.
	h := newHarness(t)
	h.putService(t, "shop", "web", 2)
	h.putService(t, "shop", "api", 1)
	h.putService(t, "blog", "site", 1)

	status, body := h.raw(t, http.MethodGet, api.PathProjects)
	if status != http.StatusOK {
		t.Fatalf("list projects = %d: %s", status, body)
	}
	var resp api.ProjectsResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Projects) != 2 {
		t.Fatalf("projects = %d, want 2: %s", len(resp.Projects), body)
	}
	// Sorted, so a dashboard and a CLI agree about the order.
	if resp.Projects[0].Name != "blog" || resp.Projects[1].Name != "shop" {
		t.Errorf("projects are not sorted by name: %s", body)
	}
	if resp.Projects[1].Services != 2 {
		t.Errorf("shop has %d services, want 2", resp.Projects[1].Services)
	}
}

func TestGetProjectReports404ForOneThatDoesNotExist(t *testing.T) {
	h := newHarness(t)
	h.putService(t, "shop", "web", 1)

	if status, _ := h.raw(t, http.MethodGet, api.PathProjects+"/shop"); status != http.StatusOK {
		t.Errorf("get shop = %d, want 200", status)
	}
	if status, _ := h.raw(t, http.MethodGet, api.PathProjects+"/nope"); status != http.StatusNotFound {
		t.Errorf("get nope = %d, want 404", status)
	}
}

func TestRestartBumpsTheGenerationRatherThanTouchingContainers(t *testing.T) {
	// A restart is a spec change, so it rolls through the update policy like
	// any other. Nothing here reaches the runtime, which is what keeps the
	// reconciler the only thing that converges state.
	h := newHarness(t)
	h.putService(t, "shop", "web", 2)

	before := desiredFromStore(t, h, "shop/web")
	status, body := h.raw(t, http.MethodPost, api.PathServices+"/shop/web/restart")
	if status != http.StatusOK {
		t.Fatalf("restart = %d: %s", status, body)
	}
	after := desiredFromStore(t, h, "shop/web")

	if after.Generation != before.Generation+1 {
		t.Errorf("generation = %d, want %d", after.Generation, before.Generation+1)
	}
	if reconciler.SpecHash(after) == reconciler.SpecHash(before) {
		t.Error("the spec hash did not change, so nothing would roll")
	}
	// Everything else is untouched: a restart is not a deploy.
	if after.Image != before.Image || after.Count != before.Count {
		t.Error("restart changed something other than the generation")
	}
}

func TestServicesListCarriesTheComputedSpecHash(t *testing.T) {
	// The served hash is a projection (v1.64): computed per response, never
	// stored. Beside the hash alloc records carry, it is what lets a client
	// see a deploy in flight, so it must match the planner's own computation
	// exactly, and it must move when a restart bumps the generation.
	h := newHarness(t)
	h.putService(t, "shop", "web", 2)

	fetch := func() string {
		t.Helper()
		status, body := h.raw(t, http.MethodGet, api.PathServices)
		if status != http.StatusOK {
			t.Fatalf("list services = %d: %s", status, body)
		}
		var resp api.ServicesResponse
		if err := json.Unmarshal([]byte(body), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(resp.Services) != 1 {
			t.Fatalf("services = %d, want 1: %s", len(resp.Services), body)
		}
		return resp.Services[0].SpecHash
	}

	before := fetch()
	if want := reconciler.SpecHash(desiredFromStore(t, h, "shop/web")); before != want {
		t.Errorf("served spec_hash = %q, want the planner's %q", before, want)
	}

	if status, body := h.raw(t, http.MethodPost, api.PathServices+"/shop/web/restart"); status != http.StatusOK {
		t.Fatalf("restart = %d: %s", status, body)
	}
	if after := fetch(); after == before {
		t.Error("the served spec_hash did not move on restart, so no client could see the deploy")
	}
}

func TestRestartOfAnUnknownServiceIs404(t *testing.T) {
	h := newHarness(t)
	if status, _ := h.raw(t, http.MethodPost, api.PathServices+"/shop/web/restart"); status != http.StatusNotFound {
		t.Errorf("restart of a missing service = %d, want 404", status)
	}
}

func TestApplyPreservesTheRestartGeneration(t *testing.T) {
	// The generation belongs to the running service, not to the file. Without
	// this, the first `kanea run` after a restart would look like another spec
	// change and roll the service a second time.
	ctx := context.Background()
	h := newHarness(t)
	h.putService(t, "shop", "web", 2)

	if status, body := h.raw(t, http.MethodPost, api.PathServices+"/shop/web/restart"); status != http.StatusOK {
		t.Fatalf("restart = %d: %s", status, body)
	}
	generation := desiredFromStore(t, h, "shop/web").Generation

	// An apply from a spec file, which knows nothing about generations.
	fresh := desiredFromStore(t, h, "shop/web")
	fresh.Generation = 0
	if _, err := h.client.Apply(ctx, []reconciler.Desired{fresh}, nil); err != nil {
		t.Fatalf("apply: %v", err)
	}

	if got := desiredFromStore(t, h, "shop/web").Generation; got != generation {
		t.Errorf("generation = %d after an apply, want %d preserved", got, generation)
	}
}

// The pinned digest belongs to the watcher, not to the file (§6.2 R19). An
// apply that reset it would unpin the service, redeploy it onto its bare tag,
// and re-pin on the next poll: two deploys of a service nobody changed. The
// check clock is the one piece of watcher state an apply does NOT carry
// (v1.110): left zero, the next sweep re-resolves the tag, which is how a
// re-pushed same-tag image lands with a push and an apply instead of waiting
// out update.interval.
func TestApplyPreservesThePinAndReArmsThePoll(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	h.putService(t, "shop", "web", 2)

	// Seeded through the store rather than through Apply: Apply deliberately
	// ignores a client-supplied pin, which is the property under test.
	pinned := desiredFromStore(t, h, "shop/web")
	pinned.Update.Auto = true
	pinned.PinnedImage = "docker.io/library/nginx@sha256:" + strings.Repeat("a", 64)
	pinned.RollbackImage = "docker.io/library/nginx@sha256:" + strings.Repeat("b", 64)
	pinned.ImageCheckedAt = time.Now()
	pinned.ImageUpdatedAt = time.Now()
	h.putDesired(t, pinned)

	// An apply from a spec file, which knows nothing about pinned digests.
	fresh := desiredFromStore(t, h, "shop/web")
	fresh.PinnedImage = ""
	fresh.RollbackImage = ""
	fresh.ImageCheckedAt = time.Time{}
	fresh.ImageUpdatedAt = time.Time{}
	if _, err := h.client.Apply(ctx, []reconciler.Desired{fresh}, nil); err != nil {
		t.Fatalf("apply: %v", err)
	}

	got := desiredFromStore(t, h, "shop/web")
	if got.PinnedImage != pinned.PinnedImage {
		t.Errorf("PinnedImage = %q after an apply, want %q preserved", got.PinnedImage, pinned.PinnedImage)
	}
	if got.RollbackImage != pinned.RollbackImage {
		t.Errorf("RollbackImage = %q after an apply, want %q preserved", got.RollbackImage, pinned.RollbackImage)
	}
	if got.ImageUpdatedAt.IsZero() {
		t.Error("ImageUpdatedAt was reset, so the watcher would forget an in-flight update")
	}
	if !got.ImageCheckedAt.IsZero() {
		t.Errorf("ImageCheckedAt = %v after an apply, want zero so the next sweep re-resolves the tag",
			got.ImageCheckedAt)
	}
}

// Editing the declared tag is the operator saying which tag to follow. Carrying
// the old pin over would leave the service running the previous tag's digest:
// the spec edited and ignored.
func TestApplyDropsThePinWhenTheImageChanges(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	h.putService(t, "shop", "web", 2)

	pinned := desiredFromStore(t, h, "shop/web")
	pinned.Update.Auto = true
	pinned.Image = "nginx:1.27"
	pinned.PinnedImage = "docker.io/library/nginx@sha256:" + strings.Repeat("a", 64)
	h.putDesired(t, pinned)

	bumped := pinned
	bumped.Image = "nginx:1.28"
	bumped.PinnedImage = ""
	if _, err := h.client.Apply(ctx, []reconciler.Desired{bumped}, nil); err != nil {
		t.Fatalf("apply: %v", err)
	}

	got := desiredFromStore(t, h, "shop/web")
	if got.PinnedImage != "" {
		t.Errorf("PinnedImage = %q, want the stale pin dropped so 1.28 actually runs", got.PinnedImage)
	}
	if got.RunImage() != "nginx:1.28" {
		t.Errorf("RunImage() = %q, want the newly declared tag", got.RunImage())
	}
}

// `kanea deploy` reads the stored service, changes its image and sends the
// record back, auto-update state and all. The state is the server's: a pin
// that came back in the request and was kept left the service running the
// digest of the tag it had just been moved off, under a record naming the new
// one, and `kanea restart` recreated it from the same pin.
func TestApplyIgnoresTheAutoUpdateStateARequestCarries(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	h.putService(t, "shop", "web", 2)

	pinned := desiredFromStore(t, h, "shop/web")
	pinned.Update.Auto = true
	pinned.Image = "nginx:1.27"
	pinned.PinnedImage = "docker.io/library/nginx@sha256:" + strings.Repeat("a", 64)
	pinned.RollbackImage = "docker.io/library/nginx@sha256:" + strings.Repeat("b", 64)
	pinned.ImageCheckedAt = time.Now()
	pinned.ImageUpdatedAt = time.Now()
	pinned.ImageCheckFailures = 3
	pinned.ImageCheckError = "401 Unauthorized"
	h.putDesired(t, pinned)

	t.Run("the same image keeps what the watcher wrote", func(t *testing.T) {
		echoed := pinned
		echoed.Count = 3
		echoed.PinnedImage = "docker.io/library/nginx@sha256:" + strings.Repeat("c", 64)
		echoed.ImageCheckFailures = 0
		echoed.ImageCheckError = ""
		if _, err := h.client.Apply(ctx, []reconciler.Desired{echoed}, nil); err != nil {
			t.Fatalf("apply: %v", err)
		}
		got := desiredFromStore(t, h, "shop/web")
		if got.PinnedImage != pinned.PinnedImage {
			t.Errorf("PinnedImage = %q, want the stored %q: a request does not choose the pin", got.PinnedImage, pinned.PinnedImage)
		}
		if got.ImageCheckFailures != 3 || got.ImageCheckError != "401 Unauthorized" {
			t.Errorf("failed checks = %d %q, want 3 and the stored text: an apply must not re-arm the announcement",
				got.ImageCheckFailures, got.ImageCheckError)
		}
		if !got.ImageCheckedAt.IsZero() {
			t.Errorf("ImageCheckedAt = %v, want zero: every apply re-arms the poll, whatever the request says", got.ImageCheckedAt)
		}
	})

	t.Run("a new image drops all of it", func(t *testing.T) {
		deployed := desiredFromStore(t, h, "shop/web")
		deployed.Image = "nginx:1.28"
		if _, err := h.client.Apply(ctx, []reconciler.Desired{deployed}, nil); err != nil {
			t.Fatalf("apply: %v", err)
		}
		got := desiredFromStore(t, h, "shop/web")
		if got.RunImage() != "nginx:1.28" {
			t.Errorf("RunImage() = %q, want the tag just deployed", got.RunImage())
		}
		if got.PinnedImage != "" || got.RollbackImage != "" || !got.ImageUpdatedAt.IsZero() {
			t.Errorf("pin %q, rollback %q, updated %v survived a changed image",
				got.PinnedImage, got.RollbackImage, got.ImageUpdatedAt)
		}
		if got.ImageCheckFailures != 0 || got.ImageCheckError != "" {
			t.Errorf("failed checks = %d %q for a tag that has not been checked yet",
				got.ImageCheckFailures, got.ImageCheckError)
		}
	})
}

// fakePinner stands in for the registry on the apply path.
type fakePinner struct {
	digest string
	err    error
	calls  []string
}

func (p *fakePinner) ResolvePin(_ context.Context, d reconciler.Desired) (string, error) {
	p.calls = append(p.calls, d.Image)
	if p.err != nil {
		return "", p.err
	}
	return "docker.io/library/nginx@sha256:" + p.digest, nil
}

// A release is one rolling deploy (PRD v1.114). The pin is SpecHash material,
// so an apply that changed the tag used to roll every alloc onto the bare tag
// and then roll them all again when the watcher pinned the digest a tick later
// - twice, for one release, and twice through any init sequence.
func TestApplyResolvesANewTagSoTheReleaseRollsOnce(t *testing.T) {
	ctx := context.Background()
	pinner := &fakePinner{digest: strings.Repeat("c", 64)}
	h := newHarness(t, func(cfg *api.ServerConfig) { cfg.Pinner = pinner })
	h.putService(t, "shop", "web", 2)

	pinned := desiredFromStore(t, h, "shop/web")
	pinned.Update.Auto = true
	pinned.Image = "nginx:1.27"
	pinned.PinnedImage = "docker.io/library/nginx@sha256:" + strings.Repeat("a", 64)
	h.putDesired(t, pinned)

	bumped := pinned
	bumped.Image = "nginx:1.28"
	bumped.PinnedImage = ""
	if _, err := h.client.Apply(ctx, []reconciler.Desired{bumped}, nil); err != nil {
		t.Fatalf("apply: %v", err)
	}

	got := desiredFromStore(t, h, "shop/web")
	if want := "docker.io/library/nginx@sha256:" + pinner.digest; got.PinnedImage != want {
		t.Errorf("PinnedImage = %q, want the new tag resolved in the same mutation (%q)",
			got.PinnedImage, want)
	}
	if got.RunImage() != "docker.io/library/nginx@sha256:"+pinner.digest {
		t.Errorf("RunImage() = %q, want the digest rather than the bare tag", got.RunImage())
	}
	if len(pinner.calls) != 1 || pinner.calls[0] != "nginx:1.28" {
		t.Errorf("resolved %v, want exactly the newly declared tag", pinner.calls)
	}
	// The clock is armed by the resolve that just happened, so the watcher's
	// next sweep finds nothing to do rather than re-resolving immediately.
	if got.ImageCheckedAt.IsZero() {
		t.Error("ImageCheckedAt is zero after the apply resolved the tag itself")
	}
	// Not an unattended update, so R19's revert deadline stays unarmed: a
	// release somebody typed must not be rolled back by a timer.
	if !got.ImageUpdatedAt.IsZero() || got.RollbackImage != "" {
		t.Errorf("the apply armed the revert deadline: rollback %q updated %v",
			got.RollbackImage, got.ImageUpdatedAt)
	}
}

// Best-effort, deliberately: a registry that cannot be reached must not fail
// the deploy. The fallback is exactly the previous behaviour - unpinned, and
// pinned by the watcher on its next sweep.
func TestApplySucceedsUnpinnedWhenTheRegistryIsUnreachable(t *testing.T) {
	ctx := context.Background()
	pinner := &fakePinner{err: errors.New("dial tcp: i/o timeout")}
	h := newHarness(t, func(cfg *api.ServerConfig) { cfg.Pinner = pinner })
	h.putService(t, "shop", "web", 2)

	svc := desiredFromStore(t, h, "shop/web")
	svc.Update.Auto = true
	svc.Image = "nginx:1.28"
	if _, err := h.client.Apply(ctx, []reconciler.Desired{svc}, nil); err != nil {
		t.Fatalf("apply failed on an unreachable registry: %v", err)
	}
	got := desiredFromStore(t, h, "shop/web")
	if got.PinnedImage != "" {
		t.Errorf("PinnedImage = %q after a failed resolve, want empty", got.PinnedImage)
	}
	if !got.ImageCheckedAt.IsZero() {
		t.Error("a failed resolve armed the check clock, so the watcher would not retry promptly")
	}
}

// The two cases that must not reach the registry at all: a carried-over pin is
// already the digest the service runs, and a service that never asked for
// auto-update has no tag to follow.
func TestApplyDoesNotResolveWhenItDoesNotNeedTo(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		mutate  func(*reconciler.Desired)
		seeded  func(*reconciler.Desired)
		wantPin string
	}{
		{
			name:    "the tag is unchanged, so the pin is carried",
			seeded:  func(d *reconciler.Desired) { d.Update.Auto = true },
			mutate:  func(d *reconciler.Desired) { d.Count = 3 },
			wantPin: "docker.io/library/nginx@sha256:" + strings.Repeat("a", 64),
		},
		{
			name:   "auto-update is off",
			seeded: func(d *reconciler.Desired) { d.Update.Auto = false },
			mutate: func(d *reconciler.Desired) { d.Image = "nginx:1.28" },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pinner := &fakePinner{digest: strings.Repeat("c", 64)}
			h := newHarness(t, func(cfg *api.ServerConfig) { cfg.Pinner = pinner })
			h.putService(t, "shop", "web", 2)

			seeded := desiredFromStore(t, h, "shop/web")
			seeded.Image = "nginx:1.27"
			seeded.PinnedImage = "docker.io/library/nginx@sha256:" + strings.Repeat("a", 64)
			tc.seeded(&seeded)
			h.putDesired(t, seeded)

			next := seeded
			next.PinnedImage = ""
			tc.mutate(&next)
			if _, err := h.client.Apply(ctx, []reconciler.Desired{next}, nil); err != nil {
				t.Fatalf("apply: %v", err)
			}
			if len(pinner.calls) != 0 {
				t.Errorf("the apply reached the registry for %v", pinner.calls)
			}
			if got := desiredFromStore(t, h, "shop/web").PinnedImage; got != tc.wantPin {
				t.Errorf("PinnedImage = %q, want %q", got, tc.wantPin)
			}
		})
	}
}

// Turning auto off hands the spec back the authority over what runs.
func TestApplyDropsThePinWhenAutoIsTurnedOff(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	h.putService(t, "shop", "web", 2)

	pinned := desiredFromStore(t, h, "shop/web")
	pinned.Update.Auto = true
	pinned.PinnedImage = "docker.io/library/nginx@sha256:" + strings.Repeat("a", 64)
	h.putDesired(t, pinned)

	off := pinned
	off.Update.Auto = false
	off.PinnedImage = ""
	if _, err := h.client.Apply(ctx, []reconciler.Desired{off}, nil); err != nil {
		t.Fatalf("apply: %v", err)
	}

	if got := desiredFromStore(t, h, "shop/web").PinnedImage; got != "" {
		t.Errorf("PinnedImage = %q, want the pin dropped when auto-update was turned off", got)
	}
}

func TestNodeStatsCountsWhatIsRunning(t *testing.T) {
	h := newHarness(t)
	h.putService(t, "shop", "web", 2)

	status, body := h.raw(t, http.MethodGet, api.PathStats)
	if status != http.StatusOK {
		t.Fatalf("node stats = %d: %s", status, body)
	}
	var stats api.NodeStats
	if err := json.Unmarshal([]byte(body), &stats); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if stats.Projects != 1 || stats.Services != 1 {
		t.Errorf("projects/services = %d/%d, want 1/1", stats.Projects, stats.Services)
	}
	// Nothing has been reconciled, so nothing is running, and the field says
	// zero rather than being absent, because zero running is a real answer.
	if stats.Running != 0 {
		t.Errorf("running = %d, want 0", stats.Running)
	}
}

func TestServiceStatsNeedsBothProjectAndService(t *testing.T) {
	h := newHarness(t)
	status, body := h.raw(t, http.MethodGet, api.PathStats+"?project=shop")
	if status != http.StatusBadRequest {
		t.Fatalf("half a service name = %d, want 400: %s", status, body)
	}
	if !strings.Contains(body, "project and service") {
		t.Errorf("the error does not say what is missing: %s", body)
	}
}

func TestNotificationTestIs503WithoutChannels(t *testing.T) {
	// "No channels are configured" and "the test failed" are different answers,
	// and an operator acts differently on each.
	h := newHarness(t)
	status, body := h.raw(t, http.MethodPost, api.PathProjects+"/shop/notifications/test")
	if status != http.StatusServiceUnavailable {
		t.Fatalf("test with no dispatcher = %d, want 503: %s", status, body)
	}
}

// desiredFromStore reads a service straight out of the Store.
func desiredFromStore(t *testing.T, h *harness, key string) reconciler.Desired {
	t.Helper()
	d, _, err := store.GetValue[reconciler.Desired](
		context.Background(), h.store, store.KindService, key)
	if err != nil {
		t.Fatalf("read %s: %v", key, err)
	}
	return d
}

// TestDeleteProject pins v1.104's semantics: every service declaration and
// the project's config record go in one batch, the response names what went,
// and everything else - other projects included - is untouched.
func TestDeleteProject(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.putService(t, "shop", "web", 2)
	h.putService(t, "shop", "api", 1)
	h.putService(t, "blog", "site", 1)
	if _, err := store.PutValue(ctx, h.store, store.KindProject, "shop", gitops.Config{
		Project: "shop", Source: gitops.Source{URL: "https://git.example/shop.git"},
	}); err != nil {
		t.Fatalf("put config: %v", err)
	}

	out, err := h.client.DeleteProject(ctx, "shop")
	if err != nil {
		t.Fatalf("delete project: %v", err)
	}
	if want := []string{"shop/api", "shop/web"}; !slices.Equal(out.Removed, want) {
		t.Errorf("removed = %v, want %v (sorted)", out.Removed, want)
	}
	if !out.ConfigRemoved {
		t.Error("the config record existed and the response does not say it went")
	}

	if _, err := h.store.Get(ctx, store.KindService, "shop/web"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("shop/web still exists: %v", err)
	}
	if _, err := h.store.Get(ctx, store.KindService, "shop/api"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("shop/api still exists: %v", err)
	}
	if _, err := h.store.Get(ctx, store.KindProject, "shop"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the config record still exists: %v", err)
	}
	// The neighbour is untouched: the delete's scope is the one project.
	if _, err := h.store.Get(ctx, store.KindService, "blog/site"); err != nil {
		t.Errorf("blog/site should have survived: %v", err)
	}
}

// A config-only project (git-backed, pre-first-sync) is deletable: that is
// half the route's point, and the reason 404 needs both absences.
func TestDeleteProjectOfConfigOnlyProject(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if _, err := store.PutValue(ctx, h.store, store.KindProject, "shop", gitops.Config{
		Project: "shop", Source: gitops.Source{URL: "https://git.example/shop.git"},
	}); err != nil {
		t.Fatalf("put config: %v", err)
	}

	out, err := h.client.DeleteProject(ctx, "shop")
	if err != nil {
		t.Fatalf("delete config-only project: %v", err)
	}
	if len(out.Removed) != 0 || !out.ConfigRemoved {
		t.Errorf("removed = %v config_removed = %v, want none and true", out.Removed, out.ConfigRemoved)
	}
	if _, err := h.store.Get(ctx, store.KindProject, "shop"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the config record still exists: %v", err)
	}
}

func TestDeleteProjectUnknownIs404(t *testing.T) {
	h := newHarness(t)
	if status, body := h.raw(t, http.MethodDelete, api.PathProjects+"/nope"); status != http.StatusNotFound {
		t.Errorf("delete nope = %d, want 404: %s", status, body)
	}
}
