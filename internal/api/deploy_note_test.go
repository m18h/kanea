package api_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/m18h/kanea/internal/api"
	"github.com/m18h/kanea/internal/notify"
	"github.com/m18h/kanea/internal/reconciler"
)

// eventLog collects what a server published and what it told the reconciler.
type eventLog struct {
	mu     sync.Mutex
	events []notify.Event
	notes  []string
}

func (l *eventLog) wire(cfg *api.ServerConfig) {
	cfg.Publish = func(e notify.Event) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.events = append(l.events, e)
	}
	cfg.NoteDeploy = func(project, service, note string) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.notes = append(l.notes, project+"/"+service+": "+note)
	}
}

func (l *eventLog) snapshot() ([]notify.Event, []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.events), slices.Clone(l.notes)
}

// An accepted spec is not a finished rollout (PRD v1.125). The apply and
// restart routes used to announce deploys themselves; they now announce
// nothing and leave the reconciler a note saying who asked, which is the one
// thing only they know.
func TestApplyAndRestartLeaveDeployEventsToTheReconciler(t *testing.T) {
	log := &eventLog{}
	h := newHarness(t, log.wire)
	ctx := context.Background()

	if _, err := h.client.Apply(ctx, []reconciler.Desired{testService("web", 1)}, nil); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if _, err := h.client.Restart(ctx, "shop", "web"); err != nil {
		t.Fatalf("restart: %v", err)
	}

	events, notes := log.snapshot()
	for _, e := range events {
		if strings.HasPrefix(e.Name, "deploy.") {
			t.Errorf("the API published %s %q; deploy events are the reconciler's", e.Name, e.Message)
		}
	}
	// The harness talks over the unix socket with no auth configured, which
	// is the node's local admin.
	want := []string{"shop/web: applied by a local admin", "shop/web: requested by a local admin"}
	if !slices.Equal(notes, want) {
		t.Errorf("notes = %q\n   want  %q", notes, want)
	}
}

// service.removed names who asked (PRD v1.124), from each of the three paths
// that delete a declaration.
func TestServiceRemovedNamesWhoAsked(t *testing.T) {
	log := &eventLog{}
	h := newHarness(t, log.wire)
	ctx := context.Background()

	if _, err := h.client.Apply(ctx, []reconciler.Desired{
		testService("web", 1), testService("worker", 1), testService("cron", 1),
	}, nil); err != nil {
		t.Fatalf("apply: %v", err)
	}
	// The prune: the project re-declared without cron.
	if _, err := h.client.ApplyScoped(ctx, api.ApplyRequest{
		Services:      []reconciler.Desired{testService("web", 1), testService("worker", 1)},
		PruneProjects: []string{"shop"},
	}); err != nil {
		t.Fatalf("prune: %v", err)
	}
	if _, err := h.client.DeleteService(ctx, "shop", "worker"); err != nil {
		t.Fatalf("delete service: %v", err)
	}
	if _, err := h.client.DeleteProject(ctx, "shop"); err != nil {
		t.Fatalf("delete project: %v", err)
	}

	want := map[string]string{
		"cron":   "no longer declared by the spec that owns this project, applied by a local admin",
		"worker": "declaration deleted by a local admin",
		"web":    "project deleted by a local admin",
	}
	events, _ := log.snapshot()
	got := map[string]string{}
	for _, e := range events {
		if e.Name == notify.EventServiceRemoved {
			got[e.Service] = e.Message
		}
	}
	for service, message := range want {
		if got[service] != message {
			t.Errorf("service.removed for %s = %q\n   want %q", service, got[service], message)
		}
	}
}
