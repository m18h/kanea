package backup

import (
	"context"
	"log/slog"
	"time"

	"github.com/m18h/kanea/internal/store"
)

// backlogWorthSaying is how many dropped change records make a pass worth an
// Info line. A minute of an idle node's mutations is a handful and belongs at
// Debug; a node arriving with months of them is something its operator should
// be able to find in the journal.
const backlogWorthSaying = 10_000

// DiscardUnreplicated keeps the change log empty on a node with no backup
// destination (PRD v1.128), until the context ends.
//
// The log has one consumer, the replicator, and the replicator was the only
// thing that ever pruned it. A node that replicates nowhere therefore kept
// every mutation it had ever made: the node this was found on carried a 19 GB
// state.db, nearly all of it change records. Nothing will ship them, and a
// destination configured later starts from a snapshot, which already holds
// everything they describe; Run sees the hole they leave and waits for that
// snapshot before it ships a segment.
//
// The first pass runs at once, so a node that arrives with a backlog starts
// shedding it at boot rather than a minute in.
func DiscardUnreplicated(ctx context.Context, st store.Store, every time.Duration, log *slog.Logger) {
	if every <= 0 {
		every = DefaultSegmentInterval
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		discardChanges(ctx, st, log)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// discardChanges drops every change record written so far.
func discardChanges(ctx context.Context, st store.Store, log *slog.Logger) {
	index, err := st.Index(ctx)
	dropped := 0
	if err == nil {
		dropped, err = st.PruneChanges(ctx, index)
	}
	// Counted whether or not the pass finished: a prune works in bounded
	// transactions, so one interrupted by a shutdown still dropped what it says.
	if dropped >= backlogWorthSaying {
		log.Info("dropped change records nothing will ship", "records", dropped,
			"detail", "no backup destination is configured; state.db is compacted at kanead's next start if most of it is now free")
	} else if dropped > 0 {
		log.Debug("dropped change records nothing will ship", "records", dropped)
	}
	if err != nil && ctx.Err() == nil {
		log.Warn("cannot drop change records nothing will ship", "error", err)
	}
}
