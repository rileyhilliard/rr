package lock

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/errors"
)

func TestWait_Describe(t *testing.T) {
	// No start time, because its text would change as the test runs.
	holding := func(command, user string, pid int) Holding {
		return Holding{Info: &LockInfo{User: user, Hostname: "far-away", PID: pid, Command: command, Dir: "~/rr/" + user}}
	}
	sam, kim := holding("pytest -x", "sam", 1), holding("make", "kim", 2)
	lee := holding("go test", "lee", 3)
	noDir := LockInfo{User: "sam", Hostname: "far-away", PID: 1}
	queued := func(command, user string, pid, slots int) QueuedRun {
		return QueuedRun{User: user, Hostname: "far-away", PID: pid, Command: command, RealDir: "/rr/" + user, Slots: slots}
	}
	bench, lint := queued("make bench", "kim", 2, 0), queued("make lint", "lee", 3, 4)
	stuck := &mutexHeldError{pid: 12, guard: "/tmp/rr-locks/rr.mutex.1"}

	tests := []struct {
		name    string
		wait    Wait
		want    string
		timeout string // how it goes on after "Lock timeout after 5m0s: "
	}{
		{"one run has it", Wait{Reason: WaitHeld, Holders: []Holding{sam}, Slots: 1, Wants: 1},
			"the lock on box: 'pytest -x' held by sam@far-away (pid 1)",
			"the lock on box: 'pytest -x' held by sam@far-away (pid 1)"},
		{"nobody knows who", Wait{Reason: WaitHeld, Slots: 1, Wants: 4},
			"the lock on box: holder unknown",
			"the lock on box: holder unknown"},
		{"full, three holders", Wait{Reason: WaitFull, Holders: []Holding{sam, kim, lee}, Slots: 4, Wants: 4},
			"a free slot on box, which has all 4 in use: 'pytest -x' held by sam@far-away (pid 1), 'make' held by kim@far-away (pid 2) and 1 more",
			"no slot came free on box, which has all 4 in use: 'pytest -x' held by sam@far-away (pid 1), 'make' held by kim@far-away (pid 2) and 1 more"},
		{"full, one of two can't be read", Wait{Reason: WaitFull, Holders: []Holding{sam, {}}, Slots: 2, Wants: 2},
			"a free slot on box, which has all 2 in use: 'pytest -x' held by sam@far-away (pid 1) and holder unknown",
			"no slot came free on box, which has all 2 in use: 'pytest -x' held by sam@far-away (pid 1) and holder unknown"},
		{"directory in use", Wait{Reason: WaitSameDir, Holders: []Holding{kim, sam}, Slots: 4, Wants: 4, Conflict: sam.Info},
			"its directory on box, because another run is using ~/rr/sam: 'pytest -x' held by sam@far-away (pid 1)",
			"another run on box is still using ~/rr/sam: 'pytest -x' held by sam@far-away (pid 1)"},
		{"directory in use, the lock doesn't name it", Wait{Reason: WaitSameDir, Conflict: &noDir},
			"its directory on box, because another run is using it: sam@far-away (pid 1)",
			"another run on box is still using this run's directory: sam@far-away (pid 1)"},
		{"directory comes back", Wait{Reason: WaitSameDir, Holders: []Holding{kim}, Slots: 4, Wants: 4},
			"its directory on box, because another run is using it or coming back to it",
			"another run on box is still using this run's directory or coming back to it"},
		{"another slots value", Wait{Reason: WaitSlotsValue, Holders: []Holding{sam, kim}, Slots: 4, Wants: 2},
			"box to be empty, because it's shared at slots: 4 and this run has slots: 2: 'pytest -x' held by sam@far-away (pid 1) and 'make' held by kim@far-away (pid 2)",
			"box never got empty. It's shared at slots: 4 and this run has slots: 2: 'pytest -x' held by sam@far-away (pid 1) and 'make' held by kim@far-away (pid 2)"},
		{"needs it whole", Wait{Reason: WaitExclusive, Holders: []Holding{sam}, Slots: 4, Wants: 1},
			"box to be empty, because this run needs all of it and others share its 4 slots: 'pytest -x' held by sam@far-away (pid 1)",
			"box never got empty. This run needs all of it and others share its 4 slots: 'pytest -x' held by sam@far-away (pid 1)"},
		{"in line for a shared host", Wait{Reason: WaitInLine, Holders: []Holding{sam}, Slots: 4, Wants: 4},
			"its turn on box, because another run is ahead in line and the host is in use: 'pytest -x' held by sam@far-away (pid 1)",
			"it's still not this run's turn on box, because another run is ahead in line and the host is in use: 'pytest -x' held by sam@far-away (pid 1)"},
		{"in line for a free host", Wait{Reason: WaitInLine, Wants: 4},
			"its turn on box, because another run is ahead in line",
			"it's still not this run's turn on box, because another run is ahead in line"},
		{"a run ahead needs the whole host", Wait{Reason: WaitInLine, Holders: []Holding{sam}, Slots: 4, Wants: 4, Ahead: []QueuedRun{lint, bench}},
			"its turn on box, because 'make bench' by kim@far-away (pid 2) is ahead in line and needs the host to itself, and the host is in use: 'pytest -x' held by sam@far-away (pid 1)",
			"it's still not this run's turn on box, because 'make bench' by kim@far-away (pid 2) is ahead in line and needs the host to itself, and the host is in use: 'pytest -x' held by sam@far-away (pid 1)"},
		{"a run ahead has another slots value", Wait{Reason: WaitInLine, Wants: 2, Ahead: []QueuedRun{lint}},
			"its turn on box, because 'make lint' by lee@far-away (pid 3) is ahead in line and shares the host at slots: 4, so it needs it empty",
			"it's still not this run's turn on box, because 'make lint' by lee@far-away (pid 3) is ahead in line and shares the host at slots: 4, so it needs it empty"},
		{"a run ahead shares too", Wait{Reason: WaitInLine, Holders: []Holding{sam}, Slots: 4, Wants: 4, Ahead: []QueuedRun{lint}},
			"its turn on box, because 'make lint' by lee@far-away (pid 3) is ahead in line and the host is in use: 'pytest -x' held by sam@far-away (pid 1)",
			"it's still not this run's turn on box, because 'make lint' by lee@far-away (pid 3) is ahead in line and the host is in use: 'pytest -x' held by sam@far-away (pid 1)"},
		{"it needs the whole host itself", Wait{Reason: WaitInLine, Wants: 1, Ahead: []QueuedRun{lint, bench}},
			"its turn on box, because 'make lint' by lee@far-away (pid 3) is ahead in line",
			"it's still not this run's turn on box, because 'make lint' by lee@far-away (pid 3) is ahead in line"},
		{"a run ahead says only its pid", Wait{Reason: WaitInLine, Wants: 4, Ahead: []QueuedRun{{PID: 7}}},
			"its turn on box, because a run (pid 7) is ahead in line and needs the host to itself",
			"it's still not this run's turn on box, because a run (pid 7) is ahead in line and needs the host to itself"},
		{"a process has the mutex", Wait{Reason: WaitLockBusy, Wants: 4, mutex: stuck},
			"the lock on box, which process 12 there has been changing for too long (/tmp/rr-locks/rr.mutex.1 names it)",
			"process 12 on box has been changing the lock for too long (/tmp/rr-locks/rr.mutex.1 names it)"},
		{"something has the mutex", Wait{Reason: WaitLockBusy, Wants: 4, mutex: &mutexHeldError{}},
			"the lock on box, which another process there has been changing for too long",
			"another process on box has been changing the lock for too long"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.wait.Describe("box"))
			var gaveUp *errors.Error
			require.ErrorAs(t, timeoutError("box", 5*time.Minute, tt.wait), &gaveUp)
			assert.Equal(t, "Lock timeout after 5m0s: "+tt.timeout, gaveUp.Message)
		})
	}
}

// Warnings about a run that's gone say which slots it had.
func TestSharedRun_WhatItHas(t *testing.T) {
	assert.Equal(t, "lock", sharedRun{}.whatItHas())
	assert.Equal(t, "slot 2", sharedRun{key: "a", slots: []int{2}}.whatItHas())
	assert.Equal(t, "slots 0, 3", sharedRun{key: "a", slots: []int{0, 3}}.whatItHas())
	assert.Equal(t, "slot", sharedRun{key: "a"}.whatItHas(), "its files are broken")
}
