package reconciler_test

import (
	"slices"
	"testing"

	"github.com/m18h/kanea/internal/runtime"
)

// A debug session's container (PRD §16.2, v1.120) has no alloc record, like an
// init container. Read as an alloc it is an orphan, and the planner would stop
// and remove it in the middle of someone's session. The session owns it; the
// reconciler's whole part is to remove one nobody holds.
func TestADebugContainerIsLeftToItsSessionAndReapedWithoutOne(t *testing.T) {
	h := newHarness(t)
	h.setDesired(t, desired(1))
	h.reconcile(t)

	held := runtime.DebugID("shop-web-0", "held")
	leftover := runtime.DebugID("shop-web-0", "leftover")
	h.driver.allocs[held] = runtime.Status{
		ID: held, State: runtime.StateRunning, Role: runtime.RoleDebug, Session: true,
	}
	// What a kanead restart leaves: the container, and no session.
	h.driver.allocs[leftover] = runtime.Status{
		ID: leftover, State: runtime.StateRunning, Role: runtime.RoleDebug,
	}
	h.driver.calls = nil

	h.reconcile(t)

	if _, ok := h.driver.allocs[held]; !ok {
		t.Error("a debug container with a live session was removed")
	}
	for _, call := range []string{"stop:" + held, "remove:" + held} {
		if slices.Contains(h.driver.calls, call) {
			t.Errorf("the reconciler issued %q against a live session's container", call)
		}
	}
	if _, ok := h.driver.allocs[leftover]; ok {
		t.Error("a debug container nobody holds was left behind")
	}
	// And the alloc beside them is untouched: neither container was taken for
	// it, or counted against it.
	if status, ok := h.driver.allocs["shop-web-0"]; !ok || status.State != runtime.StateRunning {
		t.Errorf("the alloc itself is %+v, want it running", status)
	}
}
