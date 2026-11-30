package reconciler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/m18h/kanea/internal/network"
	"github.com/m18h/kanea/internal/notify"
	"github.com/m18h/kanea/internal/passthrough"
	"github.com/m18h/kanea/internal/runtime"
	"github.com/m18h/kanea/internal/storage"
	"github.com/m18h/kanea/internal/store"
)

// Store is the slice of the state store this package needs. Declaring it here
// rather than importing the full interface keeps the dependency honest and lets
// tests substitute a store without implementing CDC or compaction.
type Store interface {
	Get(ctx context.Context, kind store.Kind, key string) (store.Record, error)
	List(ctx context.Context, kind store.Kind, opts store.ListOptions) (store.Page, error)
	Apply(ctx context.Context, muts ...store.Mutation) (uint64, error)
	// Index stamps the edge snapshot with the state it was projected from
	// (PRD §5.2.6), so a reload is loggable and a stale file recognisable.
	Index(ctx context.Context) (uint64, error)
}

// Driver is the slice of the runtime driver this package needs.
type Driver interface {
	EnsureImage(ctx context.Context, img runtime.ImageRef) (string, error)
	Create(ctx context.Context, spec runtime.AllocSpec) error
	Start(ctx context.Context, project, id string) error
	ProcessUser(ctx context.Context, project, id string) (runtime.User, error)
	List(ctx context.Context, project string) ([]runtime.Status, error)
	Stop(ctx context.Context, project, id string, grace time.Duration) error
	Remove(ctx context.Context, project, id string) error
}

// Network wires an alloc's namespace up and tears it down. On Linux that is
// the eBPF datapath (internal/datapath); anywhere else it is NetnsNetwork,
// behind the same seam.
type Network interface {
	Attach(ctx context.Context, spec runtime.AllocSpec) error
	Detach(ctx context.Context, spec runtime.AllocSpec) error
}

// NetworkInspector is an optional Network capability: reporting what the
// datapath currently holds, keyed by alloc id.
//
// Two things need this. Reclaiming orphans: an attachment can outlive
// everything that refers to it, because teardown detaches *after* the container
// is removed, so a kanead that dies in that window leaves a namespace and an
// endpoint with no container and no record; invisible to the planner, which
// reasons only about allocs it has heard of. And load balancing: backend
// addresses are read live rather than remembered, because they are reassigned
// whenever the datapath's maps are repopulated after a restart (constraint #9).
//
// The implementation must return only attachments it owns. Reaping deletes.
type NetworkInspector interface {
	Attachments(ctx context.Context) (map[string]network.Attachment, error)
}

// PolicySyncer is an optional Network capability: making the datapath's network
// policies match the projects that currently exist.
//
// Policy is derived state (it follows from desired state and is rebuilt rather
// than remembered (constraint #9)) so it belongs in the convergence loop
// alongside everything else that has to agree with the Store.
type PolicySyncer interface {
	// SyncPolicies installs the default policy for each named project and
	// withdraws policies for projects that no longer exist.
	SyncPolicies(ctx context.Context, projects []network.ProjectPolicy) error
}

// IdentityRepairer is an optional Network capability: re-writing the identity
// entries an attachment depends on, map-only, for attachments that exist but
// are not Ready; the state a pinned-map schema wipe leaves behind at upgrade
// (PRD v1.65). Repair is deliberately not Attach: an existing veth under a
// running workload is never re-plumbed.
type IdentityRepairer interface {
	RepairIdentity(ctx context.Context, spec runtime.AllocSpec) error
}

// EgressEnsurer is an optional Network capability: re-asserting the
// node-level egress plumbing (the masquerade rule, ip_forward) that a
// firewall manager can destroy while kanead runs (PRD v1.65). Called every
// pass; the implementation throttles itself.
type EgressEnsurer interface {
	EnsureEgress(ctx context.Context) error
}

// Mounter establishes and releases the volume mounts a service declares. It is
// the seam onto internal/storage; a nil Mounter leaves only local volumes,
// which need no mount at all.
type Mounter interface {
	Ensure(ctx context.Context, req storage.Request) error
	// ResolveHost checks a host volume against the operator's allowlist and
	// returns the real directory to bind-mount (R15). The allowlist is node
	// configuration, so only the agent can answer this, which is the point.
	//
	// create is the spec's opt-in to making a missing directory (v1.69). It
	// permits, it never widens: the allowlist still decides where.
	ResolveHost(path string, create bool) (string, error)
	// StageHost pins a resolved host volume and returns the path the runtime
	// may bind from: a staging bind under a root-owned tree, mounted from the
	// checked object by fd, so the path an attacker could rename after the
	// allowlist check is no longer the thing that gets mounted (K-20).
	// UnstageHost releases them; both are per-alloc, and UnstageHost is the
	// teardown half.
	StageHost(allocID, volume, resolved string) (string, error)
	UnstageHost(allocID string) error
	// Prune releases every mount whose target is not in keep. Releasing is
	// driven by a sweep rather than by teardown because a network volume is
	// shared by every alloc of its service: "the last one stopped" is a fact
	// about the service, not about the alloc being torn down.
	Prune(ctx context.Context, keep map[string]struct{}) error
}

// VolumeUsage is an optional seam onto the volume usage sampler (PRD v1.69,
// R31). The reconciler tells it which volumes exist; measuring them is the
// sampler's own background job, on its own schedule.
//
// It is push-only by design. The reconciler already walks desired state every
// pass, so it is the cheapest place to learn what exists, and giving the
// sampler a Store of its own would put a metric collector behind the state
// interface, which constraint #2 exists to prevent.
type VolumeUsage interface {
	SetTargets(targets []storage.UsageTarget)
}

// Passthrough is the slice of the node's device and socket grants this package
// needs (R17, R18).
//
// It is the same seam Mounter's ResolveHost is: a grant is node configuration,
// so only the agent can answer what one means, and a spec that could answer for
// itself would not be a grant. A nil Passthrough permits nothing: a service
// that asked for one fails, rather than starting without what it asked for.
type Passthrough interface {
	ResolveDevice(project, grant string) ([]passthrough.Device, error)
	ResolveSocket(project, grant string) (string, error)
}

// SecretResolver resolves a `secret:` reference to its value.
//
// The reconciler needs exactly one secret of its own: the registry credential
// an image is pulled with (R19). It is resolved here, at alloc start, rather
// than carried on the desired state: a resolved credential in the Store would
// be a secret at rest in the one place §15.3 replicates off the node.
type SecretResolver interface {
	Resolve(ctx context.Context, ref string) ([]byte, error)
}

// LoadBalancer is an optional Network capability: programming stable service
// frontends backed by the allocs currently able to serve.
type LoadBalancer interface {
	// SyncServices makes the datapath's load balancing match this set exactly.
	SyncServices(ctx context.Context, services []network.Service) error
}

// Config configures a Reconciler.
type Config struct {
	Store  Store
	Driver Driver
	// Network is optional; nil means allocs run with a bare private netns.
	Network Network
	Logger  *slog.Logger
	// Breaker pauses rollouts when the node is failing broadly (§4.3). Nil
	// disables it, which is what a test that is not about it wants.
	Breaker *Breaker
	// Interval is how often the loop runs without an external trigger.
	// Defaults to 10s: PRD §21 requires drift to heal within 30s.
	Interval time.Duration
	// StopGrace bounds SIGTERM before SIGKILL. Defaults to the driver's.
	StopGrace time.Duration
	// LogDir receives per-alloc log files.
	LogDir string
	// VolumeDir is the root of local volume storage (PRD §8: data_dir/volumes).
	VolumeDir string
	// VolumeUsage receives the set of volumes to measure (v1.69). Nil means
	// usage is not sampled, which is what a test that is not about it wants.
	VolumeUsage VolumeUsage
	// ServiceCIDR is the pool service frontends are allocated from
	// (PRD §15.1). Empty means DefaultServiceCIDR.
	ServiceCIDR string
	// ServiceCIDR6 is the v6 twin pool (v1.41). Empty means v4-only; there
	// is deliberately no default: dual-stack is opt-in.
	ServiceCIDR6 string
	// ResolvConfDir holds the generated per-project resolv.conf files.
	ResolvConfDir string
	// Nameserver is the address allocs are pointed at for DNS. Empty means
	// allocs keep whatever resolv.conf their image ships.
	Nameserver string
	// Emit publishes notification events (§11). Nil disables them, which is
	// what every test that is not about notifications wants. It must never
	// block: the reconcile loop is not a place to wait on Telegram.
	Emit func(notify.Event)
	// Prober runs health checks. Nil disables health checking entirely, which
	// makes every running service count as healthy for dependency gating.
	Prober Prober
	// Mounts establishes non-local volumes. Nil means only local volumes work.
	Mounts Mounter
	// Passthrough resolves device and socket grants. Nil permits none, which is
	// the default: the grants come from a config file the operator writes.
	Passthrough Passthrough
	// Secrets resolves the registry credential a service names. Nil means a
	// service that names one cannot start, which is the honest failure, since
	// the alternative is pulling anonymously and reporting a confusing 401.
	Secrets SecretResolver
	// SecretsDir is where per-alloc env-secret tmpfs files live (PRD §6.2 R3).
	// Empty means DefaultSecretsDir; tests override it with a temp directory.
	SecretsDir string
	// Auth receives the R27 verifier material for the restricted bundle
	// (v1.40). Nil disables the projection; routes marked auth then answer
	// 503, which is what fail-closed means for a daemon missing the wiring.
	Auth AuthSink
	// EdgeSnapshot is where the route table is published for kanea-edge
	// (PRD §5.2.6). Empty disables publishing, which is what a node with no
	// ingress wants.
	EdgeSnapshot string
	// BaseDomain generates the auto-FQDN of an expose block that declares no
	// domains (PRD §7.2). It is node configuration, not spec content: one
	// wildcard DNS record for it makes every service routable.
	BaseDomain string
	// DefaultPullPolicy is the node's answer for a service that declares none
	// (jobspec R33, §15.1's images stanza). Empty means
	// runtime.PullIfNotPresent, which is what every node did before v1.84.
	//
	// Resolved here rather than in toDesired for the reason Expose.TLSMode is
	// (R20): conversion runs client-side, so a node default baked in there
	// would make one spec mean different things on two machines.
	DefaultPullPolicy string
	// FilesDir is the tmpfs root for spec-declared files that interpolate a
	// secret (jobspec R35). Empty takes DefaultFilesDir.
	FilesDir string
	// PlainFilesDir is where files that interpolate nothing are written, under
	// the data directory beside the generated resolv.conf files.
	//
	// Deliberately NOT a subdirectory of FilesDir: that one becomes a tmpfs
	// mount point the first time any alloc needs one, and a tmpfs mounted over
	// a directory hides everything already written under it. A plain file
	// written before the first secret-bearing file would simply vanish.
	PlainFilesDir string
	// Now is injectable for tests.
	Now func() time.Time
}

// DefaultInterval keeps drift correction inside the §21 budget.
const DefaultInterval = 10 * time.Second

// Reconciler converges actual state to desired state.
type Reconciler struct {
	store   Store
	driver  Driver
	network Network
	log     *slog.Logger
	breaker *Breaker
	emit    func(notify.Event)
	deploys *deployTracker
	degrade *degradedTracker
	now     func() time.Time

	vips        *vipAllocator
	prober      Prober
	mounts      Mounter
	passthrough Passthrough
	secrets     SecretResolver
	secretsDir  string

	// witnessed is the alloc ids this process has started or seen running
	// (PRD v1.98, R29): the exits that spend the restart budget. In-memory by
	// design - persisting it would recreate the cross-reboot charging it
	// exists to prevent - and touched only from the reconcile loop's
	// goroutine, so it needs no lock.
	witnessed map[string]struct{}

	interval      time.Duration
	stopGrace     time.Duration
	logDir        string
	volumeDir     string
	volumeUsage   VolumeUsage
	resolvConfDir string
	nameserver    string
	authSink      AuthSink
	edgeSnapshot  string
	baseDomain    string
	pullPolicy    string
	filesDir      string
	plainFilesDir string
}

// New builds a Reconciler.
func New(cfg Config) (*Reconciler, error) {
	if cfg.Store == nil {
		return nil, errors.New("reconciler: store is required")
	}
	if cfg.Driver == nil {
		return nil, errors.New("reconciler: driver is required")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultInterval
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.FilesDir == "" {
		cfg.FilesDir = DefaultFilesDir
	}
	if cfg.SecretsDir == "" {
		cfg.SecretsDir = DefaultSecretsDir
	}
	vips, err := newVIPAllocator(cfg.Store, cfg.ServiceCIDR, cfg.ServiceCIDR6)
	if err != nil {
		return nil, err
	}
	return &Reconciler{
		store:         cfg.Store,
		witnessed:     make(map[string]struct{}),
		vips:          vips,
		prober:        cfg.Prober,
		mounts:        cfg.Mounts,
		passthrough:   cfg.Passthrough,
		secrets:       cfg.Secrets,
		secretsDir:    cfg.SecretsDir,
		driver:        cfg.Driver,
		network:       cfg.Network,
		log:           cfg.Logger,
		breaker:       cfg.Breaker,
		emit:          cfg.Emit,
		deploys:       newDeployTracker(cfg.Prober != nil),
		degrade:       newDegradedTracker(cfg.Prober != nil, cfg.Now()),
		now:           cfg.Now,
		interval:      cfg.Interval,
		stopGrace:     cfg.StopGrace,
		logDir:        cfg.LogDir,
		volumeDir:     cfg.VolumeDir,
		volumeUsage:   cfg.VolumeUsage,
		resolvConfDir: cfg.ResolvConfDir,
		nameserver:    cfg.Nameserver,
		edgeSnapshot:  cfg.EdgeSnapshot,
		authSink:      cfg.Auth,
		baseDomain:    strings.Trim(cfg.BaseDomain, "."),
		pullPolicy:    cfg.DefaultPullPolicy,
		filesDir:      cfg.FilesDir,
		plainFilesDir: cfg.PlainFilesDir,
	}, nil
}

// Result summarises one pass, for logs and tests.
type Result struct {
	Planned  int
	Applied  int
	Failed   int
	Observed int
	// Reaped counts orphaned network attachments reclaimed this pass.
	Reaped int
}

// Run drives the loop until the context is cancelled. Trigger is an optional
// channel that wakes the loop early: an apply, or a task exit, should not wait
// out the full interval.
func (r *Reconciler) Run(ctx context.Context, trigger <-chan struct{}) error {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	for {
		if _, err := r.Reconcile(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// A failed pass is not fatal: the next one retries. Converging is
			// the loop's job, and transient containerd errors are expected.
			r.log.Error("reconcile pass failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		case <-trigger:
		}
	}
}

// Reconcile runs one pass: observe reality, record what changed, plan, apply.
func (r *Reconciler) Reconcile(ctx context.Context) (Result, error) {
	var result Result
	// Before the Store is read, so every note this pass is shown describes a
	// change it will see (deployTracker.pending).
	deployNotes := r.deploys.pending()

	desired, err := r.loadDesired(ctx)
	if err != nil {
		return result, fmt.Errorf("load desired state: %w", err)
	}

	// Policy before allocs, and fail the pass if it does not land.
	//
	// An endpoint with no policy selecting it has no ingress enforcement at all:
	// it is reachable from every other workload on the node. So a project
	// whose isolation policy could not be written must not get new allocs:
	// convergence stalling is recoverable, a workload started unprotected is
	// not. Allocs already running are unaffected; the next pass retries.
	if err := r.syncPolicies(ctx, desired); err != nil {
		return result, fmt.Errorf("sync network policies: %w", err)
	}

	records, err := r.loadRecords(ctx)
	if err != nil {
		return result, fmt.Errorf("load alloc records: %w", err)
	}
	actual, initActual, err := r.loadActual(ctx, desired, records)
	if err != nil {
		return result, fmt.Errorf("load actual state: %w", err)
	}
	r.witness(actual, initActual)
	r.pruneWitnessed(records, actual)

	// Read the datapath before planning: health checks need alloc addresses, and
	// the planner needs the health verdicts to gate dependents.
	attachments := r.attachments(ctx)
	world := World{
		Desired: desired, Records: records, Actual: actual,
		InitActual: initActual, Now: r.now(), Witnessed: r.witnessed,
	}
	// Tell the usage sampler what exists. Cheap (one slice build and a pointer
	// store) and idempotent, so it rides the pass rather than needing a loop of
	// its own: the sampler does the expensive part on its own schedule.
	if r.volumeUsage != nil {
		r.volumeUsage.SetTargets(volumeTargets(desired, r.volumeDir))
	}

	// Probing is separate from observation for the same reason observation is
	// separate from planning: "the check failed" is a fact about the world, and
	// what to do about it is a decision.
	probed := r.probeHealth(ctx, world, attachments)
	if len(probed) > 0 {
		if err := r.persist(ctx, probed); err != nil {
			return result, fmt.Errorf("persist health: %w", err)
		}
		for id, rec := range probed {
			records[id] = rec
		}
		world.Records = records
	}

	// Observation is separate from planning on purpose: recording "this alloc
	// crashed at T with code N" is a fact, while deciding what to do about it
	// is policy. Keeping them apart is what lets the planner stay pure.
	changed := Observe(world)
	if len(changed) > 0 {
		if err := r.persist(ctx, changed); err != nil {
			return result, fmt.Errorf("persist observations: %w", err)
		}
		for id, rec := range changed {
			records[id] = rec
		}
		world.Records = records
		result.Observed = len(changed)
		// The breaker is fed here rather than inside Observe, which is a pure
		// function on purpose: recording a fact and reacting to it are separate
		// jobs, and a pure observer is what makes the planner testable.
		//
		// Backoff and Failed are exactly the transitions a crash produces, and
		// *both* are counted: a node where every alloc dies on first start
		// never reaches a restart budget, which is precisely the case §4.3's
		// breaker exists for.
		r.recordFailures(world, changed)
	}

	// The deploy events (PRD v1.125), from the records as this pass found
	// them and before it plans: deploy.started precedes the first action of
	// the rollout it names, and the outcome is read off a later pass.
	events := r.deploys.observe(desired, records, deployNotes, world.Now)
	// The service-level pair (PRD v1.126), after the deploy tracker because
	// it stays silent for a service whose rollout is still in flight.
	events = append(events, r.degrade.observe(desired, records, r.deploys.rolling, world.Now)...)
	for _, event := range events {
		if r.emit != nil {
			r.emit(event)
		}
	}

	actions := Plan(world)
	result.Planned = len(actions)

	for _, action := range actions {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if err := r.apply(ctx, world, action); err != nil {
			// One alloc's failure must not stall the others: log it, count it,
			// and let the next pass retry.
			result.Failed++
			r.log.Error("action failed",
				"action", action.Kind, "alloc", action.AllocID, "reason", action.Reason, "error", err)
			// Put the cause where a person will look for it. Without this an
			// alloc that cannot start sits at `pending` forever and the only
			// explanation is in a daemon log nobody reading `kanea describe`
			// has (PRD v1.68). Retry behaviour is unchanged: this records, it
			// does not decide.
			r.recordStartFailure(ctx, action, err)
			continue
		}
		result.Applied++
		r.log.Info("action applied",
			"action", action.Kind, "alloc", action.AllocID, "reason", action.Reason)
		// A container this daemon just started is witnessed: its next exit is
		// a crash the budget must count, even one faster than the reconcile
		// interval - without this, a service that dies before ever being seen
		// running would recover free forever (PRD v1.98).
		switch action.Kind {
		case ActionCreate, ActionStart, ActionRestart, ActionReplace, ActionRecover, ActionInitStep:
			r.witnessed[action.AllocID] = struct{}{}
		}
	}

	// Everything below reasons about the world *after* the actions, so refresh
	// the view when there were any. Without this a service deployed in this
	// pass would have no backends until the next one: a full interval of a
	// frontend that exists and answers nothing.
	//
	// Skipped when nothing was applied, which is the overwhelmingly common case:
	// a steady-state pass should not cost an extra round trip per project.
	if result.Applied > 0 {
		if actual, initActual, err := r.loadActual(ctx, desired, records); err != nil {
			r.log.Warn("cannot re-read alloc state after applying actions", "error", err)
		} else {
			world.Actual, world.InitActual = actual, initActual
			r.witness(actual, initActual)
		}
		// The allocs just created are attached by now, and the ones just
		// removed are not.
		attachments = r.attachments(ctx)
	}

	// Egress plumbing before anything that depends on it: the masquerade rule
	// and ip_forward are re-asserted (throttled inside) so a firewall reload
	// mid-flight costs seconds, not a kanead restart (v1.65).
	if ensurer, ok := r.network.(EgressEnsurer); ok {
		if err := ensurer.EnsureEgress(ctx); err != nil {
			r.log.Error("ensure egress plumbing", "error", err)
		}
	}

	// Repair before the sweep and the backend sync: an attachment that exists
	// but is not Ready is a running workload whose identity a pin wipe took;
	// re-writing the map entry brings it back without touching the veth, and
	// the re-read makes it eligible as a backend in this same pass (v1.65).
	if repaired := r.repairNetwork(ctx, world, attachments); repaired > 0 {
		attachments = r.attachments(ctx)
	}

	// Sweep before publishing backends, so an orphan cannot be advertised as
	// somewhere to send traffic even for one settle window.
	result.Reaped = r.reapNetwork(ctx, world, attachments)
	r.pruneMounts(ctx, world)
	vips, err := r.syncServices(ctx, world, attachments)
	if err != nil {
		// Unlike policy, this is not fail-closed: stale load balancing points at
		// allocs that were healthy a few seconds ago, which is a degraded
		// service rather than an unprotected one. Failing the pass here would
		// stop crash recovery over a routing update.
		r.log.Error("sync service load balancing", "error", err)
	}
	// Routes last: an edge route points at a frontend, so publishing one before
	// the frontend is programmed would advertise a host that 502s. Attachments
	// travel too: udp listeners carry backend addresses (v1.42).
	r.syncEdgeRoutes(ctx, world, vips, attachments)
	// Auth material after the routes for the same reason in reverse: a route
	// marked auth answers 503 until its material lands, which is the fail-
	// closed direction (R27), never a window where it serves open.
	r.syncEdgeAuth(ctx, world)
	return result, nil
}

// attachments reads what the datapath holds, or nil if the driver cannot say.
func (r *Reconciler) attachments(ctx context.Context) map[string]network.Attachment {
	inspector, ok := r.network.(NetworkInspector)
	if !ok {
		return nil
	}
	found, err := inspector.Attachments(ctx)
	if err != nil {
		// Not worth failing a pass over: every other part of convergence still
		// works, and the next pass retries. A nil map disables both the sweep
		// and the LB update, which is the safe reading of "I cannot see".
		r.log.Warn("cannot read network attachments", "error", err)
		return nil
	}
	return found
}

// syncServices publishes each service's frontend and its live backends, and
// returns the frontend addresses keyed by "project/service": the edge route
// table needs the same mapping, and allocating it twice would be two sources of
// truth for one fact.
func (r *Reconciler) syncServices(ctx context.Context, w World, attachments map[string]network.Attachment) (map[string]string, error) {
	lb, ok := r.network.(LoadBalancer)
	if !ok {
		return nil, nil
	}
	if attachments == nil {
		return nil, nil // no view of the datapath; leave the last known good state alone
	}

	// Only services that will actually get a frontend hold an address. A worker
	// with no ports would otherwise consume one for its whole life and shift
	// every later assignment along, which makes the pool harder to read and the
	// numbering harder to explain. udp ports do not count (v1.42, §5.2.5):
	// connect-time rewrite has no hook an unconnected sendto ever calls, so a
	// udp frontend would be a VIP that silently black-holes; the published
	// udp listener reaches backends directly instead, and a udp-only service
	// holds no address at all.
	refs := make([]serviceRef, 0, len(w.Desired))
	for _, d := range w.Desired {
		if len(lbPorts(d)) == 0 {
			continue
		}
		refs = append(refs, serviceRef{Project: d.Project, Service: d.Service})
	}
	vips, vips6, err := r.vips.Sync(ctx, refs)
	if err != nil {
		return nil, err
	}

	services := make([]network.Service, 0, len(w.Desired))
	for _, d := range w.Desired {
		lbPortSet := lbPorts(d)
		if len(lbPortSet) == 0 {
			continue // nothing to load balance
		}
		ports := make([]network.ServicePort, 0, len(lbPortSet))
		for _, p := range lbPortSet {
			ports = append(ports, network.ServicePort{
				Name: p.Name, Port: p.Container, TargetPort: p.Container,
			})
		}
		services = append(services, network.Service{
			Project:  d.Project,
			Service:  d.Service,
			VIP:      vips[d.Project+"/"+d.Service],
			VIP6:     vips6[d.Project+"/"+d.Service],
			Ports:    ports,
			Backends: backendsFor(w, d, attachments),
		})
	}
	if err := lb.SyncServices(ctx, services); err != nil {
		// The addresses are still returned: they are durable assignments read
		// from the Store, and a failed datapath write does not make them wrong.
		// Withholding them would drop every edge route over one transient error.
		return vips, err
	}
	return vips, nil
}

// backendsFor picks the allocs of one service that should receive traffic.
//
// "Desired" is not the test: "serving right now" is. An alloc that is created
// but not started, waiting out a restart backoff, or has exhausted its budget
// may still hold an attachment, and routing real requests into it is a black
// hole.
//
// The two conditions are what the runtime reports and what the datapath
// reports, deliberately not what the Store remembers. An alloc's record is
// written at the end of the pass that changed it, so a just-restarted alloc
// still reads `backoff` while containerd already reports it running: trusting
// the record would drop a healthy backend for a full interval. Observed state
// is the truth about whether traffic can be served; the record is the truth
// about why, which is a different question.
//
// A ready attachment is required as well: one whose identity is not present is
// not yet fit to receive traffic, so advertising it would route requests into a
// drop.
func backendsFor(w World, d Desired, attachments map[string]network.Attachment) []network.Backend {
	backends := make([]network.Backend, 0, d.Count)
	for i := range d.Count {
		id := AllocID(d.Project, d.Service, i)

		if status, ok := w.Actual[id]; !ok || status.State != runtime.StateRunning {
			continue
		}
		att, ok := attachments[id]
		if !ok || !att.Ready || att.IPv4 == "" {
			continue
		}
		backends = append(backends, network.Backend{AllocID: id, IPv4: att.IPv4, IPv6: att.IPv6})
	}
	sort.Slice(backends, func(i, j int) bool { return backends[i].AllocID < backends[j].AllocID })
	return backends
}

// lbPorts is the subset of a service's ports the LB fronts: everything but
// udp, which has no connect-time hook and is served by published listeners
// alone (v1.42).
func lbPorts(d Desired) []Port {
	out := make([]Port, 0, len(d.Ports))
	for _, p := range d.Ports {
		if !p.IsUDP() {
			out = append(out, p)
		}
	}
	return out
}

// resolvConfFor renders the project's resolv.conf, or reports why it cannot.
func (r *Reconciler) resolvConfFor(project string) (string, error) {
	if r.resolvConfDir == "" || r.nameserver == "" {
		return "", errNoInternalDNS
	}
	return network.WriteResolvConf(r.resolvConfDir, project, r.nameserver)
}

// errNoInternalDNS marks a node with no embedded resolver configured: the
// netns mode a non-Linux node runs, or an operator who turned DNS off.
var errNoInternalDNS = errors.New("no internal resolver is configured")

// syncPolicies makes network policy match the set of projects in desired state.
func (r *Reconciler) syncPolicies(ctx context.Context, desired []Desired) error {
	syncer, ok := r.network.(PolicySyncer)
	if !ok {
		return nil
	}
	// One entry per project, carrying only the services that asked for extra
	// ingress. Sorted so an unchanged spec produces an identical call: the
	// writer skips unchanged files, and that only works if the input is stable.
	byProject := map[string]*network.ProjectPolicy{}
	for _, d := range desired {
		policy, ok := byProject[d.Project]
		if !ok {
			policy = &network.ProjectPolicy{Project: d.Project}
			byProject[d.Project] = policy
		}
		if len(d.AllowFrom) == 0 {
			continue
		}
		peers := make([]network.ServiceRef, 0, len(d.AllowFrom))
		for _, p := range d.AllowFrom {
			peers = append(peers, network.ServiceRef{Project: p.Project, Service: p.Service})
		}
		policy.Services = append(policy.Services, network.ServicePolicy{
			Service: d.Service, AllowFrom: peers,
		})
	}

	out := make([]network.ProjectPolicy, 0, len(byProject))
	for _, name := range sortedKeys(byProject) {
		policy := byProject[name]
		sort.Slice(policy.Services, func(i, j int) bool {
			return policy.Services[i].Service < policy.Services[j].Service
		})
		out = append(out, *policy)
	}
	return syncer.SyncPolicies(ctx, out)
}

// repairNetwork re-writes identities for attachments that exist but are not
// Ready and whose alloc the Store still declares (v1.65). Only records the
// planner keeps are repaired: an unknown attachment is the reaper's, and
// repairing it would resurrect what a delete removed.
func (r *Reconciler) repairNetwork(ctx context.Context, w World, attachments map[string]network.Attachment) int {
	repairer, ok := r.network.(IdentityRepairer)
	if !ok || len(attachments) == 0 {
		return 0
	}
	repaired := 0
	for id, record := range w.Records {
		att, present := attachments[id]
		if !present || att.Ready {
			continue
		}
		spec := runtime.AllocSpec{ID: id, Project: record.Project, Service: record.Service}
		if err := repairer.RepairIdentity(ctx, spec); err != nil {
			r.log.Warn("repair attachment identity", "alloc", id, "error", err)
			continue
		}
		repaired++
	}
	return repaired
}

// reapNetwork detaches network attachments belonging to no known alloc.
//
// "Known" is deliberately generous: desired, recorded, or running. An alloc
// that is mid-create is desired but has no record yet, and detaching it would
// cut the network out from under a workload that is about to start. Reclaiming
// a leaked IP a pass later is free; taking down a live alloc is not.
func (r *Reconciler) reapNetwork(ctx context.Context, w World, attachments map[string]network.Attachment) int {
	if len(attachments) == 0 {
		return 0
	}

	known := make(map[string]struct{}, len(w.Records)+len(w.Actual))
	for _, d := range w.Desired {
		for i := range d.Count {
			known[AllocID(d.Project, d.Service, i)] = struct{}{}
		}
	}
	for id := range w.Records {
		known[id] = struct{}{}
	}
	for id := range w.Actual {
		known[id] = struct{}{}
	}

	var reaped int
	for _, id := range sortedKeys(attachments) {
		if _, ok := known[id]; ok {
			continue
		}
		if err := r.network.Detach(ctx, runtime.AllocSpec{ID: id}); err != nil {
			r.log.Error("reap network attachment", "alloc", id, "error", err)
			continue
		}
		reaped++
		r.log.Info("reaped orphaned network attachment", "alloc", id)
	}
	return reaped
}

// recordFailures feeds crash transitions to the circuit breaker.
// witness folds one runtime view into the witnessed set (PRD v1.98):
// everything reported running has been seen. A running init container
// witnesses its alloc, since a step failure charges the alloc's budget.
func (r *Reconciler) witness(actual map[string]runtime.Status, initActual map[string]InitStatus) {
	for id, status := range actual {
		if status.State == runtime.StateRunning {
			r.witnessed[id] = struct{}{}
		}
	}
	for _, status := range initActual {
		if status.State == runtime.StateRunning {
			r.witnessed[status.AllocID] = struct{}{}
		}
	}
}

// pruneWitnessed drops witnessed ids that exist nowhere any more, keeping the
// set bounded by what the node actually runs. Called only at the start of a
// pass, against freshly loaded records: mid-pass views are stale the moment an
// action writes a record, and pruning against one would forget an alloc the
// pass itself just started (an alloc mid-init has no container in actual and
// its record write happens after the pass's load).
func (r *Reconciler) pruneWitnessed(records map[string]AllocRecord, actual map[string]runtime.Status) {
	for id := range r.witnessed {
		if _, ok := records[id]; ok {
			continue
		}
		if _, ok := actual[id]; ok {
			continue
		}
		delete(r.witnessed, id)
	}
}

func (r *Reconciler) recordFailures(w World, changed map[string]AllocRecord) {
	for _, record := range changed {
		crashed := record.State == AllocBackoff || record.State == AllocFailed
		// An unwitnessed exit is being recovered, not crash-handled (PRD
		// v1.98): eight services dying at power-off is one fact about the
		// node, not eight about workloads. A breaker tripped by the outage
		// would slow the very recovery it exists to protect, and the recovery
		// is announced by its applied-action log line instead of an event.
		if crashed && !w.witnessed(record.ID) {
			continue
		}
		if crashed && r.breaker != nil {
			r.breaker.RecordFailure(record.Project + "/" + record.Service)
		}
		if !crashed || r.emit == nil {
			continue
		}
		// One event per alloc, not per service. Forty allocs of one service
		// crashing is forty facts; turning that into one message is the
		// dispatcher's job, and it does it better knowing how many there were
		// (§11 storm coalescing).
		// The event name stays `service.crashed` whatever the cause, including
		// an OOM (PRD v1.68). A new `service.oom_killed` would read better right
		// up until it silently stopped matching every filter that already lists
		// `service.crashed` by name, which is the failure the vocabulary is
		// centralized to prevent (internal/notify/event.go). The cause goes in
		// the message instead, where nothing has to opt in to see it.
		policy, declared := restartPolicy(w.Desired, record)
		r.emit(crashEvent(record, policy, declared, w.Now))
	}
}

// restartPolicy finds the restart policy of the service an alloc belongs to.
// False when the service is no longer declared: its budget is then unknown,
// and the default must not be reported as if it were the service's own.
func restartPolicy(desired []Desired, record AllocRecord) (RestartPolicy, bool) {
	for _, d := range desired {
		if d.Project == record.Project && d.Service == record.Service {
			return d.Restart, true
		}
	}
	return RestartPolicy{}, false
}

// crashEvent builds service.crashed. It is pure so the wording can be tested
// without a runtime.
//
// A crash alone does not say whether anyone needs to act (PRD v1.124): the
// first crash of a service that restarts itself and the last crash of one
// Kanea has stopped restarting read the same without the budget. So the
// message says which restart comes next, of how many, and when; or that there
// will be none. The restart count stays in the detail for a receiver that
// wants the number as a field.
func crashEvent(record AllocRecord, policy RestartPolicy, declared bool, now time.Time) notify.Event {
	message := crashMessage(record)
	switch {
	case record.State == AllocFailed:
		message += fmt.Sprintf("; gave up after %s, it stays down until the service is restarted or redeployed",
			restartCount(record.Restarts))
	case record.State == AllocBackoff && declared:
		message += fmt.Sprintf("; restart %d of %d", record.Restarts+1, policy.attempts())
		if wait := record.NextRestartAt.Sub(now); wait > 0 {
			message += " in " + outage(wait)
		}
	}
	return notify.NewEvent(notify.EventServiceCrashed, record.Project, record.Service, message, now).
		WithDetail(fmt.Sprintf("restart %d", record.Restarts))
}

// recordStartFailure writes the cause of a failed create onto the alloc's
// record, so an alloc that never started can explain itself (PRD v1.68, §17).
//
// It records; it never decides. The retry stays exactly what it was (every
// pass, budget untouched) because R29's restart budget is for a workload that
// ran and crashed, and spending it on a registry outage would fail a service
// permanently for something on the node's side of the line.
func (r *Reconciler) recordStartFailure(ctx context.Context, action Action, cause error) {
	reason, message, ok := startFailure(cause)
	if !ok {
		return // not a create-path failure: a teardown, a removal, a bad action
	}
	// An ActionRemoveInit carries the *init container's* id in AllocID and
	// names no service (R32), so there is no alloc record for it to annotate;
	// proceeding would mint one keyed on an empty service name. Today that
	// branch returns a plain error and never reaches here, and this is what
	// keeps that true if it ever grows a failedAt.
	if action.Service == "" {
		return
	}

	record, err := r.loadRecord(ctx, action.Project, action.Service, action.Index)
	switch {
	case errors.Is(err, store.ErrNotFound):
		// The first create of this alloc, so there is nothing to annotate yet.
		// State stays pending, which is what the planner already assumes for an
		// alloc with no container: this record adds an explanation, not a
		// decision.
		record = AllocRecord{
			ID: action.AllocID, Project: action.Project, Service: action.Service,
			Index: action.Index, State: AllocPending, CreatedAt: r.now(),
		}
	case err != nil:
		r.log.Warn("cannot record start failure", "alloc", action.AllocID, "error", err)
		return
	}

	// A create that fails fails again every pass (a missing image does not
	// heal in five seconds) and rewriting an identical record each time would
	// turn one typo into a steady stream of Store writes, CDC changes and S3
	// uploads. Same rule as the secret syncer's: an unchanged value is not
	// written (PRD v1.44).
	if record.LastExitReason == reason && record.LastExitMessage == message {
		return
	}
	record.LastExitReason = reason
	record.LastExitMessage = message
	record.UpdatedAt = r.now()

	if err := r.persist(ctx, map[string]AllocRecord{record.ID: record}); err != nil {
		r.log.Warn("cannot record start failure", "alloc", action.AllocID, "error", err)
	}
}

// Observe turns "what containerd reports" into durable facts: crashes recorded,
// backoff deadlines set, restart budgets marked exhausted. It returns only the
// records that changed, so a steady-state pass writes nothing to the Store.
func Observe(w World) map[string]AllocRecord {
	changed := map[string]AllocRecord{}

	byService := make(map[string]Desired, len(w.Desired))
	for _, d := range w.Desired {
		byService[d.Project+"/"+d.Service] = d
	}

	// Init sequences are observed from the records rather than from w.Actual:
	// an alloc part-way through one has no main container, so it appears in
	// neither map the loop below walks (R32).
	for id, record := range w.Records {
		// A follower in AllocInit is a leftover from a node upgraded mid-
		// sequence, back when init ran per alloc. It is not running a sequence
		// any more, so timing one out would record a failure against work that
		// nothing is doing; the planner creates its task instead.
		if record.State != AllocInit || record.Index != InitLeaderIndex {
			continue
		}
		desired, isDesired := byService[record.Project+"/"+record.Service]
		if !isDesired || record.Index >= desired.Count {
			continue // being scaled in or removed; the planner tears it down
		}
		if updated, ok := observeInit(w, desired, record); ok {
			changed[id] = updated
		}
	}

	for id, status := range w.Actual {
		record, ok := w.Records[id]
		if !ok {
			continue // orphan: the planner removes it, there is nothing to record
		}
		desired, isDesired := byService[record.Project+"/"+record.Service]

		switch status.State {
		case runtime.StateRunning:
			// Adopt the spec of a record written before the field existed. Done
			// here rather than by the planner because it is an observation, not
			// a decision: this alloc is running, and what it is running is
			// whatever was declared when it started, which, for a record that
			// predates the field, is the best available answer and the only one
			// that does not roll every alloc on the node after an upgrade.
			if record.SpecHash == "" && isDesired {
				record.SpecHash = SpecHash(desired)
				record.UpdatedAt = w.Now
				changed[id] = record
			}
			if record.State != AllocRunning {
				record.State = AllocRunning
				record.NextRestartAt = time.Time{}
				// The sequence is over the moment the task is running. Clearing
				// it here rather than only in create() also covers the crash
				// window: kanead dying between starting the task and writing
				// the record leaves an AllocInit record beside a running
				// container, and this is the pass that reconciles the two.
				record.InitStep, record.InitName = 0, ""
				record.InitStartedAt = time.Time{}
				record.UpdatedAt = w.Now
				changed[id] = record
			}

		case runtime.StateStopped:
			// Only interesting if we thought it was running: that is a crash.
			// AllocInit counts: a main container that exists at all means the
			// sequence finished, so its exit is an ordinary crash.
			if record.State != AllocRunning && record.State != AllocPending &&
				record.State != AllocInit {
				continue
			}
			if !isDesired || record.Index >= desired.Count {
				continue // being scaled in or removed; not a crash
			}
			record.LastExitCode = status.ExitCode
			record.LastExitAt = exitTime(status, w.Now)
			record.LastExitReason, record.LastExitMessage = classifyExit(status)
			record.UpdatedAt = w.Now

			// An exit nobody witnessed is not a crash (PRD v1.98, R29): this
			// daemon neither started the container nor saw it run, so it died
			// with the node or during a daemon restart. The exit is recorded -
			// it happened - but the alloc goes straight to restartable with no
			// deadline and no budget verdict; the planner recovers it without
			// charge, however spent the counter is.
			if !w.witnessed(id) {
				record.State = AllocBackoff
				record.NextRestartAt = time.Time{}
				changed[id] = record
				continue
			}

			if record.Restarts >= desired.Restart.attempts() {
				record.State = AllocFailed
			} else {
				// Wait before restarting. The delay escalates with the attempt
				// number so a service that crashes on startup does not spin.
				record.State = AllocBackoff
				record.NextRestartAt = w.Now.Add(desired.Restart.delayFor(record.Restarts + 1))
			}
			changed[id] = record
		}
	}
	return changed
}

func exitTime(status runtime.Status, fallback time.Time) time.Time {
	if status.ExitedAt.IsZero() {
		return fallback
	}
	return status.ExitedAt
}

// apply executes one action.
func (r *Reconciler) apply(ctx context.Context, w World, action Action) error {
	desired, ok := desiredFor(w, action)
	switch action.Kind {
	case ActionCreate, ActionStart, ActionRestart, ActionReplace, ActionRecover:
		if !ok {
			return fmt.Errorf("no desired state for %s", action.AllocID)
		}
	}

	switch action.Kind {
	case ActionWait:
		return nil // nothing to do; the reason is the whole point

	case ActionCreate:
		return r.create(ctx, desired, action)

	case ActionStart:
		if err := r.driver.Start(ctx, action.Project, action.AllocID); err != nil {
			return failedAt(phaseStart, err)
		}
		return r.markRunning(ctx, w, action)

	case ActionRestart, ActionReplace, ActionRecover:
		// Tear the old container down first: containerd will not reuse the id,
		// and a half-dead task would keep its cgroup and netns pinned.
		//
		// The three kinds do the same thing here and differ in what create
		// makes of the record they leave behind: a crash spends the restart
		// budget, a deploy starts a new one, and a recovery carries the
		// counter untouched (PRD v1.98).
		if err := r.teardown(ctx, w, desired, action); err != nil {
			return err
		}
		return r.create(ctx, desired, action)

	case ActionRemove:
		return r.remove(ctx, w, desired, ok, action)

	case ActionInitStep:
		if !ok {
			return fmt.Errorf("no desired state for %s", action.AllocID)
		}
		return r.advanceInit(ctx, desired, action)

	case ActionRemoveInit:
		// AllocID is the init container's own id here. Removal only: the
		// alloc's netns, secrets and volumes are shared and outlive any one
		// step, so tearing them down would cut the sequence off at the knees.
		if err := r.driver.Remove(ctx, action.Project, action.AllocID); err != nil {
			return fmt.Errorf("remove init container: %w", err)
		}
		return nil

	default:
		return fmt.Errorf("unknown action %q", action.Kind)
	}
}

// prepareAlloc does everything an alloc needs before any of its containers can
// be created: the resolver, the images, the volumes, the grants, the secrets
// tree and the network attachment.
//
// It is shared by create() and by advanceInit() (R32), and every step of it is
// idempotent, which is what lets an init sequence resume after a kanead
// restart: the daemon that starts step 3 may not be the one that started
// step 0. It takes *Desired because ensureVolumes and ensurePassthrough resolve
// node-local paths into it, and the spec cannot be built until they have.
func (r *Reconciler) prepareAlloc(
	ctx context.Context, desired *Desired, action Action,
) (runtime.AllocSpec, allocSecrets, allocFiles, error) {
	var sec allocSecrets
	var files allocFiles

	// Which resolver an alloc talks to is a property of the node, not the job,
	// so it is filled in here rather than carried through the Store.
	if path, err := r.resolvConfFor(desired.Project); err != nil {
		// Not fatal: an alloc with the image's own resolv.conf can still reach
		// external names, it just cannot resolve peers by their internal name.
		// Refusing to start it would turn a degraded deploy into no deploy.
		r.log.Warn("cannot provide internal DNS to alloc",
			"project", desired.Project, "alloc", action.AllocID, "error", err)
	} else {
		desired.ResolvConfPath = path
	}

	auth, err := r.registryAuth(ctx, *desired)
	if err != nil {
		// Credentials are part of getting the image, and that is how it reads to
		// whoever has to fix it.
		return runtime.AllocSpec{}, sec, files, failedAt(phaseImage, err)
	}
	// RunImage, not Image: a service with auto-update on declares a tag and
	// runs the digest that tag resolved to (R19).
	if _, err := r.driver.EnsureImage(ctx, runtime.ImageRef{
		Project: desired.Project, Ref: desired.RunImage(), Auth: auth,
		Policy: r.effectivePullPolicy(desired.PullPolicy),
	}); err != nil {
		return runtime.AllocSpec{}, sec, files, failedAt(phaseImage, err)
	}
	// Every init image too, before any of them runs (R32).
	//
	// The main image first and the steps before step 0 is deliberate on both
	// counts: discovering a typo in the third block after two irreversible
	// database steps have run is exactly the failure this ordering avoids, and
	// so is running a five-minute migration for a task whose own image does not
	// exist. Pulling is cheap and side-effect-free; a half-applied migration is
	// neither. Nothing is re-pulled at the step itself beyond a local lookup.
	for i := range desired.Init {
		if err := r.ensureInitImage(ctx, *desired, desired.Init[i]); err != nil {
			return runtime.AllocSpec{}, sec, files, failedAt(phaseImage, err)
		}
	}
	// Volumes before the spec, not just before the task. Directories have to
	// exist so the runtime does not create a bind-mount source as a root-owned
	// directory at an unpredictable moment, and a host volume's real path is
	// only known once the allowlist has resolved it, so the spec cannot be
	// built until that has happened.
	if err := r.ensureVolumes(ctx, *desired, action.Index); err != nil {
		return runtime.AllocSpec{}, sec, files, failedAt(phaseVolume, err)
	}
	// Grants resolve here for the same reason: a device node's real path is a
	// node-local fact the spec cannot carry, and it has to be known before the
	// spec is built.
	if err := r.ensurePassthrough(*desired); err != nil {
		return runtime.AllocSpec{}, sec, files, failedAt(phasePassthrough, err)
	}
	// And env secrets resolve at exactly this point (PRD §6.2 R3): the record
	// keeps the references, the alloc gets per-alloc tmpfs files and a mount
	// presenting them, and the spec's env carries the file paths (or the
	// inlined values, for the weaker secret-env: form). A reference that does
	// not resolve fails the alloc honestly, like a missing image.
	sec, err = r.ensureSecrets(ctx, *desired,
		AllocID(desired.Project, desired.Service, action.Index))
	if err != nil {
		return runtime.AllocSpec{}, sec, files, failedAt(phaseSecrets, err)
	}

	// Spec-declared files, after secrets so both trees exist before the spec is
	// built, and appended to Mounts last so a file at a path inside a volume
	// wins - the reverse would make "declare a file at a path" mean something
	// else (R35).
	files, err = r.ensureFiles(ctx, *desired,
		AllocID(desired.Project, desired.Service, action.Index))
	if err != nil {
		return runtime.AllocSpec{}, sec, files, failedAt(phaseFiles, err)
	}

	spec := AllocSpecFor(*desired, action.Index, r.logDir, r.volumeDir)
	if sec.Env != nil {
		spec.Env = sec.Env
	}
	if sec.Mount != nil {
		spec.Mounts = append(spec.Mounts, *sec.Mount)
	}
	spec.Mounts = append(spec.Mounts, files.Mounts...)
	// Network before task: an alloc must never run without its network, and the
	// datapath denies an attachment whose identity is not yet written (§5.2.5).
	if r.network != nil {
		if err := r.network.Attach(ctx, spec); err != nil {
			return runtime.AllocSpec{}, sec, files, failedAt(phaseNetwork, err)
		}
	} else {
		spec.NetnsPath = ""
	}
	return spec, sec, files, nil
}

func (r *Reconciler) create(ctx context.Context, desired Desired, action Action) error {
	spec, sec, files, err := r.prepareAlloc(ctx, &desired, action)
	if err != nil {
		return err
	}

	// The sequence starts here and create returns: the netns, the volumes and
	// the secrets tree are in place and every step joins them, so nothing below
	// is needed until the last step has exited zero. The pass moves on to other
	// services rather than waiting (R32).
	//
	// action.Init is set by planInit alone, and only with InitDone: the
	// sequence already ran and this create is the one that finally builds the
	// task. Anything else - a first create, a restart, a deploy - starts at
	// step 0, which is what makes a sequence re-run on every alloc creation.
	//
	// Only for the leader, though (R32, v1.92). Every other alloc reaches this
	// point having already waited for the leader's sequence in the planner, so
	// it builds its task directly; running a sequence here would be the third
	// concurrent migration this change exists to prevent.
	sequenceDone := action.Init != nil && action.Init.Op == InitDone
	if len(desired.Init) > 0 && action.Index == InitLeaderIndex && !sequenceDone {
		return r.startInitStep(ctx, desired, action, spec, sec, files, 0)
	}

	if err := r.driver.Create(ctx, spec); err != nil {
		return failedAt(phaseCreate, err)
	}
	// Between create and start, and nowhere else: this is when the uid of a
	// task with no user block is first known, and the last moment before it
	// reads its credentials (R3, v1.119).
	if phase, err := r.claimFiles(ctx, desired.Project, spec.ID, taskReader, sec, files); err != nil {
		// Removed rather than left created: the planner starts a created
		// container it finds, and this one would start unable to read them.
		return failedAt(phase, errors.Join(err, r.driver.Remove(ctx, desired.Project, spec.ID)))
	}
	if err := r.driver.Start(ctx, desired.Project, spec.ID); err != nil {
		return failedAt(phaseStart, err)
	}

	now := r.now()
	record := AllocRecord{
		ID: spec.ID, Project: desired.Project, Service: desired.Service, Index: action.Index,
		Image: desired.Image, SpecHash: SpecHash(desired),
		State: AllocRunning, CreatedAt: now, UpdatedAt: now,
	}
	// The sequence is over; a running alloc must not keep pointing at a step.
	// The zero values are what omitempty needs to drop the keys entirely, so a
	// service with no init blocks writes exactly the record it wrote before
	// v1.84 (the R23 rule, applied to the record's wire format).
	if existing, err := r.loadRecord(ctx, desired.Project, desired.Service, action.Index); err == nil {
		// Whether the history carries over is decided by the spec, not by the
		// action kind: an alloc created from a different spec than the one that
		// was here is a new thing that happens to occupy the same index, and
		// charging it for the previous occupant's crashes would mean a service
		// that exhausted its restart budget could not be fixed by deploying the
		// fix. An unstamped record is treated as the same spec, because it is
		// the same spec far more often than not.
		sameSpec := existing.SpecHash == "" || existing.SpecHash == record.SpecHash
		if sameSpec {
			// Preserve the restart history across a restart: the budget is the
			// whole point, and resetting it here would make attempts unbounded.
			record.CreatedAt = existing.CreatedAt
			record.Restarts = existing.Restarts
			record.LastExitCode = existing.LastExitCode
			record.LastExitAt = existing.LastExitAt
			// The explanation travels with the exit it explains, but only when
			// there was one. A record whose reason came from a *start* failure
			// has no exit to carry, and this create is the moment that failure
			// stopped being true: leaving the reason on would leave "image not
			// found" printed against an alloc that is now running.
			if !existing.LastExitAt.IsZero() {
				record.LastExitReason = existing.LastExitReason
				record.LastExitMessage = existing.LastExitMessage
			}
			if action.Kind == ActionRestart {
				record.Restarts++
			}
		}
	}
	return r.persist(ctx, map[string]AllocRecord{record.ID: record})
}

// ensureVolumes prepares each declared volume before the alloc that needs it.
//
// It walks the service's volumes rather than the spec's mounts, because not
// every mount is a volume. resolv.conf is bind-mounted from a *file*, and
// running MkdirAll over the mount list would try to turn it into a directory:
// which fails, and takes the whole alloc with it.
//
// A failure here fails the alloc, which is the point (PRD §8): a workload that
// starts against a volume that did not mount writes its data into an empty
// local directory and reports success the whole time.
func (r *Reconciler) ensureVolumes(ctx context.Context, d Desired, index int) error {
	for i := range d.Volumes {
		v := &d.Volumes[i]

		// A host volume is the operator's directory, not Kanea's. It is checked
		// against the allowlist and, unless the spec asked for it with
		// `create = true`, never created: a host path that does not exist is a
		// mistake to report, not a directory to invent (R15). Even when it is
		// created it is not chowned: creating a directory does not change
		// whose it is, which is why R24 still refuses ownership here.
		if v.Resource.IsHost() {
			if r.mounts == nil {
				return fmt.Errorf("volume %s is a host volume but host volumes are not configured", v.Name)
			}
			resolved, err := r.mounts.ResolveHost(v.Resource.Path, v.Resource.Create)
			if err != nil {
				return fmt.Errorf("volume %s: %w", v.Name, err)
			}
			// The string Resolve answers about is not pinned; the staging
			// bind is (K-20). What the alloc mounts is the staged object.
			staged, err := r.mounts.StageHost(AllocID(d.Project, d.Service, index), v.Name, resolved)
			if err != nil {
				return fmt.Errorf("volume %s: %w", v.Name, err)
			}
			v.resolvedHostPath = staged
			continue
		}

		path := VolumePath(r.volumeDir, d, index, *v)
		if !withinBase(r.volumeDir, path) {
			// Names are DNS-1123 labels at both boundaries (parse, apply
			// seam); this is the assertion at the point of the root write.
			return fmt.Errorf("volume %s: path %q escapes the volume directory", v.Name, path)
		}
		if err := os.MkdirAll(path, 0o750); err != nil {
			return fmt.Errorf("volume %s: %w", v.Name, err)
		}
		if !v.Resource.NeedsMount() {
			// A local volume is a directory Kanea owns, so ownership (R24) is
			// a chown on it. For a mounted volume this directory is only the
			// mount point and vanishes underneath the mount, so the ownership
			// travels in the mount command instead.
			if err := applyOwnership(path, *v); err != nil {
				return fmt.Errorf("volume %s: %w", v.Name, err)
			}
			continue
		}
		if r.mounts == nil {
			return fmt.Errorf("volume %s needs a %s mount but no mount manager is configured",
				v.Name, v.Resource.Type)
		}
		req := storage.Request{
			Resource: v.Resource, Target: path, ReadOnly: v.ReadOnly,
			UID: v.UID, GID: v.GID, Mode: v.Mode,
			// Who the mount is for, so its failure is an event about this
			// service and a project's own channels receive it (PRD v1.124).
			Project: d.Project, Service: d.Service,
		}
		if err := r.mounts.Ensure(ctx, req); err != nil {
			return fmt.Errorf("volume %s: %w", v.Name, err)
		}
	}
	return nil
}

// applyOwnership chowns and chmods a local volume's directory (jobspec R24).
//
// The top level only, and reapplied at every alloc start. Both halves of that
// are deliberate: it is O(1) in the alloc start path and idempotent, where a
// recursive walk would be neither and would additionally overwrite ownership a
// workload had set on purpose. A stock image writing into the directory
// inherits the ownership anyway, which is the case this serves.
//
// A failure fails the alloc, like a mount failure (PRD §8). A workload started
// against a directory it cannot write reports healthy and does the wrong thing
// for as long as nobody looks.
func applyOwnership(path string, v Volume) error {
	if !v.Owned() {
		return nil
	}
	// -1 leaves that half unchanged, which is chown(2)'s own convention and
	// what an operator who set only one of the two is asking for.
	uid, gid := -1, -1
	if v.UID != nil {
		uid = int(*v.UID)
	}
	if v.GID != nil {
		gid = int(*v.GID)
	}
	if uid >= 0 || gid >= 0 {
		if err := os.Chown(path, uid, gid); err != nil {
			return fmt.Errorf("chown %s to %d:%d: %w", path, uid, gid, err)
		}
	}
	if v.Mode != nil {
		if err := os.Chmod(path, os.FileMode(*v.Mode)); err != nil {
			return fmt.Errorf("chmod %s to %04o: %w", path, *v.Mode, err)
		}
	}
	return nil
}

// registryAuth resolves the credential an image is pulled with, if one is named.
//
// The value is never logged and never stored: it is read at alloc start and
// handed straight to the driver.
func (r *Reconciler) registryAuth(ctx context.Context, d Desired) ([]byte, error) {
	if d.RegistryAuthRef == "" {
		return nil, nil
	}
	if r.secrets == nil {
		return nil, fmt.Errorf("service names a registry credential but no secret store is configured")
	}
	auth, err := r.secrets.Resolve(ctx, d.RegistryAuthRef)
	if err != nil {
		// The reference is named, the value is not: quoting the ref is safe
		// and is the only way to find the typo.
		return nil, fmt.Errorf("registry credential %q: %w", d.RegistryAuthRef, err)
	}
	return auth, nil
}

// ensurePassthrough resolves the service's device and socket grants against the
// node's config (R17, R18).
//
// Every failure here fails the alloc. There is deliberately no path on which a
// container starts without a passthrough it asked for: a transcoder silently
// running without its GPU is a service that looks healthy and does the wrong
// thing slowly, and a socket that quietly did not appear is worse; the
// workload's own error would be the first anyone hears of it.
func (r *Reconciler) ensurePassthrough(d Desired) error {
	if len(d.Devices) == 0 && len(d.Sockets) == 0 {
		return nil
	}
	if r.passthrough == nil {
		return fmt.Errorf("service asks for device or socket passthrough but no grants " +
			"are configured on this node (this node's /etc/kanea/kanea.hcl " +
			"defines no device or socket blocks)")
	}

	for i := range d.Devices {
		req := &d.Devices[i]
		granted, err := r.passthrough.ResolveDevice(d.Project, req.Grant)
		if err != nil {
			return fmt.Errorf("device %s: %w", req.Name, err)
		}
		nodes := make([]runtime.Device, 0, len(granted))
		for _, g := range granted {
			nodes = append(nodes, runtime.Device{Path: g.Path, Perms: g.Perms})
		}
		req.resolved = nodes
	}

	for i := range d.Sockets {
		req := &d.Sockets[i]
		resolved, err := r.passthrough.ResolveSocket(d.Project, req.Grant)
		if err != nil {
			return fmt.Errorf("socket %s: %w", req.Name, err)
		}
		req.resolvedHostPath = resolved
	}
	return nil
}

func (r *Reconciler) teardown(ctx context.Context, w World, desired Desired, action Action) error {
	// Init containers first (R32). They live in the alloc's network namespace
	// and may be mid-write to its volumes, so every reason the main container
	// goes before Detach, discardSecrets and UnstageHost applies to them one
	// container wider.
	//
	// Swept by what exists under this alloc's prefix rather than by the spec's
	// list: a half-run sequence a deploy is abandoning has steps whose names
	// the new spec no longer contains, and iterating the current spec would
	// leave exactly those behind.
	for id, status := range w.InitActual {
		if status.AllocID != action.AllocID {
			continue
		}
		if err := r.driver.Stop(ctx, action.Project, id, r.stopGrace); err != nil {
			return fmt.Errorf("stop init container %s: %w", id, err)
		}
		if err := r.driver.Remove(ctx, action.Project, id); err != nil {
			return fmt.Errorf("remove init container %s: %w", id, err)
		}
	}
	if err := r.driver.Stop(ctx, action.Project, action.AllocID, r.stopGrace); err != nil {
		return fmt.Errorf("stop: %w", err)
	}
	if err := r.driver.Remove(ctx, action.Project, action.AllocID); err != nil {
		return fmt.Errorf("remove: %w", err)
	}
	// Detach after the task is gone: CNI DEL needs the namespace to still
	// exist (spike ②).
	if r.network != nil {
		spec := AllocSpecFor(desired, action.Index, r.logDir, r.volumeDir)
		if err := r.network.Detach(ctx, spec); err != nil {
			return fmt.Errorf("detach network: %w", err)
		}
	}
	// The alloc's secrets are per-alloc tmpfs files (PRD §6.2 R3): they die
	// with the alloc, not at the next boot.
	r.discardSecrets(action.AllocID)
	// The alloc's secret-bearing files go with it, for the same reason. The
	// plain tree is shared by every alloc of the service and is left alone.
	r.discardFiles(action.AllocID)
	// Staged host-volume binds die with the alloc too (K-20): the staging
	// tree is per-alloc, and a leaked bind pins a directory nobody owns.
	if r.mounts != nil {
		if err := r.mounts.UnstageHost(action.AllocID); err != nil {
			// Logged, not returned: the alloc is already gone, and retrying
			// teardown for a mount is the janitor's job, not a reconcile
			// failure's.
			r.log.Warn("cannot unstage host volumes", "alloc", action.AllocID, "error", err)
		}
	}
	return nil
}

func (r *Reconciler) remove(ctx context.Context, w World, desired Desired, stillDeclared bool, action Action) error {
	if err := r.teardown(ctx, w, desired, action); err != nil {
		return err
	}

	record, ok := w.Records[action.AllocID]
	if !ok {
		return nil // nothing durable to clean up
	}
	// An alloc that exhausted its restart budget keeps its record, marked
	// failed: `kanea ps` must be able to explain why it is not running. The
	// decision comes from the record and the policy, never from the reason
	// string: that text is for humans.
	//
	// But only while the service still exists. Once it is deleted, keeping the
	// record would leave a permanent ghost in `kanea ps` that no command could
	// clear.
	if stillDeclared && (record.State == AllocFailed || record.Restarts >= desired.Restart.attempts()) {
		record.State = AllocFailed
		record.UpdatedAt = r.now()
		return r.persist(ctx, map[string]AllocRecord{record.ID: record})
	}
	_, err := r.store.Apply(ctx, store.DeleteMutation(store.KindAlloc, record.Key()))
	return err
}

func (r *Reconciler) markRunning(ctx context.Context, w World, action Action) error {
	return r.updateRecord(ctx, w, action, func(rec *AllocRecord) {
		rec.State = AllocRunning
		rec.NextRestartAt = time.Time{}
		rec.UpdatedAt = r.now()
	})
}

func (r *Reconciler) updateRecord(ctx context.Context, w World, action Action, mutate func(*AllocRecord)) error {
	record, ok := w.Records[action.AllocID]
	if !ok {
		return nil
	}
	mutate(&record)
	return r.persist(ctx, map[string]AllocRecord{record.ID: record})
}

// persist writes alloc records in one batch, so a multi-alloc change commits
// and replicates atomically (store.Apply allocates a single index per batch).
func (r *Reconciler) persist(ctx context.Context, records map[string]AllocRecord) error {
	muts := make([]store.Mutation, 0, len(records))
	for _, rec := range sortedRecords(records) {
		mut, err := store.PutMutation(store.KindAlloc, rec.Key(), rec)
		if err != nil {
			return err
		}
		muts = append(muts, mut)
	}
	if len(muts) == 0 {
		return nil
	}
	_, err := r.store.Apply(ctx, muts...)
	return err
}

// ---- state loading ----

func (r *Reconciler) loadDesired(ctx context.Context) ([]Desired, error) {
	var out []Desired
	opts := store.ListOptions{}
	for {
		values, page, err := store.ListValues[Desired](ctx, r.store, store.KindService, opts)
		if err != nil {
			return nil, err
		}
		for _, d := range values {
			// A service declared with a `build` block and no `task.image` has
			// nothing to run until its first build lands and the deployer pins
			// a digest (§6.2 R8, §10.2). Skipping it is what makes that a
			// legitimate declaration rather than an alloc that fails to pull
			// "" every backoff for as long as the build takes.
			if d.Image == "" {
				r.log.Debug("service has no image yet; waiting for a build",
					"service", d.Project+"/"+d.Service)
				continue
			}
			out = append(out, d)
		}
		if !page.More {
			return out, nil
		}
		opts.After = page.NextAfter
	}
}

func (r *Reconciler) loadRecords(ctx context.Context) (map[string]AllocRecord, error) {
	out := map[string]AllocRecord{}
	opts := store.ListOptions{}
	for {
		values, page, err := store.ListValues[AllocRecord](ctx, r.store, store.KindAlloc, opts)
		if err != nil {
			return nil, err
		}
		for _, rec := range values {
			out[rec.ID] = rec
		}
		if !page.More {
			return out, nil
		}
		opts.After = page.NextAfter
	}
}

func (r *Reconciler) loadRecord(ctx context.Context, project, service string, index int) (AllocRecord, error) {
	rec, _, err := store.GetValue[AllocRecord](ctx, r.store, store.KindAlloc, AllocKey(project, service, index))
	return rec, err
}

// loadActual asks the driver about every project that appears in desired state
// or in the records: the latter so an alloc whose service was deleted is still
// discovered and cleaned up.
func (r *Reconciler) loadActual(
	ctx context.Context, desired []Desired, records map[string]AllocRecord,
) (map[string]runtime.Status, map[string]InitStatus, error) {
	projects := map[string]struct{}{}
	for _, d := range desired {
		projects[d.Project] = struct{}{}
	}
	for _, rec := range records {
		projects[rec.Project] = struct{}{}
	}

	out := map[string]runtime.Status{}
	inits := map[string]InitStatus{}
	for _, project := range sortedKeys(projects) {
		statuses, err := r.driver.List(ctx, project)
		if err != nil {
			return nil, nil, fmt.Errorf("list %s: %w", project, err)
		}
		for _, s := range statuses {
			// The partition, and it is the whole safety property of R32's
			// container identity: everything downstream of Actual reasons about
			// allocs, and an init container has no alloc record, so leaving one
			// in Actual would make planOrphans destroy a running migration on
			// the pass after it started.
			if s.IsInit() {
				allocID, ok := runtime.AllocIDOf(s.ID)
				if !ok {
					// Labelled init, unparseable id: not something this
					// package created, so leave it alone rather than invent a
					// removal for a container it cannot attribute.
					r.log.Warn("ignoring init-labelled container with an unrecognised id",
						"project", project, "container", s.ID)
					continue
				}
				inits[s.ID] = InitStatus{Status: s, Project: project, AllocID: allocID}
				continue
			}
			// A debug session's container (PRD §16.2, v1.120) is the same
			// hazard from the other side: it has no alloc record either, so
			// in Actual it would be planned away as an orphan alloc in the
			// middle of someone's session. The session owns it; this only
			// removes one that nobody holds any more, which after a kanead
			// restart is every one of them.
			if s.IsDebug() {
				if !s.Session {
					r.reapDebug(ctx, project, s.ID)
				}
				continue
			}
			out[s.ID] = s
		}
	}
	return out, inits, nil
}

// reapDebug removes a debug container no session holds. A failure is logged
// and retried by the next pass: the container's processes are already dead or
// dying with their session, so what is left is a snapshot, not a workload.
func (r *Reconciler) reapDebug(ctx context.Context, project, id string) {
	if err := r.driver.Remove(ctx, project, id); err != nil {
		r.log.Warn("cannot remove a leftover debug container",
			"project", project, "container", id, "error", err)
		return
	}
	r.log.Info("removed a debug container no session holds",
		"project", project, "container", id)
}

func desiredFor(w World, action Action) (Desired, bool) {
	for _, d := range w.Desired {
		if d.Project == action.Project && d.Service == action.Service {
			return d, true
		}
	}
	return Desired{Project: action.Project, Service: action.Service}, false
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedRecords(m map[string]AllocRecord) []AllocRecord {
	out := make([]AllocRecord, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key() < out[j].Key() })
	return out
}

// NetnsNetwork is the network off Linux, where the eBPF datapath cannot load:
// a persistent netns per alloc, no IPs, no policy, no LB. It lets kanead start
// on a development machine and is never a deployment; cmd/kanea selects it by
// platform, and no setting does (PRD v1.115).
type NetnsNetwork struct{}

// Attach creates the alloc's network namespace.
func (NetnsNetwork) Attach(_ context.Context, spec runtime.AllocSpec) error {
	_, err := runtime.CreateNetns(spec.ID)
	return err
}

// Detach removes it. Called only after the task is gone.
func (NetnsNetwork) Detach(_ context.Context, spec runtime.AllocSpec) error {
	return runtime.DeleteNetns(spec.ID)
}

// NetnsNetwork deliberately does not implement NetworkInspector. /run/netns is a
// shared host resource and a bare namespace carries no mark of who made it, so
// "everything I did not expect" would include namespaces belonging to other
// tools, and reaping means deleting. The datapath driver can reap precisely
// because its veths carry an ownership alias (internal/datapath).

// probeHealth runs due health checks and returns the records that changed.
//
// Probes run concurrently and every one is bounded by its own timeout, because
// this is inside the reconcile pass: a service whose check hangs must not delay
// convergence for everything else on the node. The declared interval is honoured
// via LastProbeAt rather than by a separate timer, so a check declaring "30s"
// runs every 30s even though the loop wakes every 10s.
func (r *Reconciler) probeHealth(ctx context.Context, w World, attachments map[string]network.Attachment) map[string]AllocRecord {
	if r.prober == nil {
		return nil
	}

	type job struct {
		record AllocRecord
		target ProbeTarget
		check  HealthCheck
		// count is the service's declared allocs, for "N of M healthy".
		count int
	}
	var jobs []job

	for _, d := range w.Desired {
		if !d.Check.configured() {
			continue
		}
		for i := range d.Count {
			id := AllocID(d.Project, d.Service, i)

			// Only a running alloc is worth probing: a stopped one is the
			// restart policy's business, and probing it would just produce
			// failures that mean nothing new.
			if status, ok := w.Actual[id]; !ok || status.State != runtime.StateRunning {
				continue
			}
			record, ok := w.Records[id]
			if !ok {
				continue // created this pass; probe it on the next one
			}
			if !record.LastProbeAt.IsZero() && w.Now.Sub(record.LastProbeAt) < d.Check.interval() {
				continue
			}
			jobs = append(jobs, job{
				record: record,
				target: ProbeTarget{Project: d.Project, AllocID: id, IPv4: attachments[id].IPv4},
				check:  *d.Check,
				count:  d.Count,
			})
		}
	}
	if len(jobs) == 0 {
		return nil
	}

	type flip struct {
		before, after AllocRecord
		count         int
	}
	var (
		mu      sync.Mutex
		changed = make(map[string]AllocRecord, len(jobs))
		flips   []flip
		wg      sync.WaitGroup
	)
	for _, j := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := r.prober.Probe(ctx, j.target, j.check)

			mu.Lock()
			defer mu.Unlock()
			if record, ok := applyProbe(j.record, j.check, err, w.Now); ok {
				changed[record.ID] = record
				// Only the transition, not every failing probe. A service that
				// is unhealthy for an hour is one event, not one every five
				// seconds: the check interval must not become a message rate.
				if record.Healthy != j.record.Healthy {
					flips = append(flips, flip{before: j.record, after: record, count: j.count})
				}
			}
		}()
	}
	wg.Wait()

	// Announced once every probe of the pass is in, because the event says
	// how many of the service's allocs are still healthy (PRD v1.124) and a
	// count taken mid-pass would miss the sibling that failed a moment later.
	// In alloc order, so two allocs flipping in one pass read the same way
	// every time.
	sort.Slice(flips, func(i, k int) bool { return flips[i].after.ID < flips[k].after.ID })
	for _, f := range flips {
		r.emitHealth(f.before, f.after, healthOf(w.Records, changed, f.after, f.count))
	}
	return changed
}

// fleetHealth is how many of a service's declared allocs are healthy. A zero
// total means it was not counted, which is not the same as none.
type fleetHealth struct {
	healthy, total int
}

// healthOf counts a service's healthy allocs after a pass's probes: changed
// holds what the probes just decided and wins over the stored record.
func healthOf(records, changed map[string]AllocRecord, of AllocRecord, count int) fleetHealth {
	out := fleetHealth{total: count}
	for i := range count {
		id := AllocID(of.Project, of.Service, i)
		rec, ok := changed[id]
		if !ok {
			rec = records[id]
		}
		if rec.State == AllocRunning && rec.Healthy {
			out.healthy++
		}
	}
	return out
}

// emitHealth publishes a health transition (§11): before is the record the
// probe found, after is what the probe made of it.
func (r *Reconciler) emitHealth(before, after AllocRecord, fleet fleetHealth) {
	if r.emit == nil {
		return
	}
	r.emit(healthEvent(before, after, fleet, r.now()))
}

// healthEvent builds the event for a health transition. It is pure so the
// wording can be tested without a prober.
//
// A recovery says what it recovered from (PRD v1.123): the passing probe
// clears the failure count, the message and the start of the run, so the
// record as the probe found it is the only place they still exist. Without
// them the message that closes an incident says neither how long it was nor
// what it had been.
//
// A failure says how far the service has fallen (PRD v1.124): one alloc of
// three failing its check is a degraded service, the last one failing is an
// outage, and the failure text alone does not tell them apart.
func healthEvent(before, after AllocRecord, fleet fleetHealth, now time.Time) notify.Event {
	if !after.Healthy {
		message := fmt.Sprintf("alloc %d: %s", after.Index, after.HealthMessage)
		if after.HealthFailures > 0 {
			checks := "checks"
			if after.HealthFailures == 1 {
				checks = "check"
			}
			message += fmt.Sprintf(" (%d failed %s)", after.HealthFailures, checks)
		}
		if fleet.total > 0 {
			message += fmt.Sprintf("; %d of %d allocs healthy", fleet.healthy, fleet.total)
		}
		event := notify.NewEvent(notify.EventServiceUnhealthy, after.Project, after.Service, message, now)
		if after.HealthMessage != "" {
			event = event.WithDetail(after.HealthMessage)
		}
		return event
	}

	message := "health check passing"
	if before.HealthFailures > 0 {
		checks := "checks"
		if before.HealthFailures == 1 {
			checks = "check"
		}
		if before.FailingSince.IsZero() {
			// A run that began before the field existed. The count times the
			// interval is not its length: probes run on reconcile passes.
			message += fmt.Sprintf(" after %d failed %s", before.HealthFailures, checks)
		} else {
			message += fmt.Sprintf(" after failing for %s (%d %s)",
				outage(after.LastProbeAt.Sub(before.FailingSince)), before.HealthFailures, checks)
		}
		if before.HealthMessage != "" {
			message += "; last failure: " + before.HealthMessage
		}
	}
	event := notify.NewEvent(notify.EventServiceHealthy, after.Project, after.Service,
		fmt.Sprintf("alloc %d: %s", after.Index, message), now)
	if before.HealthFailures > 0 && before.HealthMessage != "" {
		event = event.WithDetail(before.HealthMessage)
	}
	return event
}

// outage renders how long a check was failing: to the second, which is finer
// than any probe interval, and to the millisecond below one so that a very
// short run does not read as "0s".
func outage(d time.Duration) string {
	if d < time.Second {
		return d.Round(time.Millisecond).String()
	}
	return d.Round(time.Second).String()
}

// applyProbe folds one probe result into a record, reporting whether anything
// changed. It is pure so the threshold logic can be tested directly.
func applyProbe(record AllocRecord, check HealthCheck, probeErr error, now time.Time) (AllocRecord, bool) {
	before := record

	record.LastProbeAt = now
	if probeErr == nil {
		// A single pass clears the counter, so a service that fails
		// intermittently below the threshold is never marked unhealthy.
		record.HealthFailures = 0
		record.HealthMessage = ""
		record.FailingSince = time.Time{}
		record.Healthy = true
	} else {
		record.HealthFailures++
		record.HealthMessage = probeErr.Error()
		// The start of the run, set once: the first failure after a pass. A
		// run already under way keeps whatever it has, including nothing.
		if record.HealthFailures == 1 {
			record.FailingSince = now
		}
		// Healthy stays true until the threshold is crossed: that is what the
		// `failures` field is for, and flipping on the first failure would make
		// every transient blip a dependency outage for everything downstream.
		if record.HealthFailures >= check.failureThreshold() {
			record.Healthy = false
		}
	}

	if record.Healthy != before.Healthy {
		record.UpdatedAt = now
	}
	// LastProbeAt always moves, so the record is always worth writing, but only
	// report a change when something a reader cares about actually differs.
	changed := record.Healthy != before.Healthy ||
		record.HealthFailures != before.HealthFailures ||
		record.HealthMessage != before.HealthMessage ||
		now.Sub(before.LastProbeAt) >= check.interval()
	return record, changed
}

// pruneMounts releases network volumes no declared service still needs.
//
// It runs as a sweep, like the network reaper, rather than in teardown. A
// network volume is shared by every alloc of its service, so the question is
// never "is this alloc gone" but "does anything still want this mount", and
// the answer only exists at the level of the whole desired state.
func (r *Reconciler) pruneMounts(ctx context.Context, w World) {
	if r.mounts == nil {
		return
	}
	keep := map[string]struct{}{}
	for _, d := range w.Desired {
		for _, v := range d.Volumes {
			if v.Resource.NeedsMount() {
				keep[SharedVolumeHostPath(r.volumeDir, d.Project, d.Service, v.Name)] = struct{}{}
			}
		}
	}
	if err := r.mounts.Prune(ctx, keep); err != nil {
		// A mount that will not release is not worth failing a pass over: the
		// data is safe, the next pass retries, and the alternative is halting
		// convergence because a dead NFS server will not let go.
		r.log.Warn("cannot release unused volume mounts", "error", err)
	}
}
