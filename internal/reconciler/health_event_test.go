package reconciler

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/m18h/kanea/internal/notify"
)

// A run of failures has a start, and the recovery event needs it (PRD v1.123):
// it is the first failed probe after a pass, however many follow.
func TestApplyProbeRemembersWhenTheFailuresBegan(t *testing.T) {
	start := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	check := HealthCheck{Type: HealthTCP, Failures: 3, Interval: time.Second}
	record := AllocRecord{ID: "shop-web-0", Healthy: true}
	fail := errors.New("connection refused")

	for i := range 5 {
		record, _ = applyProbe(record, check, fail, start.Add(time.Duration(i)*10*time.Second))
		if !record.FailingSince.Equal(start) {
			t.Fatalf("after %d failures the run began at %s, want the first failure at %s",
				i+1, record.FailingSince, start)
		}
	}

	record, _ = applyProbe(record, check, nil, start.Add(time.Minute))
	if !record.FailingSince.IsZero() {
		t.Errorf("a passing probe left the run's start at %s", record.FailingSince)
	}

	// The next run is its own: it starts at its own first failure.
	again := start.Add(time.Hour)
	record, _ = applyProbe(record, check, fail, again)
	if !record.FailingSince.Equal(again) {
		t.Errorf("a second run began at %s, want %s", record.FailingSince, again)
	}
}

// A run that was already failing when the field arrived has no recorded
// start. Stamping it at the next failure would make the outage look shorter
// than it was, so it keeps nothing.
func TestApplyProbeDoesNotInventTheStartOfARunAlreadyUnderWay(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	check := HealthCheck{Type: HealthTCP, Failures: 3, Interval: time.Second}
	upgraded := AllocRecord{ID: "shop-web-0", HealthFailures: 40, HealthMessage: "connection refused"}

	record, _ := applyProbe(upgraded, check, errors.New("connection refused"), now)
	if !record.FailingSince.IsZero() {
		t.Errorf("the run's start was set to %s, forty failures after it began", record.FailingSince)
	}
}

// What service.healthy says. Each case is the record a passing probe found;
// the probe itself is applied here, so the event is built from exactly what
// the reconciler hands it.
func TestARecoverySaysWhatItRecoveredFrom(t *testing.T) {
	began := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	check := HealthCheck{Type: HealthTCP, Failures: 3, Interval: time.Second}
	refused := "dial tcp 10.244.0.5:8080: connect: connection refused"

	cases := []struct {
		name       string
		before     AllocRecord
		recovered  time.Duration
		want       string
		wantDetail string
	}{
		{
			"an outage: how long, how many checks, and the last failure",
			AllocRecord{HealthFailures: 51, HealthMessage: refused, FailingSince: began},
			4*time.Minute + 12*time.Second,
			"alloc 2: health check passing after failing for 4m12s (51 checks); last failure: " + refused,
			refused,
		},
		{
			// A slow start: never healthy, so no service.unhealthy was sent
			// and this is the only message there is.
			"one failed check before the first pass",
			AllocRecord{HealthFailures: 1, HealthMessage: refused, FailingSince: began},
			5 * time.Second,
			"alloc 2: health check passing after failing for 5s (1 check); last failure: " + refused,
			refused,
		},
		{
			"a run with no recorded start reports its count and no duration",
			AllocRecord{HealthFailures: 40, HealthMessage: refused},
			time.Minute,
			"alloc 2: health check passing after 40 failed checks; last failure: " + refused,
			refused,
		},
		{
			"a first pass with nothing before it",
			AllocRecord{},
			time.Minute,
			"alloc 2: health check passing",
			"",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := tc.before
			before.ID, before.Project, before.Service, before.Index = "shop-web-2", "shop", "web", 2
			at := began.Add(tc.recovered)

			after, _ := applyProbe(before, check, nil, at)
			if !after.Healthy {
				t.Fatal("a passing probe did not make the alloc healthy")
			}
			event := healthEvent(before, after, fleetHealth{}, at)

			if event.Name != notify.EventServiceHealthy || event.Project != "shop" || event.Service != "web" {
				t.Errorf("event = %s for %s/%s, want service.healthy for shop/web",
					event.Name, event.Project, event.Service)
			}
			if event.Message != tc.want {
				t.Errorf("message = %q\n   want   %q", event.Message, tc.want)
			}
			if event.Detail != tc.wantDetail {
				t.Errorf("detail = %q, want %q", event.Detail, tc.wantDetail)
			}
		})
	}
}

// The other direction: the failure, how many checks it took, and how much of
// the service is left (PRD v1.124), which is what separates degraded from down.
func TestAnUnhealthyEventSaysHowMuchOfTheServiceIsLeft(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)

	cases := []struct {
		name     string
		failures int
		fleet    fleetHealth
		want     string
	}{
		{
			"one of three down is a degraded service",
			3, fleetHealth{healthy: 2, total: 3},
			"alloc 0: connection refused (3 failed checks); 2 of 3 allocs healthy",
		},
		{
			"the only alloc down is an outage",
			1, fleetHealth{healthy: 0, total: 1},
			"alloc 0: connection refused (1 failed check); 0 of 1 allocs healthy",
		},
		{
			"an uncounted service claims nothing about its siblings",
			1, fleetHealth{},
			"alloc 0: connection refused (1 failed check)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			check := HealthCheck{Type: HealthTCP, Failures: tc.failures, Interval: time.Second}
			before := AllocRecord{ID: "shop-web-0", Project: "shop", Service: "web", Healthy: true}
			after := before
			for range tc.failures {
				before = after
				after, _ = applyProbe(before, check, errors.New("connection refused"), now)
			}
			if after.Healthy {
				t.Fatalf("%d failed probes left the alloc healthy", tc.failures)
			}

			event := healthEvent(before, after, tc.fleet, now)
			if event.Name != notify.EventServiceUnhealthy || event.Message != tc.want {
				t.Errorf("event = %s %q\n   want service.unhealthy %q", event.Name, event.Message, tc.want)
			}
			if event.Detail != "connection refused" {
				t.Errorf("detail = %q, want the failure text", event.Detail)
			}
		})
	}
}

// The count is taken after the pass's probes: a sibling that failed in the
// same pass is not healthy, whatever its stored record still says.
func TestHealthOfPrefersWhatThePassJustDecided(t *testing.T) {
	stored := map[string]AllocRecord{}
	for i := range 3 {
		id := AllocID("shop", "web", i)
		stored[id] = AllocRecord{ID: id, Project: "shop", Service: "web", Index: i, State: AllocRunning, Healthy: true}
	}
	failed := stored[AllocID("shop", "web", 1)]
	failed.Healthy = false
	changed := map[string]AllocRecord{failed.ID: failed}

	got := healthOf(stored, changed, failed, 3)
	if got != (fleetHealth{healthy: 2, total: 3}) {
		t.Errorf("healthOf = %+v, want 2 of 3", got)
	}
}

// AllocRecord is CDC-replicated and is the API's wire format: a record that
// never failed a check has to serialize as it did before the field existed.
func TestARecordThatNeverFailedACheckCarriesNoFailingSince(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	check := HealthCheck{Type: HealthTCP, Interval: time.Second}
	record, _ := applyProbe(AllocRecord{ID: "shop-web-0"}, check, nil, now)

	body, err := json.Marshal(record)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(body), `"failing_since"`) {
		t.Errorf("a healthy record serialized failing_since; the field needs omitzero\n%s", body)
	}
}
