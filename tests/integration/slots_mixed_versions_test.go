package integration

// Machines with slots next to one that still has the last rr without them. That
// one knows two things only: who has rr.lock, and who is ahead in rr.queue.

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// Without slots in the config, the two versions take turns as they always did.
func TestSlots_OldAndNewRRTakeTurnsWithoutSlots(t *testing.T) {
	h := newSlotHost(t, "")
	updated, old := h.machine(0), h.oldMachine()
	a, b, c := h.worktree("a"), h.worktree("b"), h.worktree("c")

	first := old.startJob(a, "old-1")
	h.waitStarted("old-1")
	second := updated.startJob(b, "new")
	second.waitUntilWaiting()
	third := old.startJob(c, "old-2")
	third.waitUntilWaiting()
	h.letWaitersTry()

	h.finish("old-1", "new", "old-2")
	first.requireSuccess()
	second.requireSuccess()
	third.requireSuccess()
	jobs := h.requireSlotsKept()
	assert.Less(t, jobs["old-1"].ended, jobs["new"].started)
	assert.Less(t, jobs["new"].ended, jobs["old-2"].started)
	h.requireHostFree()
}

// New runs wait until an rr without slots is done, and then share the host.
func TestSlots_RunsShareAfterAnOldRR(t *testing.T) {
	h := newSlotHost(t, "")
	updated, old := h.machine(2), h.oldMachine()
	holds := old.startJob(h.worktree("old"), "old")
	h.waitStarted("old")
	a := updated.startJob(h.worktree("a"), "a")
	assert.Equal(t, "held", a.waitUntilWaiting())
	b := updated.startJob(h.worktree("b"), "b")
	assert.Equal(t, "held", b.waitUntilWaiting())
	h.letWaitersTry()

	h.finish("old")
	h.waitStarted("a", "b")
	h.finish("a", "b")
	for _, run := range []*slotRun{holds, a, b} {
		run.requireSuccess()
	}
	jobs := h.requireSlotsKept()
	assert.Less(t, jobs["old"].ended, min(jobs["a"].started, jobs["b"].started))
	assert.True(t, overlap(jobs["a"], jobs["b"]))
	h.requireHostFree()
}

// The line that could stop for good. A parallel run lets an old rr have the host
// and wants it back. A run in the directory around its own has to wait for that,
// and a second old rr waits for that one, since all it can see is who came
// first. The parallel run must not wait for the second old rr in turn.
func TestSlots_OldRRAndAReturningRunDontWaitForEachOther(t *testing.T) {
	h := newSlotHost(t, `tasks:
  one: {run: JOB parallel/one}
  two: {run: JOB parallel/two}
  both: {parallel: [one, two], max_parallel: 1}
`)
	returning := h.machine(3).start(h.worktree("a"), "both")
	h.waitStarted("parallel/one")
	old := h.oldMachine()
	firstOld := old.startJob(h.worktree("b"), "old-1")
	firstOld.waitUntilWaiting()
	around := h.machineInDir(3, h.base+"/src").start(h.repo, "exec", h.job("around"))
	around.waitUntilWaiting()
	secondOld := old.startJob(h.worktree("c"), "old-2")
	secondOld.waitUntilWaiting()

	h.finish("parallel/one")
	h.waitStarted("old-1")
	h.letWaitersTry()
	h.finish("old-1", "parallel/two", "around", "old-2")
	for _, run := range []*slotRun{firstOld, returning, around, secondOld} {
		run.requireSuccess()
	}
	jobs := h.requireSlotsKept()
	assert.Less(t, jobs["old-1"].ended, jobs["parallel/two"].started)
	assert.Less(t, jobs["parallel/two"].ended, jobs["around"].started)
	assert.Less(t, jobs["around"].ended, jobs["old-2"].started)
	h.requireHostFree()
}
