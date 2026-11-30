package reconciler

import (
	"testing"
	"time"

	"github.com/m18h/kanea/internal/notify"
)

// notRolling is a service with no rollout in flight.
func notRolling(string) bool { return false }

// watch runs one degraded-tracker pass over one service.
func watch(t *degradedTracker, d Desired, records map[string]AllocRecord, at time.Time) []string {
	return said(t.observe([]Desired{d}, records, notRolling, at))
}

// with returns d's allocs, all running, after changing one of them.
func with(d Desired, index int, change func(*AllocRecord)) map[string]AllocRecord {
	records := allocsOf(d, AllocRunning, d.Count)
	id := AllocID(d.Project, d.Service, index)
	rec := records[id]
	change(&rec)
	records[id] = rec
	return records
}

func gaveUp(r *AllocRecord) { r.State, r.Restarts, r.LastExitCode = AllocFailed, 5, 1 }

// primedTracker is a tracker whose first pass found the service whole, which
// is every case except the ones about what a starting daemon finds.
func primedTracker(d Desired, clock *deployClock) *degradedTracker {
	tracker := newDegradedTracker(true, clock.at)
	watch(tracker, d, allocsOf(d, AllocRunning, d.Count), clock.after(0))
	return tracker
}

// A crash the restart policy cures is one service.crashed and nothing more
// (PRD v1.126): the minute is the time Kanea gets to fix it on its own.
func TestACrashTheRestartPolicyFixesIsNotADegradedService(t *testing.T) {
	clock := newDeployClock()
	d := deployService("nginx:1.27", 1)
	tracker := primedTracker(d, clock)
	whole := allocsOf(d, AllocRunning, 1)

	expect(t, "the crash",
		watch(tracker, d, with(d, 0, func(r *AllocRecord) { r.State = AllocBackoff }), clock.after(time.Second)))
	expect(t, "restarted ten seconds later", watch(tracker, d, whole, clock.after(10*time.Second)))
	// Nothing was announced, so there is no all-clear to send either.
	expect(t, "long after", watch(tracker, d, whole, clock.after(10*time.Minute)))
}

// A service that stays short is announced once, and its recovery once, with
// how long it was short: the all-clear service.crashed never had.
func TestAServiceThatStaysShortIsAnnouncedAndSoIsItsRecovery(t *testing.T) {
	clock := newDeployClock()
	d := deployService("nginx:1.27", 3)
	tracker := primedTracker(d, clock)
	short := with(d, 1, gaveUp)
	whole := allocsOf(d, AllocRunning, 3)

	expect(t, "the moment it goes short", watch(tracker, d, short, clock.after(time.Second)))
	expect(t, "a second before the minute", watch(tracker, d, short, clock.after(59*time.Second)))

	events := tracker.observe([]Desired{d}, short, notRolling, clock.after(time.Second))
	expect(t, "at the minute", said(events),
		"service.degraded: 2 of 3 allocs ready for the last 1m0s; "+
			"alloc 1 gave up after 5 restarts: exited with code 1")
	if len(events) == 1 && (events[0].Detail != "2/3" || events[0].Severity != notify.SeverityError) {
		t.Errorf("detail %q at %s, want 2/3 at error", events[0].Detail, events[0].Severity)
	}
	expect(t, "said once, not on every pass", watch(tracker, d, short, clock.after(10*time.Minute)))

	// Whole again 12m30s after it went short. That is not yet a recovery: a
	// service that has just come back has not shown it will stay.
	expect(t, "the pass that finds it whole", watch(tracker, d, whole, clock.after(90*time.Second)))
	expect(t, "a second before it has held for a minute", watch(tracker, d, whole, clock.after(59*time.Second)))
	expect(t, "held for a minute", watch(tracker, d, whole, clock.after(time.Second)),
		"service.recovered: 3 allocs ready again after 12m30s")
	expect(t, "forgotten afterwards", watch(tracker, d, whole, clock.after(time.Hour)))
}

// A crash loop is ready for a moment between crashes. It must still be
// reported as degraded, and none of those moments is a recovery.
func TestACrashLoopIsDegradedNotASeriesOfRecoveries(t *testing.T) {
	clock := newDeployClock()
	d := deployService("nginx:1.27", 1)
	tracker := primedTracker(d, clock)
	whole := allocsOf(d, AllocRunning, 1)
	crashed := with(d, 0, func(r *AllocRecord) { r.State, r.Restarts, r.LastExitCode = AllocBackoff, 1, 1 })

	expect(t, "first crash", watch(tracker, d, crashed, clock.after(time.Second)))
	expect(t, "up", watch(tracker, d, whole, clock.after(20*time.Second)))
	expect(t, "second crash", watch(tracker, d, crashed, clock.after(20*time.Second)))
	expect(t, "up again", watch(tracker, d, whole, clock.after(20*time.Second)))
	expect(t, "third crash, over a minute after the first",
		watch(tracker, d, crashed, clock.after(20*time.Second)),
		"service.degraded: 0 of 1 allocs ready for the last 1m20s; "+
			"alloc 0 is waiting to restart (2 of 5): exited with code 1")

	expect(t, "up for half a minute", watch(tracker, d, whole, clock.after(30*time.Second)))
	expect(t, "and down again", watch(tracker, d, crashed, clock.after(5*time.Second)))
	expect(t, "up", watch(tracker, d, whole, clock.after(5*time.Second)))
	expect(t, "up for a minute", watch(tracker, d, whole, clock.after(time.Minute)),
		"service.recovered: 1 alloc ready again after 2m0s")
}

// Degraded and down are different pages: losing the last ready alloc is said
// once more, and only once however the count moves afterwards.
func TestLosingTheLastReadyAllocIsSaidOnceMore(t *testing.T) {
	clock := newDeployClock()
	d := deployService("nginx:1.27", 3)
	tracker := primedTracker(d, clock)
	one := with(d, 1, gaveUp)
	all := allocsOf(d, AllocFailed, 3)
	for id, rec := range all {
		gaveUp(&rec)
		all[id] = rec
	}

	watch(tracker, d, one, clock.after(time.Second))
	expect(t, "one alloc gone for a minute", watch(tracker, d, one, clock.after(time.Minute)),
		"service.degraded: 2 of 3 allocs ready for the last 1m0s; "+
			"alloc 1 gave up after 5 restarts: exited with code 1")
	expect(t, "the rest follow", watch(tracker, d, all, clock.after(4*time.Minute)),
		"service.degraded: 0 of 3 allocs ready for the last 5m0s; "+
			"alloc 0 gave up after 5 restarts: exited with code 1; 2 more not ready")
	expect(t, "one comes back", watch(tracker, d, one, clock.after(time.Minute)))
	expect(t, "and goes again", watch(tracker, d, all, clock.after(time.Minute)))
}

// A rolling update is short of its count by design, and deploy.failed reports
// the one that does not finish. An episode already under way keeps its clock.
func TestARolloutSpeaksForItself(t *testing.T) {
	clock := newDeployClock()
	d := deployService("nginx:1.27", 2)
	tracker := primedTracker(d, clock)
	short := with(d, 1, func(r *AllocRecord) { r.State = AllocPending })
	rolling := true
	inRollout := func(string) bool { return rolling }
	observe := func(at time.Time) []string {
		return said(tracker.observe([]Desired{d}, short, inRollout, at))
	}

	rolling = false
	expect(t, "short, before any rollout", observe(clock.after(time.Second)))
	rolling = true
	expect(t, "five minutes into a rollout", observe(clock.after(5*time.Minute)))
	rolling = false
	expect(t, "the rollout over and the service still short", observe(clock.after(time.Second)),
		"service.degraded: 1 of 2 allocs ready for the last 5m1s; alloc 1 is pending")
}

// A service scaled to zero is not short of anything, and stopping one that
// was degraded ends the matter without an all-clear nobody is owed.
func TestAStoppedServiceIsNotDegraded(t *testing.T) {
	clock := newDeployClock()
	d := deployService("nginx:1.27", 1)
	tracker := primedTracker(d, clock)
	down := with(d, 0, gaveUp)

	watch(tracker, d, down, clock.after(time.Second))
	if got := watch(tracker, d, down, clock.after(time.Minute)); len(got) != 1 {
		t.Fatalf("the service was not announced as degraded: %q", got)
	}

	stopped := d
	stopped.Count = 0
	expect(t, "scaled to zero", watch(tracker, stopped, down, clock.after(time.Minute)))
	expect(t, "started again and whole",
		watch(tracker, d, allocsOf(d, AllocRunning, 1), clock.after(time.Minute)))
	expect(t, "and a minute later",
		watch(tracker, d, allocsOf(d, AllocRunning, 1), clock.after(time.Minute)))
}

// What a daemon that has just started finds (PRD v1.126). Trouble already on
// the record was announced by the daemon that watched it begin, so only its
// recovery is sent; everything else gets the same minute as at any other
// time, which is what makes a reboot silent and a service that does not come
// back from one loud.
func TestWhatAStartingDaemonFindsShort(t *testing.T) {
	checked := deployService("nginx:1.27", 1)
	checked.Check = &HealthCheck{Type: HealthTCP}
	plain := deployService("nginx:1.27", 1)

	cases := []struct {
		name string
		d    Desired
		// found is the alloc as the first pass finds it, given when the
		// daemon started.
		found func(started time.Time) func(*AllocRecord)
		// heals is whether the alloc is running and healthy ten seconds in.
		heals bool
		want  []string
	}{
		{
			"an alloc that had already given up, still down",
			plain,
			func(started time.Time) func(*AllocRecord) {
				return func(r *AllocRecord) { gaveUp(r); r.UpdatedAt = started.Add(-time.Hour) }
			},
			false, nil,
		},
		{
			"an alloc that had already given up, fixed after the restart",
			plain,
			func(started time.Time) func(*AllocRecord) {
				return func(r *AllocRecord) { gaveUp(r); r.UpdatedAt = started.Add(-time.Hour) }
			},
			true, []string{"service.recovered: 1 alloc ready again"},
		},
		{
			"a check that was already failing, passing after the restart",
			checked,
			func(started time.Time) func(*AllocRecord) {
				return func(r *AllocRecord) { r.FailingSince = started.Add(-time.Hour) }
			},
			true, []string{"service.recovered: 1 alloc ready again"},
		},
		{
			// A reboot: every service is short for a few seconds.
			"an alloc being recovered after a reboot",
			plain,
			func(time.Time) func(*AllocRecord) {
				return func(r *AllocRecord) { r.State = AllocBackoff }
			},
			true, nil,
		},
		{
			"an alloc that cannot start after a reboot",
			plain,
			func(time.Time) func(*AllocRecord) {
				return func(r *AllocRecord) {
					r.State, r.LastExitReason = AllocPending, ExitImageFailed
					r.LastExitMessage = "pull nginx:1.27: connection refused"
				}
			},
			false,
			[]string{"service.degraded: 0 of 1 allocs ready for the last 1m0s; " +
				"alloc 0 cannot start: its image could not be fetched: pull nginx:1.27: connection refused"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := newDeployClock()
			tracker := newDegradedTracker(true, clock.at)
			found := with(tc.d, 0, tc.found(clock.at))
			after := found
			if tc.heals {
				after = with(tc.d, 0, func(r *AllocRecord) { r.Healthy = true })
			}

			var got []string
			got = append(got, watch(tracker, tc.d, found, clock.after(time.Second))...)
			got = append(got, watch(tracker, tc.d, after, clock.after(10*time.Second))...)
			got = append(got, watch(tracker, tc.d, after, clock.after(50*time.Second))...)
			got = append(got, watch(tracker, tc.d, after, clock.after(time.Minute))...)
			expect(t, "over the first two minutes", got, tc.want...)
		})
	}
}

// An alloc that never passes its first check was never healthy, so it never
// became unhealthy and service.unhealthy never fired for it. The service is
// short all the same, where that can be known.
func TestAnAllocThatNeverBecameHealthyMakesTheServiceShort(t *testing.T) {
	d := deployService("nginx:1.27", 1)
	d.Check = &HealthCheck{Type: HealthTCP}

	cases := []struct {
		name    string
		probing bool
		want    []string
	}{
		{"with a prober", true,
			[]string{"service.degraded: 0 of 1 allocs ready for the last 1m0s; alloc 0 has not passed its health check"}},
		// Nothing is ever marked healthy on a node that does not probe.
		{"without a prober, running is all that can be known", false, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := newDeployClock()
			tracker := newDegradedTracker(tc.probing, clock.at)
			healthy := with(d, 0, func(r *AllocRecord) { r.Healthy = true })
			watch(tracker, d, healthy, clock.after(0))

			// Recreated by a scale or a recovery: running, never probed.
			fresh := allocsOf(d, AllocRunning, 1)
			watch(tracker, d, fresh, clock.after(time.Second))
			expect(t, "a minute on", watch(tracker, d, fresh, clock.after(time.Minute)), tc.want...)
		})
	}
}

// What an alloc that is not ready is doing, as every event that has to
// explain a short service says it (PRD v1.126): which init step, which step
// of the create path, which restart.
func TestWhatAnAllocThatIsNotReadyIsDoing(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	plain := deployService("nginx:1.27", 2)
	staged := plain
	staged.Init = []InitContainer{{Name: "schema"}, {Name: "migrate"}, {Name: "seed"}}
	migrateFailed := `init "migrate" (2 of 3) exited with code 1`

	leader := func(change func(*AllocRecord)) map[string]AllocRecord {
		rec := AllocRecord{ID: AllocID("shop", "web", 0), Project: "shop", Service: "web", SpecHash: SpecHash(staged)}
		change(&rec)
		return map[string]AllocRecord{rec.ID: rec}
	}

	cases := []struct {
		name    string
		d       Desired
		records map[string]AllocRecord
		index   int
		want    string
	}{
		{
			"an init step still running, and for how long",
			staged, leader(func(r *AllocRecord) {
				r.State, r.InitName, r.InitStep = AllocInit, "migrate", 1
				r.InitStartedAt = now.Add(-(4*time.Minute + 12*time.Second))
			}), 0,
			`alloc 0 is running init step "migrate" (2 of 3), for 4m12s`,
		},
		{
			"an init step that failed until the budget ran out",
			staged, leader(func(r *AllocRecord) {
				r.State, r.Restarts, r.InitName, r.InitStep = AllocFailed, 5, "migrate", 1
				r.LastExitReason, r.LastExitMessage = ExitInitFailed, migrateFailed
			}), 0,
			`alloc 0 gave up after 5 restarts: ` + migrateFailed + `, before its task could start`,
		},
		{
			"an init step that timed out and will be retried",
			staged, leader(func(r *AllocRecord) {
				r.State, r.Restarts, r.NextRestartAt = AllocBackoff, 1, now.Add(30*time.Second)
				r.LastExitReason = ExitInitTimeout
				r.LastExitMessage = `init "migrate" (2 of 3) exceeded its 5m0s timeout`
			}), 0,
			`alloc 0 is waiting to restart (2 of 5, in 30s): ` +
				`init "migrate" (2 of 3) exceeded its 5m0s timeout, before its task could start`,
		},
		{
			"a follower while the leader's sequence runs",
			staged, leader(func(r *AllocRecord) { r.State, r.InitName, r.InitStep = AllocInit, "migrate", 1 }), 1,
			`alloc 1 is waiting for init step "migrate" (2 of 3) on alloc 0`,
		},
		{
			"a follower of a sequence that failed",
			staged, leader(func(r *AllocRecord) {
				r.State, r.InitName, r.LastExitReason = AllocFailed, "migrate", ExitInitFailed
			}), 1,
			`alloc 1 is waiting for the init sequence, which failed at "migrate" on alloc 0`,
		},
		{
			"a follower before the leader exists",
			staged, nil, 1,
			"alloc 1 is waiting for alloc 0 to run the init sequence",
		},
		{
			"an alloc of a service with no init that does not exist yet",
			plain, nil, 1,
			"alloc 1 has not been created",
		},
		{
			"a create path that failed at the image",
			plain, leader(func(r *AllocRecord) {
				r.State, r.LastExitReason = AllocPending, ExitImageFailed
				r.LastExitMessage = "pull nginx:1.27: manifest unknown"
			}), 0,
			"alloc 0 cannot start: its image could not be fetched: pull nginx:1.27: manifest unknown",
		},
		{
			"a create path that failed at a secret",
			plain, leader(func(r *AllocRecord) {
				r.State, r.LastExitReason = AllocPending, ExitSecretsFailed
				r.LastExitMessage = "secret:shop/db-password is not set"
			}), 0,
			"alloc 0 cannot start: a secret did not resolve: secret:shop/db-password is not set",
		},
		{
			"an alloc that is simply not started yet",
			plain, leader(func(r *AllocRecord) { r.State = AllocPending }), 0,
			"alloc 0 is pending",
		},
		{
			"an OOM kill waiting on its restart",
			plain, leader(func(r *AllocRecord) {
				r.State, r.LastExitReason = AllocBackoff, ExitOOMKilled
				r.LastExitMessage = "exceeded its 256 MiB memory limit"
			}), 0,
			"alloc 0 is waiting to restart (1 of 5): OOM-killed: exceeded its 256 MiB memory limit",
		},
		{
			"a running alloc that fails its check",
			plain, leader(func(r *AllocRecord) { r.State, r.HealthMessage = AllocRunning, "connection refused" }), 0,
			"alloc 0 is failing its health check: connection refused",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := allocTrouble(tc.d, tc.records, tc.index, "", now); got != tc.want {
				t.Errorf("trouble = %q\n   want   %q", got, tc.want)
			}
		})
	}
}

// A new step on the create path must come with its words. Without them an
// alloc that failed there would read "cannot start: <error>" with nothing to
// say which step it was.
func TestEveryCreateStepCanBeNamed(t *testing.T) {
	for _, phase := range []applyPhase{
		phaseImage, phaseVolume, phasePassthrough, phaseSecrets,
		phaseFiles, phaseNetwork, phaseCreate, phaseStart,
	} {
		if startFailures[phase.reason] == "" {
			t.Errorf("the %s step (%s) has no description in startFailures", phase.what, phase.reason)
		}
	}
}

// service.crashed for a failed init step says the task never started: "a
// migration failed" and "the service is not running" are different news.
func TestACrashedInitStepSaysTheTaskNeverStarted(t *testing.T) {
	record := AllocRecord{
		Index: 0, State: AllocBackoff, InitName: "migrate", InitStep: 1, LastExitCode: 1,
		LastExitReason: ExitInitFailed, LastExitMessage: `init "migrate" (2 of 3) exited with code 1`,
	}
	want := `alloc 0 init "migrate" (2 of 3) exited with code 1, before its task could start`
	if got := crashMessage(record); got != want {
		t.Errorf("crashMessage = %q\n   want %q", got, want)
	}
}
