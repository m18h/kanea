package notify_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/m18h/kanea/internal/notify"
)

// A notification names the node it came from (PRD v1.124): with two nodes and
// one chat, "service.crashed shop/web" is a question, not an alert.
func TestAnEventNamesItsNode(t *testing.T) {
	at := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)

	cases := []struct {
		name  string
		event notify.Event
		node  string
		want  string
	}{
		{
			"a service's event",
			notify.NewEvent(notify.EventServiceCrashed, "shop", "web", "alloc 0 exited with code 1", at),
			"gmims",
			"service.crashed shop/web on gmims: alloc 0 exited with code 1",
		},
		{
			"a node-level event, which has no other subject",
			notify.NewEvent(notify.EventBackupFailed, "", "", "the bucket is unreachable", at),
			"gmims",
			"backup.failed on gmims: the bucket is unreachable",
		},
		{
			"an event with no node reads as it always did",
			notify.NewEvent(notify.EventServiceCrashed, "shop", "web", "alloc 0 exited with code 1", at),
			"",
			"service.crashed shop/web: alloc 0 exited with code 1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			event := tc.event
			event.Node = tc.node
			got := notify.Render([]notify.Event{event})
			// The severity tag leads the line; what follows it is the claim.
			if _, rest, _ := strings.Cut(got, "] "); rest != tc.want {
				t.Errorf("rendered %q\n   want the line to read %q", got, tc.want)
			}
		})
	}
}

// A digest names the node once, in its header. Forty lines each ending in the
// same host name bury the part that differs between them.
func TestADigestNamesTheNodeOnce(t *testing.T) {
	at := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	var batch []notify.Event
	for i := range 3 {
		e := notify.NewEvent(notify.EventServiceCrashed, "shop", "web", "alloc exited",
			at.Add(time.Duration(i)*time.Second))
		e.Node = "gmims"
		batch = append(batch, e)
	}

	out := notify.Render(batch)
	header, _, _ := strings.Cut(out, "\n")
	if !strings.HasSuffix(header, " on gmims") {
		t.Errorf("the header does not name the node: %q", header)
	}
	if got := strings.Count(out, "gmims"); got != 1 {
		t.Errorf("the node is named %d times, want once:\n%s", got, out)
	}

	// Lines from different nodes cannot share a header, so each keeps its own.
	batch[2].Node = "other"
	out = notify.Render(batch)
	if strings.Count(out, "on gmims") != 2 || strings.Count(out, "on other") != 1 {
		t.Errorf("a mixed digest lost a line's node:\n%s", out)
	}
}

// feedSink is a Sink that keeps what it was given.
type feedSink struct {
	mu     sync.Mutex
	events []notify.Event
}

func (s *feedSink) Record(_ context.Context, e notify.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, e)
}

func (s *feedSink) recorded() []notify.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]notify.Event(nil), s.events...)
}

// The dispatcher stamps the node, so no emitter has to know its host name and
// none can get it wrong: the feed, the channels and a test message all carry
// the same one.
func TestTheDispatcherStampsItsNodeOnEverything(t *testing.T) {
	ch := newRecorder("chat")
	sink := &feedSink{}
	c := newClock()

	d, err := notify.New(notify.Config{
		Routes: []notify.Route{{Channel: ch, Filter: allEvents(t)}},
		Sink:   sink,
		Now:    c.now,
		// A host name is whatever bytes the kernel was given. A line break
		// in one would otherwise reach an HTTP header and fail every send.
		Node: "gm\r\nims ",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.Run(ctx)

	d.Publish(notify.NewEvent(notify.EventServiceCrashed, "shop", "web", "alloc exited", c.now()))
	waitFor(t, func() bool { return len(sink.recorded()) == 1 })
	c.advance(notify.DefaultCoalesceWindow + time.Second)
	waitFor(t, func() bool { return ch.attempts() == 1 })

	if got := sink.recorded()[0].Node; got != "gmims" {
		t.Errorf("the feed recorded node %q, want gmims", got)
	}
	if got := ch.sent()[0][0].Node; got != "gmims" {
		t.Errorf("the channel was sent node %q, want gmims", got)
	}

	for _, result := range d.Test("", "") {
		if !result.OK {
			t.Fatalf("test message failed: %+v", result)
		}
	}
	waitFor(t, func() bool { return ch.attempts() == 2 })
	if got := ch.sent()[1][0].Node; got != "gmims" {
		t.Errorf("the test message carried node %q, want gmims", got)
	}
}
