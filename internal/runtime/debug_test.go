package runtime

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/containerd/containerd/v2/pkg/oci"
	specs "github.com/opencontainers/runtime-spec/specs-go"
)

// taskSpec is the OCI spec of a running distroless task, as the driver reads
// it back: a non-root user, one capability, the alloc's cgroup, and the binds
// the reconciler gave it.
func taskSpec() *oci.Spec {
	return &oci.Spec{
		Process: &specs.Process{
			User: specs.User{UID: 65532, GID: 65532, AdditionalGids: []uint32{2000}},
			Capabilities: &specs.LinuxCapabilities{
				Bounding: []string{"CAP_NET_BIND_SERVICE"},
			},
		},
		Linux: &specs.Linux{CgroupsPath: "/kanea-workloads.slice/shop-web-0"},
		Mounts: []specs.Mount{
			{Type: "bind", Source: "/var/lib/kanea/dns/shop.resolv.conf", Destination: "/etc/resolv.conf"},
			{Type: "bind", Source: "/run/kanea/secrets/shop-web-0", Destination: "/run/kanea/secrets/shop-web-0"},
		},
	}
}

func debugOpts() DebugOptions {
	return DebugOptions{
		ExecOptions: ExecOptions{Command: []string{"sh"}, TTY: true},
		Image:       "busybox:1.36",
	}
}

// The session sees what the workload sees and no more, and every half of that
// is read from the task's own spec: the ids and the capability set are what
// open /proc/1/root, and anything beyond them would be a way to get more out
// of a debug session than out of the workload.
func TestADebugContainerRunsAsTheTaskAndNoMore(t *testing.T) {
	spec, err := debugSpecFor("shop", "shop-web-0", 4242, taskSpec(), debugOpts(), "n1")
	if err != nil {
		t.Fatalf("debugSpecFor: %v", err)
	}
	if err := spec.Validate(); err != nil {
		t.Fatalf("the derived spec does not validate: %v", err)
	}

	want := User{UID: 65532, GID: 65532, AdditionalGIDs: []uint32{2000}}
	if spec.User == nil || !reflect.DeepEqual(*spec.User, want) {
		t.Errorf("user = %+v, want the task's %+v", spec.User, want)
	}
	if !reflect.DeepEqual(spec.Capabilities, []string{"CAP_NET_BIND_SERVICE"}) {
		t.Errorf("capabilities = %v, want exactly the task's", spec.Capabilities)
	}

	// Its own limits, in its own cgroup, beside the task's: under the same
	// parent, so the node's ceiling holds, and not inside the alloc's, so a
	// debug tool cannot OOM-kill what it is looking at.
	if spec.Resources.MemoryBytes != DebugMemoryBytes || spec.Resources.PidsLimit != DebugPidsLimit {
		t.Errorf("resources = %+v, want the fixed debug limits", spec.Resources)
	}
	if spec.CgroupPath != "/kanea-workloads.slice/shop-web-0.debug.n1" {
		t.Errorf("cgroup = %q, want a sibling of the task's", spec.CgroupPath)
	}

	if spec.NetnsPath != "/proc/4242/ns/net" {
		t.Errorf("netns = %q, want the task's by way of its process", spec.NetnsPath)
	}
	// resolv.conf comes across so names resolve as they do for the workload.
	// Nothing else does: the secrets tree is reached through /proc/1/root,
	// under the kernel's own check, never handed over as a second bind.
	if len(spec.Mounts) != 1 || spec.Mounts[0].Destination != "/etc/resolv.conf" || !spec.Mounts[0].ReadOnly {
		t.Errorf("mounts = %+v, want only the task's resolv.conf, read-only", spec.Mounts)
	}

	// Not an alloc id and not an init id: nothing that parses ids may take a
	// session's container for either.
	if _, isInit := AllocIDOf(spec.ID); isInit || !looksLikeDebugID(spec.ID) {
		t.Errorf("id %q is not recognisably a debug container's", spec.ID)
	}
}

// PID and IPC are the two namespaces a debug container trades for the task's.
// Everything else every container gets, it still gets.
func TestADebugContainerJoinsTheTasksPIDAndIPCNamespaces(t *testing.T) {
	alloc, err := debugSpecFor("shop", "shop-web-0", 4242, taskSpec(), debugOpts(), "n1")
	if err != nil {
		t.Fatalf("debugSpecFor: %v", err)
	}
	s := buildSpec(t, alloc)

	paths := map[specs.LinuxNamespaceType]string{}
	for _, ns := range s.Linux.Namespaces {
		paths[ns.Type] = ns.Path
	}
	joined := map[specs.LinuxNamespaceType]string{
		specs.PIDNamespace:     "/proc/4242/ns/pid",
		specs.IPCNamespace:     "/proc/4242/ns/ipc",
		specs.NetworkNamespace: "/proc/4242/ns/net",
	}
	for typ, want := range joined {
		if paths[typ] != want {
			t.Errorf("%s namespace = %q, want %q", typ, paths[typ], want)
		}
	}
	// Its own, and they must stay that way: the task's mount namespace is the
	// one with no shell in it, and its cgroup namespace is the alloc's limits.
	for _, typ := range []specs.LinuxNamespaceType{
		specs.MountNamespace, specs.UTSNamespace, specs.CgroupNamespace,
	} {
		path, ok := paths[typ]
		if !ok || path != "" {
			t.Errorf("%s namespace: present = %v, path = %q; want a fresh one", typ, ok, path)
		}
	}

	if !s.Process.NoNewPrivileges {
		t.Error("a debug container lost no-new-privileges")
	}
	if s.Linux.Seccomp == nil {
		t.Error("a debug container has no seccomp profile")
	}
	if !s.Process.Terminal {
		t.Error("a session that asked for a terminal has none")
	}
	// The alloc's name: the prompt should say which workload this is.
	if s.Hostname != "shop-web-0" {
		t.Errorf("hostname = %q, want the alloc's id", s.Hostname)
	}
}

func TestADebugUserIsANumericUIDAndNothingElse(t *testing.T) {
	opts := debugOpts()
	opts.User = "0"
	spec, err := debugSpecFor("shop", "shop-web-0", 4242, taskSpec(), opts, "n1")
	if err != nil {
		t.Fatalf("debugSpecFor: %v", err)
	}
	// The uid moves and nothing else does: the gid and the capability set are
	// still the task's.
	if spec.User.UID != 0 || spec.User.GID != 65532 {
		t.Errorf("user = %d:%d, want 0:65532", spec.User.UID, spec.User.GID)
	}

	// A name would mean reading the task's /etc/passwd from the host (R23).
	opts.User = "nonroot"
	if _, err := debugSpecFor("shop", "shop-web-0", 4242, taskSpec(), opts, "n1"); !errors.Is(err, ErrInvalidSpec) {
		t.Errorf("a named user was not refused as an invalid spec: %v", err)
	}
}

func TestDebugSessionsThatCannotStartAreRefused(t *testing.T) {
	cases := []struct {
		name    string
		pid     uint32
		mutate  func(*DebugOptions)
		mention string
	}{
		{"no command", 4242, func(o *DebugOptions) { o.Command = nil }, "empty debug command"},
		{"no image", 4242, func(o *DebugOptions) { o.Image = "" }, "needs an image"},
		// A task with no process has no namespaces to join.
		{"no process", 0, func(*DebugOptions) {}, "no process to join"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := debugOpts()
			tc.mutate(&opts)
			_, err := debugSpecFor("shop", "shop-web-0", tc.pid, taskSpec(), opts, "n1")
			if err == nil || !strings.Contains(err.Error(), tc.mention) {
				t.Errorf("error = %v, want a mention of %q", err, tc.mention)
			}
		})
	}
}

// The role label is what keeps the reconciler's listing from reading a debug
// container as an alloc with no record, which it would remove mid-session.
func TestADebugContainerIsLabelledWithItsRoleAndItsAlloc(t *testing.T) {
	spec, err := debugSpecFor("shop", "shop-web-0", 4242, taskSpec(), debugOpts(), "n1")
	if err != nil {
		t.Fatalf("debugSpecFor: %v", err)
	}
	got := labels(spec)
	if got[LabelRole] != RoleDebug {
		t.Errorf("role label = %q, want %q", got[LabelRole], RoleDebug)
	}
	if got["kanea.alloc"] != "shop-web-0" {
		t.Errorf("alloc label = %q, want the alloc the session joined", got["kanea.alloc"])
	}
}
