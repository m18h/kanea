package mcp_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/m18h/kanea/internal/gitops"
	"github.com/m18h/kanea/internal/mcp"
	"github.com/m18h/kanea/internal/reconciler"
	"github.com/m18h/kanea/internal/runtime"
)

// plan_spec carries the memory block `kanea plan` prints (PRD §5.2.11), and
// refuses what apply_spec would be refused for.

// newServerDeclaring is newServer with a parser that declares the given
// per-alloc memory limit on shop/web, three allocs of it.
func newServerDeclaring(t *testing.T, api *fakeAPI, memory int64) *mcp.Server {
	t.Helper()
	handler := api.handler()
	s, err := mcp.New(mcp.Config{
		Backend: mcp.HandlerBackend{Handler: func() http.Handler { return handler }},
		Version: "test",
		ParseSpec: func(source []byte) ([]reconciler.Desired, []gitops.Config, error) {
			return []reconciler.Desired{{
				Project: "shop", Service: "web", Count: 3, Image: string(source),
				Resources: runtime.Resources{MemoryBytes: memory},
			}}, nil, nil
		},
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	return s
}

func TestPlanSpecReportsTheMemoryBudget(t *testing.T) {
	const mib, gib = int64(1) << 20, int64(1) << 30
	known := &reconciler.MemoryBudget{
		Known: true, Budget: uint64(8*gib - 512*mib), Total: uint64(8 * gib), Reserve: uint64(512 * mib),
	}
	const header = "\n\nMemory budget: 7.5GiB for workloads (the node's 8.0GiB less the 512.0MiB reserve).\n"

	tests := []struct {
		name    string
		budget  *reconciler.MemoryBudget
		memory  int64
		want    string // the text the result ends with
		refused string
		silent  bool // the result says nothing about memory
	}{
		{
			name: "within the budget", budget: known, memory: 512 * mib,
			want: header + "Declared limits after this apply: 1.5GiB across 3 allocs, within the budget.",
		},
		{
			name: "above the budget is reported and explained", budget: known, memory: 4 * gib,
			want: header + "Declared limits after this apply: 12.0GiB across 3 allocs, 1.6 times the budget.\n" +
				"Limits are caps, not reservations: together the allocs are held to the budget " +
				"by the workload ceiling.",
		},
		{
			name: "no limit declared", budget: known,
			want: header + "Declared limits after this apply: none; 3 allocs declare no limit.",
		},
		{
			name:   "an unknown budget is said",
			budget: &reconciler.MemoryBudget{Reason: "read the reserve: no such file"}, memory: 64 * gib,
			want: "\n\nMemory budget: unknown on this node (read the reserve: no such file); " +
				"no limit is checked against it.",
		},
		{
			name: "a limit above the budget is refused before apply_spec is", budget: known, memory: 16 * gib,
			refused: "service shop/web declares a memory limit of 16.0GiB, and this node's workload " +
				"budget is 7.5GiB",
		},
		{name: "an older daemon adds nothing and fails nothing", memory: 64 * gib, silent: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPI("admin")
			api.budget = tc.budget
			text, isError := callTool(t, newServerDeclaring(t, api, tc.memory), "plan_spec",
				map[string]any{"spec": "nginx:1.28"})

			if tc.refused != "" {
				if !isError || !strings.Contains(text, tc.refused) {
					t.Fatalf("plan_spec = %q (error %v), want the refusal", text, isError)
				}
				return
			}
			if isError {
				t.Fatalf("plan_spec failed: %s", text)
			}
			if !strings.Contains(text, "update shop/web") {
				t.Errorf("the plan lost its changes: %s", text)
			}
			if tc.silent {
				if strings.Contains(text, "Memory budget") || strings.Contains(text, "Declared limits") {
					t.Errorf("a daemon with no budget route produced a memory block: %s", text)
				}
				return
			}
			if !strings.HasSuffix(text, tc.want) {
				t.Errorf("plan_spec =\n%q\nwant it to end with\n%q", text, tc.want)
			}
		})
	}
}

// A spec that changes nothing still says where the node stands.
func TestPlanSpecReportsTheMemoryBudgetWhenNothingChanges(t *testing.T) {
	api := newFakeAPI("admin")
	api.budget = &reconciler.MemoryBudget{Known: true, Budget: 7 << 30, Total: 8 << 30, Reserve: 1 << 30}
	handler := api.handler()
	s, err := mcp.New(mcp.Config{
		Backend: mcp.HandlerBackend{Handler: func() http.Handler { return handler }},
		Version: "test",
		// Exactly what the fake API stores.
		ParseSpec: func([]byte) ([]reconciler.Desired, []gitops.Config, error) {
			return []reconciler.Desired{{
				Project: "shop", Service: "web", Count: 2, Image: "nginx:1.27",
				Resources: runtime.Resources{CPUMillis: 100, MemoryBytes: 256 << 20},
			}}, nil, nil
		},
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	text, isError := callTool(t, s, "plan_spec", map[string]any{"spec": "same"})
	if isError {
		t.Fatalf("plan_spec failed: %s", text)
	}
	const want = "No changes. The declared state already matches this spec.\n\n" +
		"Memory budget: 7.0GiB for workloads (the node's 8.0GiB less the 1.0GiB reserve).\n" +
		"Declared limits after this apply: 512.0MiB across 2 allocs, within the budget."
	if text != want {
		t.Errorf("plan_spec =\n%q\nwant\n%q", text, want)
	}
}
