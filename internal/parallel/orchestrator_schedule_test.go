package parallel

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
)

// noTool is what CheckTask returns for a host that misses a task's tool.
func noTool(hostName string) error {
	return errors.New(errors.ErrDependency, "Missing node on "+hostName, "Install it.")
}

// refuseOn returns a CheckTask that turns down every task on one host.
func refuseOn(hostName string) func(context.Context, *host.Connection, TaskInfo) error {
	return func(_ context.Context, conn *host.Connection, _ TaskInfo) error {
		if conn.Name == hostName {
			return noTool(hostName)
		}
		return nil
	}
}

// With max_parallel: 1 the run starts on host a alone, so whatever keeps a
// from running tasks has to bring in b.
func TestRun_SpareHostStepsIn(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		fail func(f *lockFleet)
	}{
		{"for a host that refuses every task", Config{MaxParallel: 1, CheckTask: refuseOn("a")}, func(*lockFleet) {}},
		{"for a host that can't be reached", Config{MaxParallel: 1}, func(f *lockFleet) { f.down["a"] = true }},
		{"for a host that can't be synced", Config{MaxParallel: 1}, func(f *lockFleet) { f.noSync["a"] = true }},
		{"for a locked host", Config{MaxParallel: 1}, func(f *lockFleet) { f.hold("a") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newLockFleet(t, time.Hour, "a", "b")
			tt.fail(f)
			result := f.run(context.Background(), tt.cfg, []string{"a", "b"},
				TaskInfo{Name: "one", Command: "true"}, TaskInfo{Name: "two", Command: "true"}, TaskInfo{Name: "three", Command: "true"})
			assert.Equal(t, []string{"one@b", "three@b", "two@b"}, ranOn(result))
		})
	}
}

// Losing one host can leave two tasks that each need a different unused one.
func TestRun_SpareHostsCoverEveryPinnedTask(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a", "b", "c")
	f.down["a"] = true
	result := f.run(context.Background(), Config{MaxParallel: 1}, []string{"a", "b", "c"},
		TaskInfo{Name: "one", Command: "true", AllowedHosts: []string{"a", "b"}},
		TaskInfo{Name: "two", Command: "true", AllowedHosts: []string{"a", "c"}})
	assert.Equal(t, []string{"one@b", "two@c"}, ranOn(result))
}

func TestRun_EveryTaskFailsOnceWhenNoHostIsLeft(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		fail func(f *lockFleet)
		want []string // the codes a task may end with
	}{
		{"both unreachable", Config{MaxParallel: 1}, func(f *lockFleet) { f.down["a"], f.down["b"] = true, true }, []string{errors.ErrSSH}},
		{"one refuses, the other is unreachable", Config{MaxParallel: 1, CheckTask: refuseOn("a")}, func(f *lockFleet) { f.down["b"] = true }, []string{errors.ErrSSH, errors.ErrDependency}},
		{"both can't be synced", Config{MaxParallel: 1}, func(f *lockFleet) { f.noSync["a"], f.noSync["b"] = true, true }, []string{errors.ErrSync}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newLockFleet(t, time.Hour, "a", "b")
			tt.fail(f)
			result := f.run(context.Background(), tt.cfg, []string{"a", "b"},
				TaskInfo{Name: "one", Command: "true"}, TaskInfo{Name: "two", Command: "true"})
			assert.Equal(t, []string{"one@none!", "two@none!"}, ranOn(result))
			for i := range result.TaskResults {
				tr := &result.TaskResults[i]
				assert.Equal(t, 1, tr.ExitCode)
				assert.Contains(t, tr.Error.Error(), "all hosts unavailable")
				var cause *errors.Error
				require.ErrorAs(t, tr.Error, &cause)
				assert.Contains(t, tt.want, cause.Code)
			}
		})
	}
}

func TestRun_FailedTaskNamesItsOwnHostsCause(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a", "b")
	f.down["a"] = true
	f.dialing["b"] = func() { // so b's cause comes last
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			f.mu.Lock()
			reported := f.causes["a"] != nil
			f.mu.Unlock()
			if reported {
				return
			}
		}
	}
	result := f.run(context.Background(), Config{CheckTask: refuseOn("b")}, []string{"a", "b"},
		TaskInfo{Name: "for-a", Command: "true", AllowedHosts: []string{"a"}},
		TaskInfo{Name: "for-b", Command: "true", AllowedHosts: []string{"b"}},
		TaskInfo{Name: "for-either", Command: "true", AllowedHosts: []string{"a", "b"}})

	forA, forB, forEither := resultFor(t, result, "for-a"), resultFor(t, result, "for-b"), resultFor(t, result, "for-either")
	assert.Contains(t, forA.Error.Error(), "no available host allowed for this task (hosts: [a])")
	assert.Contains(t, forA.Error.Error(), "Couldn't connect to 'a'")
	assert.True(t, errors.IsCode(forA.Error, errors.ErrSSH))
	assert.Contains(t, forB.Error.Error(), "Missing node on b")
	assert.True(t, errors.IsCode(forB.Error, errors.ErrDependency))
	assert.True(t, errors.IsCode(forEither.Error, errors.ErrDependency), "the latest cause among its hosts: %v", forEither.Error)
}

func TestRun_MissingToolKeepsOnlyThatTaskOffTheHost(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a", "b")
	refused := make(chan struct{})
	f.dialing["b"] = func() { <-refused } // so a is the one offered needs-tool first
	check := func(_ context.Context, conn *host.Connection, task TaskInfo) error {
		if conn.Name == "a" && task.Name == "needs-tool" {
			close(refused)
			return noTool("a")
		}
		return nil
	}
	// needs-tool ends only once a has run the other task.
	marker := filepath.Join(t.TempDir(), "plain-ran-on-a")
	result := f.run(context.Background(), Config{CheckTask: check}, []string{"a", "b"},
		TaskInfo{Name: "needs-tool", Command: "while [ ! -e '" + marker + "' ]; do sleep 0.02; done"},
		TaskInfo{Name: "plain", Command: "touch '" + marker + "'"})

	assert.Equal(t, []string{"needs-tool@b", "plain@a"}, ranOn(result))
	assert.Equal(t, map[string]string{"a": "needs-tool"}, f.requeues)
}

// Issue #291: a short task pinned to one host waited behind long tasks that
// could have run anywhere, and then ran last on its own.
func TestRun_StartsPinnedAndLongTasksFirst(t *testing.T) {
	startOrder := func(result *Result, hostName string) []string {
		var ran []TaskResult
		for i := range result.TaskResults {
			if result.TaskResults[i].Host == hostName {
				ran = append(ran, result.TaskResults[i])
			}
		}
		sort.Slice(ran, func(i, j int) bool { return ran[i].StartTime.Before(ran[j].StartTime) })
		names := make([]string, len(ran))
		for i := range ran {
			names[i] = ran[i].TaskName
		}
		return names
	}

	t.Run("one host", func(t *testing.T) {
		f := newLockFleet(t, time.Hour, "a")
		result := f.run(context.Background(), Config{}, []string{"a"},
			TaskInfo{Name: "short", Command: "true", Estimate: time.Second},
			TaskInfo{Name: "long", Command: "true", Estimate: time.Minute},
			TaskInfo{Name: "new", Command: "true"},
			TaskInfo{Name: "pinned", Command: "true", Estimate: time.Second, AllowedHosts: []string{"a"}})
		assert.Equal(t, []string{"pinned", "new", "long", "short"}, startOrder(result, "a"))
	})

	t.Run("the pinned task's host runs it before any other", func(t *testing.T) {
		f := newLockFleet(t, time.Hour, "a", "b")
		result := f.run(context.Background(), Config{}, []string{"a", "b"},
			TaskInfo{Name: "long-1", Command: "sleep 0.1", Estimate: 3 * time.Minute},
			TaskInfo{Name: "long-2", Command: "sleep 0.1", Estimate: 2 * time.Minute},
			TaskInfo{Name: "long-3", Command: "sleep 0.1", Estimate: time.Minute},
			TaskInfo{Name: "pinned", Command: "true", Estimate: time.Second, AllowedHosts: []string{"b"}})
		require.Equal(t, 4, result.Passed)
		assert.Equal(t, "pinned", startOrder(result, "b")[0])
	})
}

// A pinned task gets its host a worker beyond max_parallel, so the limit has
// to count running tasks rather than workers.
func TestRun_MaxParallelLimitsRunningTasks(t *testing.T) {
	f := newLockFleet(t, time.Hour, "a", "b", "c")
	running := t.TempDir()
	seen := filepath.Join(t.TempDir(), "seen")
	var tasks []TaskInfo
	for i := range 9 {
		tasks = append(tasks, TaskInfo{
			Name:         fmt.Sprintf("task-%d", i),
			Command:      fmt.Sprintf("touch '%[1]s/%[2]d'; ls '%[1]s' | wc -l >> '%[3]s'; sleep 0.1; rm '%[1]s/%[2]d'", running, i, seen),
			AllowedHosts: []string{[]string{"a", "b", "c"}[i%3]},
		})
	}
	result := f.run(context.Background(), Config{MaxParallel: 2}, []string{"a", "b", "c"}, tasks...)

	assert.Equal(t, 9, result.Passed)
	counts, err := os.ReadFile(seen)
	require.NoError(t, err)
	most := 0
	for _, line := range strings.Fields(string(counts)) {
		count, err := strconv.Atoi(line)
		require.NoError(t, err)
		most = max(most, count)
	}
	assert.Equal(t, 2, most)
}

func TestRun_HostReached(t *testing.T) {
	tests := []struct {
		name string
		fail func(f *lockFleet)
		want bool
	}{
		{"every host unreachable", func(f *lockFleet) { f.down["a"], f.down["b"] = true, true }, false},
		{"one host answered but its sync failed", func(f *lockFleet) { f.noSync["a"], f.down["b"] = true, true }, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newLockFleet(t, time.Hour, "a", "b")
			tt.fail(f)
			result := f.run(context.Background(), Config{}, []string{"a", "b"}, TaskInfo{Name: "one", Command: "true"}, TaskInfo{Name: "two", Command: "true"})
			assert.Equal(t, 2, result.Failed)
			assert.Equal(t, tt.want, result.HostReached)
		})
	}
}

// With no hosts, tasks run here in config order and AfterTask still gets each
// one that ran.
func TestRunLocal_CallsAfterTask(t *testing.T) {
	var after []string
	cfg := Config{OutputMode: OutputNone, AfterTask: func(_ context.Context, task TaskInfo, result TaskResult) {
		after = append(after, fmt.Sprintf("%s:%d", task.Name, result.ExitCode))
	}}
	tasks := []TaskInfo{
		{Name: "one", Index: 0, Command: "exit 3", Estimate: time.Second},
		{Name: "two", Index: 1, Command: "true", Estimate: time.Minute},
	}
	_, err := NewOrchestrator(tasks, nil, nil, nil, cfg).Run(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{"one:3", "two:0"}, after)

	after = nil
	cfg.Setup = "exit 1"
	_, err = NewOrchestrator(tasks, nil, nil, nil, cfg).Run(context.Background())
	require.NoError(t, err)
	assert.Empty(t, after, "nothing ran, so there's nothing to follow up on")
}

// Issue #364: hosts that differ in speed get the tasks they're quick at, with
// what the scheduler expected in the timing.
func TestRun_PlacesTasksByHostEstimates(t *testing.T) {
	quickOnA := func() []TaskInfo {
		tasks := browserAndLint()
		for i := range tasks {
			tasks[i].Command = "sleep 0.3"
		}
		return tasks
	}

	t.Run("each host up", func(t *testing.T) {
		f := newLockFleet(t, time.Hour, "a", "b")
		result := f.run(context.Background(), Config{}, []string{"b", "a"}, quickOnA()...)
		assert.Equal(t, []string{"browser@a", "lint@b"}, ranOn(result))
		assert.Equal(t, &TaskEstimate{Exec: 12, Source: "host", Samples: 1}, result.Timing.Tasks[0].Estimate)
		assert.Equal(t, &TaskEstimate{Exec: 40, Source: "host", Samples: 1}, result.Timing.Tasks[1].Estimate)
	})

	t.Run("the quick host is unreachable today", func(t *testing.T) {
		f := newLockFleet(t, time.Hour, "a", "b")
		f.down["a"] = true
		result := f.run(context.Background(), Config{}, []string{"a", "b"}, quickOnA()...)
		assert.Equal(t, []string{"browser@b", "lint@b"}, ranOn(result))
	})

	t.Run("the quick host stays locked", func(t *testing.T) {
		f := newLockFleet(t, time.Hour, "a", "b")
		f.hold("a")
		result := f.run(context.Background(), Config{}, []string{"a", "b"}, quickOnA()...)
		assert.Equal(t, []string{"browser@b", "lint@b"}, ranOn(result))
	})
}
