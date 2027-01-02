package cli

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
)

// phaseEvents parses the JSON lines in events and returns those matching
// phase and status.
func phaseEvents(t *testing.T, events, phase, status string) []PhaseEvent {
	t.Helper()
	var found []PhaseEvent
	for _, line := range strings.Split(events, "\n") {
		var ev PhaseEvent
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		if ev.Type == "phase" && ev.Phase == phase && ev.Status == status {
			found = append(found, ev)
		}
	}
	return found
}

// A run that finds its single host locked says so while it waits: one
// lock/waiting event naming the holder, in the same details shape the
// load-balanced connect/waiting event uses.
func TestRun_LockWaitReportsHolder(t *testing.T) {
	projectDir, lockCfg := writeMachineLockConfigs(t, "[dev]")
	t.Chdir(projectDir)
	defer lock.SetRetryIntervalForTesting(20 * time.Millisecond)()
	holdMachineLock(t, lockCfg)

	_, events, err := runQuietly(t, RunOptions{Command: "true"})
	require.Error(t, err, events)
	assert.True(t, errors.IsCode(err, errors.ErrLock), "got %v", err)

	waiting := phaseEvents(t, events, "lock", "waiting")
	require.Len(t, waiting, 1, events)
	ev := waiting[0]
	assert.Equal(t, "dev", ev.Host)
	assert.Equal(t, 0.3, ev.Details["wait_timeout_s"])
	assert.Contains(t, ev.Details["message"], "rr test (other run)")

	holders, ok := ev.Details["holders"].([]interface{})
	require.True(t, ok, "holders is a list: %v", ev.Details)
	require.Len(t, holders, 1)
	holder := holders[0].(map[string]interface{})
	assert.Equal(t, "dev", holder["host"])
	assert.Equal(t, "rr test (other run)", holder["command"])
	assert.Equal(t, true, holder["same_machine"])
	assert.Equal(t, float64(os.Getpid()), holder["pid"])
}

// The host is free, but another run is ahead in line, as it is right after a run
// let others go first. Where hosts have no slots the event is the one it always
// was: someone has the host, and it's not known who.
func TestRun_LockWaitBehindAnotherRun(t *testing.T) {
	projectDir, lockCfg := writeMachineLockConfigs(t, "[dev]")
	t.Chdir(projectDir)
	defer lock.SetRetryIntervalForTesting(20 * time.Millisecond)()
	queue := filepath.Join(lockCfg.Dir, "rr.queue")
	require.NoError(t, os.MkdirAll(queue, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(queue, "1000000001-7-aaaaaaaa-w045ad805"), nil, 0o644))

	_, events, err := runQuietly(t, RunOptions{Command: "true"})
	assert.True(t, errors.IsCode(err, errors.ErrLock), "got %v", err)
	waiting := phaseEvents(t, events, "lock", "waiting")
	require.Len(t, waiting, 1, events)
	assert.Equal(t, map[string]any{
		"message":        "Waiting up to 300ms for the lock on dev: holder unknown",
		"wait_timeout_s": 0.3,
		"holders":        []any{map[string]any{"host": "dev"}},
	}, waiting[0].Details)
}

// waitingOn is a run that has the host someone waits for, on another machine.
func waitingOn(command, user string, slots ...int) lock.Holding {
	info := &lock.LockInfo{User: user, Hostname: "far-away", PID: 7, Command: command, Dir: "~/rr/" + user, MachineToken: "another"}
	return lock.Holding{Info: info, Slots: slots}
}

// The details of a waiting event, by what the run waits for. The ones of a host
// without slots are what they were before there were any.
func TestLockWaitNotice_EventDetails(t *testing.T) {
	sam := map[string]any{"host": "box", "user": "sam", "pid": 7.0, "command": "pytest", "same_machine": false}
	with := func(holder map[string]any, slots ...any) map[string]any {
		holder = maps.Clone(holder)
		holder["held_slots"] = slots
		return holder
	}
	kim := map[string]any{"host": "box", "user": "kim", "pid": 7.0, "command": "make", "same_machine": false}
	runs := []lock.Holding{waitingOn("pytest", "sam", 0, 2), waitingOn("make", "kim", 1)}
	bench := lock.QueuedRun{User: "lee", Hostname: "far-away", PID: 9, Command: "make bench", RealDir: "/rr/lee"}
	const pytest, both = "'pytest' held by sam@far-away (pid 7)", "'pytest' held by sam@far-away (pid 7) and 'make' held by kim@far-away (pid 7)"
	tests := []struct {
		name string
		wait lock.Wait
		want map[string]any
	}{
		{"one run has it, no slots", lock.Wait{Reason: lock.WaitHeld, Holders: []lock.Holding{waitingOn("pytest", "sam")}, Slots: 1, Wants: 1}, map[string]any{
			"message": "Waiting up to 5m0s for the lock on box: " + pytest, "holders": []any{sam},
		}},
		{"nobody knows who has it, no slots", lock.Wait{Reason: lock.WaitHeld, Slots: 1, Wants: 1}, map[string]any{
			"message": "Waiting up to 5m0s for the lock on box: holder unknown", "holders": []any{map[string]any{"host": "box"}},
		}},
		{"an exclusive run has it", lock.Wait{Reason: lock.WaitHeld, Holders: []lock.Holding{waitingOn("pytest", "sam")}, Slots: 1, Wants: 3}, map[string]any{
			"message": "Waiting up to 5m0s for the lock on box: " + pytest, "holders": []any{with(sam, 0.0)}, "reason": "held", "slots": 1.0,
		}},
		{"full", lock.Wait{Reason: lock.WaitFull, Holders: runs, Slots: 3, Wants: 3}, map[string]any{
			"message": "Waiting up to 5m0s for a free slot on box, which has all 3 in use: " + both,
			"holders": []any{with(sam, 0.0, 2.0), with(kim, 1.0)}, "reason": "full", "slots": 3.0,
		}},
		{"its directory is in use", lock.Wait{Reason: lock.WaitSameDir, Holders: runs, Slots: 4, Wants: 4, Conflict: runs[1].Info}, map[string]any{
			"message": "Waiting up to 5m0s for its directory on box, because another run is using ~/rr/kim: 'make' held by kim@far-away (pid 7). Worktrees share it",
			"holders": []any{with(sam, 0.0, 2.0), with(kim, 1.0)}, "reason": "same_dir", "slots": 4.0,
		}},
		{"another slots value", lock.Wait{Reason: lock.WaitSlotsValue, Holders: runs, Slots: 3, Wants: 2}, map[string]any{
			"message": "Waiting up to 5m0s for box to be empty, because it's shared at slots: 3 and this run has slots: 2: " + both,
			"holders": []any{with(sam, 0.0, 2.0), with(kim, 1.0)}, "reason": "slots_value", "slots": 3.0,
		}},
		{"it needs the whole host", lock.Wait{Reason: lock.WaitExclusive, Holders: runs[1:], Slots: 3, Wants: 1}, map[string]any{
			"message": "Waiting up to 5m0s for box to be empty, because this run needs all of it and others share its 3 slots: 'make' held by kim@far-away (pid 7)",
			"holders": []any{with(kim, 1.0)}, "reason": "exclusive", "slots": 3.0,
		}},
		{"a run on a shared host can't be read", lock.Wait{Reason: lock.WaitFull, Holders: []lock.Holding{{Slots: []int{0, 1}}}, Slots: 2, Wants: 2}, map[string]any{
			"message": "Waiting up to 5m0s for a free slot on box, which has all 2 in use: holder unknown",
			"holders": []any{map[string]any{"host": "box", "held_slots": []any{0.0, 1.0}}}, "reason": "full", "slots": 2.0,
		}},
		{"in line for a free host", lock.Wait{Reason: lock.WaitInLine, Wants: 3, HostSlots: 3, Ahead: []lock.QueuedRun{bench}}, map[string]any{
			"message": "Waiting up to 5m0s for its turn on box, because 'make bench' by lee@far-away (pid 9) is ahead in line and needs the host to itself",
			"holders": []any{}, "reason": "line", "slots": 3.0,
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withStructuredOutput(t)
			notice := lockWaitNotice{host: "box", wait: tt.wait, timeout: 5 * time.Minute, whySharedDir: "Worktrees share it"}
			waiting := phaseEvents(t, captureStderr(t, notice.emit), "lock", "waiting")
			require.Len(t, waiting, 1)
			assert.Equal(t, "box", waiting[0].Host)
			for _, holder := range waiting[0].Details["holders"].([]any) {
				delete(holder.(map[string]any), "age_s") // it goes on counting
			}
			tt.want["wait_timeout_s"] = 300.0
			assert.Equal(t, tt.want, waiting[0].Details)
		})
	}
}

// Only the project and the host's config say why two checkouts use one
// directory.
func TestNewLockWaitNotice_ExplainsASharedDirectory(t *testing.T) {
	isolated := false
	ctx := &WorkflowContext{
		Conn:     &host.Connection{Name: "box", Host: config.Host{Dir: "~/rr/${PROJECT}"}},
		Resolved: &config.ResolvedConfig{Project: &config.Config{Sync: config.SyncConfig{WorktreeIsolation: &isolated}}},
	}
	inUse := lock.Wait{Reason: lock.WaitSameDir, Slots: 4, Wants: 4, Conflict: waitingOn("make", "kim").Info}
	assert.Equal(t, "Waiting up to 1m0s for its directory on box, because another run is using ~/rr/kim: 'make' held by kim@far-away (pid 7). "+
		"Worktrees share that directory because sync.worktree_isolation is false", newLockWaitNotice(ctx, inUse, time.Minute).message())

	ctx.Resolved.Project.Sync.WorktreeIsolation = nil
	assert.Equal(t, "Waiting up to 1m0s for its directory on box, because another run is using ~/rr/kim: 'make' held by kim@far-away (pid 7)",
		newLockWaitNotice(ctx, inUse, time.Minute).message())
}

// A run that lets others have a shared host names all of them.
func TestLockYieldedEvent_SharedHost(t *testing.T) {
	withStructuredOutput(t)
	wait := lock.Wait{Reason: lock.WaitFull, Holders: []lock.Holding{waitingOn("pytest", "sam", 0), waitingOn("make", "kim", 1)}, Slots: 2, Wants: 2}
	yielded := phaseEvents(t, captureStderr(t, func() { lockYieldedEvent("box", wait) }), "lock", "yielded")
	require.Len(t, yielded, 1)
	assert.Equal(t, "full", yielded[0].Details["reason"])
	assert.Equal(t, 2.0, yielded[0].Details["slots"])
	assert.Len(t, yielded[0].Details["holders"], 2)
}

// The run that goes next takes the host some time after this one let go of it, so
// the event names it from its place in line.
func TestLockYieldedEvent_NextRunHasNotTakenTheHost(t *testing.T) {
	bench := lock.QueuedRun{User: "lee", Hostname: "far-away", PID: 9, Command: "make bench", RealDir: "/rr/lee", Since: time.Now().Add(-time.Minute)}
	lint := lock.QueuedRun{User: "kim", Hostname: "far-away", PID: 8, Command: "make lint", RealDir: "/rr/kim", Slots: 3}
	tests := []struct {
		name string
		wait lock.Wait
		want []string // the holders' commands
	}{
		{"nobody has the host", lock.Wait{Reason: lock.WaitInLine, Wants: 3, HostSlots: 3, Ahead: []lock.QueuedRun{bench, lint}}, []string{"make bench"}},
		{"others still share it", lock.Wait{Reason: lock.WaitInLine, Holders: []lock.Holding{waitingOn("pytest", "sam", 1)}, Slots: 3, Wants: 3, HostSlots: 3,
			Ahead: []lock.QueuedRun{bench, lint}}, []string{"pytest", "make bench"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withStructuredOutput(t)
			yielded := phaseEvents(t, captureStderr(t, func() { lockYieldedEvent("box", tt.wait) }), "lock", "yielded")
			require.Len(t, yielded, 1)
			assert.Equal(t, "line", yielded[0].Details["reason"])
			assert.Equal(t, 3.0, yielded[0].Details["slots"])

			holders := yielded[0].Details["holders"].([]any)
			var commands []string
			for _, h := range holders {
				commands = append(commands, h.(map[string]any)["command"].(string))
			}
			require.Equal(t, tt.want, commands)
			next := holders[len(holders)-1].(map[string]any)
			assert.InDelta(t, 60, next["age_s"], 5, "since it joined the line")
			delete(next, "age_s")
			assert.Equal(t, map[string]any{"host": "box", "user": "lee", "pid": 9.0, "command": "make bench", "same_machine": false}, next)
		})
	}
}

// recordJobProbe returns a command that waits for job_pgid to appear in the
// lock's info file, then copies the file and its own process group into dir.
// It matches the field with its value: the file also records this command, so
// a bare job_pgid would match before rr has written the field. If the field
// never appears, the probe fails rather than copying a file without it.
func recordJobProbe(lockDir, dir string) string {
	info := filepath.Join(lockDir, "info.json")
	recorded := `grep -Eq '"job_pgid":[0-9]+' '` + info + `'`
	return `for i in $(seq 100); do ` + recorded + ` && break; sleep 0.1; done; ` +
		recorded + ` || { echo "rr never recorded the job"; exit 1; }; ` +
		`cp '` + info + `' '` + filepath.Join(dir, "info.out") + `'; ` +
		`ps -o pgid= -p $$ > '` + filepath.Join(dir, "pgid.out") + `'`
}

// assertJobRecorded checks that the lock info the probe saw names the
// probe's own process group.
func assertJobRecorded(t *testing.T, dir string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "info.out"))
	require.NoError(t, err)
	info, err := lock.ParseLockInfo(data)
	require.NoError(t, err)
	pgidOut, err := os.ReadFile(filepath.Join(dir, "pgid.out"))
	require.NoError(t, err)
	pgid, err := strconv.Atoi(strings.TrimSpace(string(pgidOut)))
	require.NoError(t, err)
	assert.Equal(t, pgid, info.JobPGID, "the lock names the running job's process group")
	assert.Equal(t, os.Getpid(), info.PID, "and still names rr as the holder")
}

// A run on a local host records its job's process group in the lock, so a
// SIGKILLed rr doesn't free the lock while the job runs on.
func TestRun_LocalHostRecordsJobInLock(t *testing.T) {
	projectDir, lockDir := writeLocalHostConfigs(t)
	t.Chdir(projectDir)

	code, events, err := runQuietly(t, RunOptions{Command: recordJobProbe(lockDir, projectDir)})
	require.NoError(t, err, events)
	require.Equal(t, 0, code, events)
	assertJobRecorded(t, projectDir)
}

// A parallel task on a local host records each subtask's process group too.
func TestRunParallelTask_LocalHostRecordsJobInLock(t *testing.T) {
	projectDir, lockDir := writeLocalHostConfigs(t)
	t.Chdir(projectDir)
	project := `version: 1
hosts: [dev]
lock:
  dir: ` + filepath.Dir(lockDir) + `
tasks:
  pair:
    parallel: [probe]
  probe:
    run: ` + strconv.Quote(recordJobProbe(lockDir, projectDir)) + `
`
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, ".rr.yaml"), []byte(project), 0o644))

	var code int
	var err error
	var events string
	captureStdout(t, func() {
		events = captureStderr(t, func() {
			code, err = RunParallelTask(ParallelTaskOptions{TaskName: "pair", NoLogs: true})
		})
	})
	require.NoError(t, err, events)
	require.Equal(t, 0, code, events)
	assertJobRecorded(t, projectDir)
}
