package runtime

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/pkg/oci"
	specs "github.com/opencontainers/runtime-spec/specs-go"
)

// MinAllocIDLength is the shortest usable alloc id. The datapath derives a
// host veth name from a hash of the id (internal/datapath), and keeping a
// floor of 5 leaves headroom and matches the id lengths the reconciler mints.
// Catching a too-short id here turns a downstream failure into a clear error.
const MinAllocIDLength = 5

// Container-label keys and roles (PRD §6.2 R32). A container with no
// LabelRole is the alloc's own task: that is what every container created
// before v1.84 is, so absence must never read as "unknown". The third role,
// RoleDebug, lives beside the sessions it labels (debug.go).
const (
	LabelRole = "kanea.role"
	RoleInit  = "init"
)

// initIDInfix separates an alloc id from the step it carries.
//
// The dot is load-bearing. An alloc id is "<project>-<service>-<index>" where
// both names are DNS-1123 labels (lowercase alphanumerics and dashes) and the
// index is digits, so a dot cannot occur in one; with a dash instead, an init
// block named "1" on alloc "shop-web-0" would yield "shop-web-0-init-0-1",
// which is a perfectly well-formed alloc id for project "shop", service
// "web-0-init-0", index 1. World.Actual is keyed by id, so that collision is a
// live alloc silently overwritten by a migration's status.
const initIDInfix = ".init."

// InitID is the containerd id of one init container: "<alloc>.init.<n>.<name>".
//
// The ordinal is in it so a sweep can work by prefix and a listing reads in
// order; the name is in it so the log file and `ctr containers ls` are legible.
func InitID(allocID string, ordinal int, name string) string {
	return allocID + initIDInfix + strconv.Itoa(ordinal) + "." + name
}

// AllocIDOf returns the alloc an init container id belongs to, and whether the
// id was one. It is the inverse of InitID and is safe precisely because an
// alloc id contains no dot.
func AllocIDOf(id string) (string, bool) {
	i := strings.Index(id, initIDInfix)
	if i <= 0 {
		return "", false
	}
	return id[:i], true
}

// looksLikeInitID is the id-shape half of the role check, used only when the
// label could not be read at all.
func looksLikeInitID(id string) bool {
	_, ok := AllocIDOf(id)
	return ok
}

// invalidID is (uid_t)-1, which is a sentinel rather than a user (PRD §6.2 R23).
const invalidID uint32 = 1<<32 - 1

// DefaultPidsLimit contains fork bombs when the caller does not set one.
// PRD §5.2.11 requires a pids cap on every alloc, not just a memory cap.
const DefaultPidsLimit int64 = 256

// cpuPeriod is the standard CFS period; quota is derived from millicores.
const cpuPeriod uint64 = 100_000

// Validate rejects specs this driver will not run. It is strict on purpose:
// the alternative to a clear error here is a container that runs unlimited or
// unhardened, which is exactly what AGENTS.md constraints #6 and #11 forbid.
func (s AllocSpec) Validate() error {
	switch {
	case s.ID == "":
		return fmt.Errorf("%w: empty alloc id", ErrInvalidSpec)
	case len(s.ID) < MinAllocIDLength:
		return fmt.Errorf("%w: alloc id %q is %d characters; at least %d are required so the CNI "+
			"plugin can derive a valid interface name", ErrInvalidSpec, s.ID, len(s.ID), MinAllocIDLength)
	case s.Project == "":
		return fmt.Errorf("%w: alloc %s has no project", ErrInvalidSpec, s.ID)
	case s.Image == "":
		return fmt.Errorf("%w: alloc %s has no image", ErrInvalidSpec, s.ID)
	// Zero CPU/memory means unbounded (PRD §6.2 R11, v1.58): no per-alloc
	// quota, bounded by the workload parent cgroup. Only negatives are
	// malformed.
	case s.Resources.CPUMillis < 0:
		return fmt.Errorf("%w: alloc %s has a negative CPU limit", ErrInvalidSpec, s.ID)
	case s.Resources.MemoryBytes < 0:
		return fmt.Errorf("%w: alloc %s has a negative memory limit", ErrInvalidSpec, s.ID)
	case s.Runtime != "" && s.Runtime != RuntimeWasmtime:
		// A runtime name resolves to a binary containerd executes as root, so
		// the set is closed rather than passed through (PRD §6.2 R25).
		return fmt.Errorf("%w: alloc %s names runtime %q; only %q is supported (or empty for the default)",
			ErrInvalidSpec, s.ID, s.Runtime, RuntimeWasmtime)
	}
	if s.User != nil {
		// (uid_t)-1 is the kernel's "leave this unchanged" sentinel in chown(2)
		// and setresuid(2), not a user. A spec that reached here holding it
		// would produce a container running as whatever the image said, which
		// is the opposite of what asking for a uid means.
		for _, id := range append([]uint32{s.User.UID, s.User.GID}, s.User.AdditionalGIDs...) {
			if id == invalidID {
				return fmt.Errorf("%w: alloc %s declares id %d, which the kernel reserves to mean "+
					"\"unchanged\"", ErrInvalidSpec, s.ID, id)
			}
		}
	}
	// runc refuses an unknown capability name at task create, which fails
	// every alloc of the service with an error nobody can attribute. The
	// reconciler's projection strips jobspec's "none" token and only ever
	// emits real names: this catches the caller that forgot to project.
	for _, c := range s.Capabilities {
		if !strings.HasPrefix(c, "CAP_") {
			return fmt.Errorf("%w: alloc %s capability %q is not a capability name; "+
				"the spec-level tokens must be resolved before the spec reaches the driver",
				ErrInvalidSpec, s.ID, c)
		}
	}
	for _, m := range s.Mounts {
		if !filepath.IsAbs(m.Source) || !filepath.IsAbs(m.Destination) {
			return fmt.Errorf("%w: alloc %s mount %s -> %s: both paths must be absolute",
				ErrInvalidSpec, s.ID, m.Source, m.Destination)
		}
	}
	if s.Init != nil {
		// R32 gives an init block no `device` and no `socket` field, so a spec
		// carrying either did not come from the parser. Refuse rather than
		// honour it: delegating an R17/R18 grant to a step would widen the
		// grant surface for something nobody asked for.
		if len(s.Devices) > 0 {
			return fmt.Errorf("%w: init container %s declares devices; an init block has no "+
				"device grant", ErrInvalidSpec, s.ID)
		}
		if s.Init.AllocID == "" {
			return fmt.Errorf("%w: init container %s names no alloc", ErrInvalidSpec, s.ID)
		}
		if s.Init.Name == "" {
			return fmt.Errorf("%w: init container %s has no step name", ErrInvalidSpec, s.ID)
		}
	}
	if s.Debug != nil {
		// A debug container is built by DebugStream from the task it joins,
		// never from a job spec, so each of these is a caller bug.
		switch {
		case s.Init != nil:
			return fmt.Errorf("%w: container %s is marked both init and debug", ErrInvalidSpec, s.ID)
		case len(s.Devices) > 0:
			return fmt.Errorf("%w: debug container %s declares devices; a debug session has no "+
				"device grant", ErrInvalidSpec, s.ID)
		case s.Debug.AllocID == "":
			return fmt.Errorf("%w: debug container %s names no alloc", ErrInvalidSpec, s.ID)
		case s.Debug.PID == 0:
			return fmt.Errorf("%w: debug container %s names no process to join", ErrInvalidSpec, s.ID)
		}
	}
	for _, d := range s.Devices {
		if !filepath.IsAbs(d.Path) {
			return fmt.Errorf("%w: alloc %s device %q: the path must be absolute",
				ErrInvalidSpec, s.ID, d.Path)
		}
		// A device with no permissions is a node the container can see and
		// cannot open; almost certainly a caller that forgot the field rather
		// than an operator who meant it.
		if d.Perms == "" {
			return fmt.Errorf("%w: alloc %s device %q has no cgroup permissions",
				ErrInvalidSpec, s.ID, d.Path)
		}
	}
	return nil
}

// specOpts builds the OCI spec options for an alloc, in the order they must be
// applied. The image config comes first so later options override it.
//
// Args with no Command is deliberately absent here: that case needs the
// image's own ENTRYPOINT, which only the image config knows, so Create swaps
// the base opt to WithImageConfigArgs instead (R12, v1.97).
func specOpts(spec AllocSpec) []oci.SpecOpts {
	opts := []oci.SpecOpts{}
	if len(spec.Command) > 0 {
		// Beside Command, Args extend it: the pair replaces the image's
		// ENTRYPOINT and CMD with command then args (R12, v1.97).
		opts = append(opts, oci.WithProcessArgs(append(spec.Command, spec.Args...)...))
	}
	if len(spec.Env) > 0 {
		opts = append(opts, oci.WithEnv(envSlice(spec.Env)))
	}
	opts = append(opts, withHardening(spec))
	opts = append(opts, withResources(spec))
	if spec.NetnsPath != "" {
		// Join the netns CNI already wired up. Created before the task starts,
		// removed after it dies (spike ②).
		opts = append(opts, oci.WithLinuxNamespace(specs.LinuxNamespace{
			Type: specs.NetworkNamespace,
			Path: spec.NetnsPath,
		}))
	}
	if len(spec.Mounts) > 0 {
		opts = append(opts, oci.WithMounts(ociMounts(spec.Mounts)))
	}
	if spec.Debug != nil {
		// After withHardening, which gives every container fresh PID and IPC
		// namespaces: a debug container trades those two for the task's, which
		// is what lets it see the task's processes and, through them, its
		// files (PRD §16.2, v1.120). The mount, UTS and cgroup namespaces stay
		// its own.
		opts = append(opts,
			oci.WithLinuxNamespace(specs.LinuxNamespace{
				Type: specs.PIDNamespace, Path: namespacePath(spec.Debug.PID, "pid"),
			}),
			oci.WithLinuxNamespace(specs.LinuxNamespace{
				Type: specs.IPCNamespace, Path: namespacePath(spec.Debug.PID, "ipc"),
			}),
		)
		if spec.Debug.TTY {
			opts = append(opts, oci.WithTTY)
		}
	}
	// Devices last, and after withResources: containerd's default spec carries a
	// deny-all device cgroup rule that withResources preserves, and an allow
	// rule only means anything if it is appended after that deny (PRD §6.2 R17).
	for _, device := range spec.Devices {
		opts = append(opts, oci.WithLinuxDevice(device.Path, device.Perms))
	}
	return opts
}

// withHardening applies the PRD §14 (A05) workload defaults. These are not
// configurable: v1 has no `privileged` escape hatch in the job spec, so there
// is no path by which a workload can ask for more.
func withHardening(spec AllocSpec) oci.SpecOpts {
	return func(_ context.Context, _ oci.Client, _ *containers.Container, s *oci.Spec) error {
		if s.Process == nil {
			s.Process = &specs.Process{}
		}
		if s.Linux == nil {
			s.Linux = &specs.Linux{}
		}

		// Named, because an unnamed score is the shim's (PRD §5.2.11,
		// v1.136): containerd runs its shims one above its own -900, and an
		// alloc that inherited that was as protected from the global OOM
		// killer as the control plane.
		s.Process.OOMScoreAdj = workloadOOMScore()

		// Drop ALL capabilities, then grant back exactly what the spec
		// carries. The driver has no default of its own: the R13 baseline
		// (and the union with a service's declared grants) is the
		// reconciler's projection (effectiveCapabilities), so what arrives
		// here is already the effective, validated set.
		//
		// Bounding, effective and permitted, never inheritable or ambient: a
		// granted capability must not survive into a child that re-execs, which
		// is how a capability turns into a persistent foothold.
		granted := append([]string(nil), spec.Capabilities...)
		s.Process.Capabilities = &specs.LinuxCapabilities{
			Bounding:    granted,
			Effective:   granted,
			Permitted:   granted,
			Inheritable: []string{},
			Ambient:     []string{},
		}
		// No setuid escalation, even if the image ships setuid binaries.
		s.Process.NoNewPrivileges = true

		// Run as the declared uid/gid (PRD §6.2 R23), overriding the image's
		// USER: this runs after oci.WithImageConfig, which is what makes the
		// override work. A nil user leaves the image's own choice alone; it is
		// not a request to run as root.
		//
		// Set directly rather than through oci.WithUser or oci.WithUserID:
		// both read the container's /etc/passwd to fill in the group, and a
		// file inside the image deciding which gid the control plane runs a
		// process as is the thing R23 refuses. The consequence is that an
		// unlisted gid stays exactly what the spec said, which is the point.
		if spec.User != nil {
			s.Process.User.UID = spec.User.UID
			s.Process.User.GID = spec.User.GID
			s.Process.User.AdditionalGids = append(
				[]uint32(nil), spec.User.AdditionalGIDs...)
		}

		if spec.ReadOnlyRootfs {
			s.Root = &specs.Root{Path: rootPath(s), Readonly: true}
		}

		// Per-alloc PID and IPC namespaces: one alloc must not see or signal
		// another's processes, nor share its shared memory. The cgroup namespace
		// matters twice over: it hides the host's cgroup tree, and it puts the
		// alloc's own cgroup at /sys/fs/cgroup, which is where a workload (and
		// any runtime that reads its own limits) expects to find it.
		s.Linux.Namespaces = ensureNamespaces(s.Linux.Namespaces,
			specs.PIDNamespace, specs.IPCNamespace, specs.UTSNamespace,
			specs.MountNamespace, specs.CgroupNamespace)

		// A UTS namespace with the host's hostname in it is the worst of both
		// worlds: the alloc is isolated but every log line, every `hostname`
		// call and every client library that self-identifies claims to be the
		// node. The alloc id is what `kanea ps` and `kanea logs` use, so it is
		// the name that lets someone correlate what they see inside a container
		// with what they see outside it.
		s.Hostname = spec.ID
		if spec.Debug != nil {
			// The alloc's name, not the session's: the prompt should say
			// which workload this is.
			s.Hostname = spec.Debug.AllocID
		}

		// Standard kernel-surface reduction: these are the paths a container
		// must not read or write even with no capabilities.
		s.Linux.MaskedPaths = maskedPaths()
		s.Linux.ReadonlyPaths = readonlyPaths()

		// The default seccomp profile (PRD §14 A05), resolved for this alloc's
		// effective capability set: SCMP_ACT_ERRNO for everything not named,
		// and the capability-gated allowances (bpf, mount, ptrace and friends)
		// present only where the R13 set actually grants the capability - for
		// the baseline, none of them.
		profile, err := defaultSeccomp(spec.Capabilities)
		if err != nil {
			return err
		}
		s.Linux.Seccomp = profile

		// containerd's default spec leaves /sys/fs/cgroup unmounted, so a
		// workload cannot read its own limits, and container-aware runtimes
		// (JVM, Node, Go's GOMEMLIMIT tooling) size themselves from exactly
		// that. Mount it read-only: with the cgroup namespace above, the alloc
		// sees its own cgroup at the root and cannot rewrite its limits.
		s.Mounts = ensureCgroupMount(s.Mounts)
		return nil
	}
}

// workloadOOMScore is WorkloadOOMScoreAdj as the OCI spec takes it.
func workloadOOMScore() *int {
	score := WorkloadOOMScoreAdj
	return &score
}

// withResources applies the mandatory limits and the cgroup placement. Swap is
// pinned to the memory limit, i.e. zero swap headroom: PRD §5.2.11 makes the
// reserve RAM, not swap, so an alloc must not escape its ceiling via swap.
func withResources(spec AllocSpec) oci.SpecOpts {
	return func(_ context.Context, _ oci.Client, _ *containers.Container, s *oci.Spec) error {
		if s.Linux == nil {
			s.Linux = &specs.Linux{}
		}
		if s.Linux.Resources == nil {
			s.Linux.Resources = &specs.LinuxResources{}
		}

		// A zero limit is unbounded (R11, v1.58): no memory.max, no cpu.max;
		// the workload parent cgroup is the ceiling. Swap is capped to the
		// memory limit only when one exists, so a limited alloc cannot spill
		// its pressure sideways.
		if mem := spec.Resources.MemoryBytes; mem > 0 {
			s.Linux.Resources.Memory = &specs.LinuxMemory{Limit: &mem, Swap: &mem}
		}
		if millis := spec.Resources.CPUMillis; millis > 0 {
			quota := int64(millis) * int64(cpuPeriod) / 1000
			period := cpuPeriod
			s.Linux.Resources.CPU = &specs.LinuxCPU{Quota: &quota, Period: &period}
		}

		pids := spec.Resources.PidsLimit
		if pids <= 0 {
			pids = DefaultPidsLimit
		}
		s.Linux.Resources.Pids = &specs.LinuxPids{Limit: &pids}

		if spec.CgroupPath != "" {
			s.Linux.CgroupsPath = spec.CgroupPath
		}
		return nil
	}
}

// ensureNamespaces adds any of the given namespace types that are missing,
// preserving existing entries (which may carry a path, as the netns does).
func ensureNamespaces(have []specs.LinuxNamespace, want ...specs.LinuxNamespaceType) []specs.LinuxNamespace {
	present := make(map[specs.LinuxNamespaceType]bool, len(have))
	for _, ns := range have {
		present[ns.Type] = true
	}
	for _, t := range want {
		if !present[t] {
			have = append(have, specs.LinuxNamespace{Type: t})
		}
	}
	return have
}

// ensureCgroupMount adds a read-only cgroup mount unless one is already there.
func ensureCgroupMount(mounts []specs.Mount) []specs.Mount {
	for _, m := range mounts {
		if m.Destination == "/sys/fs/cgroup" {
			return mounts
		}
	}
	return append(mounts, specs.Mount{
		Destination: "/sys/fs/cgroup",
		Type:        "cgroup",
		Source:      "cgroup",
		Options:     []string{"nosuid", "noexec", "nodev", "relatime", "ro"},
	})
}

func rootPath(s *oci.Spec) string {
	if s.Root != nil && s.Root.Path != "" {
		return s.Root.Path
	}
	return "rootfs"
}

// maskedPaths hides kernel interfaces that leak host state or allow tampering.
func maskedPaths() []string {
	return []string{
		"/proc/acpi",
		"/proc/asound",
		"/proc/kcore",
		"/proc/keys",
		"/proc/latency_stats",
		"/proc/timer_list",
		"/proc/timer_stats",
		"/proc/sched_debug",
		"/proc/scsi",
		"/sys/firmware",
		"/sys/devices/virtual/powercap",
	}
}

// readonlyPaths keeps /proc control files visible but immutable.
func readonlyPaths() []string {
	return []string{
		"/proc/bus",
		"/proc/fs",
		"/proc/irq",
		"/proc/sys",
		"/proc/sysrq-trigger",
	}
}

// envSlice renders the env map as KEY=VALUE, sorted so a spec change produces a
// stable diff in `kanea plan` rather than map-order churn.
func envSlice(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

func ociMounts(mounts []Mount) []specs.Mount {
	out := make([]specs.Mount, 0, len(mounts))
	for _, m := range mounts {
		options := []string{"rbind"}
		if m.ReadOnly {
			options = append(options, "ro")
		} else {
			options = append(options, "rw")
		}
		// Caller-supplied options come last so they cannot be silently dropped,
		// and are appended rather than replacing: rbind is not negotiable; a
		// host path may carry submounts, and a plain bind would hide them.
		options = append(options, m.Options...)
		out = append(out, specs.Mount{
			Type:        "bind",
			Source:      m.Source,
			Destination: m.Destination,
			Options:     options,
		})
	}
	return out
}

// CgroupPath composes the per-alloc cgroup path under the workload parent
// (PRD §5.2.11). Every alloc lives under one parent so the collective ceiling
// applies even if a per-alloc limit is somehow missed.
func CgroupPath(parent, allocID string) string {
	if parent == "" {
		parent = WorkloadSlice
	}
	return "/" + strings.Trim(parent, "/") + "/" + allocID
}

// WorkloadSlice is the single parent cgroup for every managed alloc.
const WorkloadSlice = "kanea-workloads.slice"

// Namespace is the containerd namespace for a project: one namespace per
// project gives free isolation of images and containers (PRD §5.2.4).
func Namespace(project string) string {
	return "kanea-" + project
}

// ProjectFromNamespace is Namespace's inverse: the project a containerd
// namespace belongs to, and whether it is one of ours at all. The image GC
// enumerates namespaces rather than the Store's projects on purpose: a
// deleted project's namespace still holds images, and those are exactly the
// garbage worth finding (PRD §5.2.4, v1.111).
func ProjectFromNamespace(ns string) (string, bool) {
	project, ok := strings.CutPrefix(ns, "kanea-")
	if !ok || project == "" {
		return "", false
	}
	return project, true
}
