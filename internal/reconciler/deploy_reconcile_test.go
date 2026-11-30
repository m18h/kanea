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

// The service-level pair through real passes (PRD v1.126): a service whose
// alloc runs out of restarts is announced as degraded once the minute is up,
// stays silent while the restart that fixes it rolls, and is announced as
// recovered once it has held.
func TestReconcileAnnouncesADegradedServiceAndItsRecovery(t *testing.T) {
	var events []notify.Event
	h := newHarness(t, func(cfg *reconciler.Config) {
		cfg.Emit = func(e notify.Event) { events = append(events, e) }
	})
	// Everything but the per-crash events, which have their own tests.
	story := func() []string {
		var out []string
		for _, e := range events {
			if e.Name != notify.EventServiceCrashed {
				out = append(out, e.Name)
			}
		}
		return out
	}

	d := desired(1)
	d.Restart = reconciler.RestartPolicy{Attempts: 1}
	h.setDesired(t, d)
	h.reconcile(t)
	h.reconcile(t)
	id := reconciler.AllocID("shop", "web", 0)

	// One restart allowed: the second crash is the end of the budget.
	h.driver.crash(id, 1, h.now)
	h.reconcile(t)
	h.now = h.now.Add(15 * time.Second)
	h.reconcile(t)
	h.driver.crash(id, 1, h.now)
	h.reconcile(t)
	if got := h.allocRecord(t, 0).State; got != reconciler.AllocFailed {
		t.Fatalf("alloc state = %q, want failed after the budget is spent", got)
	}
	if got := story(); len(got) != 0 {
		t.Fatalf("announced before the minute was up: %q", got)
	}

	h.now = h.now.Add(time.Minute)
	h.reconcile(t)
	if got := story(); len(got) != 1 || got[0] != notify.EventServiceDegraded {
		t.Fatalf("a minute short said %q, want service.degraded", got)
	}
	want := "0 of 1 allocs ready for the last 1m15s; alloc 0 gave up after 1 restart: exited with code 1"
	if got := events[len(events)-1].Message; got != want {
		t.Errorf("service.degraded = %q\n   want %q", got, want)
	}

	// The operator restarts it. The rollout has its own events, and the
	// recovery waits until the new alloc has held for a minute.
	d.Generation++
	h.setDesired(t, d)
	for range 4 {
		h.reconcile(t)
		h.now = h.now.Add(15 * time.Second)
	}
	h.now = h.now.Add(time.Minute)
	h.reconcile(t)

	wantStory := []string{
		notify.EventServiceDegraded, notify.EventDeployStarted,
		notify.EventDeploySucceeded, notify.EventServiceRecovered,
	}
	got := story()
	if strings.Join(got, " ") != strings.Join(wantStory, " ") {
		t.Fatalf("the story was %q\n   want %q", got, wantStory)
	}
	if msg := events[len(events)-1].Message; !strings.HasPrefix(msg, "1 alloc ready again after ") {
		t.Errorf("service.recovered = %q, want how long the service was short", msg)
	}
}
