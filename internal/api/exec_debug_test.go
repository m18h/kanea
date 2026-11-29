package api_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/m18h/kanea/internal/api"
)

// Debug sessions (PRD §16.2, v1.120): the exec route, in a container of its
// own. What the route decides is which image runs and whether anything runs
// at all; the container is the driver's.

func withDebugDefault(image, policy string) func(*api.ServerConfig) {
	return func(cfg *api.ServerConfig) {
		cfg.DebugImage = image
		cfg.DebugPullPolicy = policy
	}
}

func TestADebugSessionRunsItsCommandInADebugContainer(t *testing.T) {
	fake := &fakeExecer{script: "PID   USER\n", code: 3}
	h := newHarness(t, withExec(fake), withDebugDefault("busybox:1.36", "never"))

	cases := []struct {
		name      string
		image     string
		wantImage string
	}{
		{"the node's default when the session names none", "", "busybox:1.36"},
		// --image is the session's own choice and beats the file's.
		{"the session's own image", "alpine:3.20", "alpine:3.20"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := len(fake.debugCalls())
			var stdout bytes.Buffer
			code, err := h.client.Exec(context.Background(), api.ExecOptions{
				Project: "shop", Alloc: "shop-web-0", Command: []string{"ps", "-o", "pid,user"},
				Debug: true, Image: tc.image, Stdout: &stdout,
			})
			if err != nil {
				t.Fatalf("debug: %v", err)
			}
			if code != 3 || stdout.String() != "PID   USER\n" {
				t.Errorf("code = %d, stdout = %q; the session's result did not come back", code, stdout.String())
			}

			calls := fake.debugCalls()
			if len(calls) != before+1 {
				t.Fatalf("the driver saw %d debug sessions, want one more than %d", len(calls), before)
			}
			got := calls[len(calls)-1]
			if got.Image != tc.wantImage {
				t.Errorf("image = %q, want %q", got.Image, tc.wantImage)
			}
			// The node's policy, not a default of the route's: on a "never"
			// node a debug image is no more pullable than a service's.
			if got.PullPolicy != "never" {
				t.Errorf("pull policy = %q, want the node's", got.PullPolicy)
			}
			if len(got.Command) != 3 || got.Command[2] != "pid,user" {
				t.Errorf("command = %q, want the argument array intact", got.Command)
			}
		})
	}
}

// Each of these is refused before the socket opens and before the driver is
// reached. The second matters most: an image with no debug flag must not fall
// through to an exec in the task, which is a different thing happening quietly
// (R21).
func TestDebugRequestsThatCannotBeHonouredAreRefused(t *testing.T) {
	cases := []struct {
		name    string
		with    []func(*api.ServerConfig)
		opts    api.ExecOptions
		mention string
	}{
		{
			"no image anywhere", nil,
			api.ExecOptions{Debug: true},
			"kanea.hcl",
		},
		{
			"an image without the debug flag",
			[]func(*api.ServerConfig){withDebugDefault("busybox:1.36", "")},
			api.ExecOptions{Image: "busybox:1.36"},
			"debug",
		},
		{
			"a malformed image", nil,
			api.ExecOptions{Debug: true, Image: "Not An Image"},
			"image reference",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeExecer{}
			h := newHarness(t, append([]func(*api.ServerConfig){withExec(fake)}, tc.with...)...)

			opts := tc.opts
			opts.Project, opts.Alloc, opts.Command = "shop", "shop-web-0", []string{"sh"}
			_, err := h.client.Exec(context.Background(), opts)
			if err == nil {
				t.Fatal("accepted")
			}
			if !strings.Contains(err.Error(), tc.mention) {
				t.Errorf("the refusal does not say why: %v", err)
			}
			if n := len(fake.calls()); n != 0 {
				t.Errorf("the driver was reached %d times by a refused request", n)
			}
		})
	}
}
