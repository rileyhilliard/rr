package parallel

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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

// journal is a file that tasks and other runs append to, so a test can tell in
// which order they had a host.
type journal string

func newJournal(t *testing.T) journal {
	return journal(filepath.Join(t.TempDir(), "journal"))
}

// note is the shell command that appends word.
func (j journal) note(word string) string { return fmt.Sprintf("echo %s >> '%s'", word, string(j)) }

func (j journal) words(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(string(j))
	require.NoError(t, err)
	return strings.Fields(string(data))
}

// queueUp starts another run that waits for a host from dir, calls use once it
// has the host, and lets go of it. The test ends only after it's done.
func (f *lockFleet) queueUp(name, dir string, use func()) {
	f.t.Helper()
	f.queueUpWith(name, dir, func(*lock.Lock) { use() })
}

// queueUpWith is queueUp for a run that locks the host with opts, and looks at
// its lock.
func (f *lockFleet) queueUpWith(name, dir string, use func(*lock.Lock), opts ...lock.AcquireOption) {
	f.t.Helper()
	h := f.hosts[name]
	h.Dir = dir
	conn, err := f.connect(f.t.Context(), name, h)
	require.NoError(f.t, err)
	cfg := f.lockCfg
	cfg.Timeout = time.Hour
	done := make(chan struct{})
	go func() {
		defer close(done)
		held, err := lock.Acquire(conn, cfg, "short run", append(opts, lock.WithContext(f.t.Context()))...)
		if err != nil {
			return // the test is over
		}
		use(held)
		assert.NoError(f.t, held.Release())
	}()
	f.t.Cleanup(func() { <-done })
}

// untilQueued is the shell command that ends once a run waits for a host.
func (f *lockFleet) untilQueued(name string) string {
	return "until ls '" + filepath.Join(f.roots[name], "locks", "rr.queue") + "' 2>/dev/null | grep -q .; do sleep 0.02; done"
}

func (f *lockFleet) queueLength(name string) int {
	tickets, _ := os.ReadDir(filepath.Join(f.roots[name], "locks", "rr.queue"))
	return len(tickets)
}

// firstTask runs one task that starts another run behind itself and ends when
// that run is in line.
func (f *lockFleet) firstTask(name, dir string, j journal, use func()) (TaskInfo, func(context.Context, *host.Connection, TaskInfo) error) {
	task := TaskInfo{Name: "one", Command: f.untilQueued(name) + "; " + j.note("one")}
	queued := false
	return task, func(context.Context, *host.Connection, TaskInfo) error {
		if !queued { // the host is locked by now, so the other run has to wait
			queued = true
			f.queueUp(name, dir, use)
		}
		return nil
	}
}

// heldUntil keeps another run on its host until over is closed. It gives up
// when the test ends, so a run that waits for the host fails the test instead
// of hanging it.
func heldUntil(t *testing.T, over <-chan struct{}) func() {
	return func() {
		select {
		case <-over:
		case <-t.Context().Done():
		}
	}
}

func (f *lockFleet) yielded(name string) func() bool {
	return func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, y := range f.yields {
			if y == name {
				return true
			}
		}
		return false
	}
}

func appendTo(t *testing.T, j journal, word string) {
	t.Helper()
	file, err := os.OpenFile(string(j), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if assert.NoError(t, err) {
		_, err = file.WriteString(word + "\n")
		assert.NoError(t, err)
		assert.NoError(t, file.Close())
	}
}

// A run that waits for a host gets it after the current task, not after the
// whole run, and only once that task's files were pulled.
func TestYield_WaitingRunGoesBetweenTwoTasks(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a")
	j := newJournal(t)
	otherHadIt := make(chan time.Time, 1)
	one, startOther := f.firstTask("a", t.TempDir(), j, func() {
		f.until("a goes to the other run", f.yielded("a"))
		otherHadIt <- time.Now()
		appendTo(t, j, "short")
	})
	setup := newJournal(t)
	result := f.run(context.Background(), Config{
		CheckTask: startOther,
		Setup:     setup.note("setup"),
		AfterTask: func(_ context.Context, task TaskInfo, _ TaskResult) { appendTo(t, j, "pull-"+task.Name) },
	}, []string{"a"}, one, TaskInfo{Name: "two", Command: j.note("two")}, TaskInfo{Name: "three", Command: j.note("three")})

	assert.Equal(t, []string{"one@a", "three@a", "two@a"}, ranOn(result))
	assert.Equal(t, []string{"one", "pull-one", "short", "two", "pull-two", "three", "pull-three"}, j.words(t))
	assert.Equal(t, []string{"a"}, f.yields)
	assert.Positive(t, result.Timing.Hosts["a"].Queue, "time waiting to get the host back")
	during := <-otherHadIt
	for _, r := range result.TaskResults {
		assert.False(t, r.StartTime.Before(during) && r.StartTime.Add(r.Duration).After(during),
			"that wait is in the duration of %s, which estimates come from", r.TaskName)
	}
	assert.Empty(t, f.waits, "a yield isn't reported as a lock wait too")
	assert.Equal(t, []string{"setup"}, setup.words(t), "nobody synced to a directory rr runs in place")
}

// Its files would change under this run, so a run of the same directory waits
// until the end.
func TestYield_RunOfTheSameDirectoryWaitsForTheEnd(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a")
	j := newJournal(t)
	used := make(chan struct{})
	one, startOther := f.firstTask("a", f.hosts["a"].Dir, j, func() { appendTo(t, j, "short"); close(used) })
	result := f.run(context.Background(), Config{CheckTask: startOther}, []string{"a"}, one, TaskInfo{Name: "two", Command: j.note("two")})

	assert.Equal(t, 2, result.Passed)
	<-used
	assert.Equal(t, []string{"one", "two", "short"}, j.words(t))
	assert.Empty(t, f.yields)
}

// After its last task a host is given up for good, so there's nothing to come
// back for.
func TestYield_NotAfterTheLastTask(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a")
	j := newJournal(t)
	one, startOther := f.firstTask("a", t.TempDir(), j, func() {})
	result := f.run(context.Background(), Config{CheckTask: startOther}, []string{"a"}, one)
	assert.Equal(t, 1, result.Passed)
	assert.Empty(t, f.yields)
}

// The host has no task in hand while other runs use it. Another host does what
// is left, one that wasn't needed before included, and the run doesn't wait
// for the first host to come back.
func TestYield_OtherHostsFinishTheRunMeanwhile(t *testing.T) {
	for _, maxParallel := range []int{0, 1} {
		f := newLockFleet(t, time.Hour, "a", "b")
		if maxParallel == 0 { // both hosts start, so b has to leave a its first task
			f.dialing["b"] = func() { f.until("a goes to the other run", f.yielded("a")) }
		}
		runIsOver := make(chan struct{})
		one, startOther := f.firstTask("a", t.TempDir(), newJournal(t), heldUntil(t, runIsOver))
		check := func(ctx context.Context, conn *host.Connection, task TaskInfo) error {
			if conn.Name == "a" {
				return startOther(ctx, conn, task)
			}
			return nil
		}
		result := f.run(context.Background(), Config{MaxParallel: maxParallel, CheckTask: check}, []string{"a", "b"},
			one, TaskInfo{Name: "two", Command: "true"}, TaskInfo{Name: "three", Command: "true"})
		close(runIsOver)

		assert.Equal(t, []string{"one@a", "three@b", "two@b"}, ranOn(result), "max_parallel %d", maxParallel)
		assert.Empty(t, f.requeues)
		assert.Empty(t, f.warnings)
	}
}

// A refused task counts as a gap between two tasks as well.
func TestYield_AfterARefusedTask(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a")
	j := newJournal(t)
	check := func(_ context.Context, _ *host.Connection, task TaskInfo) error {
		if task.Name != "refused" {
			return nil
		}
		f.queueUp("a", t.TempDir(), func() { appendTo(t, j, "short") })
		f.until("the other run is in line", func() bool { return f.queueLength("a") > 0 })
		return noTool("a")
	}
	result := f.run(context.Background(), Config{CheckTask: check}, []string{"a"},
		TaskInfo{Name: "refused", Command: "true"}, TaskInfo{Name: "two", Command: j.note("two")})
	assert.Equal(t, []string{"refused@none!", "two@a"}, ranOn(result))
	assert.Equal(t, []string{"short", "two"}, j.words(t))
}

func TestYield_CtrlCWhileOtherRunsHaveTheHost(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runIsOver := make(chan struct{})
	one, startOther := f.firstTask("a", t.TempDir(), newJournal(t), heldUntil(t, runIsOver))
	f.when(f.yielded("a"), cancel)
	result := f.run(ctx, Config{CheckTask: startOther}, []string{"a"}, one, TaskInfo{Name: "two", Command: "true"})

	assert.Equal(t, []string{"one@a", "two@a!"}, ranOn(result))
	two := resultFor(t, result, "two")
	assert.True(t, errors.IsCode(two.Error, errors.ErrInterrupted), "got %v", two.Error)
	assert.False(t, two.Ran)
	assert.True(t, f.isLocked("a"), "the other run keeps the host")
	close(runIsOver)
}

// With max_parallel a host can be out of work for a while and come back to
// find another run on it. This run had the host before, so it waits for it
// longer than lock.timeout, which is for getting a host in the first place.
func TestYield_HostThatHadTheLockWaitsLongerThanTheTimeout(t *testing.T) {
	f := newLockFleet(t, 100*time.Millisecond, "a", "b")
	dir := t.TempDir()
	bStarted, bMayEnd := filepath.Join(dir, "started"), filepath.Join(dir, "end")
	exists := func(file string) func() bool {
		return func() bool { _, err := os.Stat(file); return err == nil }
	}
	// While the first run has a, b takes the only slot, so a has nothing to do
	// when it comes back and gives up its lock. The second run then gets a, and
	// keeps it for longer than the timeout once a has work again.
	one, startOther := f.firstTask("a", t.TempDir(), newJournal(t), func() { f.until("b has the slot", exists(bStarted)) })
	outOfWork := func() bool { // the order matters: a holds its place in line until it has the lock
		return exists(bStarted)() && f.queueLength("a") == 0 && !f.isLocked("a")
	}
	f.when(outOfWork, func() {
		f.queueUp("a", t.TempDir(), func() {
			assert.NoError(t, os.WriteFile(bMayEnd, nil, 0o600))
			f.until("a waits", f.waiting("a"))
			time.Sleep(3 * f.lockCfg.Timeout)
		})
	})
	one.AllowedHosts = []string{"a"}
	f.dialing["b"] = func() { f.until("a goes to the first run", f.yielded("a")) }
	check := func(ctx context.Context, conn *host.Connection, task TaskInfo) error {
		if conn.Name == "a" {
			return startOther(ctx, conn, task)
		}
		return nil
	}
	result := f.run(context.Background(), Config{MaxParallel: 1, CheckTask: check}, []string{"a", "b"}, one,
		TaskInfo{Name: "two", Command: "touch '" + bStarted + "'; until [ -e '" + bMayEnd + "' ]; do sleep 0.02; done", AllowedHosts: []string{"b"}},
		TaskInfo{Name: "three", Command: "true", AllowedHosts: []string{"a"}})

	assert.Equal(t, []string{"one@a", "three@a", "two@b"}, ranOn(result))
	assert.Empty(t, f.warnings)
}

// The next task syncs and sets up again after a yield, unless the sync marker
// shows that nobody else synced to the directory.
func TestYieldLock_KeepsTheSyncOnlyWhileTheMarkerIsTheSame(t *testing.T) {
	marker := func(content string) func(*testing.T, *lockFleet, string) {
		return func(t *testing.T, _ *lockFleet, file string) {
			if content != "" {
				require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
			}
		}
	}
	tests := []struct {
		name  string
		ours  string // the marker our sync left
		found func(t *testing.T, f *lockFleet, file string)
		keeps bool
	}{
		{"same", "mine", marker("mine"), true},
		{"another sync", "mine", marker("theirs"), false},
		{"can't be read", "mine", func(t *testing.T, f *lockFleet, file string) {
			marker("mine")(t, f, file)
			f.refuse["a"] = func(cmd string) bool { return strings.Contains(cmd, ".rr-source") }
		}, false},
		{"none, before and after", "", marker(""), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newLockFleet(t, time.Hour, "a")
			f.noSync["a"] = true // a host with a synced directory
			tt.found(t, f, filepath.Join(f.hosts["a"].Dir, ".rr-source"))
			orch := NewOrchestrator(nil, f.hosts, []string{"a"}, &config.ResolvedConfig{Project: &config.Config{Lock: f.lockCfg}}, Config{})
			orch.connect = f.connect
			w := &hostWorker{orchestrator: orch, hostName: "a", host: f.hosts["a"]}
			defer w.close()
			require.NoError(t, w.ensureConnection(t.Context()))
			require.NoError(t, w.acquireLock(t.Context(), func() {}))
			w.synced, w.marker = true, tt.ours
			w.setups.byCommand = map[string]error{"npm ci": nil}

			yielded := make(chan struct{})
			f.queueUp("a", t.TempDir(), heldUntil(t, yielded))
			f.until("the other run is in line", func() bool { return f.queueLength("a") > 0 })
			letGo, err := w.yieldLock(t.Context(), func() { close(yielded) })
			require.NoError(t, err)
			assert.True(t, letGo)

			assert.Equal(t, tt.keeps, w.synced)
			assert.Equal(t, tt.keeps, len(w.setups.byCommand) > 0)
		})
	}
}
