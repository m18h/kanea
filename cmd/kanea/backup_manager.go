package main

// The backup manager (PRD v1.46): the swappable owner of the replication
// pipeline. Before it, "which destination" was decided once at startup; now a
// PUT on /v1/settings/backup replaces the destination at runtime, and this is
// the machinery that makes the swap safe: the one property it must never give
// up is that a bad new destination cannot stop a working old one.

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/m18h/kanea/internal/api"
	"github.com/m18h/kanea/internal/backup"
	"github.com/m18h/kanea/internal/store"
)

// Effective sources for the settings view. sourceFile is the backup stanza
// of kanea.hcl: the seed a Store record wins over.
const (
	sourceStore = "store"
	sourceFile  = "file"
	sourceNone  = "none"
)

// destinationProbeTimeout bounds the swap's test write, so a black-hole
// endpoint cannot pin the settings handler.
const destinationProbeTimeout = 30 * time.Second

// backupManager implements api.Backups over a replaceable pipeline. It is
// always non-nil (a node can go unconfigured → configured at runtime now) so
// "nothing is configured" is ErrNotConfigured from a method rather than a nil
// interface, and the API maps it to the same 503 it always answered.
type backupManager struct {
	mu   sync.Mutex
	base context.Context //nolint:containedctx // the parent every replicator run derives from
	log  *slog.Logger
	// store is what the manager prunes while nothing replicates (v1.128).
	store  store.Store
	svc    *backupService
	cancel context.CancelFunc
	done   chan struct{}
	source string
}

func newBackupManager(st store.Store, log *slog.Logger) *backupManager {
	return &backupManager{store: st, log: log, source: sourceNone}
}

// adopt installs a pipeline without probing it: the startup path, where the
// destination was either running yesterday or written by the operator into
// the unit, and where a down bucket must not keep the daemon from starting.
func (m *backupManager) adopt(svc *backupService, source string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.svc, m.source = svc, source
}

// run launches whatever is adopted and holds the manager's parent context.
// Called once, alongside the other daemon goroutines; on shutdown it waits for
// the running replicator's final ship.
func (m *backupManager) run(ctx context.Context) {
	m.mu.Lock()
	m.base = ctx
	if m.cancel == nil {
		m.launchLocked()
	}
	m.mu.Unlock()

	<-ctx.Done()
	m.mu.Lock()
	done := m.done
	m.mu.Unlock()
	if done != nil {
		// Run's own shutdown path bounds the final ship at 30 s.
		<-done
	}
}

// launchLocked starts the current pipeline: the replicator, or with no
// destination the loop that drops the change records nothing will ever ship
// (v1.128). Both run under the same cancel/done pair, so stopLocked ends
// whichever it is before the next one looks at the change log. Callers hold mu.
func (m *backupManager) launchLocked() {
	svc := m.svc
	if svc == nil && m.store == nil {
		return
	}
	ctx, cancel := context.WithCancel(m.base)
	m.cancel = cancel
	done := make(chan struct{})
	m.done = done
	go func() {
		defer close(done)
		if svc == nil {
			backup.DiscardUnreplicated(ctx, m.store, backup.DefaultSegmentInterval, m.log)
			return
		}
		svc.replicator.Run(ctx)
	}()
}

// stopLocked halts the current pipeline and waits for its final ship, which
// lands in the *old* destination, so nothing pending is lost to the swap.
// Callers hold mu.
func (m *backupManager) stopLocked() {
	if m.cancel != nil {
		m.cancel()
		<-m.done
		m.cancel, m.done = nil, nil
	}
	m.svc, m.source = nil, sourceNone
}

// swap replaces the pipeline, in the one order that keeps the safety property:
// probe the new destination first (the old replication untouched), then commit
// the caller's record, then stop the old pipeline, then start the new one. A
// nil svc is a deliberate transition to unconfigured.
func (m *backupManager) swap(
	ctx context.Context, svc *backupService, source string, commit func() error,
) error {
	if svc != nil {
		probeCtx, cancel := context.WithTimeout(ctx, destinationProbeTimeout)
		defer cancel()
		if err := svc.archiver.Probe(probeCtx); err != nil {
			// The old replicator never stopped and the record was never
			// written: a refused destination costs the operator nothing but
			// the retype.
			return fmt.Errorf("%w: the destination failed its probe "+
				"(nothing was changed): %v", api.ErrInvalidSettings, err)
		}
	}
	if err := commit(); err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopLocked()
	m.svc, m.source = svc, source
	if m.base != nil {
		m.launchLocked()
	}
	if svc == nil {
		m.log.Info("state replication stopped", "source", source)
		return nil
	}
	m.log.Info("state replication swapped", "sink", svc.archiver.Sink(), "source", source)
	return nil
}

// configured reports whether anything is behind the manager.
func (m *backupManager) configured() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.svc != nil
}

// Source reports where the effective configuration came from.
func (m *backupManager) Source() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.source
}

// current is the guarded read every delegating method goes through.
func (m *backupManager) current() (*backupService, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.svc == nil {
		return nil, backup.ErrNotConfigured
	}
	return m.svc, nil
}

// The api.Backups surface, by delegation.

func (m *backupManager) List(ctx context.Context) ([]backup.Manifest, error) {
	svc, err := m.current()
	if err != nil {
		return nil, err
	}
	return svc.List(ctx)
}

func (m *backupManager) Create(ctx context.Context, reason string) (backup.Manifest, error) {
	svc, err := m.current()
	if err != nil {
		return backup.Manifest{}, err
	}
	return svc.Create(ctx, reason)
}

func (m *backupManager) Verify(ctx context.Context, id string) error {
	svc, err := m.current()
	if err != nil {
		return err
	}
	return svc.Verify(ctx, id)
}

func (m *backupManager) Stage(
	ctx context.Context, id string, skipReplay bool, by string,
) (backup.Manifest, error) {
	svc, err := m.current()
	if err != nil {
		return backup.Manifest{}, err
	}
	return svc.Stage(ctx, id, skipReplay, by)
}

func (m *backupManager) Status() backup.Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.svc == nil {
		return backup.Status{}
	}
	return m.svc.Status()
}
