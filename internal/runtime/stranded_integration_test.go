//go:build integration

package runtime

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	shimapi "github.com/containerd/containerd/api/runtime/task/v3"
	tasktypes "github.com/containerd/containerd/api/types/task"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/ttrpc"
)

// strand reproduces what an interrupted task delete leaves behind (PRD §5.2.4,
// v1.129): the task deleted inside its shim, the shim still alive, containerd
// still holding the shim on record.
//
// It talks to the shim directly. The honest way in is to cancel containerd's
// own delete between two of its steps, and that is a race no test can win on
// demand; the shim's half of that delete is one call, so it is made here and
// containerd is never told.
func strand(t *testing.T, spec AllocSpec) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	conn, err := net.Dial("unix", shimSocket(t, spec))
	if err != nil {
		t.Fatalf("dial the shim of %s: %v", spec.ID, err)
	}
	client := ttrpc.NewClient(conn)
	defer func() { _ = client.Close() }()
	shim := shimapi.NewTTRPCTaskClient(client)

	if _, err := shim.Kill(ctx, &shimapi.KillRequest{
		ID: spec.ID, Signal: uint32(syscall.SIGKILL), All: true,
	}); err != nil {
		t.Fatalf("kill %s in its shim: %v", spec.ID, err)
	}
	for {
		state, err := shim.State(ctx, &shimapi.StateRequest{ID: spec.ID})
		if err != nil {
			t.Fatalf("state of %s in its shim: %v", spec.ID, err)
		}
		if state.Status == tasktypes.Status_STOPPED {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s did not stop: %v", spec.ID, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
	if _, err := shim.Delete(ctx, &shimapi.DeleteRequest{ID: spec.ID}); err != nil {
		t.Fatalf("delete %s in its shim: %v", spec.ID, err)
	}
}

// shimSocket finds the socket a task's shim serves on, from its bundle.
func shimSocket(t *testing.T, spec AllocSpec) string {
	t.Helper()
	state := os.Getenv("KANEA_TEST_CONTAINERD_STATE")
	if state == "" {
		state = "/run/kanea/containerd"
	}
	bundle := filepath.Join(state, "io.containerd.runtime.v2.task", Namespace(spec.Project), spec.ID)

	address := ""
	if raw, err := os.ReadFile(filepath.Join(bundle, "address")); err == nil {
		address = strings.TrimSpace(string(raw))
	} else if raw, err := os.ReadFile(filepath.Join(bundle, "bootstrap.json")); err == nil {
		var params struct {
			Address string `json:"address"`
		}
		if err := json.Unmarshal(raw, &params); err != nil {
			t.Fatalf("parse the shim's bootstrap.json: %v", err)
		}
		address = params.Address
	}
	if address == "" {
		t.Fatalf("no shim address under %s (is KANEA_TEST_CONTAINERD_STATE this daemon's state directory?)", bundle)
	}
	return strings.TrimPrefix(address, "unix://")
}

// running creates and starts an alloc that will sit there until it is killed.
func running(t *testing.T, d Driver) AllocSpec {
	t.Helper()
	ctx := context.Background()
	spec := allocFor(t, "sleep", "300")
	if err := d.Create(ctx, spec); err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = d.Remove(context.Background(), spec.Project, spec.ID) })
	if err := d.Start(ctx, spec.Project, spec.ID); err != nil {
		t.Fatalf("start: %v", err)
	}
	return spec
}

// mustRun creates and starts spec again and requires that it is running: the
// proof that nothing of its predecessor is left under the id.
func mustRun(t *testing.T, d Driver, spec AllocSpec) {
	t.Helper()
	ctx := context.Background()
	if err := d.Create(ctx, spec); err != nil {
		t.Fatalf("create under the same id: %v", err)
	}
	if err := d.Start(ctx, spec.Project, spec.ID); err != nil {
		t.Fatalf("start: %v", err)
	}
	status, err := d.Status(ctx, spec.Project, spec.ID)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if status.State != StateRunning {
		t.Errorf("state = %q, want %q", status.State, StateRunning)
	}
}

// The sequence that stranded an alloc on a real node: a task delete that got as
// far as the shim and no further, then a Remove that was told there was no task.
func TestIntegrationRemoveFinishesAnInterruptedTaskDelete(t *testing.T) {
	d := newDriver(t)
	mustPull(t, d)
	spec := running(t, d)
	strand(t, spec)

	if err := d.Remove(context.Background(), spec.Project, spec.ID); err != nil {
		t.Fatalf("remove: %v", err)
	}
	mustRun(t, d, spec)
}

// And the node that is already there: the container gone, as Remove left it
// before v1.129, and the task still on record. Create is the only thing that
// will ever be asked about that id again, so Create has to clear it.
func TestIntegrationCreateClearsATaskThatOutlivedItsContainer(t *testing.T) {
	d := newDriver(t)
	mustPull(t, d)
	spec := running(t, d)
	strand(t, spec)

	ctx := scope(context.Background(), spec.Project)
	container, err := d.(*containerdDriver).client.LoadContainer(ctx, spec.ID)
	if err != nil {
		t.Fatalf("load %s: %v", spec.ID, err)
	}
	if err := container.Delete(ctx, containerd.WithSnapshotCleanup); err != nil {
		t.Fatalf("delete the container and leave its task: %v", err)
	}
	mustRun(t, d, spec)
}
