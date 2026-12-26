package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/m18h/kanea/internal/api"
	"github.com/m18h/kanea/internal/reconciler"
	"github.com/m18h/kanea/internal/runtime"
)

const (
	budgetTestMiB = int64(1) << 20
	budgetTestGiB = int64(1) << 30
)

// budgetNode is a daemon that answers the budget route with answer, or with a
// 404 when answer is nil: the daemon from before the route existed.
func budgetNode(t *testing.T, answer *reconciler.MemoryBudget) *api.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != api.PathMemoryBudget || answer == nil {
			http.NotFound(w, r)
			return
		}
		if err := json.NewEncoder(w).Encode(answer); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(srv.Close)
	client, err := api.NewClientFor(api.Endpoint{URL: srv.URL, Token: "t"})
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	return client
}

func memoryService(service string, count int, memory int64) reconciler.Desired {
	return reconciler.Desired{
		Project: "shop", Service: service, Count: count, Image: "web:v1",
		Resources: runtime.Resources{MemoryBytes: memory},
	}
}

func TestPlanMemory(t *testing.T) {
	known := &reconciler.MemoryBudget{
		Known: true, Budget: uint64(8*budgetTestGiB - 512*budgetTestMiB),
		Total: uint64(8 * budgetTestGiB), Reserve: uint64(512 * budgetTestMiB),
	}
	const header = "\nMemory budget: 7.5GiB for workloads (the node's 8.0GiB less the 512.0MiB reserve).\n"

	tests := []struct {
		name             string
		answer           *reconciler.MemoryBudget
		current, desired []reconciler.Desired
		prune            []string
		want             string
		refused          string
	}{
		{
			name:    "within the budget, counting what the apply leaves in place",
			answer:  known,
			current: []reconciler.Desired{memoryService("db", 1, budgetTestGiB), memoryService("web", 4, budgetTestGiB)},
			desired: []reconciler.Desired{memoryService("web", 2, 256*budgetTestMiB), memoryService("api", 3, 0)},
			want: header + "Declared limits after this apply: 1.5GiB across 3 allocs, within the budget; " +
				"3 allocs declare no limit.\n",
		},
		{
			name:    "a prune takes the pruned service's limit out of the total",
			answer:  known,
			current: []reconciler.Desired{memoryService("db", 1, budgetTestGiB), memoryService("web", 4, budgetTestGiB)},
			desired: []reconciler.Desired{memoryService("web", 1, 256*budgetTestMiB), memoryService("api", 1, 0)},
			prune:   []string{"shop"},
			want: header + "Declared limits after this apply: 256.0MiB across 1 alloc, within the budget; " +
				"1 alloc declares no limit.\n",
		},
		{
			name:    "above the budget is reported and not refused",
			answer:  known,
			desired: []reconciler.Desired{memoryService("web", 5, 4*budgetTestGiB)},
			want: header + "Declared limits after this apply: 20.0GiB across 5 allocs, 2.7 times the budget.\n" +
				"Limits are caps, not reservations: together the allocs are held to the budget " +
				"by the workload ceiling.\n",
		},
		{
			name:    "nothing declares a limit",
			answer:  known,
			desired: []reconciler.Desired{memoryService("web", 2, 0)},
			want:    header + "Declared limits after this apply: none; 2 allocs declare no limit.\n",
		},
		{
			name:    "an unknown budget is said, and refuses nothing",
			answer:  &reconciler.MemoryBudget{Reason: "read the reserve: no such file"},
			desired: []reconciler.Desired{memoryService("web", 1, 64*budgetTestGiB)},
			want: "\nMemory budget: unknown on this node (read the reserve: no such file); " +
				"no limit is checked against it.\n",
		},
		{
			name:    "an older daemon prints nothing and fails nothing",
			desired: []reconciler.Desired{memoryService("web", 1, 64*budgetTestGiB)},
		},
		{
			name:    "a limit the node would refuse is refused here, in the node's words",
			answer:  known,
			desired: []reconciler.Desired{memoryService("web", 1, 16*budgetTestGiB)},
			refused: "service shop/web declares a memory limit of 16.0GiB, and this node's workload " +
				"budget is 7.5GiB (its 8.0GiB less the 512.0MiB reserve)",
		},
		{
			name:    "a limit the node already stores is not",
			answer:  known,
			current: []reconciler.Desired{memoryService("web", 1, 16*budgetTestGiB)},
			desired: []reconciler.Desired{memoryService("web", 1, 16*budgetTestGiB)},
			want: header + "Declared limits after this apply: 16.0GiB across 1 alloc, 2.1 times the budget.\n" +
				"Limits are caps, not reservations: together the allocs are held to the budget " +
				"by the workload ceiling.\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lines, err := planMemory(context.Background(), budgetNode(t, tc.answer),
				tc.current, tc.desired, tc.prune)
			if tc.refused != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refused) {
					t.Fatalf("error = %v, want the refusal %q", err, tc.refused)
				}
				return
			}
			if err != nil {
				t.Fatalf("planMemory: %v", err)
			}
			var buf bytes.Buffer
			o := &out{w: &buf}
			writeMemory(o, lines)
			if err := o.Err(); err != nil {
				t.Fatal(err)
			}
			if buf.String() != tc.want {
				t.Errorf("block =\n%q\nwant\n%q", buf.String(), tc.want)
			}
		})
	}
}

// The refusal is worded on the node and the block beside the CLI's own tables,
// so the node's byte format has to be the CLI's.
func TestTheBudgetIsRenderedInTheCLIsByteFormat(t *testing.T) {
	for _, n := range []uint64{
		0, 1, 1023, 1024, 1536, 1<<20 - 1, 1 << 20, 256 << 20, 1<<30 - 1, 1 << 30,
		8053063680, 24342421504, 1 << 40,
	} {
		if got, want := reconciler.FormatBytes(n), formatBytes(float64(n)); got != want {
			t.Errorf("%d bytes: the node says %q, the CLI %q", n, got, want)
		}
	}
}
