package reconciler

import (
	"fmt"
	"time"
)

// What an alloc that is not ready is doing, in words (PRD v1.126).
//
// One description, used wherever a notification has to explain a service
// that is short of its count: deploy.failed and service.degraded. Two
// renderings of the same record would drift, and the reader of the second
// one would be told less than the reader of the first.

// allocReady is the standard both the deploy and the degraded events hold an
// alloc to: running, and healthy where that can be known. A service with no
// check is as ready as "running" can say, and without a prober nothing is
// ever marked healthy, so neither may be waited for.
func allocReady(d Desired, rec AllocRecord, probing bool) bool {
	if rec.State != AllocRunning {
		return false
	}
	return !probing || !d.Check.configured() || rec.Healthy
}

// startFailures says, for each step of the create path, what could not be
// done. The reasons are the applyPhase list (exit.go); the record's message
// carries the detail, and this is the half that says which step it was.
var startFailures = map[ExitReason]string{ // #nosec G101: sentences about failures, not credentials
	ExitImageFailed:       "its image could not be fetched",
	ExitVolumeFailed:      "a volume could not be prepared",
	ExitPassthroughFailed: "a device or socket grant did not resolve",
	ExitSecretsFailed:     "a secret did not resolve",
	ExitFilesFailed:       "a declared file could not be written",
	ExitNetworkFailed:     "its network could not be attached",
	ExitCreateFailed:      "the container could not be created",
	ExitStartFailed:       "the container would not start",
}

// exitCause renders why an alloc last stopped, or why it never started. Empty
// when the record says nothing.
//
// An init failure says what it cost: the step's own message names the step
// and its position, and what a reader cannot see from it is that the task was
// therefore never started, which is the difference between "a migration
// failed" and "the service is not running".
func exitCause(rec AllocRecord) string {
	switch {
	case isInitFailure(rec.LastExitReason) && rec.LastExitMessage != "":
		return rec.LastExitMessage + ", before its task could start"
	case startFailures[rec.LastExitReason] != "":
		if rec.LastExitMessage == "" {
			return startFailures[rec.LastExitReason]
		}
		return startFailures[rec.LastExitReason] + ": " + rec.LastExitMessage
	case rec.LastExitReason == ExitOOMKilled:
		return "OOM-killed: " + rec.LastExitMessage
	case rec.LastExitMessage != "":
		return rec.LastExitMessage
	case rec.LastExitCode != 0:
		return fmt.Sprintf("exited with code %d", rec.LastExitCode)
	}
	return ""
}

// allocTrouble says what one alloc that is not ready is doing. want is the
// spec hash it should be on, or empty when any spec will do.
func allocTrouble(d Desired, records map[string]AllocRecord, index int, want string, now time.Time) string {
	rec, ok := records[AllocID(d.Project, d.Service, index)]
	switch {
	case !ok:
		if waiting := waitingOnInit(d, records, index); waiting != "" {
			return fmt.Sprintf("alloc %d %s", index, waiting)
		}
		return fmt.Sprintf("alloc %d has not been created", index)

	case want != "" && rec.SpecHash != want:
		return fmt.Sprintf("alloc %d is still on the previous spec", index)

	case rec.State == AllocFailed:
		return withCause(fmt.Sprintf("alloc %d gave up after %s", index, restartCount(rec.Restarts)), rec)

	case rec.State == AllocBackoff:
		next := fmt.Sprintf("%d of %d", rec.Restarts+1, d.Restart.attempts())
		if wait := rec.NextRestartAt.Sub(now); wait > 0 {
			next += ", in " + outage(wait)
		}
		return withCause(fmt.Sprintf("alloc %d is waiting to restart (%s)", index, next), rec)

	case rec.State == AllocInit:
		out := fmt.Sprintf("alloc %d is running init step %q (%d of %d)",
			index, rec.InitName, rec.InitStep+1, len(d.Init))
		if !rec.InitStartedAt.IsZero() && now.After(rec.InitStartedAt) {
			out += ", for " + outage(now.Sub(rec.InitStartedAt))
		}
		return out

	case rec.State == AllocPending:
		if cause := exitCause(rec); cause != "" {
			return fmt.Sprintf("alloc %d cannot start: %s", index, cause)
		}
		if waiting := waitingOnInit(d, records, index); waiting != "" {
			return fmt.Sprintf("alloc %d %s", index, waiting)
		}
		return fmt.Sprintf("alloc %d is pending", index)

	case rec.State == AllocRunning && rec.HealthMessage != "":
		return fmt.Sprintf("alloc %d is failing its health check: %s", index, rec.HealthMessage)

	case rec.State == AllocRunning:
		return fmt.Sprintf("alloc %d has not passed its health check", index)
	}
	return fmt.Sprintf("alloc %d is %s", index, rec.State)
}

// withCause appends the alloc's last exit to a sentence, when there is one.
func withCause(sentence string, rec AllocRecord) string {
	if cause := exitCause(rec); cause != "" {
		return sentence + ": " + cause
	}
	return sentence
}

// waitingOnInit explains an alloc that has not started because the service's
// init sequence has not finished. The sequence runs once per service, on the
// leader (PRD v1.92), so every other alloc's answer to "why is it not
// running" is on the leader's record; without this the followers of a failed
// migration read as "has not been created", which says nothing.
func waitingOnInit(d Desired, records map[string]AllocRecord, index int) string {
	if len(d.Init) == 0 || index == InitLeaderIndex {
		return ""
	}
	leader, ok := records[InitLeaderID(d)]
	switch {
	case !ok:
		return fmt.Sprintf("is waiting for alloc %d to run the init sequence", InitLeaderIndex)
	case leader.State == AllocInit:
		return fmt.Sprintf("is waiting for init step %q (%d of %d) on alloc %d",
			leader.InitName, leader.InitStep+1, len(d.Init), InitLeaderIndex)
	case isInitFailure(leader.LastExitReason) && (leader.State == AllocFailed || leader.State == AllocBackoff):
		return fmt.Sprintf("is waiting for the init sequence, which failed at %q on alloc %d",
			leader.InitName, InitLeaderIndex)
	}
	return ""
}
