package reconciler_test

import (
	"strings"
	"testing"
	"time"

	"github.com/m18h/kanea/internal/notify"
	"github.com/m18h/kanea/internal/reconciler"
)

// The deploy events through a real pass (PRD v1.125): nothing for what the
// daemon finds when it starts, deploy.started when the spec changes with the
// note its writer left, and deploy.succeeded only once the allocs have
// actually been replaced.
func TestReconcileAnnouncesARolloutFromStartToFinish(t *testing.T) {
	var events []notify.Event
	h := newHarness(t, func(cfg *reconciler.Config) {
		cfg.Emit = func(e notify.Event) { events = append(events, e) }
	})
	deploys := func() []string {
		var out []string
		for _, e := range events {
			if strings.HasPrefix(e.Name, "deploy.") {
				out = append(out, e.Name+": "+e.Message)
			}
		}
		return out
	}

	d := desired(2)
	h.setDesired(t, d)
	for range 3 {
		h.reconcile(t)
		h.now = h.now.Add(15 * time.Second)
	}
	if got := deploys(); len(got) != 0 {
		t.Fatalf("a service found at start was announced: %q", got)
	}

	// The writer's order: the Store, then the note.
	d.Image = "nginx:1.28-alpine"
	h.setDesired(t, d)
	h.r.NoteDeploy("shop", "web", "applied by ada")

	h.reconcile(t)
	want := "deploy.started: image nginx:1.27-alpine → nginx:1.28-alpine, applied by ada"
	if got := deploys(); len(got) != 1 || got[0] != want {
		t.Fatalf("the pass that saw the new spec said %q\n   want %q", got, want)
	}

	// A rolling update takes several passes; the success must wait for the
	// last alloc, and must be said once.
	for range 12 {
		h.now = h.now.Add(15 * time.Second)
		h.reconcile(t)
	}
	got := deploys()
	if len(got) != 2 || !strings.HasPrefix(got[1], "deploy.succeeded: 2 allocs running nginx:1.28-alpine after ") {
		t.Fatalf("after the rollout the deploy events were %q\n   want the start and one success", got)
	}
	for i := range 2 {
		if rec := h.allocRecord(t, i); rec.SpecHash != reconciler.SpecHash(d) {
			t.Errorf("alloc %d was announced as deployed while still on the old spec", i)
		}
	}
}
