//go:build !windows

package lock

// Runs that share a host: who gets in beside whom, what each has, and what
// becomes of the others when one is gone.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	sshtesting "github.com/rileyhilliard/rr/pkg/sshutil/testing"
)

// slotsIn is a connection for a run in dir, by a config that gives the host this
// many slots.
func slotsIn(dir string, slots int) *host.Connection {
	conn := connIn(dir)
	conn.Host.Slots = &slots
	return conn
}

// hold takes the host for a run named after its directory.
func hold(t *testing.T, cfg config.LockConfig, conn *host.Connection, opts ...AcquireOption) *Lock {
	t.Helper()
	held, err := TryAcquire(conn, cfg, "run in "+conn.Host.Dir, opts...)
	require.NoError(t, err)
	t.Cleanup(func() {
		held.StopHeartbeat()
		_ = held.Release()
	})
	return held
}

// refused tries to take the host and returns why that isn't possible.
func refused(t *testing.T, cfg config.LockConfig, conn *host.Connection, opts ...AcquireOption) Wait {
	t.Helper()
	held, err := TryAcquire(conn, cfg, "run in "+conn.Host.Dir, opts...)
	if err == nil {
		_ = held.Release()
	}
	require.ErrorIs(t, err, ErrLocked)
	var why *HeldError
	require.ErrorAs(t, err, &why)
	return why.Wait
}

// onHost maps the directory of every run that shares the host to its slots.
func onHost(t *testing.T, cfg config.LockConfig) map[string][]int {
	t.Helper()
	state, err := background(connIn(repoDir)).readHostState(cfg, "/", nil, true)
	require.NoError(t, err)
	runs := map[string][]int{}
	for _, run := range state.runs {
		runs[run.dir] = run.slots
	}
	return runs
}

// changeInfo rewrites the info.json of l's run.
func changeInfo(t *testing.T, l *Lock, change func(*LockInfo)) {
	t.Helper()
	info := *l.Info
	change(&info)
	data, err := info.Marshal()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(l.Dir, "info.json"), data, 0o644))
}

// onRecord puts a command that runs on record for l's run.
func onRecord(t *testing.T, l *Lock) (pid int) {
	t.Helper()
	pid = startJobGroup(t)
	record := fmt.Sprintf("%d %d\n", pid, time.Now().Unix())
	require.NoError(t, os.WriteFile(filepath.Join(l.Dir, "job.1"), []byte(record), 0o644))
	return pid
}

func endJob(t *testing.T, pid int) {
	t.Helper()
	require.NoError(t, syscall.Kill(-pid, syscall.SIGKILL))
	require.Eventually(t, func() bool { return !processGroupAlive(pid) }, 10*time.Second, 5*time.Millisecond, "the job is still there")
}

func TestShare_RunsInTwoDirectoriesAtOnce(t *testing.T) {
	for name, acquire := range bothAcquires {
		t.Run(name, func(t *testing.T) {
			cfg, _ := freeLocalLock(t, time.Second)
			first, err := acquire(slotsIn(repoDir, 4), cfg, "first")
			require.NoError(t, err)
			second, err := acquire(slotsIn(otherDir, 4), cfg, "second", WithWaitFunc(func(Wait) { t.Error("it didn't have to wait") }))
			require.NoError(t, err)

			for want, l := range []*Lock{first, second} {
				slot, slots := l.Slot()
				assert.Equal(t, want, slot)
				assert.Equal(t, 4, slots)
				assert.True(t, l.Shared())
				assert.False(t, l.Lost())
			}
			assert.Equal(t, map[string][]int{repoDir: {0}, otherDir: {1}}, onHost(t, cfg))

			require.NoError(t, first.Release())
			assert.Equal(t, map[string][]int{otherDir: {1}}, onHost(t, cfg))
			require.NoError(t, second.Release())
			require.NoError(t, second.Release(), "a later call does nothing")
			assert.Empty(t, lockEntries(t, cfg))
			slot, slots := second.Slot()
			assert.Equal(t, []int{1, 4}, []int{slot, slots}, "results are written after the release")
		})
	}
}

// A run comes to a host where others are already at work.
func TestShare_WhoGetsInBesideWhom(t *testing.T) {
	type run struct {
		dir   string
		slots int
		whole bool
	}
	sharer := func(dir string, slots int) run { return run{dir: dir, slots: slots} }
	whole := func(dir string, slots int) run { return run{dir: dir, slots: slots, whole: true} }
	tests := []struct {
		name     string
		there    []run
		comes    run
		idleOnly bool
		want     WaitReason // "" when it gets in
		slots    int        // what Wait says the host has
		wants    int        // and this run
		conflict string     // the directory of the run it waits for
	}{
		{name: "every slot taken", there: []run{sharer("/rr/a", 2), sharer("/rr/b", 2)}, comes: sharer(repoDir, 2), want: WaitFull, slots: 2, wants: 2},
		{name: "same directory", there: []run{sharer(repoDir, 4)}, comes: sharer(repoDir, 4), want: WaitSameDir, slots: 4, wants: 4, conflict: repoDir},
		{name: "directory around it", there: []run{sharer("/srv/rr", 4)}, comes: sharer(repoDir, 4), want: WaitSameDir, slots: 4, wants: 4, conflict: "/srv/rr"},
		{name: "directory inside it", there: []run{sharer(repoDir+"/sub", 4)}, comes: sharer(repoDir, 4), want: WaitSameDir, slots: 4, wants: 4, conflict: repoDir + "/sub"},
		{name: "longer name", there: []run{sharer(repoDir+"-fix", 4)}, comes: sharer(repoDir, 4)},
		{name: "same directory spelled differently", there: []run{sharer(repoDir+"/../repo/", 4)}, comes: sharer(repoDir, 4), want: WaitSameDir, slots: 4, wants: 4, conflict: repoDir + "/../repo"},
		{name: "shared at more slots", there: []run{sharer(otherDir, 4)}, comes: sharer(repoDir, 2), want: WaitSlotsValue, slots: 4, wants: 2},
		{name: "its config has one slot", there: []run{sharer(otherDir, 4)}, comes: sharer(repoDir, 1), want: WaitSlotsValue, slots: 4, wants: 1},
		{name: "needs the whole host", there: []run{sharer(otherDir, 4)}, comes: whole(repoDir, 4), want: WaitExclusive, slots: 4, wants: 1},
		{name: "one has the whole host", there: []run{whole(otherDir, 4)}, comes: sharer(repoDir, 4), want: WaitHeld, slots: 1, wants: 4},
		{name: "one with one slot has it", there: []run{sharer(otherDir, 1)}, comes: sharer(repoDir, 4), want: WaitHeld, slots: 1, wants: 4},
		{name: "wants it idle, shared", there: []run{sharer(otherDir, 4)}, comes: sharer(repoDir, 4), idleOnly: true, want: WaitHeld, slots: 4, wants: 4},
		{name: "wants it idle, free", comes: sharer(repoDir, 4), idleOnly: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, _ := freeLocalLock(t, time.Second)
			var holders []string
			for _, there := range tt.there {
				hold(t, cfg, slotsIn(there.dir, there.slots), WithExclusive(there.whole))
				holders = append(holders, "run in "+there.dir)
			}
			before := onHost(t, cfg)
			opts := []AcquireOption{WithExclusive(tt.comes.whole)}
			if tt.idleOnly {
				opts = append(opts, WithIdleOnly())
			}
			conn := slotsIn(tt.comes.dir, tt.comes.slots)
			if tt.want == "" {
				hold(t, cfg, conn, opts...)
				return
			}

			wait := refused(t, cfg, conn, opts...)

			assert.Equal(t, tt.want, wait.Reason)
			assert.Equal(t, tt.slots, wait.Slots)
			assert.Equal(t, tt.wants, wait.Wants)
			var named []string
			for _, holder := range wait.Holders {
				named = append(named, holder.Info.Command)
			}
			assert.Equal(t, holders, named, "the longest-running first")
			if tt.conflict == "" {
				assert.Nil(t, wait.Conflict)
			} else if assert.NotNil(t, wait.Conflict) {
				assert.Equal(t, tt.conflict, wait.Conflict.Dir)
			}
			assert.Equal(t, before, onHost(t, cfg))
		})
	}
}

// Another run changes the host between this one's look and its try.
func TestShare_HostChangesBeforeItGetsThere(t *testing.T) {
	tests := []struct {
		name string
		then func(t *testing.T, cfg config.LockConfig)
		want WaitReason
	}{
		{"one takes the last slot", func(t *testing.T, cfg config.LockConfig) { hold(t, cfg, slotsIn(thirdDir, 2)) }, WaitFull},
		{"one starts in the directory", func(t *testing.T, cfg config.LockConfig) { hold(t, cfg, slotsIn(repoDir, 2)) }, WaitSameDir},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, _ := freeLocalLock(t, time.Second)
			hold(t, cfg, slotsIn(otherDir, 2))
			conn, client := scriptedConn(repoDir)
			conn.Host.Slots = slotsIn(repoDir, 2).Host.Slots
			looked := false
			client.after = func(cmd string) {
				if readsState(cmd) && !looked {
					looked = true
					tt.then(t, cfg)
				}
			}
			assert.Equal(t, tt.want, refused(t, cfg, conn).Reason)
		})
	}
}

// A run that shares a host names its next task and its jobs in its own record,
// and still knows that for its own afterwards.
func TestShare_UpdatesItsOwnRecord(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	other := hold(t, cfg, slotsIn(otherDir, 2))
	l := hold(t, cfg, slotsIn(repoDir, 2))
	require.NoError(t, l.UpdateCommand("shard 2"))
	require.NoError(t, l.SetJobPGID(4242))

	state, err := background(connIn(repoDir)).readHostState(cfg, "/", nil, true)
	require.NoError(t, err)
	commands := map[string]int{}
	for _, run := range state.runs {
		commands[run.info.Command] = run.info.JobPGID
	}
	assert.Equal(t, map[string]int{"shard 2": 4242, "run in " + otherDir: 0}, commands)
	require.NoError(t, l.Release())
	assert.Equal(t, map[string][]int{otherDir: {0}}, onHost(t, cfg))
	assert.False(t, other.Lost())
}

// An rr on this machine was killed. Its place is free at once, unless a job it
// started still runs.
func TestShare_KilledRunLosesItsPlace(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	killed, other := hold(t, cfg, slotsIn(repoDir, 2)), hold(t, cfg, slotsIn(otherDir, 2))
	job := startJobGroup(t)
	changeInfo(t, killed, func(info *LockInfo) {
		info.PID, info.Jobs = deadPid(t), []LocalJob{{PGID: job, Started: time.Now()}}
	})
	age(t, filepath.Join(killed.Dir, "info.json"), time.Hour) // nobody beats for it any more

	assert.Equal(t, WaitFull, refused(t, cfg, slotsIn(thirdDir, 2)).Reason)
	assert.Equal(t, WaitSameDir, refused(t, cfg, slotsIn(repoDir, 2)).Reason)

	endJob(t, job)
	now := time.Now()
	require.NoError(t, os.Chtimes(filepath.Join(killed.Dir, "info.json"), now, now))
	var warnings []string
	next := hold(t, cfg, slotsIn(thirdDir, 2), WithWarnFunc(func(msg string) { warnings = append(warnings, msg) }))
	slot, _ := next.Slot()
	assert.Zero(t, slot, "the killed run's")
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "Warning: removing slot 0 on dev held by dead local process ('run in /srv/rr/repo'")
	assert.False(t, other.Lost())
}

// A laptop with one of the runs went to sleep. When it wakes up, its place is
// another run's, in the same directory and with the same slot.
func TestShare_StaleRunIsTakenOverAlone(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	sleeper, other := hold(t, cfg, slotsIn(repoDir, 2)), hold(t, cfg, slotsIn(otherDir, 2))
	command, otherCommand := onRecord(t, sleeper), onRecord(t, other)
	sleeper.Info.PID = 4242 // it's on another machine
	changeInfo(t, sleeper, func(info *LockInfo) { info.MachineToken = "other" })
	sleeper.Info.MachineToken = "other"
	require.False(t, sleeper.Lost())
	age(t, filepath.Join(sleeper.Dir, "info.json"), 2*cfg.Stale)

	var warnings []string
	next := hold(t, cfg, slotsIn(repoDir, 2), WithWarnFunc(func(msg string) { warnings = append(warnings, msg) }))

	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "Warning: stealing stale slot 0 on dev and stopping its command, no sign of life for over 10m0s")
	assert.Eventually(t, func() bool { return !processAlive(command) }, 5*time.Second, 5*time.Millisecond)
	assert.True(t, processAlive(otherCommand), "nobody touches the other run's")
	both := map[string][]int{repoDir: {0}, otherDir: {1}}
	assert.Equal(t, both, onHost(t, cfg))

	assert.True(t, sleeper.Lost())
	assert.True(t, errors.IsCode(sleeper.UpdateCommand("next"), errors.ErrLock))
	require.NoError(t, sleeper.Release())
	assert.Equal(t, both, onHost(t, cfg))
	assert.False(t, next.Lost())
	assert.False(t, other.Lost())
}

// From the moment another run begins to take it over, a run has lost the host,
// also while its record still looks like its own.
func TestShare_RetiredRunHasLostTheHost(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	var warnings []string
	retired := hold(t, cfg, slotsIn(repoDir, 2), WithWarnFunc(func(msg string) { warnings = append(warnings, msg) }))
	hold(t, cfg, slotsIn(otherDir, 2))
	require.NoError(t, os.WriteFile(filepath.Join(retired.Dir, "retired"), []byte("x\n"), 0o644))

	assert.True(t, retired.Lost())
	assert.Len(t, warnings, 1)
	assert.True(t, errors.IsCode(retired.UpdateCommand("next"), errors.ErrLock))
	require.NoError(t, retired.Release())
	assert.Equal(t, map[string][]int{repoDir: {0}, otherDir: {1}}, onHost(t, cfg), "its place goes when its jobs are dealt with")

	// The run that began died. The next one finishes the job.
	next := hold(t, cfg, slotsIn(thirdDir, 2))
	slot, _ := next.Slot()
	assert.Zero(t, slot)
	assert.Equal(t, map[string][]int{thirdDir: {0}, otherDir: {1}}, onHost(t, cfg))
}

// A command that Ctrl+C left cleaning up keeps its run's slot and directory until
// it's done. The others go on sharing the host.
func TestShare_StoppingRunKeepsItsPlace(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	conn := slotsIn(repoDir, 2)
	conn.Client = &recordingClient{LocalClient: host.NewLocalClient(), leftRunning: func() (bool, error) { return true, nil }}
	stopped := hold(t, cfg, conn)
	command := onRecord(t, stopped)

	require.NoError(t, stopped.Release())
	assert.Equal(t, WaitSameDir, refused(t, cfg, slotsIn(repoDir, 2)).Reason)
	hold(t, cfg, slotsIn(otherDir, 2))
	assert.Equal(t, WaitFull, refused(t, cfg, slotsIn(thirdDir, 2)).Reason)
	assert.True(t, processAlive(command))

	endJob(t, command)
	hold(t, cfg, slotsIn(repoDir, 2), WithWarnFunc(func(msg string) { t.Errorf("a normal end, only later: %s", msg) }))
}

// A run's commands are on record in its own directory, where a run that takes its
// place looks for them, and only start while the key there does.
func TestShare_RecordsItsCommandsInItsPlace(t *testing.T) {
	defer SetRetryIntervalForTesting(20 * time.Millisecond)()
	cfg, _ := freeLocalLock(t, time.Second)
	client := &recordingClient{LocalClient: host.NewLocalClient(), leftRunning: func() (bool, error) { return false, nil }}
	conn := slotsIn(repoDir, 2)
	conn.Client = client
	hold(t, cfg, slotsIn(otherDir, 2))
	l := hold(t, cfg, conn)
	recordsInPlace := func() {
		t.Helper()
		assert.Equal(t, l.Dir, client.jobs.Path)
		require.NotEmpty(t, client.jobs.Key)
		assert.FileExists(t, filepath.Join(l.Dir, "key."+client.jobs.Key))
	}
	recordsInPlace()
	first := client.jobs.Key

	waiter := lineUp(t, cfg, nil, slotsIn(thirdDir, 2))
	yielded, err := l.Yield(t.Context(), cfg, WithWaitFunc(func(Wait) {
		assert.Empty(t, client.jobs, "it has no place now")
		assert.NoError(t, takeTurn(t, cfg, slotsIn(thirdDir, 2), waiter).Release())
	}))
	require.NoError(t, err)
	require.True(t, yielded)
	recordsInPlace()
	assert.NotEqual(t, first, client.jobs.Key)

	require.NoError(t, l.Release())
	assert.Empty(t, client.jobs)
}

// The heartbeat shows two kinds of rr that the run is there: one that knows
// shared locks, and one that only looks at the lock's own info.json.
func TestShare_Heartbeat(t *testing.T) {
	defer SetHeartbeatIntervalForTesting(time.Hour)() // the test does the beats
	inEachShell(t, func(t *testing.T, shell string) {
		cfg, _ := freeLocalLock(t, time.Second)
		conn, client := scriptedConn(repoDir)
		client.shell = shell
		conn.Host.Slots = slotsIn(repoDir, 2).Host.Slots
		l, other := hold(t, cfg, conn), hold(t, cfg, slotsIn(otherDir, 2))
		l.StartHeartbeat()
		group := filepath.Join(LockDir(cfg), "info.json")
		fresh := func(l *Lock) (own, whole bool) {
			for _, file := range []string{filepath.Join(l.Dir, "info.json"), filepath.Join(other.Dir, "info.json"), group} {
				age(t, file, time.Hour)
			}
			require.NoError(t, l.touchInfo(l.heartbeatStop, time.Minute))
			isFresh := func(file string) bool {
				info, err := os.Stat(file)
				return err == nil && time.Since(info.ModTime()) < time.Minute
			}
			assert.False(t, isFresh(filepath.Join(other.Dir, "info.json")), "the other run has to show that itself")
			return isFresh(filepath.Join(l.Dir, "info.json")), isFresh(group)
		}

		own, whole := fresh(l)
		assert.True(t, own)
		assert.True(t, whole)

		require.NoError(t, os.WriteFile(filepath.Join(l.Dir, "retired"), []byte("x\n"), 0o644))
		own, whole = fresh(l)
		assert.False(t, own || whole, "it lost the host")
	})
}

// Something cut a removal short and left a shared lock without runs. Nobody else
// would ever give that up.
func TestShare_EmptyLockIsRemoved(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	gone := hold(t, cfg, slotsIn(repoDir, 2))
	require.NoError(t, os.RemoveAll(gone.Dir))
	l := hold(t, cfg, slotsIn(otherDir, 2), WithExclusive(true))
	assert.False(t, l.Shared())
	assert.NoFileExists(t, filepath.Join(LockDir(cfg), "shared"))
}

// An older rr was cut short while it deleted a shared lock, and left only the
// info.json that stands for all its runs. That goes stale like a run does.
func TestShare_RestOfASharedLockGoesStale(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	hold(t, cfg, slotsIn(otherDir, 2))
	for _, name := range []string{"runs", "shared"} {
		require.NoError(t, os.RemoveAll(filepath.Join(LockDir(cfg), name)))
	}
	assert.Equal(t, WaitHeld, refused(t, cfg, slotsIn(repoDir, 2)).Reason)
	makeStale(t, cfg)
	assert.True(t, hold(t, cfg, slotsIn(repoDir, 2)).Shared())
}

// Without knowing the directory, a sharing run could get into another one's. A
// run that has the host to itself can't.
func TestShare_HostCannotResolveTheDirectory(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	fakeCommand(t, "pwd", "echo 'pwd: lost' >&2; exit 1")

	_, err := TryAcquire(slotsIn(repoDir, 2), cfg, "sharing")
	assert.True(t, errors.IsCode(err, errors.ErrLockFailed), "got %v", err)
	assert.ErrorContains(t, err, repoDir)
	assert.NoDirExists(t, LockDir(cfg))
	assert.Empty(t, JoinQueue(t.Context(), slotsIn(repoDir, 2), cfg, "sharing").name)
}

// The same with a host that can't resolve that one directory only.
func TestShare_WholeHostWithoutTheDirectory(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	fakeCommand(t, "pwd", `here=$("$REAL" -P); if [ "$here" = / ] && [ ! -e "$ROOT_IS_FINE" ]; then : > "$ROOT_IS_FINE"; exit 1; fi; echo "$here"`)
	onlyOnce := filepath.Join(t.TempDir(), "asked")
	t.Setenv("ROOT_IS_FINE", onlyOnce)

	ticket := JoinQueue(t.Context(), slotsIn("/no/such/dir", 1), cfg, "whole")
	require.FileExists(t, onlyOnce, "the first try failed")
	require.NotEmpty(t, ticket.name)
	assert.Equal(t, "/no/such/dir", ticket.run.RealDir, "as the config has it")
	require.NoError(t, os.Remove(onlyOnce))
	held, err := TryAcquire(slotsIn("/no/such/dir", 1), cfg, "whole", WithTicket(ticket))
	require.NoError(t, err)
	require.NoError(t, held.Release())
}

// An older rr knows nothing of shared locks. It has to find a host with one slot
// as it always was, and so does anyone who looks at the files.
func TestShare_OneSlotLeavesNoTraceOfSharing(t *testing.T) {
	defer SetRetryIntervalForTesting(20 * time.Millisecond)()
	cfg, _ := freeLocalLock(t, 10*time.Second)
	files := map[string]bool{}
	note := func(string) {
		_ = filepath.WalkDir(cfg.Dir, func(path string, _ os.DirEntry, err error) error {
			if name, _ := filepath.Rel(cfg.Dir, path); err == nil && filepath.Dir(name) != "rr.queue" {
				files[name] = true
			}
			return nil
		})
	}
	conn, client := scriptedConn(repoDir)
	client.after = note
	held, err := Acquire(conn, cfg, "gate")
	require.NoError(t, err)
	waiter := JoinQueue(t.Context(), connIn(otherDir), cfg, "waiter")
	yielded, err := held.Yield(t.Context(), cfg, WithWaitFunc(func(Wait) { useHost(t, connIn(otherDir), cfg, waiter) }))
	require.NoError(t, err)
	require.True(t, yielded)
	note("")
	require.NoError(t, held.UpdateCommand("next"))
	require.NoError(t, held.Release())

	assert.Equal(t, map[string]bool{".": true, "rr.lock": true, "rr.lock/info.json": true, "rr.queue": true}, files)
}

// Runs from several directories come and go at once, some of them for the whole
// host, some with more slots while they can get them, some letting others in
// between their tasks. No two use a slot or a directory together, the whole host
// is one run's, and they all finish.
func TestShare_ManyRunsAtOnce(t *testing.T) {
	defer SetRetryIntervalForTesting(10 * time.Millisecond)()
	cfg, _ := freeLocalLock(t, time.Minute)
	const slots, tasks = 3, 3
	var inSlot [slots]atomic.Int32
	var running, whole, most atomic.Int32
	dirs := []string{repoDir, otherDir, thirdDir, "/srv/rr/fourth"}
	inDir := map[string]*atomic.Int32{}
	for _, dir := range dirs {
		inDir[dir] = new(atomic.Int32)
	}
	// enter notes that l has the host, until the function it returns is called.
	enter := func(l *Lock, dir string, exclusive bool) (leave func()) {
		assert.Equal(t, !exclusive, l.Shared(), "it has the host the way it asked for it")
		assert.Equal(t, int32(1), inDir[dir].Add(1), "directory %s", dir)
		count := &running
		if exclusive {
			count = &whole
			assert.Zero(t, running.Load(), "runs share the host")
		} else {
			assert.Zero(t, whole.Load(), "another run has the whole host")
		}
		now := count.Add(1)
		if count == &whole {
			assert.Equal(t, int32(1), now)
		} else {
			for seen := most.Load(); now > seen; seen = most.Load() {
				most.CompareAndSwap(seen, now)
			}
		}
		return func() {
			count.Add(-1)
			inDir[dir].Add(-1)
		}
	}
	use := func(slots ...int) {
		for _, slot := range slots {
			assert.Equal(t, int32(1), inSlot[slot].Add(1), "slot %d", slot)
		}
		time.Sleep(20 * time.Millisecond) // a task takes a moment, so an overlap shows
		for _, slot := range slots {
			inSlot[slot].Add(-1)
		}
	}
	run := func(dir string, exclusive bool) error {
		l, err := Acquire(slotsIn(dir, slots), cfg, "run", WithExclusive(exclusive))
		if err != nil {
			return err
		}
		for task := range tasks {
			leave := enter(l, dir, exclusive)
			slot, _ := l.Slot()
			extra, ok, err := l.AddSlot(t.Context())
			if err != nil {
				return err
			}
			if ok {
				use(slot, extra)
				if err := l.DropSlot(t.Context(), extra); err != nil {
					return err
				}
			} else {
				use(slot)
			}
			leave()
			if task < tasks-1 {
				if _, err := l.Yield(t.Context(), cfg); err != nil {
					return err
				}
			}
		}
		return l.Release()
	}

	var all sync.WaitGroup
	for i, dir := range append(dirs, dirs...) {
		all.Go(func() { assert.NoError(t, run(dir, i%4 == 3)) })
	}
	finished := make(chan struct{})
	go func() { all.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(100 * time.Second):
		t.Fatal("the runs are stuck waiting on each other")
	}
	assert.Greater(t, most.Load(), int32(1), "some ran side by side")
	assert.Empty(t, queued(t, cfg))
	assert.Empty(t, lockEntries(t, cfg))
}

// Ctrl+C can come while the host gives the run its place. The run has to give that
// up then, and must not go on.
func TestAcquire_StoppedWhileItGetsTheHost(t *testing.T) {
	tries := map[string]func(*host.Connection, config.LockConfig, string, ...AcquireOption) (*Lock, error){"Acquire": Acquire, "TryAcquire": TryAcquire}
	for name, try := range tries {
		for command, slots := range map[string]int{"claim": 1, "join": 3} {
			t.Run(name+"/"+command, func(t *testing.T) {
				cfg, _ := freeLocalLock(t, time.Second)
				conn, client := scriptedConn(repoDir)
				conn.Host.Slots = &slots
				ctx, stop := context.WithCancel(t.Context())
				client.after = func(cmd string) {
					if sshtesting.LockCommand(cmd) == command {
						stop()
					}
				}

				_, err := try(conn, cfg, "make test", WithContext(ctx))

				require.Error(t, ctx.Err(), "the host was asked for its lock")
				assert.True(t, errors.IsCode(err, errors.ErrInterrupted), "got %v", err)
				assert.Empty(t, lockEntries(t, cfg), "the host is free again")
			})
		}
	}
}
