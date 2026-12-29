// Package autoupdate follows the image tag a service declares and pins the
// digest behind it when it moves (PRD §6.2 R19).
//
// This is the feature people run watchtower for, and it is deliberately not
// built the way watchtower is. Nothing here talks to the container runtime,
// creates a container or stops one. It resolves a tag, writes one field on the
// desired state, and lets the reconciler converge; the same seam §10.2's
// pipeline uses to deploy a built image, and the same relationship the
// autoscaler has with the scheduler: *it is not a second deployer, it writes a
// digest and something else does the work.*
//
// What that buys is that an automatic update is not a special kind of deploy.
// It rolls with `max_parallel`, waits `min_healthy`, is gated by the service's
// health check and trips the same circuit breaker, because it *is* an ordinary
// deploy that nobody typed.
package autoupdate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"

	"github.com/m18h/kanea/internal/notify"
	"github.com/m18h/kanea/internal/reconciler"
	"github.com/m18h/kanea/internal/runtime"
	"github.com/m18h/kanea/internal/store"
)

// Store is the slice of the state store this package needs: read the services
// and allocs, write one field back.
type Store interface {
	store.Reader
	store.Applier
}

// Resolver reports what an image reference points at in its registry now.
type Resolver interface {
	ResolveRemote(ctx context.Context, img runtime.ImageRef) (string, error)
}

// Secrets resolves the registry credential a service names.
type Secrets interface {
	Resolve(ctx context.Context, ref string) ([]byte, error)
}

// Config configures the watcher.
type Config struct {
	Store    Store
	Resolver Resolver
	// Secrets may be nil; a service naming a credential is then skipped with a
	// logged error rather than polled anonymously, because an anonymous poll of
	// a private repository fails in a way that reads like the tag vanished.
	Secrets Secrets
	Logger  *slog.Logger
	// Emit publishes update events (§11). Optional.
	Emit func(notify.Event)
	// Tick is how often the watcher looks for work. It is not the poll
	// interval: each service has its own, and this only bounds how late a due
	// poll can be.
	Tick time.Duration
	// Now is injectable for tests.
	Now func() time.Time
	// Wake is signalled after a pin so the reconciler converges promptly
	// instead of waiting out its own interval. Optional.
	Wake chan<- struct{}
	// Note tells the reconciler that a pin it is about to roll came from here,
	// for its deploy.started (PRD v1.125). Optional.
	Note func(project, service, note string)
}

// DefaultTick bounds how late a due poll can be.
const DefaultTick = time.Minute

// checkFailuresBeforeEvent is how many registry checks must fail in a row
// before image.check_failed fires (PRD v1.138). One is weather: a registry
// that timed out or answered 429 once is asked again an interval later and
// usually answers. Two in a row, an interval apart, is a credential that
// stopped working or a repository that moved, and nothing else says so,
// because the service goes on running the image it has.
const checkFailuresBeforeEvent = 2

// maxCheckError bounds the stored text of a failed check: it is a registry's
// answer, and it is written to the Store. The end is what is kept, because
// that is where the status is ("... 401 Unauthorized").
const maxCheckError = 240

// Watcher polls registries and pins digests.
type Watcher struct {
	store    Store
	resolver Resolver
	secrets  Secrets
	log      *slog.Logger
	emit     func(notify.Event)
	tick     time.Duration
	now      func() time.Time
	wake     chan<- struct{}
	note     func(project, service, note string)
}

// New builds a watcher.
func New(cfg Config) (*Watcher, error) {
	if cfg.Store == nil {
		return nil, errors.New("autoupdate: a store is required")
	}
	if cfg.Resolver == nil {
		return nil, errors.New("autoupdate: a resolver is required")
	}
	w := &Watcher{
		store:    cfg.Store,
		resolver: cfg.Resolver,
		secrets:  cfg.Secrets,
		log:      cfg.Logger,
		emit:     cfg.Emit,
		tick:     cfg.Tick,
		now:      cfg.Now,
		wake:     cfg.Wake,
		note:     cfg.Note,
	}
	if w.log == nil {
		w.log = slog.New(slog.DiscardHandler)
	}
	if w.emit == nil {
		w.emit = func(notify.Event) {}
	}
	if w.tick <= 0 {
		w.tick = DefaultTick
	}
	if w.now == nil {
		w.now = time.Now
	}
	return w, nil
}

// Run polls until the context is cancelled.
func (w *Watcher) Run(ctx context.Context) error {
	ticker := time.NewTicker(w.tick)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := w.Once(ctx); err != nil && !errors.Is(err, context.Canceled) {
				// A sweep failure is never fatal: a registry that is down now
				// is a registry that may be up in a minute, and a watcher that
				// exited would stop updating every other service too.
				w.log.Warn("auto-update sweep failed", "error", err)
			}
		}
	}
}

// Once runs a single sweep.
func (w *Watcher) Once(ctx context.Context) error {
	services, err := w.services(ctx)
	if err != nil {
		return err
	}
	if len(services) == 0 {
		return nil
	}

	allocs, err := w.allocs(ctx)
	if err != nil {
		return err
	}

	for _, svc := range services {
		if err := w.sweepOne(ctx, svc.desired, svc.index, allocs); err != nil {
			if errors.Is(err, context.Canceled) {
				return err
			}
			w.log.Warn("auto-update failed",
				"service", key(svc.desired), "error", err)
		}
	}
	return nil
}

// sweepOne advances one service by at most one step.
//
// A service with an update in flight is never polled: settling the one that is
// running matters more than noticing the next one, and stacking a second pin
// on top of an unconverged deploy is how a bad image gets a rollback target
// that is also bad.
func (w *Watcher) sweepOne(ctx context.Context, d reconciler.Desired, index uint64,
	allocs map[string][]reconciler.AllocRecord,
) error {
	if !d.Update.Auto {
		return nil
	}
	if d.ImageUpdatedAt.IsZero() {
		// A stopped service is not polled (v1.138). Nothing of it runs, so
		// there is nothing a new digest could reach, and `kanea start` is an
		// apply: it clears the check clock, and the next sweep resolves the
		// tag before the first alloc is planned twice. Polling it anyway asked
		// a registry about a service nobody was running, and for one whose
		// credential had expired it logged the refusal every interval, for
		// as long as the service stayed stopped.
		if d.Count == 0 {
			return nil
		}
		return w.pollIfDue(ctx, d, index)
	}
	return w.settle(ctx, d, index, allocs[key(d)])
}

// settle decides an in-flight update: converged, or out of time.
func (w *Watcher) settle(ctx context.Context, d reconciler.Desired, index uint64,
	allocs []reconciler.AllocRecord,
) error {
	switch {
	case converged(d, allocs):
		// The rollback target is dropped rather than kept: it is only useful
		// while there is doubt, and a stale one would revert a later failure
		// to an image two updates old.
		updated := d
		updated.RollbackImage = ""
		updated.ImageUpdatedAt = time.Time{}
		if err := w.write(ctx, updated, index); err != nil {
			return err
		}
		w.log.Info("auto-update converged", "service", key(d), "image", d.PinnedImage)
		// RollbackImage is the digest this update replaced. It is empty for a
		// first pin, where the service ran the bare tag and the digest behind
		// it was never recorded, so the message then names only the new image
		// rather than guess at the old one.
		message := fmt.Sprintf("updated to %s", d.PinnedImage)
		if d.RollbackImage != "" {
			message = fmt.Sprintf("updated from %s to %s", d.RollbackImage, d.PinnedImage)
		}
		w.publish(notify.EventImageUpdated, d, message)
		return nil

	case w.now().Sub(d.ImageUpdatedAt) < d.Update.RevertDeadline():
		return nil // still within its deadline; leave it alone
	}

	// Out of time. Revert to what was running, which is the whole reason the
	// previous reference was kept: unattended is exactly the case where nobody
	// is watching to notice and fix it.
	failed := d.PinnedImage
	reverted := d
	reverted.PinnedImage = d.RollbackImage
	reverted.RollbackImage = ""
	reverted.ImageUpdatedAt = time.Time{}
	// Not retried on the next tick: ImageCheckedAt stays where the poll left
	// it, so the same broken digest is not re-pinned a minute later. It will be
	// tried again one interval on, by which time the tag may have moved again.
	if err := w.write(ctx, reverted, index); err != nil {
		return err
	}
	w.noteDeploy(d, "auto-update reverted")
	w.log.Warn("auto-update did not converge; reverting",
		"service", key(d), "failed", failed, "reverted_to", reverted.RunImage())
	w.publish(notify.EventImageUpdateFailed, d,
		fmt.Sprintf("%s did not become healthy within %s; reverted to %s",
			failed, d.Update.RevertDeadline(), reverted.RunImage()))
	return nil
}

// pollIfDue re-resolves the tag when the interval has elapsed.
func (w *Watcher) pollIfDue(ctx context.Context, d reconciler.Desired, index uint64) error {
	if !d.ImageCheckedAt.IsZero() && w.now().Sub(d.ImageCheckedAt) < d.Update.PollInterval() {
		return nil
	}

	pinned, err := ResolvePin(ctx, w.resolver, w.secrets, d)
	if err != nil {
		if ctx.Err() != nil {
			return err // the daemon is stopping; the registry did not fail
		}
		// The check is still recorded, so an unreachable registry is retried on
		// the service's own interval rather than on every tick. The count and
		// the text ride on that same write, so a failing check costs the Store
		// nothing it was not already paying.
		checked := d
		checked.ImageCheckedAt = w.now()
		checked.ImageCheckFailures = d.ImageCheckFailures + 1
		checked.ImageCheckError = boundedError(err)
		if writeErr := w.write(ctx, checked, index); writeErr != nil {
			return writeErr
		}
		// Exactly at the threshold, so it is said once: the count is in the
		// record, and a restart of kanead neither repeats it nor forgets it.
		if checked.ImageCheckFailures == checkFailuresBeforeEvent {
			w.publish(notify.EventImageCheckFailed, d, fmt.Sprintf(
				"the registry check for %s has failed %d times in a row: %s; the service keeps "+
					"running %s and will not follow its tag until a check succeeds",
				d.Image, checked.ImageCheckFailures, checked.ImageCheckError, d.RunImage()))
		}
		return err
	}

	updated := d
	updated.ImageCheckedAt = w.now()
	updated.ImageCheckFailures, updated.ImageCheckError = 0, ""
	if pinned == d.PinnedImage {
		// Nothing moved; just record the check.
		if err := w.write(ctx, updated, index); err != nil {
			return err
		}
		w.announceRecovery(d)
		return nil
	}

	updated.RollbackImage = d.PinnedImage
	updated.PinnedImage = pinned
	updated.ImageUpdatedAt = w.now()
	if err := w.write(ctx, updated, index); err != nil {
		return err
	}
	w.announceRecovery(d)
	w.noteDeploy(d, "auto-update")

	w.log.Info("auto-update pinned a new digest",
		"service", key(d), "image", pinned, "previous", d.RunImage())
	w.wakeReconciler()
	return nil
}

// announceRecovery closes an image.check_failed that was announced. d is the
// record as it was read, before the successful check cleared its count: below
// the threshold nothing was said, so there is nothing to take back.
func (w *Watcher) announceRecovery(d reconciler.Desired) {
	if d.ImageCheckFailures < checkFailuresBeforeEvent {
		return
	}
	w.log.Info("auto-update check recovered", "service", key(d), "failed_checks", d.ImageCheckFailures)
	w.publish(notify.EventImageCheckRecovered, d, fmt.Sprintf(
		"the registry check for %s succeeds again, after %d failed in a row",
		d.Image, d.ImageCheckFailures))
}

// boundedError is a failed check's text, cut to maxCheckError from the front.
func boundedError(err error) string {
	text := err.Error()
	if len(text) <= maxCheckError {
		return text
	}
	return "..." + text[len(text)-maxCheckError:]
}

// noteDeploy says where a pin came from, after the write that made it.
func (w *Watcher) noteDeploy(d reconciler.Desired, text string) {
	if w.note != nil {
		w.note(d.Project, d.Service, text)
	}
}

// converged reports whether every alloc is running the pinned image and is as
// healthy as the service can be known to be.
//
// The health half is conditional on purpose. AllocRecord.Healthy is only ever
// written by a probe, so a service with no `check` block has it false for every
// alloc for its whole life: testing it unconditionally would call every
// check-free service permanently failed and revert every update it ever made.
// Without a check, "running and not crash-looping" is the strongest true
// statement available, and it is the same standard the rest of the reconciler
// applies.
func converged(d reconciler.Desired, allocs []reconciler.AllocRecord) bool {
	want := reconciler.SpecHash(d)
	count := 0
	for _, a := range allocs {
		if a.SpecHash != want || a.State != reconciler.AllocRunning {
			continue
		}
		if d.Check != nil && !a.Healthy {
			continue
		}
		count++
	}
	return count >= d.Count && d.Count > 0
}

// ResolvePin is how a declared tag becomes the digest a container is built
// from: resolve it in its registry under the service's own credential, then
// write it back as a canonical `name@sha256:...` reference.
//
// Exported because the apply path needs the same answer (PRD v1.114). An apply
// that changes the tag of an auto-updating service drops the pin, and the pin
// is SpecHash material, so without this the apply rolled every alloc onto the
// bare tag and the watcher's next poll rolled them all again a minute later -
// two deploys for one release, and on a service with init containers two runs
// of its migrations. The resolve lives here, in one function with one caller
// each side, because a tag resolved two ways is two different hashes.
func ResolvePin(
	ctx context.Context, resolver Resolver, secrets Secrets, d reconciler.Desired,
) (string, error) {
	auth, err := resolveAuth(ctx, secrets, d)
	if err != nil {
		return "", err
	}
	raw, err := resolver.ResolveRemote(ctx, runtime.ImageRef{
		Project: d.Project, Ref: d.Image, Auth: auth,
	})
	if err != nil {
		// Not wrapped with the reference again: the driver's error names it,
		// and this text is what image.check_failed and `kanea describe` print.
		return "", err
	}
	return pinDigest(d.Image, raw)
}

// pinDigest composes the digest-pinned reference for a tag.
//
// The tag is dropped rather than kept alongside: `repo:tag@sha256:…` is legal
// and reads as though the tag is meaningful, when only the digest is consulted.
func pinDigest(image, raw string) (string, error) {
	named, err := reference.ParseDockerRef(image)
	if err != nil {
		return "", fmt.Errorf("image reference %q: %w", image, err)
	}
	canonical, err := reference.WithDigest(reference.TrimNamed(named), digest.Digest(raw))
	if err != nil {
		return "", fmt.Errorf("pin %q at %s: %w", image, raw, err)
	}
	return canonical.String(), nil
}

type serviceRecord struct {
	desired reconciler.Desired
	index   uint64
}

// services reads every service that has auto-update turned on.
func (w *Watcher) services(ctx context.Context) ([]serviceRecord, error) {
	var out []serviceRecord
	opts := store.ListOptions{}
	for {
		// Records rather than ListValues: the index is what makes the write
		// back a compare-and-set instead of a clobber.
		values, page, err := store.ListValues[reconciler.Desired](ctx, w.store, store.KindService, opts)
		if err != nil {
			return nil, fmt.Errorf("list services: %w", err)
		}
		for i, d := range values {
			if d.Update.Auto {
				out = append(out, serviceRecord{desired: d, index: page.Records[i].Index})
			}
		}
		if !page.More || page.NextAfter == "" {
			return out, nil
		}
		opts.After = page.NextAfter
	}
}

// allocs indexes alloc records by "project/service".
func (w *Watcher) allocs(ctx context.Context) (map[string][]reconciler.AllocRecord, error) {
	out := map[string][]reconciler.AllocRecord{}
	opts := store.ListOptions{}
	for {
		values, page, err := store.ListValues[reconciler.AllocRecord](ctx, w.store, store.KindAlloc, opts)
		if err != nil {
			return nil, fmt.Errorf("list allocs: %w", err)
		}
		for _, a := range values {
			k := a.Project + "/" + a.Service
			out[k] = append(out[k], a)
		}
		if !page.More || page.NextAfter == "" {
			return out, nil
		}
		opts.After = page.NextAfter
	}
}

// auth resolves the registry credential, if one is named.
func resolveAuth(ctx context.Context, secrets Secrets, d reconciler.Desired) ([]byte, error) {
	if d.RegistryAuthRef == "" {
		return nil, nil
	}
	if secrets == nil {
		return nil, errors.New("service names a registry credential but no secret store is configured")
	}
	auth, err := secrets.Resolve(ctx, d.RegistryAuthRef)
	if err != nil {
		return nil, fmt.Errorf("registry credential %q: %w", d.RegistryAuthRef, err)
	}
	return auth, nil
}

// write updates the service record, refusing a lost update.
//
// Read-modify-write against the index it was read at, like every other partial
// update: an operator editing the spec while a poll is in flight must not have
// their change overwritten by a watcher that read the record first.
func (w *Watcher) write(ctx context.Context, d reconciler.Desired, index uint64) error {
	mut, err := store.UpdateMutation(store.KindService, key(d), d, index)
	if err != nil {
		return err
	}
	if _, err := w.store.Apply(ctx, mut); err != nil {
		return fmt.Errorf("update %s: %w", key(d), err)
	}
	return nil
}

func (w *Watcher) wakeReconciler() {
	if w.wake == nil {
		return
	}
	select {
	case w.wake <- struct{}{}:
	default: // a wake is already pending; one is enough
	}
}

func (w *Watcher) publish(name string, d reconciler.Desired, message string) {
	w.emit(notify.NewEvent(name, d.Project, d.Service, message, w.now()))
}

func key(d reconciler.Desired) string { return d.Project + "/" + d.Service }
