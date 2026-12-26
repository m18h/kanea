package main

import (
	"context"

	"github.com/m18h/kanea/internal/api"
	"github.com/m18h/kanea/internal/reconciler"
)

// planMemory is `kanea plan`'s memory block (PRD §5.2.11): the node's workload
// budget, and what the services would declare against it after this apply.
//
// It also refuses, with the node's own rule and wording, a limit the apply
// would refuse. A courtesy, not the boundary, exactly as checkPublishedPorts
// is: the node re-checks, because a GitOps sync never comes through here.
//
// A daemon that does not answer the route prints nothing and fails nothing:
// an older one has no such route, and its apply behaves as it always did.
// That is different from a node that answers "unknown", which is said.
//
// current is the listing planChanges already fetched.
func planMemory(
	ctx context.Context, client *api.Client, current, desired []reconciler.Desired, prune []string,
) ([]string, error) {
	budget, err := client.MemoryBudget(ctx)
	if err != nil {
		return nil, nil //nolint:nilerr // an older daemon has no budget to show
	}
	if err := budget.CheckApply(current, desired); err != nil {
		return nil, err
	}
	return budget.Render(reconciler.ServicesAfter(current, desired, prune)), nil
}

// writeMemory prints the block under the plan, set off by a blank line.
func writeMemory(o *out, lines []string) {
	if len(lines) == 0 {
		return
	}
	o.println()
	for _, line := range lines {
		o.println(line)
	}
}
