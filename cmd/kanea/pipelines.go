package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/m18h/kanea/internal/gitops"
	"github.com/m18h/kanea/internal/jobspec"
	"github.com/m18h/kanea/internal/notify"
	"github.com/m18h/kanea/internal/reconciler"
	"github.com/m18h/kanea/internal/runtime"
	"github.com/m18h/kanea/internal/store"
)

// GitOps and build pipelines in kanead (PRD §10).
//
// Four moving parts run here: the queue's single worker, the sync loop that
// polls every project with a git source, the runner behind both, and the two
// seams; an Applier that turns a synced spec into desired state and a Deployer
// that pins a built digest. Everything else lives in internal/gitops.

// DefaultSyncInterval is how often a project with a git source is polled.
//
// Two minutes is a compromise: a webhook makes a push land in seconds, so the
// poll is the fallback for the repositories that have no webhook configured and
// for the deliveries that were dropped. Making it much shorter would put a
// clone on every remote every few seconds for changes that mostly are not
// there; much longer and an operator without webhooks is waiting too long to
// see whether their commit deployed.
const DefaultSyncInterval = 2 * time.Minute

// pipelineSettings is what the agent knows about pipelines.
type pipelineSettings struct {
	buildkit   string
	logDir     string
	interval   time.Duration
	baseDomain string
	// nodeVars is the node's variables stanza (R30): the sync parses synced
	// specs with the same defaults every other door uses.
	nodeVars map[string]string
	insecure bool
	// registry is the internal build registry's seam (§5.2.14): the address
	// an omitted build.target defaults to and the credential that pushes
	// there. Zero when the node has none.
	registry gitops.InternalRegistry

	store   store.Store
	secrets gitops.Resolver
	notify  chan<- struct{}
	emit    func(notify.Event)
	// note tells the reconciler a deploy came from a build (PRD v1.125).
	note func(project, service, text string)
	// budget reads the workload ceiling a synced spec's memory limits are
	// checked against (PRD §5.2.11, v1.136). Nil is an unknown budget.
	budget func() (runtime.WorkloadCeiling, error)
}

// buildPipelines assembles the pipeline stack.
//
// Returns a nil service when pipelines are switched off, which is a supported
// configuration: a node that only ever runs pre-built images has no reason to
// hold a builder connection open or to poll anything.
func buildPipelines(cfg pipelineSettings, logger *slog.Logger) (*gitops.Service, *gitops.Queue, error) {
	if cfg.buildkit == "off" {
		logger.Info("build pipelines disabled")
		return nil, nil, nil
	}

	runs, err := gitops.NewRuns(cfg.store, time.Now)
	if err != nil {
		return nil, nil, err
	}
	// A crash strands runs at queued or running with nothing left to move them:
	// the graceful path drains the queue, a kill does not (v1.37). Swept
	// here, structurally before the queue's worker exists, so a stale
	// "running" can never sit beside a real one.
	swept, err := runs.SweepOrphans(context.Background())
	if err != nil {
		logger.Error("cannot sweep pipeline runs stranded by the last shutdown", "error", err)
	}
	for _, run := range swept {
		logger.Warn("closed a pipeline run stranded by the last shutdown",
			"service", run.ServiceKey(), "run", gitops.ShortID(run.ID), "state", run.State)
		if run.State == gitops.RunFailed && cfg.emit != nil {
			// Only the lost builds notify. A queued run that was cancelled is
			// the same non-event the graceful drain treats it as.
			cfg.emit(notify.NewEvent(notify.EventBuildFailed, run.Project, run.Service,
				run.FailedMessage(), time.Now()))
		}
	}
	builder, err := gitops.NewBuilder(gitops.BuilderConfig{
		Socket: cfg.buildkit,
		// Scratch lives beside the logs rather than in /tmp: it briefly holds a
		// materialised registry config.json, and the log directory is already
		// the one place with the permissions that deserves (§10.2).
		WorkDir: filepath.Join(cfg.logDir, "scratch"),
		Logger:  logger,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("buildkit: %w", err)
	}
	runner, err := gitops.NewRunner(gitops.RunnerConfig{
		Runs:    runs,
		Syncer:  gitops.NewSyncer(gitops.SyncerConfig{Secrets: cfg.secrets, Logger: logger}),
		Builder: builder,
		// A build that produced a digest and did not deploy it is a build
		// nobody asked for, so the deployer is not optional here.
		Deployer: storeDeployer{store: cfg.store, notify: cfg.notify, note: cfg.note, log: logger},
		Secrets:  cfg.secrets,
		Registry: cfg.registry,
		LogDir:   cfg.logDir,
		// Checkouts are materialised beside the build logs (the one directory
		// §10.2 already gives the right permissions) under their own name.
		// This field was never set until v0.7.1: NewRunner refuses without it,
		// so kanead with pipelines enabled (the default) crash-looped on every
		// real node. Only unit tests ever built a RunnerConfig, and they all
		// passed their own WorkDir: TestBuildPipelinesStartsWithDefaults now
		// walks this wiring instead.
		WorkDir: filepath.Join(cfg.logDir, "checkouts"),
		Logger:  logger,
	})
	if err != nil {
		return nil, nil, err
	}
	queue, err := gitops.NewQueue(gitops.QueueConfig{
		Runner: runner, Logger: logger,
		// The adapter that keeps gitops free of a notify dependency: it hands
		// out strings, and the event vocabulary stays in one package.
		Emit: func(project, service, name, message string) {
			if cfg.emit != nil {
				cfg.emit(notify.NewEvent(name, project, service, message, time.Now()))
			}
		},
	})
	if err != nil {
		return nil, nil, err
	}

	svc, err := gitops.NewService(gitops.ServiceConfig{
		Store:    cfg.store,
		Runs:     runs,
		Runner:   runner,
		Queue:    queue,
		Syncer:   gitops.NewSyncer(gitops.SyncerConfig{Secrets: cfg.secrets, Logger: logger}),
		Webhooks: gitops.NewWebhooks(gitops.WebhooksConfig{Secrets: cfg.secrets}),
		Applier:  storeApplier{store: cfg.store, notify: cfg.notify, budget: cfg.budget, log: logger},
		// The same options `kanea deploy` parses with, so a spec means the same
		// thing whether it arrives over the API or out of a repository.
		SpecOptions: jobspec.Options{BaseDomain: cfg.baseDomain, NodeVars: cfg.nodeVars},
		Insecure:    cfg.insecure,
		Registry:    cfg.registry,
		Logger:      logger,
	})
	if err != nil {
		return nil, nil, err
	}

	// Reachability is probed but not required. buildkitd may be starting
	// alongside kanead, and refusing to start the control plane because a
	// builder is not up yet would take the whole node down for something only
	// builds need.
	if err := builder.Probe(context.Background()); err != nil {
		logger.Warn("buildkitd is not reachable; builds will fail until it is",
			"address", cfg.buildkit, "error", err)
	}
	return svc, queue, nil
}

// runSync polls every project with a git source, and syncs on demand.
//
// One loop for every project rather than one per project: syncs are cheap when
// nothing changed (a remote ref listing), builds are queued rather than run
// here, and a single loop makes the total work a node does for GitOps
// proportional to the number of projects instead of to a goroutine count.
func runSync(ctx context.Context, svc *gitops.Service, interval time.Duration, logger *slog.Logger) {
	if interval <= 0 {
		interval = DefaultSyncInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case project := <-svc.Wake():
			// A webhook said this project changed. Sync only that one: a push
			// to one repository is no reason to go and clone every other.
			syncOne(ctx, svc, project, "webhook", logger)
		case <-ticker.C:
			projects, err := svc.Projects(ctx)
			if err != nil {
				logger.Error("cannot list projects to sync", "error", err)
				continue
			}
			for _, cfg := range projects {
				if !cfg.HasSource() {
					continue
				}
				// A project's own poll_interval is honoured by skipping ticks,
				// not by a second timer: the loop already runs at the shortest
				// useful cadence and this only makes a project poll less often.
				if cfg.PollInterval > 0 && !cfg.LastSyncAt.IsZero() &&
					time.Since(cfg.LastSyncAt) < cfg.PollInterval {
					continue
				}
				syncOne(ctx, svc, cfg.Project, "poll", logger)
			}
		}
	}
}

// syncOne syncs a single project, bounded in time.
//
// The timeout is the point: a clone from a remote that accepts the connection
// and then stops talking would otherwise hold the loop forever, and every other
// project stops syncing behind it.
func syncOne(ctx context.Context, svc *gitops.Service, project, why string, logger *slog.Logger) {
	ctx, cancel := context.WithTimeout(ctx, gitops.DefaultSyncTimeout)
	defer cancel()

	result, err := svc.Sync(ctx, project, why)
	switch {
	case err == nil:
		if result.Unchanged {
			return
		}
		logger.Info("git sync applied", "project", project, "trigger", why,
			"commit", gitops.ShortID(result.Commit),
			"applied", result.Applied, "queued", result.Built, "held", result.Held)
	case errors.Is(err, context.Canceled):
		// Shutdown, not a failure.
	case errors.Is(err, gitops.ErrNoSource), errors.Is(err, gitops.ErrNotFound):
		// A project deleted, or one that never had a source. Nothing to say.
	default:
		logger.Error("git sync failed", "project", project, "trigger", why, "error", err)
	}
}

// storeApplier turns a synced job spec into desired state.
type storeApplier struct {
	store  store.Store
	notify chan<- struct{}
	// budget is §5.2.11's admission (v1.136). It is here as well as in the
	// API's apply because a sync writes the Store directly: a refusal made
	// only in applyServices is one a repository walks around.
	budget func() (runtime.WorkloadCeiling, error)
	log    *slog.Logger
}

// admit refuses a synced spec that the API's apply would refuse, with the
// same rule and the same words (reconciler.MemoryBudget): a per-alloc memory
// limit above the node's workload budget, unless the stored record already
// declares one at least as large. The budget is read once, and only when a
// service declares a limit.
func (a storeApplier) admit(ctx context.Context, desired []reconciler.Desired) error {
	var (
		budget reconciler.MemoryBudget
		read   bool
	)
	for _, d := range desired {
		if !reconciler.DeclaresMemoryLimit(d) {
			continue
		}
		if !read {
			budget, read = a.memoryBudget(), true
		}
		var stored *reconciler.Desired
		if current, _, err := store.GetValue[reconciler.Desired](
			ctx, a.store, store.KindService, d.Project+"/"+d.Service); err == nil {
			stored = &current
		}
		if err := budget.Check(d, stored); err != nil {
			return err
		}
	}
	return nil
}

// memoryBudget reads the budget, and logs a read that failed: the budget's own
// reason no longer carries the error's text (v1.138), so this is where it goes.
func (a storeApplier) memoryBudget() reconciler.MemoryBudget {
	if a.budget == nil {
		return reconciler.MemoryBudgetFrom(nil)
	}
	return reconciler.MemoryBudgetFrom(func() (runtime.WorkloadCeiling, error) {
		c, err := a.budget()
		if err != nil {
			a.log.Warn("cannot read the node's workload memory budget", "error", err)
		}
		return c, err
	})
}

// Apply writes every service in the synced spec as one batch.
//
// One batch, because they describe one commit: a multi-service change must land
// atomically or the reconciler converges on half a deploy. The project's
// pipeline configuration is written by the caller immediately after, since only
// it knows which commit succeeded: a crash in between costs one repeated sync,
// which applies the same specs again and changes nothing.
func (a storeApplier) Apply(ctx context.Context, spec *jobspec.Spec) ([]string, error) {
	desired, err := toDesired(spec)
	if err != nil {
		return nil, err
	}
	if err := a.admit(ctx, desired); err != nil {
		return nil, err
	}

	muts := make([]store.Mutation, 0, len(desired))
	applied := make([]string, 0, len(desired))
	for _, d := range desired {
		mut, err := store.PutMutation(store.KindService, d.Project+"/"+d.Service, d)
		if err != nil {
			return nil, err
		}
		muts = append(muts, mut)
		applied = append(applied, d.Project+"/"+d.Service)
	}

	if _, err := a.store.Apply(ctx, muts...); err != nil {
		return nil, fmt.Errorf("apply synced spec: %w", err)
	}
	// The reconciler converges on its own schedule; this only saves the change
	// waiting out an interval it does not need to.
	select {
	case a.notify <- struct{}{}:
	default:
	}
	return applied, nil
}

// storeDeployer pins a built image on a service.
type storeDeployer struct {
	store  store.Store
	notify chan<- struct{}
	note   func(project, service, text string)
	log    *slog.Logger
}

// Deploy sets the service's image to the digest the build produced.
//
// Read-modify-write against the stored index, like every other partial update:
// a Desired assembled from the deployer's own view would drop the count, the
// volumes and the scaling policy, and a blind put would silently overwrite an
// operator's edit made while the build was running.
func (d storeDeployer) Deploy(ctx context.Context, project, service, imageRef string) error {
	key := project + "/" + service
	current, index, err := store.GetValue[reconciler.Desired](ctx, d.store, store.KindService, key)
	if err != nil {
		return fmt.Errorf("read %s: %w", key, err)
	}
	if current.Image == imageRef {
		// A rebuild of an unchanged tree produces the same digest. Writing it
		// again would bump the store index and wake the reconciler for nothing.
		return nil
	}
	previous := current.Image
	// Init steps declaring the task's previous image move with it (PRD v1.99).
	// The pipeline is where the lock-step matters most: a step that starts
	// equal to the task stays equal through every build, each deploy matching
	// against the reference the previous one wrote.
	moved := reconciler.RetargetImage(&current, imageRef)

	mut, err := store.UpdateMutation(store.KindService, key, current, index)
	if err != nil {
		return err
	}
	if _, err := d.store.Apply(ctx, mut); err != nil {
		return fmt.Errorf("deploy %s: %w", key, err)
	}
	if d.note != nil {
		// After the write, before the wake: the pass that sees the new image
		// then finds out where it came from (PRD v1.125).
		d.note(project, service, "deployed by a pipeline build")
	}
	d.log.Info("deployed a built image", "service", key, "image", imageRef, "previous", previous)
	if len(moved) > 0 {
		d.log.Info("init steps follow the task image", "service", key, "init", strings.Join(moved, ", "))
	}

	select {
	case d.notify <- struct{}{}:
	default:
	}
	return nil
}

// resolveBuildLogDir resolves the build log directory under the data directory when
// it was not given explicitly.
func resolveBuildLogDir(explicit, dataDir string) string {
	if explicit != "" {
		return explicit
	}
	return filepath.Join(dataDir, "builds")
}
