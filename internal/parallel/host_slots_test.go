package parallel

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	rrexec "github.com/rileyhilliard/rr/internal/exec"
)

// giveSlots sets how many slots a host has.
func (f *lockFleet) giveSlots(name string, slots int) {
	h := f.hosts[name]
	h.Slots = &slots
	f.hosts[name] = h
}

// On a host with slots, exclusive subtasks need another lock than the rest. The
// host changes over once, and that costs no second sync.
func TestHostSlots_ExclusiveSubtasksGetTheirOwnLock(t *testing.T) {
	tests := []struct {
		name  string
		slots int
		order []string
	}{
		{"4 slots", 4, []string{"bench-1", "bench-2", "lint", "test"}},
		{"1 slot", 1, []string{"bench-1", "lint", "bench-2", "test"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newLockFleet(t, time.Hour, "a")
			f.giveSlots("a", tt.slots)
			j := newJournal(t)
			var counter syncCounter
			result := f.run(context.Background(), Config{SyncOptions: counter.options, MaxParallel: 1}, []string{"a"},
				TaskInfo{Name: "bench-1", Command: j.note("bench-1"), Exclusive: true},
				TaskInfo{Name: "lint", Command: j.note("lint")},
				TaskInfo{Name: "bench-2", Command: j.note("bench-2"), Exclusive: true},
				TaskInfo{Name: "test", Command: j.note("test")})

			assert.Equal(t, 4, result.Passed)
			assert.Equal(t, tt.order, j.words(t))
			assert.Equal(t, map[string]int{"a": 1}, counter.syncs)
			assert.False(t, f.isLocked("a"))
		})
	}
}

// b waits to share its host until a has run the only subtask for that. Then it
// waits for the whole host, for the exclusive one.
func TestHostSlots_WaitsForTheLockItStillNeeds(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a", "b")
	f.giveSlots("b", 4)
	held := f.hold("b")
	f.dialing["a"] = func() { f.until("b waits for its lock", f.waiting("b")) }
	f.when(func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return strings.Join(f.waits, " ") == "b b"
	}, func() { assert.NoError(t, held.Release()) })
	result := f.run(context.Background(), Config{}, []string{"a", "b"},
		TaskInfo{Name: "test", Command: "true", AllowedHosts: []string{"a", "b"}},
		TaskInfo{Name: "bench", Command: "true", AllowedHosts: []string{"b"}, Exclusive: true})
	assert.Equal(t, []string{"bench@b", "test@a"}, ranOn(result))
}

// Each subtask's files are pulled before the next one that writes them starts.
func TestHostSlots_SubtasksWithTheSamePullAllRun(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a")
	f.giveSlots("a", 4)
	j := newJournal(t)
	var tasks []TaskInfo
	for _, name := range []string{"one", "two", "three"} {
		task := pulling(name, "report.xml")
		task.Command = j.note(name)
		tasks = append(tasks, task)
	}
	result := f.run(context.Background(), Config{AfterTask: func(_ context.Context, task TaskInfo, _ TaskResult) {
		appendTo(t, j, "pull-"+task.Name)
	}}, []string{"a"}, tasks...)
	assert.Equal(t, 3, result.Passed)
	assert.Equal(t, []string{"one", "pull-one", "two", "pull-two", "three", "pull-three"}, j.words(t))
}

// RR_SLOT and RR_SLOTS are set before anything a subtask runs, and nothing in
// the config can change them.
func TestHostSlots_CommandsSeeTheirSlot(t *testing.T) {
	const show = `echo "$SEEN_BY_SETUP_COMMAND $RR_SLOT/$RR_SLOTS"`
	setupCommand := []string{`export SEEN_BY_SETUP_COMMAND=$RR_SLOT/$RR_SLOTS`}
	wrong := map[string]string{rrexec.SlotVar: "9", rrexec.SlotsVar: "9"}

	check := func(t *testing.T, result *Result, setups journal) {
		t.Helper()
		one := resultFor(t, result, "one")
		require.True(t, one.Success(), "%v", one.Error)
		assert.Equal(t, "0/1 0/1", strings.TrimSpace(string(one.Output)))
		assert.Equal(t, rrexec.Slot{Index: 0, Count: 1}, one.Slot)
		assert.Equal(t, show, one.Command, "what's shown is the command as configured")
		assert.Equal(t, []string{"0/1"}, setups.words(t))
	}

	t.Run("on a host", func(t *testing.T) {
		f := newLockFleet(t, time.Hour, "a")
		h := f.hosts["a"]
		h.Env, h.SetupCommands = wrong, setupCommand
		f.hosts["a"] = h
		setups := newJournal(t)
		result := f.run(context.Background(), Config{Setup: setups.note("$RR_SLOT/$RR_SLOTS")}, []string{"a"},
			TaskInfo{Name: "one", Command: show, Env: wrong})
		check(t, result, setups)
	})

	t.Run("on this machine without a lock", func(t *testing.T) {
		setups := newJournal(t)
		resolved := &config.ResolvedConfig{Project: &config.Config{Defaults: config.ProjectDefaults{Setup: setupCommand, Env: wrong}}}
		result, err := NewOrchestrator([]TaskInfo{{Name: "one", Command: show, Env: wrong}}, nil, nil, resolved,
			Config{OutputMode: OutputNone, Setup: setups.note("$RR_SLOT/$RR_SLOTS")}).Run(t.Context())
		require.NoError(t, err)
		check(t, result, setups)
	})
}

// A setup runs once for all subtasks of a host, so it sees every slot there is,
// also when the first one is exclusive and sees only its own.
func TestHostSlots_SetupSeesEverySlotOfTheHost(t *testing.T) {
	tests := []struct {
		name            string
		locked          bool
		setup           string
		solo, sharesToo string
	}{
		{"with the lock", true, "0/3", "0/1", "0/3"},
		{"without it nobody has slots", false, "0/1", "0/1", "0/1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newLockFleet(t, time.Hour, "a")
			f.giveSlots("a", 3)
			f.lockCfg.Enabled = tt.locked
			setups, commands := newJournal(t), newJournal(t)
			const slot = "$RR_SLOT/$RR_SLOTS"
			result := f.run(t.Context(), Config{Setup: setups.note(slot), MaxParallel: 1}, []string{"a"},
				TaskInfo{Name: "solo", Command: commands.note(slot), Exclusive: true},
				TaskInfo{Name: "normal", Command: commands.note(slot)})

			require.Equal(t, 2, result.Passed)
			assert.Equal(t, []string{tt.setup}, setups.words(t))
			assert.Equal(t, []string{tt.solo, tt.sharesToo}, commands.words(t))
		})
	}
}

// What watches one wait for the lock can outlast it, and the worker goes on to
// the next one meanwhile. It has to watch for the lock it was started for. The
// race detector sees it when it doesn't.
func TestHostWorker_NextWaitWhileAnEarlierWatcherLingers(t *testing.T) {
	o := &Orchestrator{schedule: newSchedule([]TaskInfo{{Name: "test"}, {Name: "bench", Index: 1, Exclusive: true}}, []string{"a"}, 0, map[string]int{"a": 4}, "")}
	w := &hostWorker{orchestrator: o, hostName: "a"}
	for range 200 {
		for _, next := range []hold{holdShared, holdWhole} {
			w.hold = next
			require.NoError(t, w.waitWhileNeeded(t.Context(), func(context.Context) error { return nil }))
		}
	}
}
