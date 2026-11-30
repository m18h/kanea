package reconciler

import (
	"fmt"
	"time"

	"github.com/m18h/kanea/internal/notify"
)

const (
	// DegradedAfter is how long a service must be short of its declared
	// count before service.degraded is sent (PRD v1.126). It is the time the
	// restart policy gets to fix things on its own: a crash that the first
	// restart cures is one service.crashed and nothing more.
	DegradedAfter = time.Minute
	// RecoveredAfter is how long a service must be whole again before
	// service.recovered is sent and the episode is forgotten. A crash loop is
	// ready for a moment between crashes; without this it would announce a
	// recovery on every lap, and start a fresh DegradedAfter each time, so it
	// would never be reported as degraded at all.
	RecoveredAfter = time.Minute
)

// episode is one stretch of a service being short of its declared count.
type episode struct {
	// since is when the service was first seen short. Zero when that was
	// before this daemon started, which is a time nobody measured.
	since time.Time
	// readySince is when the service was last seen whole, and zero while it
	// is short. The episode ends when it has been whole for RecoveredAfter.
	readySince time.Time
	// announced means service.degraded was sent, by this daemon or (as far
	// as the record can tell) by the one before it. Only an announced episode
	// sends service.recovered: an alert nobody received needs no all-clear.
	announced bool
	// announcedDown means the reader has been told nothing is ready. Losing
	// the last ready alloc is said once more, because degraded and down are
	// different pages.
	announcedDown bool
}

// degradedTracker turns "fewer allocs ready than declared" into
// service.degraded and service.recovered (PRD v1.126).
//
// These are the service-level pair the alloc-level events could not be. A
// crash had no all-clear, an alloc that could not start outside a rollout
// said nothing, and one that never passed its first health check was never
// "unhealthy" because it had never been healthy.
//
// Like the deploy tracker it is in memory, bounded by the declared services
// and costs no Store write; unlike it, only services in an episode are held.
type degradedTracker struct {
	probing bool
	// started is when this daemon's reconciler was built, the line between
	// trouble it watched begin and trouble it found.
	started time.Time
	// primed is false until the first pass has run.
	primed   bool
	episodes map[string]episode
}

func newDegradedTracker(probing bool, started time.Time) *degradedTracker {
	return &degradedTracker{probing: probing, started: started, episodes: map[string]episode{}}
}

// observe runs once per pass, after the deploy tracker. rolling reports
// whether a service has a rollout in flight: those are skipped whole, clocks
// included, because a rolling update is short by design and the deploy events
// report the one that does not finish.
func (t *degradedTracker) observe(
	desired []Desired, records map[string]AllocRecord, rolling func(key string) bool, now time.Time,
) []notify.Event {
	var events []notify.Event
	declared := make(map[string]struct{}, len(desired))
	for _, d := range desired {
		key := d.Project + "/" + d.Service
		declared[key] = struct{}{}
		// A service scaled to zero is not short of anything. An episode it
		// was in ends without a word: stopping it was somebody's decision.
		if d.Count == 0 {
			delete(t.episodes, key)
			continue
		}
		if rolling(key) {
			continue
		}

		ready := t.ready(d, records)
		ep, open := t.episodes[key]
		if ready >= d.Count {
			if !open {
				continue
			}
			if ep.readySince.IsZero() {
				ep.readySince = now
			}
			if now.Sub(ep.readySince) < RecoveredAfter {
				t.episodes[key] = ep
				continue
			}
			if ep.announced {
				events = append(events, recoveredEvent(d, ep, now))
			}
			delete(t.episodes, key)
			continue
		}

		if !open {
			ep = episode{since: now}
			// Found short by a daemon that has just started, with the trouble
			// already on the record: the daemon before this one saw it begin.
			// Announcing it again would be one message per broken service on
			// every restart of kanead (the cert.issued lesson, v1.121).
			if !t.primed && t.predates(d, records) {
				ep = episode{announced: true, announcedDown: ready == 0}
			}
		}
		ep.readySince = time.Time{}
		switch {
		case !ep.announced && now.Sub(ep.since) >= DegradedAfter:
			ep.announced, ep.announcedDown = true, ready == 0
			events = append(events, t.degradedEvent(d, records, ready, ep, now))
		case ep.announced && !ep.announcedDown && ready == 0:
			ep.announcedDown = true
			events = append(events, t.degradedEvent(d, records, ready, ep, now))
		}
		t.episodes[key] = ep
	}

	for key := range t.episodes {
		if _, ok := declared[key]; !ok {
			delete(t.episodes, key)
		}
	}
	t.primed = true
	return events
}

// ready counts the allocs that are ready, on whatever spec they run.
func (t *degradedTracker) ready(d Desired, records map[string]AllocRecord) int {
	n := 0
	for i := range d.Count {
		if allocReady(d, records[AllocID(d.Project, d.Service, i)], t.probing) {
			n++
		}
	}
	return n
}

// predates reports whether a service's trouble is recorded as older than this
// daemon: an alloc that had already given up, or a check that was already
// failing. Those are the two states that persist; a crash in backoff or an
// alloc that cannot start either clears or turns into one of them, and gets
// DegradedAfter like any other.
func (t *degradedTracker) predates(d Desired, records map[string]AllocRecord) bool {
	for i := range d.Count {
		rec, ok := records[AllocID(d.Project, d.Service, i)]
		if !ok || allocReady(d, rec, t.probing) {
			continue
		}
		switch {
		case rec.State == AllocFailed && rec.UpdatedAt.Before(t.started):
			return true
		case rec.State == AllocRunning && !rec.FailingSince.IsZero() && rec.FailingSince.Before(t.started):
			return true
		}
	}
	return false
}

// degradedEvent says how short the service is, for how long, and what the
// first alloc that is not ready is doing.
func (t *degradedTracker) degradedEvent(
	d Desired, records map[string]AllocRecord, ready int, ep episode, now time.Time,
) notify.Event {
	message := fmt.Sprintf("%d of %d allocs ready", ready, d.Count)
	if !ep.since.IsZero() {
		message += " for the last " + outage(now.Sub(ep.since))
	}

	first, others := -1, 0
	for i := range d.Count {
		if allocReady(d, records[AllocID(d.Project, d.Service, i)], t.probing) {
			continue
		}
		if first < 0 {
			first = i
		} else {
			others++
		}
	}
	if first >= 0 {
		message += "; " + allocTrouble(d, records, first, "", now)
	}
	if others > 0 {
		message += fmt.Sprintf("; %d more not ready", others)
	}
	return notify.NewEvent(notify.EventServiceDegraded, d.Project, d.Service, message, now).
		WithDetail(fmt.Sprintf("%d/%d", ready, d.Count))
}

// recoveredEvent closes an announced episode. The duration runs to when the
// service became whole, not to now: the RecoveredAfter it then waited out is
// the tracker's caution, not part of the outage.
func recoveredEvent(d Desired, ep episode, now time.Time) notify.Event {
	message := allocCount(d.Count) + " ready again"
	if !ep.since.IsZero() {
		message += " after " + outage(ep.readySince.Sub(ep.since))
	}
	return notify.NewEvent(notify.EventServiceRecovered, d.Project, d.Service, message, now).
		WithDetail(fmt.Sprintf("%d/%d", d.Count, d.Count))
}
