package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/m18h/kanea/internal/api"
	"github.com/m18h/kanea/internal/auth"
	"github.com/m18h/kanea/internal/reconciler"
	"github.com/m18h/kanea/internal/runtime"
)

// Memory admission (PRD §5.2.11): a declared limit above the node's workload
// budget is refused at apply, an over-committed total is not, and the budget
// is served so `kanea plan` can say both in advance.

const (
	budgetMiB = int64(1) << 20
	budgetGiB = int64(1) << 30
)

// eightGiBNode is an 8 GiB node with a 512 MiB reserve: 7.5 GiB for workloads.
func eightGiBNode() (runtime.WorkloadCeiling, error) {
	return runtime.WorkloadCeiling{
		Total:   uint64(8 * budgetGiB),
		Reserve: uint64(512 * budgetMiB),
		Want:    uint64(8*budgetGiB - 512*budgetMiB),
	}, nil
}

// node is a reading a test can swap under a running server.
type node struct {
	mu   sync.Mutex
	read func() (runtime.WorkloadCeiling, error)
}

func (n *node) set(read func() (runtime.WorkloadCeiling, error)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.read = read
}

func (n *node) ceiling() (runtime.WorkloadCeiling, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.read()
}

func withMemory(name string, count int, memory int64) reconciler.Desired {
	svc := testService(name, count)
	svc.Resources.MemoryBytes = memory
	return svc
}

func serviceNames(t *testing.T, h *harness) []string {
	t.Helper()
	services, err := h.client.Services(context.Background())
	if err != nil {
		t.Fatalf("services: %v", err)
	}
	names := make([]string, 0, len(services))
	for _, svc := range services {
		names = append(names, svc.Service)
	}
	return names
}

func TestApplyAdmission(t *testing.T) {
	// One server for every case: the reading is swapped under it, and each
	// case uses service names of its own.
	host := &node{}
	h := newHarness(t, func(cfg *api.ServerConfig) { cfg.MemoryBudget = host.ceiling })
	ctx := context.Background()

	// A record from before the check existed, or from a node that had more
	// memory: over the budget, and stored.
	host.set(func() (runtime.WorkloadCeiling, error) { return runtime.WorkloadCeiling{}, errors.New("not yet") })
	if _, err := h.client.Apply(ctx, []reconciler.Desired{withMemory("legacy", 1, 16*budgetGiB)}, nil); err != nil {
		t.Fatalf("seed the stored over-budget record: %v", err)
	}

	tests := []struct {
		name     string
		read     func() (runtime.WorkloadCeiling, error)
		services []reconciler.Desired
		refused  string // the service the refusal names; empty when admitted
	}{
		{
			name:     "a limit at the budget is admitted",
			services: []reconciler.Desired{withMemory("exact", 1, 8*budgetGiB-512*budgetMiB)},
		},
		{
			name:     "a limit one byte over is refused",
			services: []reconciler.Desired{withMemory("over", 1, 8*budgetGiB-512*budgetMiB+1)},
			refused:  "shop/over",
		},
		{
			// Limits are caps, not reservations: 5 x 4 GiB on a 7.5 GiB
			// budget is over-commit, which the ceiling handles.
			name:     "an over-committed total is admitted",
			services: []reconciler.Desired{withMemory("fleet", 5, 4*budgetGiB)},
		},
		{
			// The whole apply or none of it: the service ahead of the refused
			// one in the batch must not be written.
			name: "a refusal writes nothing, not even the services ahead of it",
			services: []reconciler.Desired{
				withMemory("innocent", 1, 256*budgetMiB), withMemory("greedy", 1, 16*budgetGiB),
			},
			refused: "shop/greedy",
		},
		{
			name:     "no declared limit is never checked",
			services: []reconciler.Desired{withMemory("unbounded", 3, 0)},
		},
		{
			name: "an unknown budget refuses nothing",
			read: func() (runtime.WorkloadCeiling, error) {
				return runtime.WorkloadCeiling{}, errors.New("read the reserve: no such file")
			},
			services: []reconciler.Desired{withMemory("unmeasured", 1, 64*budgetGiB)},
		},
		{
			// An upgrade must never break a deploy that worked.
			name:     "a stored over-budget limit may be applied again",
			services: []reconciler.Desired{withMemory("legacy", 2, 16*budgetGiB)},
		},
		{
			name:     "and may be lowered, still over the budget",
			services: []reconciler.Desired{withMemory("legacy", 2, 12*budgetGiB)},
		},
		{
			name:     "but not raised",
			services: []reconciler.Desired{withMemory("legacy", 2, 32*budgetGiB)},
			refused:  "shop/legacy",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			host.set(eightGiBNode)
			if tc.read != nil {
				host.set(tc.read)
			}
			before := serviceNames(t, h)
			_, err := h.client.Apply(ctx, tc.services, nil)

			if tc.refused == "" {
				if err != nil {
					t.Fatalf("apply was refused: %v", err)
				}
				return
			}
			var status *api.StatusError
			if !errors.As(err, &status) || status.Status != http.StatusBadRequest {
				t.Fatalf("apply = %v, want a 400", err)
			}
			if !strings.Contains(status.Message, "service "+tc.refused+" declares a memory limit of ") ||
				!strings.Contains(status.Message,
					"this node's workload budget is 7.5GiB (its 8.0GiB less the 512.0MiB reserve)") {
				t.Errorf("refusal = %q", status.Message)
			}
			if after := serviceNames(t, h); strings.Join(after, ",") != strings.Join(before, ",") {
				t.Errorf("a refused apply changed the Store: %v, was %v", after, before)
			}
		})
	}

	// The refused raise left the stored record as it was.
	services, err := h.client.Services(ctx)
	if err != nil {
		t.Fatalf("services: %v", err)
	}
	for _, svc := range services {
		if svc.Service == "legacy" && svc.Resources.MemoryBytes != 12*budgetGiB {
			t.Errorf("legacy holds %d bytes after a refused raise, want the 12 GiB it had",
				svc.Resources.MemoryBytes)
		}
	}
}

// A server built without a reader has an unknown budget: it refuses nothing
// and says why, rather than treating "nobody told me" as zero bytes.
func TestApplyWithNoBudgetReaderRefusesNothing(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.client.Apply(ctx, []reconciler.Desired{withMemory("web", 1, 64*budgetGiB)}, nil); err != nil {
		t.Fatalf("apply was refused with no budget: %v", err)
	}
	budget, err := h.client.MemoryBudget(ctx)
	if err != nil {
		t.Fatalf("budget: %v", err)
	}
	if budget.Known || budget.Reason == "" {
		t.Errorf("budget = %+v, want unknown with a reason", budget)
	}
}

func TestMemoryBudgetRoute(t *testing.T) {
	host := &node{read: eightGiBNode}
	// One harness: building it hashes two passwords.
	h := newAuthHarness(t, func(cfg *api.ServerConfig) { cfg.MemoryBudget = host.ceiling })
	viewer := h.token(t, auth.RoleViewer)

	t.Run("requires authentication", func(t *testing.T) {
		resp, body := h.do(t, h.request(t, http.MethodGet, api.PathMemoryBudget, nil))
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("GET %s = %d, want 401: %s", api.PathMemoryBudget, resp.StatusCode, body)
		}
	})

	tests := []struct {
		name string
		read func() (runtime.WorkloadCeiling, error)
		want string
	}{
		{
			name: "known",
			read: eightGiBNode,
			want: `{"known":true,"budget_bytes":8053063680,"total_bytes":8589934592,"reserve_bytes":536870912}`,
		},
		{
			// A 200, not an error: "this node could not be measured" is an
			// answer, and a client must tell it from a daemon with no route.
			name: "unknown",
			read: func() (runtime.WorkloadCeiling, error) {
				return runtime.WorkloadCeiling{Total: 1}, errors.New("read the reserve: no such file")
			},
			// Not the read error's own text: any authenticated caller gets
			// this, and the error names paths on the node (v1.138).
			want: `{"known":false,"budget_bytes":0,"total_bytes":0,"reserve_bytes":0,` +
				`"reason":"the node's memory could not be read; the daemon's log has the cause"}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name+" to a viewer", func(t *testing.T) {
			host.set(tc.read)
			req := h.request(t, http.MethodGet, api.PathMemoryBudget, nil)
			req.Header.Set("Authorization", "Bearer "+viewer)
			resp, body := h.do(t, req)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET %s = %d: %s", api.PathMemoryBudget, resp.StatusCode, body)
			}
			var got, want map[string]any
			if err := json.Unmarshal([]byte(body), &got); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if err := json.Unmarshal([]byte(tc.want), &want); err != nil {
				t.Fatalf("decode the expectation: %v", err)
			}
			if len(got) != len(want) {
				t.Fatalf("body = %s, want %s", body, tc.want)
			}
			for key, value := range want {
				if got[key] != value {
					t.Errorf("%s = %v, want %v (body %s)", key, got[key], value, body)
				}
			}
		})
	}
}
