package cli

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
)

func TestHostToEmpty(t *testing.T) {
	runs := func(n int) []lock.Holding { return make([]lock.Holding, n) }
	busy := func(wait lock.Wait) hostAttempt { return hostAttempt{conn: &host.Connection{}, wait: wait} }
	shared := func(n int) hostAttempt { // and the run needs all of it
		return busy(lock.Wait{Reason: lock.WaitExclusive, Holders: runs(n), Slots: 4, Wants: 1})
	}
	gone := shared(1)
	gone.conn = nil
	otherValue := busy(lock.Wait{Reason: lock.WaitSlotsValue, Holders: runs(3), Slots: 4, Wants: 2})
	full := busy(lock.Wait{Reason: lock.WaitFull, Holders: runs(2), Slots: 2, Wants: 2})
	tests := []struct {
		name    string
		hosts   []hostAttempt
		current int
		want    int
	}{
		{"fewest runs", []hostAttempt{shared(3), shared(1), shared(2)}, noHost, 1},
		{"as many on each", []hostAttempt{shared(2), shared(2)}, noHost, 0},
		{"a holder that can't be read is a run", []hostAttempt{busy(lock.Wait{Reason: lock.WaitHeld, Slots: 1, Wants: 1}), busy(lock.Wait{Reason: lock.WaitInLine, Wants: 1})}, noHost, 1},
		{"stays with its choice when another has fewer now", []hostAttempt{shared(1), shared(3)}, 1, 1},
		{"its choice dropped out", []hostAttempt{shared(3), gone, shared(2)}, 1, 2},
		{"its choice can be shared now", []hostAttempt{full, otherValue}, 0, 1},
		{"only one host is shared at other slots", []hostAttempt{full, otherValue, full}, noHost, 1},
		{"it's shared at slots that can't be read", []hostAttempt{full, busy(lock.Wait{Reason: lock.WaitSlotsValue, Holders: runs(1), Slots: 1, Wants: 2})}, noHost, 1},
		{"it can share every host", []hostAttempt{full, busy(lock.Wait{Reason: lock.WaitHeld, Holders: runs(1), Slots: 1, Wants: 2})}, noHost, noHost},
		{"no host left", []hostAttempt{gone}, 0, noHost},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, hostToEmpty(tt.hosts, tt.current))
		})
	}
}

// What a run that waits for several hosts says as it starts to wait, and when it
// gives up. Without slots both are what they were before there were any.
func TestWaitForSeveralHosts_Words(t *testing.T) {
	const why = "Worktrees share that directory because sync.worktree_isolation is false"
	sam, kim := waitingOn("pytest", "sam", 0), waitingOn("make", "kim", 1)
	held := lock.Wait{Reason: lock.WaitHeld, Holders: []lock.Holding{waitingOn("pytest", "sam")}, Slots: 1, Wants: 1}
	unknown := lock.Wait{Reason: lock.WaitHeld, Slots: 1, Wants: 1}
	full := lock.Wait{Reason: lock.WaitFull, Holders: []lock.Holding{sam, kim}, Slots: 2, Wants: 2}
	sameDir := lock.Wait{Reason: lock.WaitSameDir, Holders: []lock.Holding{kim}, Slots: 2, Wants: 2, Conflict: kim.Info}
	heldFromSharer := held
	heldFromSharer.Wants = 2
	holder := func(hostName, user, command string, slots ...any) map[string]any {
		h := map[string]any{"host": hostName, "user": user, "pid": 7.0, "command": command, "same_machine": false}
		if len(slots) > 0 {
			h["held_slots"] = slots
		}
		return h
	}
	reason := func(hostName, reason string, slots float64) map[string]any {
		return map[string]any{"host": hostName, "reason": reason, "slots": slots}
	}
	tests := []struct {
		name        string
		one, two    lock.Wait
		wantDetails map[string]any
		wantGaveUp  string
	}{
		{"no slots", held, unknown, map[string]any{
			"message": "All hosts locked; waiting up to 5m0s",
			"holders": []any{holder("one", "sam", "pytest"), map[string]any{"host": "two"}},
		}, "Locked hosts: [one (held by 'pytest' held by sam@far-away (pid 7)) two (held by unknown)]"},
		{"one run has each, and this one would share", heldFromSharer, heldFromSharer, map[string]any{
			"message": "All hosts locked; waiting up to 5m0s",
			"holders": []any{holder("one", "sam", "pytest", 0.0), holder("two", "sam", "pytest", 0.0)},
			"hosts":   []any{reason("one", "held", 1), reason("two", "held", 1)},
		}, "Locked hosts: [one (held by 'pytest' held by sam@far-away (pid 7)) two (held by 'pytest' held by sam@far-away (pid 7))]"},
		{"full, and held by one run", full, heldFromSharer, map[string]any{
			"message": "Waiting up to 5m0s for a free slot on one, which has all 2 in use: 'pytest' held by sam@far-away (pid 7) and 'make' held by kim@far-away (pid 7); or the lock on two: 'pytest' held by sam@far-away (pid 7)",
			"holders": []any{holder("one", "sam", "pytest", 0.0), holder("one", "kim", "make", 1.0), holder("two", "sam", "pytest", 0.0)},
			"hosts":   []any{reason("one", "full", 2), reason("two", "held", 1)},
		}, "The run waited for a free slot on one, which has all 2 in use: 'pytest' held by sam@far-away (pid 7) and 'make' held by kim@far-away (pid 7); or the lock on two: 'pytest' held by sam@far-away (pid 7)"},
		{"its directory is in use on both", sameDir, sameDir, map[string]any{
			"message": "Waiting up to 5m0s for its directory on one, because another run is using ~/rr/kim: 'make' held by kim@far-away (pid 7); or its directory on two, because another run is using ~/rr/kim: 'make' held by kim@far-away (pid 7). " + why,
			"holders": []any{holder("one", "kim", "make", 1.0), holder("two", "kim", "make", 1.0)},
			"hosts":   []any{reason("one", "same_dir", 2), reason("two", "same_dir", 2)},
		}, "The run waited for its directory on one, because another run is using ~/rr/kim: 'make' held by kim@far-away (pid 7); or its directory on two, because another run is using ~/rr/kim: 'make' held by kim@far-away (pid 7). " + why},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withStructuredOutput(t)
			notices := []lockWaitNotice{{host: "one", wait: tt.one, whySharedDir: why}, {host: "two", wait: tt.two, whySharedDir: why}}
			holders := holderDetails([]hostAttempt{{hostName: "one", wait: tt.one}, {hostName: "two", wait: tt.two}})

			stderr := captureStderr(t, func() { hostsWaitingEvent(notices, holders, 5*time.Minute) })

			waiting := eventsWith(parseEvents(t, stderr), "connect", "waiting")
			require.Len(t, waiting, 1)
			assert.Empty(t, waiting[0].Host)
			for _, h := range waiting[0].Details["holders"].([]any) {
				delete(h.(map[string]any), "age_s") // it goes on counting
			}
			tt.wantDetails["wait_timeout_s"] = 300.0
			assert.Equal(t, tt.wantDetails, waiting[0].Details)

			gaveUp := ErrorToJSON(buildAllHostsLockedError(notices, 5*time.Minute))
			assert.Equal(t, "LOCK_HELD", gaveUp.Code)
			assert.Equal(t, "All hosts are locked - timed out after 5m0s", gaveUp.Message)
			assert.Equal(t, tt.wantGaveUp+". Run it again later, or raise lock.wait_timeout to wait longer. 'rr ps' shows who holds each host.", gaveUp.Suggestion)
		})
	}
}
