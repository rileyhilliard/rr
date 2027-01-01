package parallel

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/rileyhilliard/rr/internal/lock"
)

func TestLockWaitAndYieldLines(t *testing.T) {
	sam := lock.Holding{Info: &lock.LockInfo{User: "sam", Hostname: "far-away", PID: 1, Command: "pytest", Dir: "~/rr/app"}, Slots: []int{0}}
	kim := lock.Holding{Info: &lock.LockInfo{User: "kim", Hostname: "far-away", PID: 2, Command: "make"}, Slots: []int{1}}
	const pytest = "'pytest' held by sam@far-away (pid 1)"
	const full = "a free slot on box, which has all 2 in use: " + pytest + " and 'make' held by kim@far-away (pid 2)"
	const sameDir = "its directory on box, because another run is using ~/rr/app: " + pytest
	tests := []struct {
		name         string
		wait         lock.Wait
		whySharedDir string
		waiting      string
		yielding     string
	}{
		{"one run has the host", lock.Wait{Reason: lock.WaitHeld, Holders: []lock.Holding{sam}, Slots: 1}, "Because",
			"box is locked, waiting: " + pytest, "box goes to a waiting run first: " + pytest},
		{"nobody knows who has it", lock.Wait{Reason: lock.WaitHeld, Slots: 1}, "",
			"box is locked, waiting: holder unknown", "box goes to a waiting run first"},
		{"full", lock.Wait{Reason: lock.WaitFull, Holders: []lock.Holding{sam, kim}, Slots: 2, Wants: 2}, "Because",
			"Waiting for " + full, "box goes to a waiting run first. This one waits for " + full},
		{"its directory is in use", lock.Wait{Reason: lock.WaitSameDir, Slots: 2, Wants: 2, Conflict: sam.Info}, "",
			"Waiting for " + sameDir, "box goes to a waiting run first. This one waits for " + sameDir},
		{"its directory is shared by config", lock.Wait{Reason: lock.WaitSameDir, Slots: 2, Wants: 2, Conflict: sam.Info}, "Because",
			"Waiting for " + sameDir + ". Because", "box goes to a waiting run first. This one waits for " + sameDir},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.waiting, lockWaitLine("box", tt.wait, tt.whySharedDir))
			assert.Equal(t, tt.yielding, yieldLine("box", tt.wait))
		})
	}
}
