package parallel

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sshtesting "github.com/rileyhilliard/rr/pkg/sshutil/testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
	rrsync "github.com/rileyhilliard/rr/internal/sync"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// isLocked reports whether anyone holds a host's lock.
func (f *lockFleet) isLocked(name string) bool {
	_, err := os.Stat(f.lockDir(name))
	return err == nil
}

func (f *lockFleet) lockDir(name string) string {
	return filepath.Join(f.roots[name], "locks", "rr.lock")
}

// until blocks until cond holds, and fails the test after 10 seconds.
func (f *lockFleet) until(what string, cond func() bool) {
	f.t.Helper()
	assert.Eventually(f.t, cond, 10*time.Second, 5*time.Millisecond, what)
}

// requeued reports whether a host has handed a task on or left the run.
func (f *lockFleet) requeued(name string) func() bool {
	return func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		_, ok := f.requeues[name]
		return ok
	}
}

// syncCounter counts how often each host syncs.
type syncCounter struct {
	mu    sync.Mutex
	syncs map[string]int
}

func (c *syncCounter) options(hostName string) *rrsync.SyncOptions {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.syncs == nil {
		c.syncs = map[string]int{}
	}
	c.syncs[hostName]++
	return nil
}

func TestHostLoop_IdleHostGivesUpItsLock(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a", "b")
	marker := filepath.Join(t.TempDir(), "ran-on-b")
	// last ends only once b has run its task and is unlocked again.
	last := "while [ ! -e '" + marker + "' ] || [ -e '" + f.lockDir("b") + "' ]; do sleep 0.02; done"
	f.dialing["b"] = func() { f.until("a is locked", func() bool { return f.isLocked("a") }) } // a gets last
	result := f.run(context.Background(), Config{}, []string{"a", "b"},
		TaskInfo{Name: "last", Command: last},
		TaskInfo{Name: "quick", Command: "touch '" + marker + "'", AllowedHosts: []string{"b"}})
	assert.Equal(t, []string{"last@a", "quick@b"}, ranOn(result))
}

// A task that comes back once the other host has gone idle runs there. The host
// was unlocked meanwhile, but what it synced and set up is still there.
func TestHostLoop_IdleHostGoesOnWithATaskThatComesBack(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a", "b")
	setups := filepath.Join(t.TempDir(), "setups")
	var counter syncCounter
	check := func(_ context.Context, conn *host.Connection, task TaskInfo) error {
		if conn.Name == "a" && task.Name == "moves" {
			f.until("b runs its task and unlocks", func() bool { return f.ended(2) && !f.isLocked("b") }) // setup and quick
			return noTool("a")
		}
		return nil
	}
	f.dialing["b"] = func() { f.until("a is locked", func() bool { return f.isLocked("a") }) } // a gets moves
	result := f.run(context.Background(), Config{
		CheckTask: check, SyncOptions: counter.options, Setup: "echo \"$PWD\" >> '" + setups + "'",
	}, []string{"a", "b"},
		TaskInfo{Name: "moves", Command: "true"},
		TaskInfo{Name: "quick", Command: "true", AllowedHosts: []string{"b"}})

	assert.Equal(t, []string{"moves@b", "quick@b"}, ranOn(result))
	assert.Equal(t, map[string]int{"b": 1}, counter.syncs)
	data, err := os.ReadFile(setups)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(data), f.hosts["b"].Dir+"\n"))
}

// The only other host stopped waiting for its lock because nothing was left
// for it. A task that then comes back still runs there.
func TestHostLoop_TaskComesBackAfterTheLockWaitEnded(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a", "b")
	held := f.hold("b")
	f.dialing["a"] = func() { f.until("b waits for its lock", f.waiting("b")) }
	check := func(_ context.Context, conn *host.Connection, _ TaskInfo) error {
		if conn.Name != "a" {
			return nil
		}
		time.Sleep(100 * time.Millisecond) // for b's wait to end
		assert.NoError(t, held.Release())
		return noTool("a")
	}
	result := f.run(context.Background(), Config{CheckTask: check}, []string{"a", "b"},
		TaskInfo{Name: "one", Command: "true"}, TaskInfo{Name: "for-a", Command: "true", AllowedHosts: []string{"a"}})
	assert.Equal(t, []string{"for-a@none!", "one@b"}, ranOn(result))
}

// A host with more tasks keeps its lock and its sync between them.
func TestHostLoop_BusyHostSyncsOnce(t *testing.T) {
	for _, locked := range []bool{true, false} {
		f := newLockFleet(t, time.Hour, "a")
		f.lockCfg.Enabled = locked
		var counter syncCounter
		held := filepath.Join(t.TempDir(), "held")
		probe := "test -e '" + f.lockDir("a") + "' && echo x >> '" + held + "'; true"
		result := f.run(context.Background(), Config{SyncOptions: counter.options, MaxParallel: 1}, []string{"a"},
			TaskInfo{Name: "one", Command: probe}, TaskInfo{Name: "two", Command: probe}, TaskInfo{Name: "three", Command: probe})

		assert.Equal(t, 3, result.Passed)
		assert.Equal(t, map[string]int{"a": 1}, counter.syncs)
		assert.False(t, f.isLocked("a"), "unlocked after the run")
		data, _ := os.ReadFile(held)
		if locked {
			assert.Equal(t, "x\nx\nx\n", string(data))
		} else {
			assert.Empty(t, data, "lock.enabled: false takes no lock")
		}
	}
}

func TestHostLoop_AfterTaskRunsUnderTheLock(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a")
	conn, err := f.connect(t.Context(), "a", f.hosts["a"])
	require.NoError(t, err)
	var after []string
	result := f.run(context.Background(), Config{AfterTask: func(_ context.Context, task TaskInfo, result TaskResult) {
		assert.True(t, lock.IsLocked(conn, f.lockCfg), "%s", task.Name)
		assert.Equal(t, "a", result.Host)
		assert.Equal(t, host.LocalAlias, result.Alias)
		after = append(after, task.Name)
	}}, []string{"a"},
		TaskInfo{Name: "fails", Command: "exit 3"}, TaskInfo{Name: "passes", Command: "true"})
	assert.Equal(t, []string{"fails@a!", "passes@a"}, ranOn(result))
	assert.Equal(t, []string{"fails", "passes"}, after, "the last task's files are pulled too")
}

// A slow pull holds up its own host only, even when max_parallel lets one task
// run at a time.
func TestHostLoop_SlowAfterTaskDoesNotHoldUpOtherHosts(t *testing.T) {
	for _, maxParallel := range []int{0, 1} {
		f := newLockFleet(t, time.Hour, "a", "b")
		f.dialing["b"] = func() { f.until("a runs its task", func() bool { return f.ended(1) }) }
		result := f.run(context.Background(), Config{MaxParallel: maxParallel, AfterTask: func(_ context.Context, task TaskInfo, _ TaskResult) {
			if task.Name == "pulls" {
				f.until("the other host runs everything else", func() bool { return f.ended(3) })
			}
		}}, []string{"a", "b"},
			TaskInfo{Name: "pulls", Command: "true", AllowedHosts: []string{"a"}},
			TaskInfo{Name: "one", Command: "true", AllowedHosts: []string{"b"}},
			TaskInfo{Name: "two", Command: "true"})
		assert.Equal(t, []string{"one@b", "pulls@a", "two@b"}, ranOn(result), "max_parallel %d", maxParallel)
	}
}

func TestHostLoop_AfterTaskIsSkippedWhenTheUserStops(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a")
	started := filepath.Join(t.TempDir(), "started")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.when(func() bool { _, err := os.Stat(started); return err == nil }, cancel)
	result := f.run(ctx, Config{AfterTask: func(context.Context, TaskInfo, TaskResult) { t.Error("the user stopped the run") }}, []string{"a"},
		TaskInfo{Name: "one", Command: "touch '" + started + "'; sleep 30"})
	assert.Equal(t, []string{"one@a!"}, ranOn(result))
}

// The failed task's files are what you need to debug it, so fail-fast doesn't
// cut its pull off.
func TestHostLoop_FailFastStillRunsAfterTask(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a")
	var after []string
	result := f.run(context.Background(), Config{FailFast: true, AfterTask: func(ctx context.Context, task TaskInfo, _ TaskResult) {
		assert.NoError(t, ctx.Err())
		after = append(after, task.Name)
	}}, []string{"a"},
		TaskInfo{Name: "fails", Command: "exit 3"}, TaskInfo{Name: "never", Command: "true"})
	assert.Equal(t, []string{"fails@a!"}, ranOn(result))
	assert.Equal(t, []string{"fails"}, after)
}

// Another run took the lock over while this one was busy (this machine slept).
// The host isn't ours any more, so nothing else runs on it until that run is
// done, and its lock stays.
func TestHostLoop_HostWithAStolenLockWaitsItsTurn(t *testing.T) {
	steal := func(f *lockFleet) TaskInfo {
		stolen := filepath.Join(t.TempDir(), "stolen.json")
		require.NoError(t, os.WriteFile(stolen, otherRunsLockInfo(t), 0o600))
		return TaskInfo{Name: "one", Command: "cp '" + stolen + "' '" + filepath.Join(f.lockDir("a"), "info.json") + "'"}
	}

	t.Run("another host does its tasks", func(t *testing.T) {
		f := newLockFleet(t, time.Hour, "a", "b")
		f.dialing["b"] = func() { f.until("a waits", f.yielded("a")) }
		result := f.run(context.Background(), Config{}, []string{"a", "b"}, steal(f), TaskInfo{Name: "two", Command: "true"})

		assert.Equal(t, []string{"one@a", "two@b"}, ranOn(result))
		assert.True(t, f.isLocked("a"), "the other run's lock stays")
	})

	t.Run("with no other host it carries on afterwards", func(t *testing.T) {
		f := newLockFleet(t, time.Hour, "a")
		f.when(f.yielded("a"), func() { assert.NoError(t, os.RemoveAll(f.lockDir("a"))) })
		result := f.run(context.Background(), Config{}, []string{"a"}, steal(f), TaskInfo{Name: "two", Command: "true"})
		assert.Equal(t, []string{"one@a", "two@a"}, ranOn(result))
	})
}

// otherRunsLockInfo is the info.json of a run on another machine.
func otherRunsLockInfo(t *testing.T) []byte {
	t.Helper()
	thief, err := lock.NewLockInfo("other run")
	require.NoError(t, err)
	thief.PID, thief.Hostname, thief.MachineToken = 1, "another-machine", "another-token"
	info, err := thief.Marshal()
	require.NoError(t, err)
	return info
}

// The lock can also go between the last look at it and the next task. Then the
// host leaves the run instead of running a task on somebody else's host.
func TestClaimHost_FailsWhenTheLockIsGone(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a")
	orch := NewOrchestrator(nil, f.hosts, []string{"a"}, &config.ResolvedConfig{Project: &config.Config{Lock: f.lockCfg}}, Config{})
	orch.connect = f.connect
	w := &hostWorker{orchestrator: orch, hostName: "a", host: f.hosts["a"]}
	defer w.close()
	require.NoError(t, w.ensureConnection(t.Context()))
	require.NoError(t, w.acquireLock(t.Context(), func() {}))
	require.NoError(t, w.claimHost("one"))

	info := otherRunsLockInfo(t)
	file := filepath.Join(f.lockDir("a"), "info.json")
	require.NoError(t, os.WriteFile(file, info, 0o600))
	err := w.claimHost("two")
	assert.True(t, errors.IsCode(err, errors.ErrLock), "got %v", err)
	left, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, info, left)
}

// A laptop that sleeps mid-run comes back to a dead connection. The next task
// moves on instead of failing there.
func TestHostLoop_DeadConnectionHandsItsTaskOn(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a", "b")
	f.dead["a"] = func() bool { return f.ended(1) }
	f.dialing["b"] = func() { f.until("a leaves", f.requeued("a")) }
	result := f.run(context.Background(), Config{}, []string{"a", "b"},
		TaskInfo{Name: "one", Command: "true"}, TaskInfo{Name: "two", Command: "true"})

	assert.Equal(t, []string{"one@a", "two@b"}, ranOn(result))
	assert.Equal(t, map[string]string{"a": "two"}, f.requeues)
	assert.True(t, sshutil.IsConnectionLost(f.causes["a"]), "got %v", f.causes["a"])
}

func TestHostLoop_FailedSetupFailsThatHostsTasks(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a")
	cfg := Config{Setup: "exit 7", AfterTask: func(context.Context, TaskInfo, TaskResult) { t.Error("nothing ran") }}
	result := f.run(context.Background(), cfg, []string{"a"},
		TaskInfo{Name: "one", Command: "true"}, TaskInfo{Name: "two", Command: "true"})

	assert.Equal(t, []string{"one@a!", "two@a!"}, ranOn(result))
	for i := range result.TaskResults {
		assert.Contains(t, result.TaskResults[i].Error.Error(), "setup command failed with exit code 7")
		assert.False(t, result.TaskResults[i].Ran)
	}
	assert.True(t, f.ended(1) && !f.ended(2), "setup runs once")
}

// Ctrl+C during setup comes before any task started, so the tasks are
// interrupted rather than failed by the setup.
func TestHostLoop_StopDuringSetupLeavesTasksUnstarted(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a")
	started := filepath.Join(t.TempDir(), "started")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.when(func() bool { _, err := os.Stat(started); return err == nil }, cancel)
	result := f.run(ctx, Config{Setup: "touch '" + started + "'; sleep 30"}, []string{"a"},
		TaskInfo{Name: "one", Command: "true"}, TaskInfo{Name: "two", Command: "true"})

	assert.Equal(t, []string{"one@none!", "two@none!"}, ranOn(result))
	for i := range result.TaskResults {
		assert.True(t, errors.IsCode(result.TaskResults[i].Error, errors.ErrInterrupted), "got %v", result.TaskResults[i].Error)
	}
}

// Durations become the next run's estimates, so the first task on a host
// can't include its setup.
func TestHostLoop_DurationIsTheCommandsOwn(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a")
	result := f.run(context.Background(), Config{Setup: "sleep 1"}, []string{"a"}, TaskInfo{Name: "one", Command: "true"})
	assert.Less(t, resultFor(t, result, "one").Duration, time.Second)
}

// With more hosts at work than max_parallel allows tasks, a host that's going
// through its tasks isn't pushed aside between two of them. These hosts sync
// every time they come back, because their sync marker can't be read.
func TestHostLoop_MaxParallelLetsABusyHostCarryOn(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a", "b")
	f.lockCfg.Enabled = false // so nothing slows the other host down
	f.syncTo("a", "b")
	f.refuse["a"] = readsMarker
	f.refuse["b"] = readsMarker
	var counter syncCounter
	quickPull := func(context.Context, TaskInfo, TaskResult) { time.Sleep(5 * time.Millisecond) }
	tasks := []TaskInfo{{Name: "pinned", Command: "true", AllowedHosts: []string{"b"}}}
	for range 12 {
		tasks = append(tasks, TaskInfo{Name: "any", Command: "true"})
	}
	result := f.run(context.Background(), Config{MaxParallel: 1, SyncOptions: counter.options, AfterTask: quickPull}, []string{"a", "b"}, tasks...)
	assert.Equal(t, len(tasks), result.Passed)
	assert.LessOrEqual(t, counter.syncs["a"], 1)
	assert.LessOrEqual(t, counter.syncs["b"], 1)
}

// Every way a host stops being of use for a task has its own reason, because
// agents act on it.
func TestHostLoop_ReportsWhyATaskMoves(t *testing.T) {
	tests := []struct {
		want    RequeueReason
		cfg     Config
		disable func(t *testing.T, f *lockFleet)
	}{
		{want: ConnectFailed, disable: func(_ *testing.T, f *lockFleet) { f.down["a"] = true }},
		{want: ConnectionLost, disable: func(_ *testing.T, f *lockFleet) { f.dead["a"] = func() bool { return f.isLocked("a") } }},
		{want: LockFailed, disable: func(t *testing.T, f *lockFleet) {
			require.NoError(t, os.WriteFile(filepath.Join(f.roots["a"], "locks"), nil, 0o600)) // so it can't be a directory
		}},
		{want: LockLost, disable: func(t *testing.T, f *lockFleet) {
			info, file := otherRunsLockInfo(t), filepath.Join(f.lockDir("a"), "info.json")
			taken := false
			f.refuse["a"] = func(string) bool { // another run takes the lock over right after a got it
				if _, err := os.Stat(file); err == nil && !taken {
					taken = true
					assert.NoError(t, os.WriteFile(file, info, 0o600))
				}
				return false
			}
		}},
		{want: SyncFailed, disable: func(_ *testing.T, f *lockFleet) { f.noSync["a"] = true }},
		{want: MissingRequirements, cfg: Config{CheckTask: refuseOn("a")}, disable: func(*testing.T, *lockFleet) {}},
	}
	for _, tt := range tests {
		t.Run(string(tt.want), func(t *testing.T) {
			f := newLockFleet(t, time.Hour, "a", "b")
			f.dialing["b"] = func() { f.until("a gives the task up", f.requeued("a")) }
			tt.disable(t, f)
			result := f.run(context.Background(), tt.cfg, []string{"a", "b"}, TaskInfo{Name: "one", Command: "true"}, TaskInfo{Name: "two", Command: "true"})
			assert.Equal(t, []string{"one@b", "two@b"}, ranOn(result))
			assert.Equal(t, map[string]RequeueReason{"a": tt.want}, f.reasons)
		})
	}
}

// The tool check can't tell a missing tool from a connection that dropped
// under it. The task fails for the reason that's true.
func TestHostLoop_ConnectionLostDuringTheToolCheck(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a")
	var lost atomic.Bool
	f.dead["a"] = lost.Load
	result := f.run(context.Background(), Config{CheckTask: func(context.Context, *host.Connection, TaskInfo) error {
		lost.Store(true)
		return noTool("a")
	}}, []string{"a"}, TaskInfo{Name: "one", Command: "true"})
	assert.Equal(t, []string{"one@none!"}, ranOn(result))
	assert.True(t, sshutil.IsConnectionLost(resultFor(t, result, "one").Error))
	assert.Equal(t, map[string]RequeueReason{"a": ConnectionLost}, f.reasons)
}

// A host that couldn't give its lock up is still locked by this run. When it
// gets work again, it must not wait for that lock.
func TestHostLoop_FailedReleaseIsTriedAgain(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a", "b")
	var refused atomic.Int32
	f.refuse["b"] = func(cmd string) bool {
		return f.ended(1) && sshtesting.LockCommand(cmd) == "remove_whole" && refused.Add(1) <= 1
	}
	check := func(_ context.Context, conn *host.Connection, task TaskInfo) error {
		if conn.Name == "a" && task.Name == "moves" {
			f.until("b fails to unlock", func() bool { return refused.Load() > 0 })
			return noTool("a")
		}
		return nil
	}
	f.dialing["b"] = func() { f.until("a is locked", func() bool { return f.isLocked("a") }) } // a gets moves
	result := f.run(context.Background(), Config{CheckTask: check}, []string{"a", "b"},
		TaskInfo{Name: "moves", Command: "true"}, TaskInfo{Name: "quick", Command: "true", AllowedHosts: []string{"b"}})

	assert.Equal(t, []string{"moves@b", "quick@b"}, ranOn(result))
	assert.Contains(t, f.warnings["b"], "couldn't release the lock on b")
	assert.Empty(t, f.waits)
	assert.False(t, f.isLocked("b"))
}

// A host that turns out to be down after fail-fast stopped the run takes no
// task with it, so there's none to report as moved.
func TestHostLoop_ConnectFailingAfterFailFastMovesNothing(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a", "b")
	f.down["b"] = true
	f.dialing["b"] = func() { f.until("a stopped the run", func() bool { return f.ended(1) && !f.isLocked("a") }) }
	result := f.run(context.Background(), Config{FailFast: true}, []string{"a", "b"},
		TaskInfo{Name: "one", Command: "exit 3"}, TaskInfo{Name: "two", Command: "true"}, TaskInfo{Name: "three", Command: "true"})

	assert.Equal(t, []string{"one@a!"}, ranOn(result))
	assert.Empty(t, f.reasons)
}
