package integration

// The commands around a shared host: what rr ps and rr unlock do there, what a
// sync cleans up, and a sharded run that fills the slots by itself.

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// slotPsHost is what these tests read of a host in rr ps.
type slotPsHost struct {
	Status  string `json:"status"`
	Holders []struct {
		Dir         string `json:"dir"`
		SameMachine bool   `json:"same_machine"`
		Slots       []int  `json:"held_slots"`
	} `json:"holders"`
	Slots     int `json:"slots"`
	FreeSlots int `json:"free_slots"`
	Waiting   []struct {
		Dir       string `json:"dir"`
		Exclusive bool   `json:"exclusive"`
	} `json:"waiting"`
}

// ps asks with rr ps from dir.
func (m *slotMachine) ps(dir string) slotPsHost {
	m.host.Helper()
	run := m.start(dir, "ps")
	run.requireSuccess()
	var report struct {
		Data struct {
			Hosts []slotPsHost `json:"hosts"`
		} `json:"data"`
	}
	require.NoError(m.host, json.Unmarshal([]byte(run.stdout.String()), &report), run.stdout.String())
	require.Len(m.host, report.Data.Hosts, 1)
	return report.Data.Hosts[0]
}

// rr ps shows every run with its slot, and rr unlock --slot ends one of them.
func TestSlots_PsAndUnlockOfOneSlot(t *testing.T) {
	h := newSlotHost(t, "")
	laptop, desktop := h.machine(3), h.machine(3)
	stays := laptop.startJob(h.worktree("stays"), "stays")
	h.waitStarted("stays")
	released := desktop.startJob(h.worktree("released"), "released")
	slot := h.waitStarted("released")[0].slot
	onlooker := h.worktree("onlooker")

	shared := laptop.ps(onlooker)
	assert.Equal(t, "busy", shared.Status)
	assert.Equal(t, []int{3, 1}, []int{shared.Slots, shared.FreeSlots})
	require.Len(t, shared.Holders, 2)
	assert.Equal(t, h.base+"/src/app@stays", shared.Holders[0].Dir, "the longest-running one first")
	assert.Equal(t, []int{h.find("stays").slot}, shared.Holders[0].Slots)
	assert.Equal(t, []int{slot}, shared.Holders[1].Slots)
	assert.Equal(t, []bool{true, false}, []bool{shared.Holders[0].SameMachine, shared.Holders[1].SameMachine})

	exclusive := laptop.startJob(h.worktree("exclusive"), "exclusive", "--exclusive")
	exclusive.waitUntilWaiting()
	contended := laptop.ps(onlooker)
	assert.Zero(t, contended.FreeSlots, "the exclusive run goes first")
	require.Len(t, contended.Waiting, 1)
	assert.True(t, contended.Waiting[0].Exclusive)

	unlock := laptop.start(onlooker, "unlock", "--slot", fmt.Sprint(slot))
	unlock.requireSuccess()
	h.finish("released") // unlocking doesn't stop it
	released.wait()
	assert.True(t, released.lostItsLock(), "%s\n%s", released.stdout.String(), released.stderr.String())
	left := laptop.ps(onlooker)
	require.Len(t, left.Holders, 1)
	assert.Equal(t, h.base+"/src/app@stays", left.Holders[0].Dir)

	h.finish("stays")
	stays.requireSuccess()
	h.waitStarted("exclusive")
	h.finish("exclusive")
	exclusive.requireSuccess()
	h.requireSlotsKept()
	h.requireHostFree()
}

// Every sync removes the directory of a worktree that's gone, but not while a run
// still works in it.
func TestSlots_SyncLeavesADirectoryInUse(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		args []string
	}{
		{"rr sync", []string{"sync"}},
		{"the sync of a run", []string{"run", "true"}},
		{"the sync of a parallel run", []string{"both"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newSlotHost(t, "tasks:\n  one: {run: 'true'}\n  two: {run: 'true'}\n  both: {parallel: [one, two]}\n")
			laptop := h.machine(2)
			inUse := laptop.startJob(h.worktree("a"), "a")
			h.waitStarted("a")
			h.git("worktree", "remove", "--force", "a")
			remoteDirs := func() string { return h.exec("ls %s/src", h.base) }

			laptop.start(h.repo, tt.args...).requireSuccess()
			assert.Equal(t, "app\napp@a\n", remoteDirs())

			h.finish("a")
			inUse.requireSuccess()
			laptop.start(h.repo, tt.args...).requireSuccess()
			assert.Equal(t, "app\n", remoteDirs(), "nobody needs it any more")
			h.requireHostFree()
		})
	}
}

// shardLanes is how many subtasks of one run a host gets at once, whatever slots
// it has. They share one SSH connection, and sshd allows ten sessions on it.
const shardLanes = 5

// startShards starts a run of 12 shards on a host with 8 slots, and returns once
// as many of them run as may.
func startShards(h *slotHost) *slotRun {
	h.Helper()
	suite := h.machine(8).start(h.repo, "suite")
	h.eventually(func() bool {
		running := 0
		for _, job := range h.jobs() {
			if job.ended == 0 {
				running++
			}
		}
		return running >= shardLanes
	}, "the shards don't fill the slots")
	return suite
}

const shardedSuite = "tasks:\n  suite:\n    run: JOB shard/{shard}\n    shards: 12\n"

// A sharded run uses the free slots, up to the number of commands that one SSH
// connection has room for. The rest is for other runs.
func TestSlots_ShardsStayWithinTheSessionLimit(t *testing.T) {
	h := newSlotHost(t, shardedSuite)
	suite := startShards(h)
	other := h.machine(8).startJob(h.worktree("other"), "other")
	h.waitStarted("other")
	h.finish("other")
	other.requireSuccess()
	for shard := 1; shard <= 12; shard++ {
		h.finish(fmt.Sprintf("shard/%d", shard))
	}
	suite.requireSuccess()

	jobs := h.requireSlotsKept()
	assert.Len(t, jobs, 13)
	delete(jobs, "other")
	shards := slices.Collect(maps.Values(jobs))
	assert.Equal(t, shardLanes, mostAtOnce(shards))
	for _, shard := range shards {
		assert.Equal(t, 8, shard.slots)
	}
	h.requireHostFree()
}

// Ctrl+C has to stop all of them, and stopping a command takes one more session
// on the connection they fill.
func TestSlots_InterruptStopsEveryShard(t *testing.T) {
	h := newSlotHost(t, shardedSuite)
	suite := startShards(h)
	require.NoError(t, suite.cmd.Process.Signal(syscall.SIGINT))
	assert.Equal(t, 130, suite.wait(), suite.stderr.String())

	jobs := h.jobs()
	assert.Len(t, jobs, shardLanes, "no shard starts after that")
	for _, job := range jobs {
		assert.Zero(t, job.ended, "%s got to its end", job.name)
		assert.False(t, h.alive(job.name), "%s still runs", job.name)
	}
	h.requireHostFree()
}
