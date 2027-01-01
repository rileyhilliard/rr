//go:build !windows

package parallel

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// A subtask whose setup has to wait for the others on its host to end: who runs
// it, and what becomes of it when the host stops meanwhile.

// withSetup is a subtask with a setup of its own.
func (l slotLog) withSetup(name, body string) TaskInfo {
	return TaskInfo{Name: name, Setup: l.during("setup-"+name, "true"), Command: l.during(name, body)}
}

// untilSetupWaits is a command that lasts until the host has had time to get to
// the next subtask, and then notes "ready".
func (l slotLog) untilSetupWaits() string { return "sleep 0.3; " + l.file.note("ready") }

// sharedAndSingle is host a with 2 slots and host b with 1. a runs long and b
// runs short, which ends once a has come to what's next.
func sharedAndSingle(t *testing.T, log slotLog, untilLongEnds string) (f *lockFleet, long, short TaskInfo) {
	f = slotFleet(t, 2, "a", "b")
	f.giveSlots("b", 1)
	long = TaskInfo{Name: "long", AllowedHosts: []string{"a"}, Command: log.during("long", untilLongEnds)}
	short = TaskInfo{Name: "short", AllowedHosts: []string{"b"}, Command: log.during("short", log.wrote("start:long")+"; "+log.untilSetupWaits())}
	return f, long, short
}

// api could run on either host. a would have to finish long first, so b runs it.
func TestLanesSetup_IdleHostTakesTheSubtaskThatWaits(t *testing.T) {
	log := newSlotLog(t)
	f, long, short := sharedAndSingle(t, log, log.wrote("end:api"))
	result := f.run(t.Context(), Config{}, []string{"a", "b"}, long, short, log.withSetup("api", "true"))
	assert.Equal(t, []string{"api@b", "long@a", "short@b"}, ranOn(result))
}

// Once another host has api, a has nothing to set up, so lint runs there beside
// long.
func TestLanesSetup_HostGoesOnWhenAnotherTookTheSubtask(t *testing.T) {
	log := newSlotLog(t)
	f, long, short := sharedAndSingle(t, log, log.wrote("end:lint"))
	result := f.run(t.Context(), Config{}, []string{"a", "b"}, long, short,
		log.withSetup("api", log.wrote("end:lint")), TaskInfo{Name: "lint", Command: log.during("lint", "true")})
	assert.Equal(t, []string{"api@b", "lint@a", "long@a", "short@b"}, ranOn(result))
}

// Subtasks without a setup don't keep the one that waits from its turn.
func TestLanesSetup_NothingOvertakesTheSubtaskThatWaits(t *testing.T) {
	f, log := slotFleet(t, 2, "a"), newSlotLog(t)
	result := f.run(t.Context(), Config{}, []string{"a"},
		TaskInfo{Name: "web", Command: log.during("web", "sleep 0.3")},
		log.withSetup("api", "true"),
		TaskInfo{Name: "lint", Command: log.during("lint", "true")})

	require.Equal(t, 3, result.Passed)
	assert.Equal(t, []string{"start:web", "end:web", "start:setup-api", "end:setup-api"}, log.check().entries[:4])
}

// What stops a host while web runs and api waits for its setup. Each of them gets
// one result.

func TestLanesSetup_StopLeavesTheWaitingSubtaskUnstarted(t *testing.T) {
	f, log := slotFleet(t, 2, "a"), newSlotLog(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.when(log.hasWritten("ready"), cancel)
	result := f.run(ctx, Config{}, []string{"a"},
		TaskInfo{Name: "web", Command: log.untilSetupWaits() + "; exec sleep 60"},
		log.withSetup("api", "true"))

	require.Equal(t, []string{"api@none!", "web@a!"}, ranOn(result))
	assert.True(t, result.Stopped)
	for name, ran := range map[string]bool{"web": true, "api": false} {
		r := resultFor(t, result, name)
		assert.Equal(t, ran, r.Ran, name)
		assert.True(t, errors.IsCode(r.Error, errors.ErrInterrupted), "%s: %v", name, r.Error)
	}
	assert.Equal(t, []string{"ready"}, log.file.words(t), "the setup didn't run")
	assert.Empty(t, f.handed)
	assert.False(t, f.isLocked("a"))
}

func TestLanesSetup_ExclusiveRunGoesBeforeTheWaitingSubtask(t *testing.T) {
	f, log := slotFleet(t, 2, "a"), newSlotLog(t)
	f.startsWhenFull(log, 1, func() {
		f.queueUpWith("a", t.TempDir(), func(*lock.Lock) {
			log.note("start", "other", 0, 1)
			log.note("end", "other", 0, 1)
		}, lock.WithExclusive(true))
	})
	result := f.run(t.Context(), Config{}, []string{"a"},
		TaskInfo{Name: "web", Command: log.during("web", f.untilQueued("a")+"; sleep 0.3")},
		log.withSetup("api", "true"))

	assert.Equal(t, []string{"api@a", "web@a"}, ranOn(result))
	assert.Equal(t, []string{"start:web", "end:web", "start:other", "end:other",
		"start:setup-api", "end:setup-api", "start:api", "end:api"}, log.check().entries)
	assert.Equal(t, []string{"a"}, f.yields)
	assert.False(t, f.isLocked("a"))
}

// lint is there so that a doesn't leave api to b, which has nothing to do.
func TestLanesSetup_LostHostLeavesTheWaitingSubtaskToAnother(t *testing.T) {
	f, log := slotFleet(t, 2, "a"), newSlotLog(t)
	f.roots["b"], f.hosts["b"] = t.TempDir(), host.NewLocalHostConnection("b", f.hosts["a"]).Host
	f.giveSlots("b", 1)
	client := &takenOverClient{started: make(chan struct{}, 3), refuse: make(chan struct{})}
	f.wrap["a"] = func(inner sshutil.SSHClient) sshutil.SSHClient {
		client.SSHClient = inner
		return client
	}
	f.dialing["b"] = func() { f.until("a leaves", f.requeued("a")) }
	f.when(func() bool { return len(client.started) == 1 }, func() {
		time.Sleep(300 * time.Millisecond) // a gets to api
		close(client.refuse)
	})
	result := f.run(t.Context(), Config{}, []string{"a", "b"},
		TaskInfo{Name: "web", Command: log.during("web", "true")},
		log.withSetup("api", "true"),
		TaskInfo{Name: "lint", Command: log.during("lint", "true")})

	assert.Equal(t, []string{"api@b", "lint@b", "web@b"}, ranOn(result))
	assert.Len(t, client.started, 1, "a started nothing beside web")
	assert.Equal(t, []string{"a:web"}, f.handed, "a is reported once")
	assert.Equal(t, map[string]RequeueReason{"a": LockLost}, f.reasons)
	assert.Equal(t, 1, log.check().most)
}
