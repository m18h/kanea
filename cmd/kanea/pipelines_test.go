package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/m18h/kanea/internal/gitops"
	"github.com/m18h/kanea/internal/jobspec"
	"github.com/m18h/kanea/internal/reconciler"
	"github.com/m18h/kanea/internal/runtime"
	"github.com/m18h/kanea/internal/store"
)

// A GitOps sync writes the Store directly and never passes the API's apply,
// so §5.2.11's admission is made here too (v1.136): a refusal that exists
// only in applyServices is one a repository walks around.
func TestASyncedSpecMeetsTheMemoryBudget(t *testing.T) {
	const budget = 8*testGiB - 256*testMiB
	node := func() (runtime.WorkloadCeiling, error) {
		return runtime.WorkloadCeiling{Total: 8 * testGiB, Reserve: 256 * testMiB, Want: budget}, nil
	}
	specWith := func(t *testing.T, memoryMiB int) *jobspec.Spec {
		t.Helper()
		src := fmt.Sprintf(`spec_version = 1
project "shop" {}
service "web" {
  project = "shop"
  task "web" {
    image = "nginx:1.27"
    resources { memory = %d }
  }
}
`, memoryMiB)
		spec, diags := jobspec.ParseSource(jobspec.Options{}, "shop.hcl", []byte(src))
		if diags.HasErrors() {
			t.Fatalf("parse: %s", diags.Error())
		}
		return spec
	}
	stored := func(t *testing.T, st store.Store) (reconciler.Desired, bool) {
		t.Helper()
		d, _, err := store.GetValue[reconciler.Desired](context.Background(), st, store.KindService, "shop/web")
		return d, err == nil
	}

	cases := []struct {
		name string
		// before is a limit already stored for the service, in MiB; zero is
		// a service the node has never seen.
		before  int
		budget  func() (runtime.WorkloadCeiling, error)
		memory  int
		refused bool
	}{
		{"a limit within the budget", 0, node, 4096, false},
		{"a limit above the budget", 0, node, 16384, true},
		// An upgrade must never break a sync that worked: the record was
		// accepted by a release that had no budget to check it against.
		{"the same over-budget limit it already had", 16384, node, 16384, false},
		{"an over-budget limit raised further", 16384, node, 32768, true},
		// Unknown is not zero: nothing is refused against it.
		{"a node whose budget cannot be read", 0, func() (runtime.WorkloadCeiling, error) {
			return runtime.WorkloadCeiling{}, errors.New("no kanea.slice")
		}, 16384, false},
		{"a daemon with no reader", 0, nil, 16384, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := openTestStore(t)
			applier := storeApplier{store: st, notify: make(chan struct{}, 1), budget: tc.budget,
				log: slog.New(slog.DiscardHandler)}
			if tc.before > 0 {
				// Stored by a daemon with no reader, as an older release was.
				seed := storeApplier{store: st, notify: make(chan struct{}, 1), log: slog.New(slog.DiscardHandler)}
				if _, err := seed.Apply(context.Background(), specWith(t, tc.before)); err != nil {
					t.Fatalf("seed: %v", err)
				}
			}

			_, err := applier.Apply(context.Background(), specWith(t, tc.memory))
			if (err != nil) != tc.refused {
				t.Fatalf("err = %v, want refused = %v", err, tc.refused)
			}
			got, found := stored(t, st)
			wantStored := int64(tc.memory) << 20
			if tc.refused {
				// The API's words, because it is the API's rule.
				if !strings.Contains(err.Error(), "the limit could never be reached") {
					t.Errorf("refusal does not say why: %v", err)
				}
				// Nothing of a refused sync reaches the Store.
				wantStored = int64(tc.before) << 20
				if tc.before == 0 && found {
					t.Fatal("a refused sync stored the service")
				}
			}
			if (tc.before > 0 || !tc.refused) && got.Resources.MemoryBytes != wantStored {
				t.Errorf("stored limit = %d, want %d", got.Resources.MemoryBytes, wantStored)
			}
		})
	}
}

// The daemon's own pipeline wiring must construct, not just the gitops
// package's pieces individually. RunnerConfig.WorkDir was required from the
// day the runner landed and this call site never set it, so kanead with
// pipelines enabled (the default) refused to start on every real node while
// every unit test, building its own RunnerConfig, passed. This walks the
// wiring the daemon actually runs.
func TestBuildPipelinesStartsWithDefaults(t *testing.T) {
	st, err := store.Open(store.Options{Path: filepath.Join(t.TempDir(), "state.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	svc, queue, err := buildPipelines(pipelineSettings{
		buildkit: "unix:///run/does-not-need-to-exist/buildkitd.sock",
		logDir:   filepath.Join(t.TempDir(), "builds"),
		store:    st,
		// The registry seam rides along the way agent.go passes it; a stack
		// that refuses to construct with one would disable the §5.2.14
		// default on every node.
		registry: gitops.InternalRegistry{
			Addr: "127.0.0.1:5100", PushAuth: func() []byte { return nil },
		},
	}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("buildPipelines with default-shaped settings refused: %v", err)
	}
	if svc == nil || queue == nil {
		t.Fatal("buildPipelines returned a nil service or queue with pipelines enabled")
	}

	// And "off" stays a supported configuration: nil everything, no error.
	svc, queue, err = buildPipelines(pipelineSettings{buildkit: "off"}, slog.New(slog.DiscardHandler))
	if err != nil || svc != nil || queue != nil {
		t.Fatalf("buildkit=off = (%v, %v, %v), want (nil, nil, nil)", svc, queue, err)
	}
}
