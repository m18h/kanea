package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// TestTheAgentAppliesTheWorkloadCeiling reads agent.go and asserts that kanead
// puts the workload ceiling in force at start (PRD §5.2.11, v1.135).
//
// §5.2.11 specified the ceiling in v1.4, constraint #11 repeats it and the
// slice unit says kanead sets it at startup. For 131 amendments nothing called
// anything: the cgroup read `max` on every node, every test was green, and the
// first to notice was someone reading /sys/fs/cgroup on a production node.
// The function is tested where it lives; what no test of it can show is that
// the daemon calls it.
func TestTheAgentAppliesTheWorkloadCeiling(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "agent.go", nil, 0)
	if err != nil {
		t.Fatalf("parse agent.go: %v", err)
	}
	// Each is a call the daemon makes once at start, with the host's own
	// implementation: what it leaves open when nobody makes it is the message.
	for _, want := range []struct{ fn, host, left string }{
		{"applyWorkloadCeiling", "hostWorkloadCeiling",
			"allocs with no declared limit are bounded only by the node's memory"},
		{"applyWorkloadSwapLimit", "hostWorkloadSwapLimit",
			"on a node with swap, workloads at the ceiling are swapped out before anything is killed"},
		{"rescoreWorkloads", "hostRescoreWorkloads",
			"allocs created before v1.136 keep the shim's OOM score until they are next recreated"},
	} {
		var applied bool
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if fn, ok := call.Fun.(*ast.Ident); ok && fn.Name == want.fn {
				for _, arg := range call.Args {
					if id, ok := arg.(*ast.Ident); ok && id.Name == want.host {
						applied = true
					}
				}
			}
			return true
		})
		if !applied {
			t.Errorf("agent.go never calls %s(…, %s): %s", want.fn, want.host, want.left)
		}
	}
}

// TestTheAgentWiresEveryOptionalReconcilerDependency reads agent.go and asserts
// that the reconciler.Config it builds populates the fields whose zero value
// silently disables a documented feature.
//
// This exists because of a bug no unit test could catch. reconciler.Config
// gained a Secrets field, the reconciler used it for registry credentials, env
// `secret:` refs and R27 route auth, and cmd/kanea never passed one - so on
// every real node those three features failed with "no secret store is
// configured" while the store itself was healthy. Every reconciler test sets
// cfg.Secrets on its own harness, which is exactly why the package's tests were
// green: they proved the reconciler works when wired, and nothing proved the
// daemon wires it.
//
// Reading the source is unusual and is the point: the defect is in the
// composite literal, not in any function's behaviour, so there is nothing else
// to assert against.
func TestTheAgentWiresEveryOptionalReconcilerDependency(t *testing.T) {
	// Each of these is nil-tolerant by design, and each nil turns off
	// something an operator asked for in a spec.
	required := map[string]string{
		"Secrets":     "registry credentials, env secret: refs and route auth all fail their alloc",
		"Passthrough": "every device and socket grant is refused",
		"Mounts":      "nfs, smb and s3 volumes never mount",
		"Breaker":     "the reconciler has no circuit breaker",
		"Emit":        "no notification is ever published",
		"VolumeUsage": "volume budgets are never measured",
		// R33's node default. Its zero value happens to behave like the
		// historical default, which is exactly why a missing wire here would
		// be invisible: `images { pull_policy = "never" }` would be accepted,
		// logged, and then quietly ignored on every pull.
		"DefaultPullPolicy": "the images stanza's pull_policy is silently ignored",
		// R35's plain-file tree. Its zero value is not a working default: a
		// service declaring any file fails its alloc, and the failure would be
		// a daemon-wiring bug wearing a spec error's clothes.
		"PlainFilesDir": "every service that declares a config file fails to start",
	}

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "agent.go", nil, 0)
	if err != nil {
		t.Fatalf("parse agent.go: %v", err)
	}

	found := map[string]bool{}
	var seen bool
	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		sel, ok := lit.Type.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Config" {
			return true
		}
		if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "reconciler" {
			return true
		}
		seen = true
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			if key, ok := kv.Key.(*ast.Ident); ok {
				found[key.Name] = true
			}
		}
		return false
	})

	if !seen {
		t.Fatal("no reconciler.Config literal in agent.go; this test can no longer see what it guards")
	}
	for field, consequence := range required {
		if !found[field] {
			t.Errorf("agent.go builds reconciler.Config without %s: %s", field, consequence)
		}
	}
}

// TestTheAgentWiresTheAPIServersOptionalDependencies is the same guard over
// api.ServerConfig. Every field here is nil-tolerant by design (the route
// answers 503), which is exactly what makes a missing wire invisible in dev:
// the api package's own tests set their fakes, and only this literal decides
// what a real node gets.
func TestTheAgentWiresTheAPIServersOptionalDependencies(t *testing.T) {
	required := map[string]string{
		"Upgrader":      "the dashboard's check-and-upgrade answers 503 on every node (PRD v1.107)",
		"HostInspector": "the dashboard's updates view answers 503 on every node (PRD v1.108)",
		// Nil here is not a 503 but something worse to spot: every release of
		// an auto-updating service silently costs two rolling deploys again,
		// and two runs of any init sequence (PRD v1.114).
		"Pinner": "an apply never resolves a changed tag, so every release rolls twice (PRD v1.114)",
		// Zero values that look like working defaults, which is what would
		// hide the missing wire: an empty image only means "name one yourself",
		// and an empty policy pulls on a node whose images stanza says never.
		"DebugImage":      "kanea.hcl's debug { image } is parsed and never offered to a session (PRD v1.120)",
		"DebugPullPolicy": "a debug image is pulled on a node whose images stanza says never (PRD v1.120)",
		// Nil here loses only a clause, which is why nothing else would
		// notice: deploy.started still fires, and stops saying who applied it.
		"NoteDeploy": "deploy.started never says who applied or restarted the service (PRD v1.125)",
		// Nil is an unknown budget, which refuses nothing and reads in `kanea
		// plan` as a node that could not be measured: §5.2.11's admission
		// would exist in every test and on no node.
		"MemoryBudget": "no declared memory limit is ever checked against the workload budget (PRD §5.2.11)",
		// Empty reads as a listener with no certificate name, so `kanea ui`
		// and init's summary go back to printing https://localhost for a
		// certificate that names something else.
		"ListenDomain": "the dashboard URL names localhost on a node whose certificate names bind.api_domain (PRD v1.137)",
	}

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "agent.go", nil, 0)
	if err != nil {
		t.Fatalf("parse agent.go: %v", err)
	}

	found := map[string]bool{}
	var seen bool
	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		sel, ok := lit.Type.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "ServerConfig" {
			return true
		}
		if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "api" {
			return true
		}
		seen = true
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			if key, ok := kv.Key.(*ast.Ident); ok {
				found[key.Name] = true
			}
		}
		return false
	})

	if !seen {
		t.Fatal("no api.ServerConfig literal in agent.go; this test can no longer see what it guards")
	}
	for field, consequence := range required {
		if !found[field] {
			t.Errorf("agent.go builds api.ServerConfig without %s: %s", field, consequence)
		}
	}
}

// TestTheAgentGivesTheSyncTheMemoryBudget is the same guard over the
// pipelineSettings literal. A GitOps sync writes the Store without passing
// the API's apply, so it carries §5.2.11's admission itself (v1.136), and a
// nil reader there is an unknown budget: the refusal would hold for `kanea
// run` and not for a repository.
func TestTheAgentGivesTheSyncTheMemoryBudget(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "agent.go", nil, 0)
	if err != nil {
		t.Fatalf("parse agent.go: %v", err)
	}
	var seen, wired bool
	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		if typ, ok := lit.Type.(*ast.Ident); !ok || typ.Name != "pipelineSettings" {
			return true
		}
		seen = true
		for _, elt := range lit.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "budget" {
					wired = true
				}
			}
		}
		return false
	})
	if !seen {
		t.Fatal("no pipelineSettings literal in agent.go; this test can no longer see what it guards")
	}
	if !wired {
		t.Error("agent.go builds pipelineSettings without budget: a synced spec's memory limit is never checked (PRD §5.2.11)")
	}
}

// TestTheAgentWiresTheBuildEgressIdentity is the same source-reading guard
// over datapath.Config (v1.105's half of recurring rule: every optional
// daemon dependency is wired in cmd/kanea, pinned by a test that reads the
// source). Each zero here is a working node with a silently open hole: the
// build-egress rules key on these and simply do not exist without them,
// which no test of the datapath package can notice, since its tests set
// their own Config.
func TestTheAgentWiresTheBuildEgressIdentity(t *testing.T) {
	required := map[string]string{
		"BuildEgressUID":   "the metadata drop for build traffic never exists",
		"BuildSubUIDStart": "a Dockerfile USER step's subuid traffic escapes the drop",
		"BuildSubUIDCount": "a Dockerfile USER step's subuid traffic escapes the drop",
	}

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "agent.go", nil, 0)
	if err != nil {
		t.Fatalf("parse agent.go: %v", err)
	}

	found := map[string]bool{}
	var seen bool
	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		sel, ok := lit.Type.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Config" {
			return true
		}
		if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "datapath" {
			return true
		}
		seen = true
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			if key, ok := kv.Key.(*ast.Ident); ok {
				found[key.Name] = true
			}
		}
		return false
	})

	if !seen {
		t.Fatal("no datapath.Config literal in agent.go; this test can no longer see what it guards")
	}
	for field, consequence := range required {
		if !found[field] {
			t.Errorf("agent.go builds datapath.Config without %s: %s", field, consequence)
		}
	}
}

// TestTheDaemonWiresWhatAnEventSaysAboutItsOrigin is the same guard over the
// two optional fields that carry where an event came from (PRD v1.124,
// v1.125). Both are optional so that tests need not set them, and both fail
// in the quietest way there is: every notification still arrives, one fact
// short.
func TestTheDaemonWiresWhatAnEventSaysAboutItsOrigin(t *testing.T) {
	cases := []struct {
		file, pkg, field, consequence string
	}{
		{"notify.go", "notify", "Node", "no notification names the node it came from"},
		{"agent.go", "autoupdate", "Note", "an auto-update's deploy.started does not say it was one"},
	}
	for _, tc := range cases {
		t.Run(tc.pkg+"."+tc.field, func(t *testing.T) {
			file, err := parser.ParseFile(token.NewFileSet(), tc.file, nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", tc.file, err)
			}

			var seen, found bool
			ast.Inspect(file, func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok {
					return true
				}
				sel, ok := lit.Type.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "Config" {
					return true
				}
				if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != tc.pkg {
					return true
				}
				seen = true
				for _, elt := range lit.Elts {
					kv, ok := elt.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					if key, ok := kv.Key.(*ast.Ident); ok && key.Name == tc.field {
						found = true
					}
				}
				return false
			})

			if !seen {
				t.Fatalf("no %s.Config literal in %s; this test can no longer see what it guards", tc.pkg, tc.file)
			}
			if !found {
				t.Errorf("%s builds %s.Config without %s: %s", tc.file, tc.pkg, tc.field, tc.consequence)
			}
		})
	}
}
