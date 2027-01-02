package parallel

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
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
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// rootedClient is a LocalClient with its own $LOCK_ROOT, so two hosts on this
// machine that share one lock.dir setting still have separate locks.
type rootedClient struct {
	*host.LocalClient
	root    string
	onClose func()                // called when rr closes the connection
	onExit  func()                // called when a subtask's command has ended
	dead    func() bool           // whether the connection has died, nil for never
	refuse  func(cmd string) bool // whether a command fails instead of running, nil for never
}

func (c *rootedClient) Close() error {
	if c.onClose != nil {
		c.onClose()
	}
	return c.LocalClient.Close()
}

func (c *rootedClient) SendRequest(name string, wantReply bool, payload []byte) (bool, []byte, error) {
	if c.dead != nil && c.dead() {
		return false, nil, io.EOF
	}
	return c.LocalClient.SendRequest(name, wantReply, payload)
}

func (c *rootedClient) ExecStreamContext(ctx context.Context, cmd string, stdout, stderr io.Writer) (int, error) {
	defer c.onExit()
	return c.LocalClient.ExecStreamContext(ctx, cmd, stdout, stderr)
}

func (c *rootedClient) Exec(cmd string) (stdout, stderr []byte, exitCode int, err error) {
	if c.refuse != nil && c.refuse(cmd) {
		return nil, []byte("refused"), 1, nil
	}
	return c.LocalClient.Exec("export LOCK_ROOT='" + c.root + "'; " + cmd)
}

// lockFleet is a set of hosts on this machine, each with a real lock.
type lockFleet struct {
	t       *testing.T
	roots   map[string]string
	hosts   map[string]config.Host
	down    map[string]bool
	onClose map[string]func()
	dialing map[string]func()                                    // runs before the host's dial answers
	dead    map[string]func() bool                               // whether the host's connection has died
	noSync  map[string]bool                                      // hosts rsync can't reach
	refuse  map[string]func(cmd string) bool                     // commands that fail on the host
	wrap    map[string]func(sshutil.SSHClient) sshutil.SSHClient // what changes the host's client, nil for none
	lockCfg config.LockConfig

	projectRoot string // the project on this machine, "" for the current directory

	mu       sync.Mutex
	finished int      // subtask commands that have ended
	waits    []string // hosts reported as waiting for a lock
	yields   []string // hosts reported as lent to another run
	warnings map[string]string
	requeues map[string]string // host -> subtask it handed on
	handed   []string          // each report of a requeue, as "host:subtask"
	reasons  map[string]RequeueReason
	causes   map[string]error // host -> why

	warningCount int // warnings can repeat for one host
}

func newLockFleet(t *testing.T, timeout time.Duration, names ...string) *lockFleet {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("local client uses a POSIX shell")
	}
	t.Cleanup(lock.SetRetryIntervalForTesting(20 * time.Millisecond))
	f := &lockFleet{
		t:        t,
		roots:    map[string]string{},
		hosts:    map[string]config.Host{},
		down:     map[string]bool{},
		onClose:  map[string]func(){},
		dialing:  map[string]func(){},
		dead:     map[string]func() bool{},
		noSync:   map[string]bool{},
		refuse:   map[string]func(string) bool{},
		wrap:     map[string]func(sshutil.SSHClient) sshutil.SSHClient{},
		lockCfg:  config.LockConfig{Enabled: true, Timeout: timeout, Stale: 10 * time.Minute, Dir: "$LOCK_ROOT/locks"},
		warnings: map[string]string{},
		requeues: map[string]string{},
		reasons:  map[string]RequeueReason{},
		causes:   map[string]error{},
	}
	for _, name := range names {
		f.roots[name] = t.TempDir()
		f.hosts[name] = config.Host{Local: true, Dir: t.TempDir()}
	}
	return f
}

func (f *lockFleet) connect(_ context.Context, name string, h config.Host) (*host.Connection, error) {
	if wait := f.dialing[name]; wait != nil {
		wait()
	}
	if f.down[name] {
		return nil, errors.New(errors.ErrSSH, "Couldn't connect to '"+name+"'", "Check the host.")
	}
	conn := host.NewLocalHostConnection(name, h)
	if f.noSync[name] {
		conn.Host.Local = false // so it's synced to over SSH
		conn.Alias = "rr-test-no-such-host.invalid"
	}
	conn.Client = &rootedClient{
		LocalClient: host.NewLocalClient(),
		root:        f.roots[name],
		onClose:     f.onClose[name],
		dead:        f.dead[name],
		refuse:      f.refuse[name],
		onExit: func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.finished++
		},
	}
	if wrap := f.wrap[name]; wrap != nil {
		conn.Client = wrap(conn.Client)
	}
	return conn, nil
}

// hold takes a host's lock as another run would.
func (f *lockFleet) hold(name string) *lock.Lock {
	f.t.Helper()
	conn, err := f.connect(f.t.Context(), name, f.hosts[name])
	require.NoError(f.t, err)
	held, err := lock.TryAcquire(conn, f.lockCfg, "other run")
	require.NoError(f.t, err)
	f.t.Cleanup(func() { _ = held.Release() })
	return held
}

func (f *lockFleet) waiting(name string) func() bool {
	return func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, w := range f.waits {
			if w == name {
				return true
			}
		}
		return false
	}
}

func (f *lockFleet) ended(n int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.finished >= n
}

// when calls do once cond holds, giving up at the end of the test.
func (f *lockFleet) when(cond func() bool, do func()) {
	go func() {
		for f.t.Context().Err() == nil {
			if cond() {
				do()
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
}

// run executes tasks over the hosts in order and fails the test if the run
// doesn't end within 20 seconds.
func (f *lockFleet) run(ctx context.Context, cfg Config, order []string, tasks ...TaskInfo) *Result {
	f.t.Helper()
	for i := range tasks {
		tasks[i].Index = i
	}
	cfg.OutputMode = OutputNone
	cfg.OnLockWait = func(name string, _ lock.Wait, _ string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.waits = append(f.waits, name)
	}
	cfg.OnYield = func(name string, _ lock.Wait) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.yields = append(f.yields, name)
	}
	cfg.OnLockWarn = func(name, msg string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.warningCount++
		f.warnings[name] = msg
	}
	cfg.OnRequeue = func(task, name string, reason RequeueReason, cause error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.requeues[name] = task
		f.handed = append(f.handed, name+":"+task)
		f.reasons[name] = reason
		f.causes[name] = cause
	}
	orch := NewOrchestrator(tasks, f.hosts, order, &config.ResolvedConfig{Project: &config.Config{Lock: f.lockCfg}, ProjectRoot: f.projectRoot}, cfg)
	orch.connect = f.connect

	type outcome struct {
		result *Result
		err    error
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan outcome, 1)
	go func() {
		result, err := orch.Run(ctx)
		done <- outcome{result, err}
	}()
	select {
	case o := <-done:
		require.NoError(f.t, o.err)
		return o.result
	case <-time.After(20 * time.Second):
		// Stop the run's commands before the test's directories go away.
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
		}
		f.t.Fatal("the run didn't end")
		return nil
	}
}

// ranOn lists "task@host" for each result, with "!" after a failed one.
func ranOn(r *Result) []string {
	out := make([]string, 0, len(r.TaskResults))
	for i := range r.TaskResults {
		tr := &r.TaskResults[i]
		s := tr.TaskName + "@" + tr.Host
		if !tr.Success() {
			s += "!"
		}
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func resultFor(t *testing.T, r *Result, task string) TaskResult {
	t.Helper()
	for i := range r.TaskResults {
		if r.TaskResults[i].TaskName == task {
			return r.TaskResults[i]
		}
	}
	t.Fatalf("no result for %s", task)
	return TaskResult{}
}

func TestLockedHost_OtherHostsFinishWithoutIt(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a", "b")
	f.hold("a")

	// b's subtasks can't finish until a is waiting for its lock.
	marker := filepath.Join(t.TempDir(), "a-waits")
	f.when(f.waiting("a"), func() { _ = os.WriteFile(marker, nil, 0o600) })
	untilAWaits := "while [ ! -e '" + marker + "' ]; do sleep 0.02; done"
	result := f.run(context.Background(), Config{}, []string{"a", "b"},
		TaskInfo{Name: "one", Command: untilAWaits}, TaskInfo{Name: "two", Command: untilAWaits}, TaskInfo{Name: "three", Command: "true"})

	assert.Equal(t, []string{"one@b", "three@b", "two@b"}, ranOn(result))
	assert.Equal(t, []string{"b"}, result.HostsUsed)
	assert.Equal(t, []string{"a"}, f.waits, "one wait reported for the locked host")
	assert.Empty(t, f.warnings, "ending the wait early is not a problem to report")
}

func TestLockedHost_JoinsWhenItsLockFrees(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a", "b")
	held := f.hold("a")

	// The subtask b takes first ends only once a has run the other one, so
	// the run can't end unless a joins. a's lock frees only once b has one,
	// so a can't run both.
	onA, onB := filepath.Join(t.TempDir(), "ran-on-a"), filepath.Join(t.TempDir(), "started-on-b")
	f.when(func() bool { _, err := os.Stat(onB); return err == nil && f.waiting("a")() }, func() { _ = held.Release() })
	either := `case "$PWD" in ` + f.hosts["a"].Dir + `) touch '` + onA + `';; *) touch '` + onB + `'; while [ ! -e '` + onA + `' ]; do sleep 0.02; done;; esac`
	result := f.run(context.Background(), Config{}, []string{"a", "b"},
		TaskInfo{Name: "one", Command: either}, TaskInfo{Name: "two", Command: either})

	assert.Equal(t, 2, result.Passed)
	sort.Strings(result.HostsUsed)
	assert.Equal(t, []string{"a", "b"}, result.HostsUsed)
}

func TestLockedHost_PinnedSubtaskWaitsForIt(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a", "b")
	held := f.hold("a")
	f.when(func() bool { return f.ended(1) && f.waiting("a")() }, func() { _ = held.Release() })

	result := f.run(context.Background(), Config{}, []string{"a", "b"},
		TaskInfo{Name: "pinned", Command: "true", AllowedHosts: []string{"a"}}, TaskInfo{Name: "any", Command: "true"})

	assert.Equal(t, []string{"any@b", "pinned@a"}, ranOn(result))
}

// Start a's lock timeout only once b has work, and keep b busy until a
// has joined the queue. Otherwise a can time out during b's dial.
func (f *lockFleet) waitWhileBWorks() Config {
	var busy atomic.Bool
	f.dialing["a"] = func() { f.until("b has a task", busy.Load) }
	return Config{CheckTask: func(_ context.Context, conn *host.Connection, _ TaskInfo) error {
		if conn.Name == "b" {
			busy.Store(true)
			f.until("a waits for its lock", f.waiting("a"))
		}
		return nil
	}}
}

// A host that's locked for longer than lock.timeout still helps out once it's
// free, as long as the run goes on elsewhere. It used to leave for good.
func TestLockedHost_JoinsAfterTimeoutWhileOthersWork(t *testing.T) {
	const timeout = 100 * time.Millisecond
	f := newLockFleet(t, timeout, "a", "b")
	held := f.hold("a")

	// b's subtask ends only once a has run the other one.
	onA := filepath.Join(t.TempDir(), "ran-on-a")
	f.when(f.waiting("a"), func() {
		time.Sleep(5 * timeout) // well past the limit
		_ = held.Release()
	})
	result := f.run(context.Background(), f.waitWhileBWorks(), []string{"a", "b"},
		TaskInfo{Name: "one", Command: "while [ ! -e '" + onA + "' ]; do sleep 0.02; done"},
		TaskInfo{Name: "two", Command: "touch '" + onA + "'"})

	assert.Equal(t, 2, result.Passed)
	assert.ElementsMatch(t, []string{"a", "b"}, result.HostsUsed)
	assert.Empty(t, f.warnings, "a never left the run")
}

// The timeout counts again once nobody else is left to work: here the last
// subtask is pinned to the locked host.
func TestLockedHost_TimesOutOnceTheOthersAreDone(t *testing.T) {
	f := newLockFleet(t, 100*time.Millisecond, "a", "b")
	f.hold("a")
	result := f.run(context.Background(), f.waitWhileBWorks(), []string{"a", "b"},
		TaskInfo{Name: "pinned", Command: "true", AllowedHosts: []string{"a"}}, TaskInfo{Name: "any", Command: "sleep 1.2"})

	assert.Equal(t, []string{"any@b", "pinned@a!"}, ranOn(result))
	assert.Regexp(t, `Lock timeout after [1-9][0-9]*s: `, f.warnings["a"], "reports the extended wait in whole seconds")
}

// Another host that waits for its lock doesn't count as at work, though it had
// it before. Here b does, for the task that a turns down.
func TestLockedHost_TimesOutWhileTheOthersOnlyWait(t *testing.T) {
	f := newLockFleet(t, 100*time.Millisecond, "a", "b", "c")
	f.hold("c")
	var onB atomic.Pointer[lock.Lock]
	check := func(_ context.Context, conn *host.Connection, task TaskInfo) error {
		if conn.Name == "a" && task.Name == "moves" {
			f.until("b runs its task and unlocks", func() bool { return f.ended(1) && !f.isLocked("b") })
			onB.Store(f.hold("b"))
			return noTool("a")
		}
		return nil
	}
	f.dialing["b"] = func() { f.until("a is locked", func() bool { return f.isLocked("a") }) } // a gets moves
	gaveUp := func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		// c can time out before b is held, if the others are slow to lock.
		return onB.Load() != nil && strings.Contains(f.warnings["c"], "Lock timeout")
	}
	f.when(gaveUp, func() { _ = onB.Load().Release() })
	result := f.run(context.Background(), Config{CheckTask: check}, []string{"a", "b", "c"},
		TaskInfo{Name: "moves", Command: "true"},
		TaskInfo{Name: "quick", Command: "true", AllowedHosts: []string{"b"}},
		TaskInfo{Name: "pinned", Command: "true", AllowedHosts: []string{"c"}})

	assert.Equal(t, []string{"moves@b", "pinned@c!", "quick@b"}, ranOn(result))
}

// A connection can die without closing, and whatever asks the host something
// then hangs. A subtask that times out meanwhile is reported all the same.
func TestLockedHost_ReportsATimeoutOnADeadConnection(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a")
	started := filepath.Join(t.TempDir(), "started")
	f.dead["a"] = func() bool { _, err := os.Stat(started); return err == nil }
	reported := make(chan struct{})
	f.refuse["a"] = func(cmd string) bool {
		if !f.dead["a"]() || sshtesting.LockCommand(cmd) != "read_holder" {
			return false
		}
		select {
		case <-reported:
		case <-time.After(5 * time.Second):
			t.Error("the result waits for the host")
		}
		return true
	}
	result := f.run(context.Background(), Config{OnTaskDone: func(TaskResult) { close(reported) }}, []string{"a"},
		TaskInfo{Name: "hangs", Command: "touch '" + started + "'; sleep 10", Timeout: 300 * time.Millisecond})
	require.Len(t, result.TaskResults, 1)
	assert.Equal(t, config.TimeoutExitCode, result.TaskResults[0].ExitCode)
}

// The same goes for a sync that fails because the connection died: another host
// gets the subtask right away.
func TestLockedHost_HandsOnATaskWhoseSyncDiedWithTheConnection(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a", "b")
	f.noSync["a"] = true
	var died atomic.Bool
	f.dead["a"] = died.Load
	f.refuse["a"] = func(cmd string) bool {
		if strings.Contains(cmd, `mv -f "$new" "$marker"`) { // the last command before rsync
			died.Store(true)
			return false
		}
		if !died.Load() || sshtesting.LockCommand(cmd) != "read_holder" {
			return false
		}
		assert.True(t, f.requeued("a")(), "the subtask waits for the dead host")
		return true
	}
	result := f.run(context.Background(), Config{MaxParallel: 1}, []string{"a", "b"}, TaskInfo{Name: "one", Command: "true"})
	assert.True(t, died.Load())
	assert.Equal(t, []string{"one@b"}, ranOn(result))
}

// A host that goes to another run while a subtask's files are pulled may have
// sent that run's files. The subtask passed all the same.
func TestLockedHost_LostDuringThePull(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a")
	result := f.run(context.Background(), Config{AfterTask: func(context.Context, TaskInfo, TaskResult) {
		require.NoError(t, os.RemoveAll(filepath.Join(f.roots["a"], "locks", "rr.lock")))
	}}, []string{"a"}, TaskInfo{Name: "one", Command: "true", Pull: []config.PullItem{{Src: "report.txt"}}})
	require.Len(t, result.TaskResults, 1)
	assert.True(t, result.TaskResults[0].Success())
	assert.True(t, result.TaskResults[0].LockLost)
}

// A Ctrl+C that comes after the last subtask, during its pull for example, cut
// nothing off: what failed failed by itself.
func TestLockedHost_StoppedAfterTheLastTask(t *testing.T) {
	for _, hosts := range [][]string{{"a"}, nil} {
		f := newLockFleet(t, time.Hour, "a")
		ctx, stop := context.WithCancel(context.Background())
		result := f.run(ctx, Config{OnTaskDone: func(TaskResult) { stop() }}, hosts, TaskInfo{Name: "one", Command: "exit 7"})
		require.Len(t, result.TaskResults, 1)
		assert.Equal(t, 7, result.TaskResults[0].ExitCode)
		assert.False(t, result.Stopped, "hosts %v", hosts)
	}
}

func TestLockedHost_TimeoutFailsWhatNoHostCanRun(t *testing.T) {
	t.Run("every host locked", func(t *testing.T) {
		f := newLockFleet(t, 100*time.Millisecond, "a", "b")
		f.hold("a")
		f.hold("b")
		result := f.run(context.Background(), Config{}, []string{"a", "b"},
			TaskInfo{Name: "one", Command: "true"}, TaskInfo{Name: "two", Command: "true"}, TaskInfo{Name: "three", Command: "true"})
		require.Len(t, result.TaskResults, 3)
		assert.Equal(t, 3, result.Failed)
		for _, tr := range result.TaskResults {
			assert.True(t, errors.IsCode(tr.Error, errors.ErrLock), "%s: %v", tr.TaskName, tr.Error)
		}
	})

	t.Run("max_parallel starts on the locked host, and a spare takes over", func(t *testing.T) {
		f := newLockFleet(t, 100*time.Millisecond, "a", "b")
		f.hold("a")
		result := f.run(context.Background(), Config{MaxParallel: 1}, []string{"a", "b"},
			TaskInfo{Name: "one", Command: "true"}, TaskInfo{Name: "two", Command: "true"})
		assert.Equal(t, []string{"one@b", "two@b"}, ranOn(result))
	})

	t.Run("subtask pinned to the locked host", func(t *testing.T) {
		f := newLockFleet(t, 100*time.Millisecond, "a", "b")
		f.hold("a")
		result := f.run(context.Background(), Config{}, []string{"a", "b"},
			TaskInfo{Name: "pinned", Command: "true", AllowedHosts: []string{"a"}}, TaskInfo{Name: "any", Command: "sleep 0.5"})
		assert.Equal(t, []string{"any@b", "pinned@a!"}, ranOn(result))
		assert.True(t, errors.IsCode(resultFor(t, result, "pinned").Error, errors.ErrLock))
	})
}

// A host still waiting for its lock doesn't keep the run open for a subtask
// it may not run.
func TestLockedHost_StopsWaitingWhenOnlyOtherHostsTasksRemain(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a", "b", "c")
	f.hold("a")
	f.down["b"] = true

	result := f.run(context.Background(), Config{}, []string{"a", "b", "c"},
		TaskInfo{Name: "any", Command: "true", AllowedHosts: []string{"a", "c"}},
		TaskInfo{Name: "pinned", Command: "true", AllowedHosts: []string{"b"}},
		TaskInfo{Name: "pinned-too", Command: "true", AllowedHosts: []string{"b"}})

	assert.Equal(t, []string{"any@c", "pinned-too@none!", "pinned@none!"}, ranOn(result))
}

// Taking a lock blocks other runs on that host, so a host no subtask may run
// on is left alone, and doesn't use up a max_parallel slot.
func TestHostNoSubtaskMayRunOn_IsNeverLocked(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a", "b", "c")
	var dialed atomic.Bool
	f.dialing["a"] = func() { dialed.Store(true) }

	result := f.run(context.Background(), Config{MaxParallel: 1}, []string{"a", "b", "c"},
		TaskInfo{Name: "one", Command: "true", AllowedHosts: []string{"b"}},
		TaskInfo{Name: "two", Command: "true", AllowedHosts: []string{"b", "c"}})

	assert.Equal(t, []string{"one@b", "two@b"}, ranOn(result))
	assert.False(t, dialed.Load(), "rr connected to a host it had no use for")
}

func TestPinToUnknownHost_FailsTheSubtask(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a")
	result := f.run(context.Background(), Config{}, []string{"a"},
		TaskInfo{Name: "lost", Command: "true", AllowedHosts: []string{"elsewhere"}})

	assert.Equal(t, []string{"lost@none!"}, ranOn(result))
	data, err := json.Marshal(result.Timing.Tasks)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"task":"lost","host":"none","exec_s":0}]`, string(data))
	assert.ErrorContains(t, result.TaskResults[0].Error, "no available host allowed for this task")
}

func TestLockedHost_FailFastEndsTheWait(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a", "b")
	f.hold("a")

	result := f.run(context.Background(), Config{FailFast: true}, []string{"a", "b"},
		TaskInfo{Name: "one", Command: "sleep 0.3; exit 3"}, TaskInfo{Name: "two", Command: "true"}, TaskInfo{Name: "three", Command: "true"})

	assert.Equal(t, []string{"one@b!"}, ranOn(result))
	assert.Equal(t, 2, result.Skipped)
	assert.Equal(t, 3, result.TaskResults[0].ExitCode)
}

func TestLockedHost_FailFastCountsOnlyPendingTasks(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a", "b")
	started := filepath.Join(t.TempDir(), "started")
	result := f.run(context.Background(), Config{FailFast: true}, []string{"a", "b"},
		TaskInfo{Name: "fail", AllowedHosts: []string{"a"}, Command: "until [ -e '" + started + "' ]; do sleep 0.1; done; exit 3"},
		TaskInfo{Name: "busy", AllowedHosts: []string{"b"}, Command: "touch '" + started + "'; sleep 30"},
		TaskInfo{Name: "pending", Command: "true"})

	assert.Equal(t, 3, resultFor(t, result, "fail").ExitCode)
	assert.True(t, resultFor(t, result, "busy").Ran)
	assert.ErrorContains(t, resultFor(t, result, "busy").Error, "stopped because another one failed")
	assert.False(t, result.Stopped, "fail_fast isn't the user stopping the run")
	assert.Equal(t, 2, result.Failed)
	assert.Equal(t, 1, result.Skipped)
}

func TestLockedHost_CancelReportsUnstartedSubtasks(t *testing.T) {
	t.Run("every host waiting", func(t *testing.T) {
		f := newLockFleet(t, time.Hour, "a", "b")
		f.hold("a")
		f.hold("b")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f.when(func() bool { return f.waiting("a")() && f.waiting("b")() }, cancel)
		result := f.run(ctx, Config{}, []string{"a", "b"},
			TaskInfo{Name: "one", Command: "true"}, TaskInfo{Name: "two", Command: "true"}, TaskInfo{Name: "three", Command: "true"})
		require.Len(t, result.TaskResults, 3)
		for _, tr := range result.TaskResults {
			assert.True(t, errors.IsCode(tr.Error, errors.ErrInterrupted), "%s: %v", tr.TaskName, tr.Error)
			assert.True(t, stderrors.Is(tr.Error, context.Canceled))
			assert.Contains(t, tr.Error.Error(), "waiting for the lock on")
		}
	})

	// The other subtask passed, so without a result for the pinned one the
	// run would look like a success.
	t.Run("pinned subtask still waiting after the rest passed", func(t *testing.T) {
		f := newLockFleet(t, time.Hour, "a", "b")
		f.hold("a")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f.when(func() bool { return f.ended(1) && f.waiting("a")() }, cancel)
		result := f.run(ctx, Config{}, []string{"a", "b"},
			TaskInfo{Name: "pinned", Command: "true", AllowedHosts: []string{"a"}}, TaskInfo{Name: "any", Command: "true"})
		assert.Equal(t, []string{"any@b", "pinned@a!"}, ranOn(result))
		assert.True(t, errors.IsCode(resultFor(t, result, "pinned").Error, errors.ErrInterrupted))
	})

	t.Run("fail_fast doesn't hide them", func(t *testing.T) {
		f := newLockFleet(t, time.Hour, "a")
		started := filepath.Join(t.TempDir(), "started")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f.when(func() bool { _, err := os.Stat(started); return err == nil }, cancel)
		result := f.run(ctx, Config{FailFast: true}, []string{"a"},
			TaskInfo{Name: "one", Command: "touch '" + started + "'; sleep 30"}, TaskInfo{Name: "two", Command: "true"})
		assert.Zero(t, result.Skipped)
		assert.Equal(t, []string{"one@a!", "two@none!"}, ranOn(result))
		assert.True(t, errors.IsCode(resultFor(t, result, "two").Error, errors.ErrInterrupted))
	})

	t.Run("bare local run", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		result, err := NewOrchestrator([]TaskInfo{{Name: "one", Command: "true"}, {Name: "two", Index: 1, Command: "true"}},
			nil, nil, nil, Config{OutputMode: OutputNone}).Run(ctx)
		require.NoError(t, err)
		assert.Equal(t, []string{"one@none!", "two@none!"}, ranOn(result))
		assert.True(t, errors.IsCode(result.TaskResults[0].Error, errors.ErrInterrupted))
	})
}

func TestUnreachableHost_ReportedWithoutHoldingSubtasks(t *testing.T) {
	t.Run("names a queued subtask", func(t *testing.T) {
		f := newLockFleet(t, time.Hour, "a", "b")
		f.down["a"] = true
		result := f.run(context.Background(), Config{}, []string{"a", "b"},
			TaskInfo{Name: "one", Command: "sleep 0.2"}, TaskInfo{Name: "two", Command: "true"}, TaskInfo{Name: "three", Command: "true"})
		assert.Equal(t, []string{"one@b", "three@b", "two@b"}, ranOn(result))
		require.Contains(t, f.requeues, "a")
		assert.NotEmpty(t, f.requeues["a"])
	})

	t.Run("doesn't name a subtask pinned elsewhere", func(t *testing.T) {
		f := newLockFleet(t, time.Hour, "a", "b", "c")
		f.down["a"] = true
		f.dialing["a"] = func() { // a's dial fails once c has run the subtask a could have
			for !f.ended(1) {
				time.Sleep(5 * time.Millisecond)
			}
		}
		f.hold("b")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f.when(func() bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			_, reported := f.requeues["a"]
			return reported
		}, cancel)
		f.run(ctx, Config{}, []string{"a", "b", "c"},
			TaskInfo{Name: "any", Command: "true", AllowedHosts: []string{"a", "c"}},
			TaskInfo{Name: "pinned", Command: "true", AllowedHosts: []string{"b"}}, TaskInfo{Name: "pinned-too", Command: "true", AllowedHosts: []string{"b"}})
		assert.Equal(t, map[string]string{"a": ""}, f.requeues)
	})

	t.Run("still reported when nothing is queued", func(t *testing.T) {
		f := newLockFleet(t, time.Hour, "a", "b")
		f.down["a"] = true
		done := filepath.Join(t.TempDir(), "done")
		f.dialing["a"] = func() { // a's dial fails only after b has run everything
			for {
				if _, err := os.Stat(done); err == nil {
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
		}
		result := f.run(context.Background(), Config{}, []string{"a", "b"},
			TaskInfo{Name: "one", Command: "true"}, TaskInfo{Name: "two", Command: "touch '" + done + "'"})
		assert.Equal(t, []string{"one@b", "two@b"}, ranOn(result))
		assert.Equal(t, map[string]string{"a": ""}, f.requeues)
	})
}

func TestTimingLateHost(t *testing.T) {
	start := time.Now()
	f := newLockFleet(t, time.Hour, "a", "b")
	held := f.hold("a")
	f.when(func() bool { return f.ended(2) && f.waiting("a")() }, func() {
		assert.NoError(t, held.Release())
	})

	result := f.run(t.Context(), Config{StartTime: start}, []string{"a", "b"},
		TaskInfo{Name: "late", Command: "true", AllowedHosts: []string{"a"}},
		TaskInfo{Name: "shard-1", Command: "true", AllowedHosts: []string{"b"}},
		TaskInfo{Name: "shard-2", Command: "true", AllowedHosts: []string{"b"}})
	require.Equal(t, 3, result.Passed)
	timing := result.Timing
	require.Len(t, timing.Tasks, 3)
	var total float64
	for i, name := range []string{"late", "shard-1", "shard-2"} {
		task := timing.Tasks[i]
		assert.Equal(t, name, task.Task)
		require.NotNil(t, task.Start)
		tr := resultFor(t, result, name)
		assert.InDelta(t, tr.StartTime.Sub(start).Seconds(), *task.Start, 0.00051, "offset from invocation for %s", name)
		assert.InDelta(t, tr.Duration.Seconds(), task.Exec, 0.00051)
		total += task.Exec
	}
	assert.Greater(t, *timing.Tasks[2].Start, *timing.Tasks[1].Start)
	assert.Positive(t, timing.Hosts["a"].Queue)
	assert.Zero(t, timing.Hosts["b"].Queue)
	assert.InDelta(t, total, timing.Exec, 0.00001)
	assert.InDelta(t, timing.Tasks[1].Exec+timing.Tasks[2].Exec, timing.Hosts["b"].Exec, 0.00001)
}
