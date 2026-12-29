package api

import (
	"context"
	"net/http"

	"github.com/m18h/kanea/internal/reconciler"
	"github.com/m18h/kanea/internal/runtime"
)

// Memory admission (PRD §5.2.11): the workload budget, served read-only, and
// the refusal of a declared limit above it.
//
// The rule itself is reconciler.MemoryBudget, shared with `kanea plan` and
// MCP's plan_spec. They ask for the budget over PathMemoryBudget so the refusal
// lands in front of whoever wrote the limit, but that is a courtesy:
// applyServices is the boundary for everything that arrives over the API. A
// GitOps sync does not arrive that way (it writes the Store from
// cmd/kanea's storeApplier), so that path makes the same check with the same
// rule.

// PathMemoryBudget reports this node's workload memory budget.
const PathMemoryBudget = "/v1/memory/budget"

// memoryBudget reads the budget now. It is not cached: the reserve is the
// kernel's copy and an operator may change it under a running daemon.
//
// A failed read is logged here and nowhere else: the answer a caller gets
// says only that the budget is unknown (v1.138).
func (s *Server) memoryBudget() reconciler.MemoryBudget {
	if s.readCeiling == nil {
		return reconciler.MemoryBudgetFrom(nil)
	}
	return reconciler.MemoryBudgetFrom(func() (runtime.WorkloadCeiling, error) {
		c, err := s.readCeiling()
		if err != nil {
			s.log.Warn("cannot read the node's workload memory budget", "error", err)
		}
		return c, err
	})
}

// handleMemoryBudget serves the budget. Unknown is a 200 with known=false and
// the reason, not an error: it is this node's answer, and a client must be
// able to tell it from a daemon too old to have the route.
func (s *Server) handleMemoryBudget(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.memoryBudget())
}

// admission checks the services of one apply against the budget, reading it
// at most once and only when a service declares a limit: an apply with no
// limits has nothing to ask the kernel about.
type admission struct {
	server *Server
	read   bool
	budget reconciler.MemoryBudget
}

func (a *admission) check(want reconciler.Desired, have *reconciler.Desired) error {
	if !reconciler.DeclaresMemoryLimit(want) {
		return nil
	}
	if !a.read {
		a.budget, a.read = a.server.memoryBudget(), true
	}
	return a.budget.Check(want, have)
}

// MemoryBudget reads the node's workload memory budget.
func (c *Client) MemoryBudget(ctx context.Context) (reconciler.MemoryBudget, error) {
	var out reconciler.MemoryBudget
	err := c.do(ctx, http.MethodGet, PathMemoryBudget, nil, &out)
	return out, err
}
