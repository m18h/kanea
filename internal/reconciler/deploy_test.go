package reconciler

import (
	"reflect"
	"testing"
	"time"

	"github.com/m18h/kanea/internal/notify"
)

// deployService is the service every case here rolls.
func deployService(image string, count int) Desired {
	return Desired{Project: "shop", Service: "web", Image: image, Count: count}
}

// allocsOf builds n allocs of d in one state, on d's own spec hash.
func allocsOf(d Desired, state AllocState, n int) map[string]AllocRecord {
	out := map[string]AllocRecord{}
	hash := SpecHash(d)
	for i := range n {
		id := AllocID(d.Project, d.Service, i)
		out[id] = AllocRecord{
			ID: id, Project: d.Project, Service: d.Service, Index: i, State: state, SpecHash: hash,
		}
	}
	return out
}

// said flattens events to "name: message", which is what a reader sees.
func said(events []notify.Event) []string {
	var out []string
	for _, e := range events {
		out = append(out, e.Name+": "+e.Message)
	}
	return out
}

// deployClock is the time the cases move by hand.
type deployClock struct{ at time.Time }

func newDeployClock() *deployClock {
	return &deployClock{at: time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)}
}

func (c *deployClock) after(d time.Duration) time.Time {
	c.at = c.at.Add(d)
	return c.at
}

// pass runs one tracker pass the way Reconcile does: the notes are read
// before the Store is.
func pass(t *deployTracker, d []Desired, records map[string]AllocRecord, at time.Time) []string {
	return said(t.observe(d, records, t.pending(), at))
}

func expect(t *testing.T, step string, got []string, want ...string) {
	t.Helper()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s:\n   got  %q\n   want %q", step, got, want)
	}
}

// The first pass after kanead starts is a baseline (PRD v1.125): the daemon
// does not know what it announced before it started, so a restart says
// nothing, whether the service it finds is converged or broken.
func TestARestartOfTheDaemonAnnouncesNoDeploy(t *testing.T) {
	cases := []struct {
		name    string
		records func(Desired) map[string]AllocRecord
	}{
		{"a converged service", func(d Desired) map[string]AllocRecord { return allocsOf(d, AllocRunning, 2) }},
		{"a service that was already failing", func(d Desired) map[string]AllocRecord { return allocsOf(d, AllocFailed, 2) }},
		{"a service with no allocs yet", func(Desired) map[string]AllocRecord { return nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := newDeployClock()
			tracker := newDeployTracker(true)
			d := deployService("nginx:1.27", 2)

			expect(t, "the first pass", pass(tracker, []Desired{d}, tc.records(d), clock.after(0)))
			// And it stays silent, the deadline included: a baseline has no
			// start to measure one from.
			expect(t, "an hour later",
				pass(tracker, []Desired{d}, tc.records(d), clock.after(time.Hour)))
		})
	}
}

// The life of a deploy: announced when the reconciler sees the new spec,
// silent while it rolls, and reported as a success only once the declared
// count is running it.
func TestADeployIsReportedWhenItConvergesNotWhenItIsApplied(t *testing.T) {
	clock := newDeployClock()
	tracker := newDeployTracker(true)
	old := deployService("nginx:1.27", 2)
	next := deployService("nginx:1.28", 2)
	pass(tracker, []Desired{old}, allocsOf(old, AllocRunning, 2), clock.after(0))

	tracker.note("shop/web", "applied by ada")
	expect(t, "the pass that sees the new spec",
		pass(tracker, []Desired{next}, allocsOf(old, AllocRunning, 2), clock.after(time.Second)),
		"deploy.started: image nginx:1.27 → nginx:1.28, applied by ada")

	// One alloc replaced, one still on the old spec: in flight, nothing to say.
	half := allocsOf(next, AllocRunning, 1)
	half[AllocID("shop", "web", 1)] = allocsOf(old, AllocRunning, 2)[AllocID("shop", "web", 1)]
	expect(t, "halfway through",
		pass(tracker, []Desired{next}, half, clock.after(20*time.Second)))

	expect(t, "the pass that finds every alloc on the new spec",
		pass(tracker, []Desired{next}, allocsOf(next, AllocRunning, 2), clock.after(22*time.Second)),
		"deploy.succeeded: 2 allocs running nginx:1.28 after 42s")

	expect(t, "steady state afterwards",
		pass(tracker, []Desired{next}, allocsOf(next, AllocRunning, 2), clock.after(time.Hour)))
}

// A service with a health check has not deployed until the check passes:
// "the container started" is the claim deploy.succeeded used to make and the
// one that is wrong for a release that boots and then refuses connections.
func TestADeployWaitsForTheHealthCheck(t *testing.T) {
	cases := []struct {
		name    string
		probing bool
		want    []string
	}{
		{"with a prober, running is not enough", true, nil},
		// No prober marks nothing healthy, ever: waiting for it would fail
		// every rollout on a node that does not probe.
		{"without a prober, running is all that can be known", false,
			[]string{"deploy.succeeded: 1 alloc running nginx:1.28 after 5s"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := newDeployClock()
			tracker := newDeployTracker(tc.probing)
			old := deployService("nginx:1.27", 1)
			next := deployService("nginx:1.28", 1)
			next.Check = &HealthCheck{Type: HealthTCP}
			pass(tracker, []Desired{old}, allocsOf(old, AllocRunning, 1), clock.after(0))
			pass(tracker, []Desired{next}, allocsOf(old, AllocRunning, 1), clock.after(time.Second))

			running := allocsOf(next, AllocRunning, 1)
			expect(t, "running, not yet healthy",
				pass(tracker, []Desired{next}, running, clock.after(5*time.Second)), tc.want...)
			if !tc.probing {
				return
			}

			id := AllocID("shop", "web", 0)
			healthy := running[id]
			healthy.Healthy = true
			running[id] = healthy
			expect(t, "healthy",
				pass(tracker, []Desired{next}, running, clock.after(5*time.Second)),
				"deploy.succeeded: 1 alloc running nginx:1.28 and healthy after 10s")
		})
	}
}

// deploy.failed existed in the vocabulary and nothing sent it. It is sent
// when the rollout cannot finish on its own, and when it has taken too long;
// either way once, and a rollout that gets there late still reports success.
func TestADeployThatDoesNotConvergeIsReportedAsFailed(t *testing.T) {
	old := deployService("nginx:1.27", 2)
	next := deployService("nginx:1.28", 2)
	checked := next
	checked.Check = &HealthCheck{Type: HealthTCP}

	// stuck is two allocs of `to` with the second one in the given shape.
	stuck := func(to Desired, second func(*AllocRecord)) map[string]AllocRecord {
		records := allocsOf(to, AllocRunning, 2)
		for id, rec := range records {
			rec.Healthy = true
			if rec.Index == 1 {
				second(&rec)
			}
			records[id] = rec
		}
		return records
	}

	cases := []struct {
		name    string
		to      Desired
		records map[string]AllocRecord
		after   time.Duration
		want    string
	}{
		{
			"an alloc out of restarts fails it at once, with its exit",
			next,
			stuck(next, func(r *AllocRecord) { r.State, r.Restarts, r.LastExitCode = AllocFailed, 5, 1 }),
			90 * time.Second,
			"deploy.failed: alloc 1 exited with code 1; gave up after 5 restarts; 1 of 2 allocs ready after 1m30s",
		},
		{
			"an alloc still on the old spec at the deadline",
			next,
			stuck(next, func(r *AllocRecord) { r.SpecHash = SpecHash(old) }),
			DeployDeadline,
			"deploy.failed: not converged after 10m0s: 1 of 2 allocs ready; alloc 1 is still on the previous spec",
		},
		{
			"an alloc that cannot start at the deadline, with why",
			next,
			stuck(next, func(r *AllocRecord) {
				r.State, r.LastExitReason = AllocPending, ExitImageFailed
				r.LastExitMessage = "pull nginx:1.28: manifest unknown"
			}),
			DeployDeadline,
			"deploy.failed: not converged after 10m0s: 1 of 2 allocs ready; " +
				"alloc 1 cannot start: its image could not be fetched: pull nginx:1.28: manifest unknown",
		},
		{
			"an alloc failing its health check at the deadline",
			checked,
			stuck(checked, func(r *AllocRecord) { r.Healthy, r.HealthMessage = false, "connection refused" }),
			DeployDeadline,
			"deploy.failed: not converged after 10m0s: 1 of 2 allocs ready; " +
				"alloc 1 is failing its health check: connection refused",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := newDeployClock()
			tracker := newDeployTracker(true)
			pass(tracker, []Desired{old}, allocsOf(old, AllocRunning, 2), clock.after(0))
			pass(tracker, []Desired{tc.to}, allocsOf(old, AllocRunning, 2), clock.after(0))

			expect(t, "the failing pass",
				pass(tracker, []Desired{tc.to}, tc.records, clock.after(tc.after)), tc.want)
			expect(t, "said once, not on every pass",
				pass(tracker, []Desired{tc.to}, tc.records, clock.after(time.Hour)))

			// The reconciler keeps trying after a reported failure, and the
			// reader should hear that it worked.
			recovered := stuck(tc.to, func(*AllocRecord) {})
			got := pass(tracker, []Desired{tc.to}, recovered, clock.after(time.Minute))
			if len(got) != 1 || got[0][:len("deploy.succeeded: ")] != "deploy.succeeded: " {
				t.Errorf("a late convergence said %q, want one deploy.succeeded", got)
			}
		})
	}
}

// Before the deadline an unconverged rollout is simply in flight.
func TestADeployInsideItsDeadlineIsNotAFailure(t *testing.T) {
	clock := newDeployClock()
	tracker := newDeployTracker(true)
	old := deployService("nginx:1.27", 1)
	next := deployService("nginx:1.28", 1)
	pass(tracker, []Desired{old}, allocsOf(old, AllocRunning, 1), clock.after(0))
	pass(tracker, []Desired{next}, allocsOf(old, AllocRunning, 1), clock.after(0))

	expect(t, "one second short of the deadline",
		pass(tracker, []Desired{next}, allocsOf(next, AllocBackoff, 1), clock.after(DeployDeadline-time.Second)))
}

// What deploy.started says changed, and what is not a deploy at all.
func TestWhatCountsAsADeployAndHowItIsDescribed(t *testing.T) {
	base := deployService("nginx:1.27", 2)

	cases := []struct {
		name   string
		change func(*Desired)
		note   string
		want   []string
	}{
		{
			"a new image",
			func(d *Desired) { d.Image = "nginx:1.28" }, "deployed by a pipeline build",
			[]string{"deploy.started: image nginx:1.27 → nginx:1.28, deployed by a pipeline build"},
		},
		{
			"a pinned digest is shortened in the sentence",
			func(d *Desired) {
				d.PinnedImage = "docker.io/library/nginx@sha256:" +
					"2222222222222222222222222222222222222222222222222222222222222222"
			},
			"auto-update",
			[]string{"deploy.started: image nginx:1.27 → docker.io/library/nginx@sha256:222222222222, auto-update"},
		},
		{
			"a restart is a bumped generation",
			func(d *Desired) { d.Generation++ }, "requested by ada",
			[]string{"deploy.started: restart, requested by ada"},
		},
		{
			"any other change that needs a new container",
			func(d *Desired) { d.Env = map[string]string{"MODE": "canary"} }, "",
			[]string{"deploy.started: spec changed"},
		},
		{
			// A scale has its own events, and SpecHash leaves the count out
			// for exactly this reason.
			"a scale is not a deploy",
			func(d *Desired) { d.Count = 5 }, "",
			nil,
		},
		{
			"an apply that changed nothing is not a deploy",
			func(*Desired) {}, "applied by ada",
			nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := newDeployClock()
			tracker := newDeployTracker(true)
			pass(tracker, []Desired{base}, allocsOf(base, AllocRunning, 2), clock.after(0))

			changed := base
			tc.change(&changed)
			tracker.note("shop/web", tc.note)
			expect(t, "the pass after the change",
				pass(tracker, []Desired{changed}, allocsOf(base, AllocRunning, 2), clock.after(time.Second)),
				tc.want...)
		})
	}
}

// A service first declared while kanead runs is a deploy; one found at start
// is not (the baseline), and one scaled to zero has nothing to roll.
func TestNewAndEmptyServices(t *testing.T) {
	clock := newDeployClock()
	tracker := newDeployTracker(true)
	pass(tracker, nil, nil, clock.after(0))

	web := deployService("nginx:1.28", 1)
	expect(t, "a service declared after the start",
		pass(tracker, []Desired{web}, nil, clock.after(time.Second)),
		"deploy.started: new service running nginx:1.28")
	expect(t, "its first alloc running",
		pass(tracker, []Desired{web}, allocsOf(web, AllocRunning, 1), clock.after(3*time.Second)),
		"deploy.succeeded: 1 alloc running nginx:1.28 after 3s")

	// Removed and declared again: the tracker kept nothing, so it is new.
	pass(tracker, nil, nil, clock.after(time.Second))
	expect(t, "declared again after a removal",
		pass(tracker, []Desired{web}, nil, clock.after(time.Second)),
		"deploy.started: new service running nginx:1.28")

	idle := deployService("nginx:1.29", 0)
	idle.Service = "batch"
	expect(t, "a service declared with no allocs",
		pass(tracker, []Desired{web, idle}, allocsOf(web, AllocRunning, 1), clock.after(time.Second)),
		"deploy.succeeded: 1 alloc running nginx:1.28 after 1s")
}

// A note belongs to the change it was left for. One whose change turned out
// not to be a rollout must not attach itself to the next rollout, which may
// be somebody else's; one that arrives while a pass is running must survive
// that pass, which read the Store before the change.
func TestADeployNoteIsUsedOnceAndOnlyForItsOwnChange(t *testing.T) {
	old := deployService("nginx:1.27", 1)
	next := deployService("nginx:1.28", 1)
	running := allocsOf(old, AllocRunning, 1)

	t.Run("a note for an apply that changed nothing is discarded", func(t *testing.T) {
		clock := newDeployClock()
		tracker := newDeployTracker(true)
		pass(tracker, []Desired{old}, running, clock.after(0))

		tracker.note("shop/web", "applied by ada")
		pass(tracker, []Desired{old}, running, clock.after(time.Second))
		expect(t, "a later rollout from another path",
			pass(tracker, []Desired{next}, running, clock.after(time.Minute)),
			"deploy.started: image nginx:1.27 → nginx:1.28")
	})

	t.Run("a note that arrives mid-pass waits for the next pass", func(t *testing.T) {
		clock := newDeployClock()
		tracker := newDeployTracker(true)
		pass(tracker, []Desired{old}, running, clock.after(0))

		// The pass has taken its notes and read the old spec; the apply
		// lands and leaves its note before the pass finishes.
		seen := tracker.pending()
		tracker.note("shop/web", "applied by ada")
		expect(t, "the pass that began before the change",
			said(tracker.observe([]Desired{old}, running, seen, clock.after(time.Second))))

		expect(t, "the next pass",
			pass(tracker, []Desired{next}, running, clock.after(time.Second)),
			"deploy.started: image nginx:1.27 → nginx:1.28, applied by ada")
		if left := tracker.pending(); len(left) != 0 {
			t.Errorf("notes left after use: %v", left)
		}
	})
}

// What service.crashed says about the restart budget (PRD v1.124): whether
// Kanea tries again, which attempt that is, and when; or that it has stopped.
func TestACrashSaysWhatHappensNext(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)

	cases := []struct {
		name     string
		record   AllocRecord
		policy   RestartPolicy
		declared bool
		want     string
		detail   string
	}{
		{
			"a restart is coming, and when",
			AllocRecord{State: AllocBackoff, Restarts: 2, LastExitCode: 1, NextRestartAt: now.Add(time.Minute)},
			RestartPolicy{}, true,
			"alloc 0 exited with code 1; restart 3 of 5 in 1m0s",
			"restart 2",
		},
		{
			"the service's own limit, and an immediate restart",
			AllocRecord{State: AllocBackoff, LastExitCode: 137},
			RestartPolicy{Attempts: 2}, true,
			"alloc 0 exited with code 137; restart 1 of 2",
			"restart 0",
		},
		{
			"out of restarts",
			AllocRecord{State: AllocFailed, Restarts: 5, LastExitCode: 1},
			RestartPolicy{}, true,
			"alloc 0 exited with code 1; gave up after 5 restarts, " +
				"it stays down until the service is restarted or redeployed",
			"restart 5",
		},
		{
			// The default budget must not be reported as the service's own.
			"a service no longer declared has no budget to quote",
			AllocRecord{State: AllocBackoff, Restarts: 1, LastExitCode: 1},
			RestartPolicy{}, false,
			"alloc 0 exited with code 1",
			"restart 1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			record := tc.record
			record.Project, record.Service = "shop", "web"
			event := crashEvent(record, tc.policy, tc.declared, now)

			if event.Name != notify.EventServiceCrashed || event.Message != tc.want {
				t.Errorf("event = %s %q\n   want service.crashed %q", event.Name, event.Message, tc.want)
			}
			if event.Detail != tc.detail {
				t.Errorf("detail = %q, want %q", event.Detail, tc.detail)
			}
		})
	}
}
