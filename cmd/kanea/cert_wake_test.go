package main

import (
	"context"
	"reflect"
	"testing"

	"github.com/m18h/kanea/internal/certsource"
	"github.com/m18h/kanea/internal/reconciler"
	"github.com/m18h/kanea/internal/store"
)

// What a wake of the certificate loop does (PRD v1.122). The defect this pins:
// the loop shares the reconciler's signal, so every deploy of anything ran a
// pass, and a name that could not be issued was ordered again and reported
// again each time.
func TestAWakeRunsAPassOnlyWhenWhatIsAskedChanged(t *testing.T) {
	h := newCertHarness(t)
	ctx := context.Background()
	mode := certsource.ModeSelfSigned

	put := func(d reconciler.Desired) {
		t.Helper()
		if _, err := store.PutValue(ctx, h.st, store.KindService, d.Project+"/"+d.Service, d); err != nil {
			t.Fatalf("put %s/%s: %v", d.Project, d.Service, err)
		}
	}
	exposed := func(service, image string, count int, expose reconciler.Expose) reconciler.Desired {
		return reconciler.Desired{
			Project: "shop", Service: service, Image: image, Count: count, Expose: &expose,
		}
	}
	changed := func() bool { return requestsChanged(ctx, h.c, h.st, "", string(mode)) }

	put(exposed("web", "img:1", 1, reconciler.Expose{Domains: []string{"web.example.com"}}))
	if !changed() {
		t.Fatal("before the first pass nothing has been asked for, and the wake was ignored")
	}

	steps := []struct {
		name   string
		mutate func()
		want   bool
	}{
		{"nothing at all", func() {}, false},
		{
			// The deploy a GitOps node makes many times a day.
			"a new image and a new count for the same route",
			func() {
				put(exposed("web", "img:2", 3, reconciler.Expose{Domains: []string{"web.example.com"}}))
			},
			false,
		},
		{
			"a service with no route",
			func() { put(reconciler.Desired{Project: "shop", Service: "worker", Image: "img:1", Count: 1}) },
			false,
		},
		{
			"a second exposed service",
			func() {
				put(exposed("api", "img:1", 1, reconciler.Expose{Domains: []string{"api.example.com"}}))
			},
			true,
		},
		{
			"a changed domain",
			func() {
				put(exposed("web", "img:2", 3, reconciler.Expose{Domains: []string{"www.example.com"}}))
			},
			true,
		},
		{
			// The names stay and the source they are asked of moves.
			"a changed tls mode",
			func() {
				put(exposed("web", "img:2", 3, reconciler.Expose{
					Domains: []string{"www.example.com"}, TLSMode: string(certsource.ModeACME),
				}))
			},
			true,
		},
		{
			"a removed service",
			func() {
				if _, err := h.st.Apply(ctx, store.DeleteMutation(store.KindService, "shop/api")); err != nil {
					t.Fatalf("delete: %v", err)
				}
			},
			true,
		},
	}
	for _, step := range steps {
		// Each step starts from a pass that has seen everything before it.
		// The pass's own result does not matter here: one step asks for an
		// ACME certificate this harness has no source for, and a failed pass
		// has still read what was asked.
		_ = h.pass(t, mode)
		if changed() {
			t.Fatalf("%s: a pass had just run and the requests already read as changed", step.name)
		}
		step.mutate()
		if got := changed(); got != step.want {
			t.Errorf("%s: changed = %v, want %v", step.name, got, step.want)
		}
	}
}

// requestsKey is an equality check over certsource.Request, and a field it
// does not read is a change the loop sleeps through until the twelve-hour
// check. This walks the struct so a new field has to be decided here.
func TestRequestsKeyReadsEveryFieldASourceReads(t *testing.T) {
	key := func(mode certsource.Mode, reqs ...certsource.Request) string {
		return requestsKey(map[certsource.Mode][]certsource.Request{mode: reqs})
	}
	base := certsource.Request{
		Domains: []string{"web.example.com"}, Service: "shop/web", Project: "shop",
	}

	typ := reflect.TypeOf(base)
	for i := range typ.NumField() {
		field := typ.Field(i)
		moved := base
		v := reflect.ValueOf(&moved).Elem().Field(i)
		switch v.Kind() {
		case reflect.String:
			v.SetString(v.String() + "x")
		case reflect.Bool:
			v.SetBool(!v.Bool())
		case reflect.Slice:
			v.Set(reflect.ValueOf([]string{"other.example.com"}))
		default:
			t.Fatalf("Request.%s is a %s: teach this test to change one", field.Name, v.Kind())
		}
		differs := key(certsource.ModeACME, moved) != key(certsource.ModeACME, base)
		if field.Name == "Renew" {
			// One pass's instruction, not part of what is asked.
			if differs {
				t.Error("Renew is in the key: a queued renewal would read as a change to what is asked")
			}
			continue
		}
		if !differs {
			t.Errorf("Request.%s is not in the key: a change to it would not wake a pass", field.Name)
		}
	}

	if key(certsource.ModeACME, base) == key(certsource.ModeSelfSigned, base) {
		t.Error("the mode is not in the key: moving a route to another source would not wake a pass")
	}
	// Services are listed in the Store's order, which is not the loop's
	// business: the same requests in another order are the same requests.
	other := certsource.Request{Domains: []string{"api.example.com"}, Service: "shop/api", Project: "shop"}
	if key(certsource.ModeACME, base, other) != key(certsource.ModeACME, other, base) {
		t.Error("the key depends on the order the requests were listed in")
	}
}
