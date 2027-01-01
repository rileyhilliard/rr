package integration

// Who gets on a host with slots, and who waits for whom.

import (
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Two worktrees have a slot each. A third waits for one, and gets the one that
// comes free.
func TestSlots_WorktreesRunAtTheSameTime(t *testing.T) {
	h := newSlotHost(t, "")
	laptop, desktop := h.machine(2), h.machine(2)
	runs := []*slotRun{laptop.startJob(h.worktree("a"), "a"), desktop.startJob(h.worktree("b"), "b")}
	h.waitStarted("a", "b")
	third := laptop.startJob(h.worktree("c"), "c")
	assert.Equal(t, "full", third.waitUntilWaiting())

	h.finish("b")
	h.waitStarted("c")
	h.finish("a", "c")
	for _, run := range append(runs, third) {
		run.requireSuccess()
	}
	jobs := h.requireSlotsKept()
	a, b, c := jobs["a"], jobs["b"], jobs["c"]
	assert.ElementsMatch(t, []int{0, 1}, []int{a.slot, b.slot})
	assert.Equal(t, []int{2, 2, 2}, []int{a.slots, b.slots, c.slots})
	assert.True(t, overlap(a, b), "a and b share the host")
	assert.True(t, overlap(a, c), "c doesn't wait for a")
	assert.Equal(t, b.slot, c.slot)
	h.requireHostFree()
}

// Runs that work in the same directory on the host take turns, though there's a
// free slot. A run from another directory takes it, past the one that waits.
func TestSlots_RunsOfOneDirectoryTakeTurns(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		project   string
		checkouts [2]string
	}{
		{"from one checkout", "", [2]string{"a", "a"}},
		{"from worktrees that aren't isolated", "sync: {worktree_isolation: false}\n", [2]string{"a", "b"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newSlotHost(t, tt.project)
			laptop, desktop := h.machine(2), h.machine(2)
			elsewhere := h.machineInDir(2, h.base+"/elsewhere")
			dirs := map[string]string{"a": h.worktree("a"), "b": h.worktree("b")}

			first := laptop.startJob(dirs[tt.checkouts[0]], "first")
			h.waitStarted("first")
			second := desktop.startJob(dirs[tt.checkouts[1]], "second")
			assert.Equal(t, "same_dir", second.waitUntilWaiting())
			other := elsewhere.startJob(h.repo, "other")
			h.waitStarted("other")
			h.letWaitersTry()

			h.finish("first")
			h.waitStarted("second")
			h.finish("second", "other")
			for _, run := range []*slotRun{first, second, other} {
				run.requireSuccess()
			}
			jobs := h.requireSlotsKept()
			assert.Equal(t, jobs["first"].dir, jobs["second"].dir)
			assert.Less(t, jobs["first"].ended, jobs["second"].started)
			assert.True(t, overlap(jobs["second"], jobs["other"]), "the two directories share the host")
			h.requireHostFree()
		})
	}
}

// A run that needs the host empty waits for everybody who shares it, and nobody
// who comes later gets in before it, whatever makes it need that.
func TestSlots_RunThatNeedsAnEmptyHostIsNotPassed(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name    string
		machine func(h *slotHost) *slotMachine
		flags   []string
		reason  string
		slots   int // RR_SLOTS of its command
	}{
		{"an exclusive one", func(h *slotHost) *slotMachine { return h.machine(3) }, []string{"--exclusive"}, "exclusive", 1},
		{"one with another slots value", func(h *slotHost) *slotMachine { return h.machine(5) }, nil, "slots_value", 5},
		{"one of an rr without slots", (*slotHost).oldMachine, nil, "", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newSlotHost(t, "")
			sharing := h.machine(3)
			needsAll := tt.machine(h)
			a := sharing.startJob(h.worktree("a"), "a")
			b := sharing.startJob(h.worktree("b"), "b")
			h.waitStarted("a", "b")
			alone := needsAll.startJob(h.worktree("alone"), "alone", tt.flags...)
			assert.Equal(t, tt.reason, alone.waitUntilWaiting())
			late := sharing.startJob(h.worktree("late"), "late")
			assert.Equal(t, "line", late.waitUntilWaiting(), "there's a free slot, but not for the last in line")

			h.finish("a")
			a.requireSuccess()
			h.letWaitersTry()
			h.finish("b")
			h.waitStarted("alone")
			h.letWaitersTry()
			h.finish("alone", "late")
			for _, run := range []*slotRun{b, alone, late} {
				run.requireSuccess()
			}
			jobs := h.requireSlotsKept()
			assert.Equal(t, tt.slots, jobs["alone"].slots)
			assert.Less(t, jobs["b"].ended, jobs["alone"].started)
			assert.Less(t, jobs["alone"].ended, jobs["late"].started)
			h.requireHostFree()
		})
	}
}

// A machine that's gone keeps its slot until its lock is stale. Whoever takes
// that over stops its command and nobody else's.
func TestSlots_StaleRunIsTakenOverAlone(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		vanish func(t *testing.T, run *slotRun)
		// back is what the run finds when its machine is there again.
		back func(t *testing.T, run *slotRun)
	}{
		{
			"rr was killed and its connection with it",
			func(_ *testing.T, run *slotRun) { run.kill() },
			func(*testing.T, *slotRun) {},
		},
		{
			"its machine sleeps and the command goes on",
			func(t *testing.T, run *slotRun) { require.NoError(t, run.cmd.Process.Signal(syscall.SIGSTOP)) },
			func(t *testing.T, run *slotRun) {
				require.NoError(t, run.cmd.Process.Signal(syscall.SIGCONT))
				assert.NotZero(t, run.wait())
				assert.True(t, run.lostItsLock(), "%s\n%s", run.stdout.String(), run.stderr.String())
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newSlotHost(t, "")
			laptop, desktop := h.machine(2), h.machine(2)
			gone := laptop.startJob(h.worktree("gone"), "gone")
			stays := desktop.startJob(h.worktree("stays"), "stays")
			h.waitStarted("gone", "stays")
			next := desktop.startJob(h.worktree("next"), "next")
			assert.Equal(t, "full", next.waitUntilWaiting())

			tt.vanish(t, gone)
			h.letWaitersTry()
			require.Nil(t, h.find("next"), "the desktop can't know yet that the laptop is gone")

			h.silence("app@gone")
			h.waitStarted("next")
			assert.False(t, h.alive("gone"), "its command still runs")
			assert.True(t, h.alive("stays"))
			tt.back(t, gone)

			h.finish("stays", "next")
			stays.requireSuccess()
			next.requireSuccess()
			jobs := h.requireSlotsKept()
			assert.Zero(t, jobs["gone"].ended, "it was stopped")
			assert.Equal(t, jobs["gone"].slot, jobs["next"].slot)
			h.requireHostFree()
		})
	}
}
