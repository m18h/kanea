package runtime

import (
	"context"
	"fmt"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/cio"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/oci"
)

// Debug sessions (PRD §16.2, v1.120).
//
// `kanea exec` runs a binary the task's own image carries. A distroless or
// scratch image carries none worth running, so a debug session brings its own:
// a short-lived container from an image the operator names, joined to the
// task's network, PID and IPC namespaces. It has its own root filesystem and
// its own mount namespace, and reaches the task's files at /proc/1/root.
//
// It is not an alloc and the reconciler never plans one. The session that
// created the container owns its whole life, the way an exec owns its
// process; the reconciler's only part is to leave a held one alone and remove
// one nobody holds (RoleDebug, Status.Session).

// RoleDebug labels a debug session's container. Like RoleInit it has no alloc
// record, so a listing that did not partition it out would read it as an
// orphan alloc and plan its removal mid-session.
const RoleDebug = "debug"

// debugIDInfix separates an alloc id from a session's nonce. A dot, for
// initIDInfix's reason: an alloc id contains none, so a debug container's id
// can never be read as some other alloc's.
const debugIDInfix = ".debug."

// The debug container's own limits. Fixed, and its own rather than the
// alloc's: an exec is charged to the alloc because it runs inside it, and a
// debug tool charged the same way could OOM-kill the workload it was started
// to look at. The cgroup still sits under the workload parent, so the node's
// collective ceiling holds (PRD §5.2.11).
const (
	DebugMemoryBytes int64 = 256 << 20
	DebugPidsLimit   int64 = 64
)

// debugCleanupTimeout bounds the removal a session does on its way out. The
// caller's context is usually already cancelled by then, so the removal runs
// detached from it, and a detached call needs a bound of its own.
const debugCleanupTimeout = 30 * time.Second

// DebugID is the containerd id of one debug session's container.
func DebugID(allocID, nonce string) string { return allocID + debugIDInfix + nonce }

// looksLikeDebugID is the id-shape half of the role check, for the path where
// no label could be read (looksLikeInitID's reason).
func looksLikeDebugID(id string) bool { return strings.Index(id, debugIDInfix) > 0 }

// DebugOptions describes a debug session: an attached command, in a container
// of its own.
type DebugOptions struct {
	ExecOptions
	// Image is the debug image. The caller has already decided it may be
	// used; this package only pulls and runs it.
	Image string
	// PullPolicy is the node's (R33). There is no credential: a debug image is
	// public, or already on the node.
	PullPolicy string
}

// DebugMeta marks an AllocSpec as a debug session's container and carries what
// joining the task needs.
type DebugMeta struct {
	// AllocID is the alloc being debugged. It names the container's labels and
	// its hostname; the container's own ID is deliberately not an alloc id.
	AllocID string
	// PID is the task's init process as the host sees it: /proc/<PID>/ns is
	// where its PID and IPC namespaces are joined from.
	PID uint32
	// TTY allocates a pseudo-terminal for the session's command.
	TTY bool
}

// debugSpecFor derives a debug container's spec from the task it joins.
//
// Everything that decides what the session may do is read from target, the
// task's own OCI spec, and nothing is resolved a second time: the uid, the gid
// and the capability set are the ones the task runs with. That is the rule
// (the session sees what the workload sees and no more) and it is also the
// mechanism, because the kernel opens /proc/1/root only to a process whose ids
// match the target's and whose capabilities cover it.
func debugSpecFor(
	project, allocID string, pid uint32, target *oci.Spec, opts DebugOptions, nonce string,
) (AllocSpec, error) {
	switch {
	case len(opts.Command) == 0:
		return AllocSpec{}, fmt.Errorf("%w: empty debug command", ErrInvalidSpec)
	case opts.Image == "":
		return AllocSpec{}, fmt.Errorf("%w: a debug session needs an image", ErrInvalidSpec)
	case pid == 0:
		return AllocSpec{}, fmt.Errorf("debug %s: the task has no process to join", allocID)
	case target == nil || target.Process == nil || target.Linux == nil:
		return AllocSpec{}, fmt.Errorf("debug %s: the task's spec is incomplete", allocID)
	}

	user := User{
		UID:            target.Process.User.UID,
		GID:            target.Process.User.GID,
		AdditionalGIDs: append([]uint32(nil), target.Process.User.AdditionalGids...),
	}
	if opts.User != "" {
		// A numeric uid only, ExecStream's rule and R23's.
		uid, err := strconv.ParseUint(opts.User, 10, 32)
		if err != nil {
			return AllocSpec{}, fmt.Errorf("%w: debug user must be a numeric uid, got %q",
				ErrInvalidSpec, opts.User)
		}
		user.UID = uint32(uid)
	}
	var capabilities []string
	if c := target.Process.Capabilities; c != nil {
		capabilities = append(capabilities, c.Bounding...)
	}

	spec := AllocSpec{
		ID:           DebugID(allocID, nonce),
		Project:      project,
		Image:        opts.Image,
		Command:      opts.Command,
		Capabilities: capabilities,
		User:         &user,
		Resources:    Resources{MemoryBytes: DebugMemoryBytes, PidsLimit: DebugPidsLimit},
		// Beside the task's cgroup, under the same parent.
		CgroupPath: CgroupPath(strings.Trim(path.Dir(target.Linux.CgroupsPath), "/."),
			DebugID(allocID, nonce)),
		// The task's namespace by way of its process: whatever the task joined
		// or was given, this is the one it is in.
		NetnsPath: namespacePath(pid, "net"),
		Debug:     &DebugMeta{AllocID: allocID, PID: pid, TTY: opts.TTY},
	}
	// The task's resolv.conf, so a name resolves here as it does for the
	// workload: "can it reach postgres" is the question most sessions ask.
	for _, m := range target.Mounts {
		if m.Type == "bind" && m.Destination == "/etc/resolv.conf" {
			spec.Mounts = append(spec.Mounts, Mount{
				Source: m.Source, Destination: m.Destination, ReadOnly: true,
			})
		}
	}
	return spec, nil
}

// namespacePath is one of a process's namespaces, as a path runc can join.
func namespacePath(pid uint32, name string) string {
	return "/proc/" + strconv.FormatUint(uint64(pid), 10) + "/ns/" + name
}

// debugSessions is the debug containers this process holds a session on.
//
// In memory on purpose. A session is a live connection, and none survives the
// daemon: after a restart the set is empty, which is exactly the statement
// "every debug container on this node is now nobody's".
type debugSessions struct {
	mu   sync.Mutex
	live map[string]struct{}
}

// hold registers a session and returns its release.
func (s *debugSessions) hold(key string) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.live == nil {
		s.live = map[string]struct{}{}
	}
	s.live[key] = struct{}{}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.live, key)
	}
}

func (s *debugSessions) held(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.live[key]
	return ok
}

// sessionKey qualifies a container id by its containerd namespace: ids are
// unique per project, not per node.
func sessionKey(ctx context.Context, id string) string {
	ns, _ := namespaces.Namespace(ctx)
	return ns + "/" + id
}

// DebugStream runs a command in a debug container beside a running alloc, with
// the caller's streams attached, and removes the container when it ends.
//
// The container lives exactly as long as this call. It ends when the command
// exits, when the caller hangs up, or when the task stops: the PID namespace
// dies with the task's init process and takes everything in it along.
func (d *containerdDriver) DebugStream(
	ctx context.Context, project, id string, opts DebugOptions,
) (uint32, error) {
	ctx = scope(ctx, project)

	task, err := d.execTask(ctx, id)
	if err != nil {
		return 0, err
	}
	state, err := task.Status(ctx)
	if err != nil {
		return 0, fmt.Errorf("status of %s: %w", id, err)
	}
	if state.Status != containerd.Running {
		return 0, fmt.Errorf("debug %s: the task is %s, and a debug session joins a running one",
			id, state.Status)
	}
	target, err := task.Spec(ctx)
	if err != nil {
		return 0, fmt.Errorf("spec of %s: %w", id, err)
	}

	nonce := strconv.FormatInt(time.Now().UnixNano(), 36)
	spec, err := debugSpecFor(project, id, task.Pid(), target, opts, nonce)
	if err != nil {
		return 0, err
	}
	if _, err := d.EnsureImage(ctx, ImageRef{
		Project: project, Ref: opts.Image, Policy: opts.PullPolicy,
	}); err != nil {
		return 0, err
	}

	// Held before the container exists, released after it is gone: a
	// reconcile pass that lists it in between must find it spoken for.
	release := d.sessions.hold(sessionKey(ctx, spec.ID))
	defer release()

	container, err := d.newContainer(ctx, spec)
	if err != nil {
		return 0, err
	}
	defer func() {
		// Always remove, and detached from the caller's context, which a
		// closed terminal has already cancelled.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), debugCleanupTimeout)
		defer cancel()
		if err := d.Remove(cleanup, project, spec.ID); err != nil {
			d.log.Warn("cannot remove a debug container; the next reconcile pass will",
				"alloc", id, "container", spec.ID, "error", err)
		}
	}()

	debugTask, err := container.NewTask(ctx, cio.NewCreator(execStreamOpts(opts.ExecOptions)...))
	if err != nil {
		return 0, fmt.Errorf("create debug task in %s: %w", id, err)
	}
	d.log.Info("debug container started",
		"project", project, "alloc", id, "container", spec.ID, "image", opts.Image)
	return d.attach(ctx, "debug session", id, debugTask, opts.ExecOptions)
}
