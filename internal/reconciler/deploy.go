package reconciler

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/m18h/kanea/internal/notify"
)

// DeployDeadline is how long a rollout may take before it is reported as
// failed (PRD v1.125). It is a reporting deadline and nothing else: the
// reconciler keeps converging after it, and a rollout that gets there late is
// still reported as a success.
//
// Fixed rather than configurable. It has to be longer than a slow image pull
// and a rolling update of a large service, and short enough that "the deploy
// did not come up" arrives while someone still remembers deploying.
const DeployDeadline = 10 * time.Minute

// rollout is what the tracker knows about one service's current spec.
type rollout struct {
	// hash is the SpecHash the service is being rolled to, or already runs.
	hash string
	// image and generation are kept so the next change can say what it was a
	// change of: the hash alone says only that something differs.
	image      string
	generation int
	// startedAt is when the reconciler first saw this hash. Zero for a
	// baseline, which has no start this daemon witnessed.
	startedAt time.Time
	// settled means nothing more will be said about this hash: it converged,
	// or it is a baseline.
	settled bool
	// failed means deploy.failed has been sent. The rollout is not settled:
	// the reconciler keeps trying, and a late convergence is still announced.
	failed bool
}

// deployNote is who changed a service, as the path that changed it put it.
type deployNote struct {
	text string
	// seq tells a note from a newer one for the same service, so a pass
	// discards exactly the notes it was shown.
	seq uint64
}

// deployTracker turns "the spec hash changed" and "the allocs caught up" into
// the deploy events (PRD v1.125).
//
// It lives in the reconciler because the reconciler is the only component
// that sees every rollout whatever started it (an apply, a pipeline, an
// auto-update, a restart) and the only one that knows how it ended. The API
// used to send deploy.succeeded the moment a spec was written, which is a
// statement about a Store write, and nothing sent deploy.failed at all.
//
// All of it is in memory: the state is derived from the Store and the allocs,
// costs no write (steady state writes nothing), and is bounded by the
// declared services.
type deployTracker struct {
	// probing is whether health checks run at all. Without a prober no alloc
	// is ever marked healthy, and waiting for one would fail every rollout.
	probing bool

	// mu guards notes and seq, which the API writes from its own goroutines.
	// rollouts and primed belong to the reconcile loop alone.
	mu    sync.Mutex
	notes map[string]deployNote
	seq   uint64

	// primed is false until the first pass has run. That pass is a baseline:
	// kanead does not know what it announced before it started, so a restart
	// records every service as it stands and says nothing (the lesson of
	// cert.issued, PRD v1.121).
	primed   bool
	rollouts map[string]rollout
}

func newDeployTracker(probing bool) *deployTracker {
	return &deployTracker{
		probing:  probing,
		notes:    map[string]deployNote{},
		rollouts: map[string]rollout{},
	}
}

// note records who changed a service. An empty text is not a note.
func (t *deployTracker) note(key, text string) {
	if text == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.seq++
	t.notes[key] = deployNote{text: text, seq: t.seq}
}

// pending is the notes as they stand before a pass reads the Store.
//
// Taken before the read on purpose. Every writer changes the Store first and
// leaves its note second, so a note this snapshot holds describes a change
// the pass is certain to see: the pass may use it, and may discard it when
// the change turned out not to be a rollout. A note that arrives mid-pass is
// not in the snapshot and waits for the next one, which is what stops a pass
// that began before the change from throwing its note away.
func (t *deployTracker) pending() map[string]deployNote {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.notes) == 0 {
		return nil
	}
	out := make(map[string]deployNote, len(t.notes))
	for key, n := range t.notes {
		out[key] = n
	}
	return out
}

// forget drops the notes a pass was shown, used or not. A note outlives the
// pass that saw it only if a newer one replaced it meanwhile, which is also
// what bounds the map: nothing stays in it for longer than two passes.
func (t *deployTracker) forget(seen map[string]deployNote) {
	if len(seen) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for key, n := range seen {
		if cur, ok := t.notes[key]; ok && cur.seq == n.seq {
			delete(t.notes, key)
		}
	}
}

// observe compares what is declared with what is running and returns the
// deploy events that follow. It is called once per pass, before planning, so
// deploy.started is published before the first action of the rollout it
// names.
func (t *deployTracker) observe(
	desired []Desired, records map[string]AllocRecord, notes map[string]deployNote, now time.Time,
) []notify.Event {
	defer t.forget(notes)

	var events []notify.Event
	declared := make(map[string]struct{}, len(desired))
	for _, d := range desired {
		key := d.Project + "/" + d.Service
		declared[key] = struct{}{}
		want := SpecHash(d)

		cur, known := t.rollouts[key]
		// A baseline, and a service scaled to zero, which has nothing to roll:
		// both are recorded as they stand, silently.
		if !t.primed || d.Count == 0 {
			t.rollouts[key] = rollout{
				hash: want, image: d.RunImage(), generation: d.Generation, settled: true,
			}
			continue
		}

		if !known || cur.hash != want {
			what := "new service running " + shortImage(d.RunImage())
			if known {
				what = changeOf(cur, d)
			}
			if n, ok := notes[key]; ok {
				what += ", " + n.text
			}
			cur = rollout{
				hash: want, image: d.RunImage(), generation: d.Generation, startedAt: now,
			}
			events = append(events, deployEvent(notify.EventDeployStarted, d, what, now))
		}
		if !cur.settled {
			var event *notify.Event
			cur, event = t.judge(cur, d, records, now)
			if event != nil {
				events = append(events, *event)
			}
		}
		t.rollouts[key] = cur
	}

	// A service that is no longer declared has no rollout to report on, and
	// dropping it here is what keeps the map bounded by the declared set.
	for key := range t.rollouts {
		if _, ok := declared[key]; !ok {
			delete(t.rollouts, key)
		}
	}
	t.primed = true
	return events
}

// judge decides whether an unsettled rollout has finished, failed, or is
// still in flight.
func (t *deployTracker) judge(
	cur rollout, d Desired, records map[string]AllocRecord, now time.Time,
) (rollout, *notify.Event) {
	ready := t.ready(d, cur.hash, records)
	elapsed := outage(now.Sub(cur.startedAt))

	if ready >= d.Count {
		cur.settled = true
		message := fmt.Sprintf("%s running %s", allocCount(ready), shortImage(d.RunImage()))
		if t.probing && d.Check.configured() {
			message += " and healthy"
		}
		event := deployEvent(notify.EventDeploySucceeded, d, message+" after "+elapsed, now)
		return cur, &event
	}
	if cur.failed {
		return cur, nil
	}

	var message string
	if rec, ok := exhausted(d, cur.hash, records); ok {
		// The alloc is out of restarts, so this rollout cannot finish on its
		// own: say so now rather than at the deadline.
		message = fmt.Sprintf("%s; gave up after %s; %d of %d allocs ready after %s",
			crashMessage(rec), restartCount(rec.Restarts), ready, d.Count, elapsed)
	} else if now.Sub(cur.startedAt) >= DeployDeadline {
		message = fmt.Sprintf("not converged after %s: %d of %d allocs ready; %s",
			elapsed, ready, d.Count, t.laggard(d, cur.hash, records))
	} else {
		return cur, nil
	}
	cur.failed = true
	event := deployEvent(notify.EventDeployFailed, d, message, now)
	return cur, &event
}

// ready counts the allocs that are running the wanted spec, and healthy where
// that can be known. It is the standard an auto-update settles by (§6.2 R19):
// a service with no check is as converged as "running" can say.
func (t *deployTracker) ready(d Desired, want string, records map[string]AllocRecord) int {
	n := 0
	for i := range d.Count {
		if t.isReady(d, want, records[AllocID(d.Project, d.Service, i)]) {
			n++
		}
	}
	return n
}

func (t *deployTracker) isReady(d Desired, want string, rec AllocRecord) bool {
	if rec.SpecHash != want || rec.State != AllocRunning {
		return false
	}
	return !t.probing || !d.Check.configured() || rec.Healthy
}

// exhausted finds an alloc of the wanted spec that has run out of restarts.
func exhausted(d Desired, want string, records map[string]AllocRecord) (AllocRecord, bool) {
	for i := range d.Count {
		rec, ok := records[AllocID(d.Project, d.Service, i)]
		if ok && rec.SpecHash == want && rec.State == AllocFailed {
			return rec, true
		}
	}
	return AllocRecord{}, false
}

// laggard says what the first alloc that is not ready is doing, which is the
// sentence a reader of "not converged" needs next.
func (t *deployTracker) laggard(d Desired, want string, records map[string]AllocRecord) string {
	for i := range d.Count {
		rec, ok := records[AllocID(d.Project, d.Service, i)]
		switch {
		case !ok:
			return fmt.Sprintf("alloc %d has not been created", i)
		case t.isReady(d, want, rec):
			continue
		case rec.SpecHash != want:
			return fmt.Sprintf("alloc %d is still on the previous spec", i)
		case rec.State != AllocRunning:
			out := fmt.Sprintf("alloc %d is %s", i, rec.State)
			if rec.LastExitMessage != "" {
				out += ": " + rec.LastExitMessage
			}
			return out
		case rec.HealthMessage != "":
			return fmt.Sprintf("alloc %d is failing its health check: %s", i, rec.HealthMessage)
		default:
			return fmt.Sprintf("alloc %d has not passed its health check", i)
		}
	}
	return "every alloc is ready"
}

// changeOf names what a new spec changed, as far as the tracker can tell from
// what it kept of the last one.
func changeOf(prev rollout, d Desired) string {
	switch {
	case prev.image != d.RunImage():
		return fmt.Sprintf("image %s → %s", shortImage(prev.image), shortImage(d.RunImage()))
	case prev.generation != d.Generation:
		return "restart"
	default:
		return "spec changed"
	}
}

// deployEvent builds a deploy event. The full image is the detail: the
// message shortens a digest, and a receiver that wants the exact reference
// should not have to guess the rest of it.
func deployEvent(name string, d Desired, message string, now time.Time) notify.Event {
	return notify.NewEvent(name, d.Project, d.Service, message, now).WithDetail(d.RunImage())
}

// shortDigest is how many hex digits of a digest a message shows: enough to
// tell two images apart at a glance, without turning a sentence into two
// lines of hash.
const shortDigest = 12

// shortImage trims a pinned reference's digest for a message.
func shortImage(ref string) string {
	const marker = "@sha256:"
	i := strings.Index(ref, marker)
	if i < 0 {
		return ref
	}
	if end := i + len(marker) + shortDigest; end < len(ref) {
		return ref[:end]
	}
	return ref
}

func allocCount(n int) string {
	if n == 1 {
		return "1 alloc"
	}
	return fmt.Sprintf("%d allocs", n)
}

func restartCount(n int) string {
	if n == 1 {
		return "1 restart"
	}
	return fmt.Sprintf("%d restarts", n)
}

// NoteDeploy records who changed a service, for the deploy.started the
// reconciler sends when it sees the change (PRD v1.125). It is how an actor
// reaches the event without being part of the spec: a name in the record
// would be hash discipline for a string no container runs. Safe to call from
// any goroutine, and never blocks on a pass.
//
// Callers write the Store first and note second, then wake the reconciler.
func (r *Reconciler) NoteDeploy(project, service, note string) {
	r.deploys.note(project+"/"+service, note)
}
