package gitops_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/m18h/kanea/internal/gitops"
)

const messageRunID = "01785920400000000000-1a2b3c4d"

func TestRunLabel(t *testing.T) {
	cases := []struct {
		name string
		run  gitops.Run
		want string
	}{
		{"ref and commit", gitops.Run{ID: messageRunID, Ref: "main", Commit: "abc1234"}, "build 1a2b3c4d of main@abc1234"},
		{"commit only", gitops.Run{ID: messageRunID, Commit: "abc1234"}, "build 1a2b3c4d of abc1234"},
		{"ref only", gitops.Run{ID: messageRunID, Ref: "main"}, "build 1a2b3c4d of main"},
		{"neither", gitops.Run{ID: messageRunID}, "build 1a2b3c4d"},
		{"full ref name", gitops.Run{ID: messageRunID, Ref: "refs/heads/feat/login", Commit: "abc1234"}, "build 1a2b3c4d of feat/login@abc1234"},
		{
			"long commit",
			gitops.Run{ID: messageRunID, Ref: "main", Commit: "abc1234def5678901234567890abcdef12345678"},
			"build 1a2b3c4d of main@abc1234",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.run.Label(); got != tc.want {
				t.Errorf("Label() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBuildMessagesStandOnTheirOwn(t *testing.T) {
	started := time.Date(2026, 8, 5, 9, 0, 0, 0, time.UTC)
	base := gitops.Run{
		ID: messageRunID, Project: "shop", Service: "web",
		Ref: "main", Commit: "abc1234def5678901234567890abcdef12345678",
		Trigger: gitops.TriggerPush, TriggeredBy: "refs/heads/main",
		StartedAt: started, FinishedAt: started.Add(83*time.Second + 400*time.Millisecond),
	}
	with := func(change func(*gitops.Run)) gitops.Run {
		run := base
		change(&run)
		return run
	}

	cases := []struct {
		name    string
		message string
		want    string
	}{
		{"started by a push", base.StartedMessage(), "build 1a2b3c4d of main@abc1234 started"},
		{
			"started by a person",
			with(func(r *gitops.Run) { r.Trigger = gitops.TriggerManual; r.TriggeredBy = "ada" }).StartedMessage(),
			"build 1a2b3c4d of main@abc1234 started, triggered by ada",
		},
		{
			"started manually by nobody known",
			with(func(r *gitops.Run) { r.Trigger = gitops.TriggerManual; r.TriggeredBy = "" }).StartedMessage(),
			"build 1a2b3c4d of main@abc1234 started",
		},
		{
			"succeeded",
			with(func(r *gitops.Run) { r.Image = "registry.example.com/shop/web:abc1234" }).SucceededMessage(),
			"build 1a2b3c4d of main@abc1234 succeeded in 1m23s → registry.example.com/shop/web:abc1234",
		},
		{"succeeded with no image", base.SucceededMessage(), "build 1a2b3c4d of main@abc1234 succeeded in 1m23s"},
		{
			"succeeded in under a second",
			with(func(r *gitops.Run) { r.FinishedAt = started.Add(250 * time.Millisecond) }).SucceededMessage(),
			"build 1a2b3c4d of main@abc1234 succeeded in 250ms",
		},
		{
			"failed",
			with(func(r *gitops.Run) { r.Error = "build: exit status 1" }).FailedMessage(),
			"build 1a2b3c4d of main@abc1234 failed after 1m23s: build: exit status 1",
		},
		{
			// A run that failed before it started has no start time, and the
			// message must not invent a duration from the zero time.
			"failed before starting",
			with(func(r *gitops.Run) { r.StartedAt = time.Time{}; r.Error = "open build log: denied" }).FailedMessage(),
			"build 1a2b3c4d of main@abc1234 failed: open build log: denied",
		},
		{
			"failed with no finish time",
			with(func(r *gitops.Run) { r.FinishedAt = time.Time{} }).FailedMessage(),
			"build 1a2b3c4d of main@abc1234 failed",
		},
		{
			"finished the instant it started",
			with(func(r *gitops.Run) { r.FinishedAt = started }).SucceededMessage(),
			"build 1a2b3c4d of main@abc1234 succeeded",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.message != tc.want {
				t.Errorf("message = %q, want %q", tc.message, tc.want)
			}
		})
	}
}

// emitted is one captured build event.
type emitted struct{ project, service, name, message string }

func TestQueueEventsNameTheCommitThatWasBuilt(t *testing.T) {
	h := newRunner(t, writeMetadata, nil)

	var mu sync.Mutex
	var events []emitted
	q, err := gitops.NewQueue(gitops.QueueConfig{
		Runner: h.runner, Depth: 2, Now: h.clock.now,
		Emit: func(project, service, name, message string) {
			mu.Lock()
			defer mu.Unlock()
			events = append(events, emitted{project, service, name, message})
		},
	})
	if err != nil {
		t.Fatalf("NewQueue: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	run, err := q.Submit(ctx, gitops.Request{
		Project: "shop", Service: "web", Source: gitops.Source{URL: buildRepo(t)},
		Build:   gitops.BuildSpec{Context: "./web", Target: "registry.example.com/shop/web"},
		Trigger: gitops.TriggerManual, TriggeredBy: "ada",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	done := make(chan struct{})
	go func() { defer close(done); q.Run(ctx) }()
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) >= 2
	}, "the started and finished events")
	cancel()
	<-done

	got, err := h.runs.Get(context.Background(), "shop", "web", run.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if len(got.Commit) < 7 || got.Ref == "" || got.Image == "" {
		t.Fatalf("run = %+v; want a commit, a ref and an image recorded", got)
	}
	short := gitops.ShortID(run.ID)
	built := strings.TrimPrefix(got.Ref, "refs/heads/") + "@" + got.Commit[:7]

	// The commit is not known until the checkout, so the started event names
	// only the run. The harness clock does not move, so the build took no
	// time and the finished event must not claim a duration.
	want := []emitted{
		{"shop", "web", "build.started", "build " + short + " started, triggered by ada"},
		{"shop", "web", "build.succeeded", "build " + short + " of " + built + " succeeded → " + got.Image},
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) != len(want) {
		t.Fatalf("events = %+v, want %d of them", events, len(want))
	}
	for i := range want {
		if events[i] != want[i] {
			t.Errorf("event %d = %+v, want %+v", i, events[i], want[i])
		}
	}
}
