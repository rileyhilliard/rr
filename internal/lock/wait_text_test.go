package lock

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWait_Describe(t *testing.T) {
	// No start time, because its text would change as the test runs.
	holding := func(command, user string, pid int) Holding {
		return Holding{Info: &LockInfo{User: user, Hostname: "far-away", PID: pid, Command: command, Dir: "~/rr/" + user}}
	}
	sam, kim := holding("pytest -x", "sam", 1), holding("make", "kim", 2)
	lee := holding("go test", "lee", 3)
	noDir := LockInfo{User: "sam", Hostname: "far-away", PID: 1}

	tests := []struct {
		name string
		wait Wait
		want string
	}{
		{"one run has it", Wait{Reason: WaitHeld, Holders: []Holding{sam}, Slots: 1, Wants: 1},
			"the lock on box: 'pytest -x' held by sam@far-away (pid 1)"},
		{"nobody knows who", Wait{Reason: WaitHeld, Slots: 1, Wants: 4},
			"the lock on box: holder unknown"},
		{"full, three holders", Wait{Reason: WaitFull, Holders: []Holding{sam, kim, lee}, Slots: 4, Wants: 4},
			"a free slot on box, which has all 4 in use: 'pytest -x' held by sam@far-away (pid 1), 'make' held by kim@far-away (pid 2) and 1 more"},
		{"full, one of two can't be read", Wait{Reason: WaitFull, Holders: []Holding{sam, {}}, Slots: 2, Wants: 2},
			"a free slot on box, which has all 2 in use: 'pytest -x' held by sam@far-away (pid 1) and holder unknown"},
		{"directory in use", Wait{Reason: WaitSameDir, Holders: []Holding{kim, sam}, Slots: 4, Wants: 4, Conflict: sam.Info},
			"its directory on box, because another run is using ~/rr/sam: 'pytest -x' held by sam@far-away (pid 1)"},
		{"directory in use, the lock doesn't name it", Wait{Reason: WaitSameDir, Conflict: &noDir},
			"its directory on box, because another run is using it: sam@far-away (pid 1)"},
		{"directory comes back", Wait{Reason: WaitSameDir, Holders: []Holding{kim}, Slots: 4, Wants: 4},
			"its directory on box, because another run is using it or coming back to it"},
		{"another slots value", Wait{Reason: WaitSlotsValue, Holders: []Holding{sam, kim}, Slots: 4, Wants: 2},
			"box to be empty, because it's shared at slots: 4 and this run has slots: 2: 'pytest -x' held by sam@far-away (pid 1) and 'make' held by kim@far-away (pid 2)"},
		{"needs it whole", Wait{Reason: WaitExclusive, Holders: []Holding{sam}, Slots: 4, Wants: 1},
			"box to be empty, because this run needs all of it and others share its 4 slots: 'pytest -x' held by sam@far-away (pid 1)"},
		{"in line for a shared host", Wait{Reason: WaitInLine, Holders: []Holding{sam}, Slots: 4, Wants: 4},
			"its turn on box, because another run is ahead in line and the host is in use: 'pytest -x' held by sam@far-away (pid 1)"},
		{"in line for a free host", Wait{Reason: WaitInLine, Wants: 4},
			"its turn on box, because another run is ahead in line"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.wait.Describe("box"))
		})
	}
}
