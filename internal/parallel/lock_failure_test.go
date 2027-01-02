package parallel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	rrerrors "github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/pkg/sshutil"
	sshtesting "github.com/rileyhilliard/rr/pkg/sshutil/testing"
)

// twoLocalHosts returns hosts "a" and "b", both this machine, and a project
// that keeps their lock under a temp dir.
func twoLocalHosts(t *testing.T) (map[string]config.Host, *config.ResolvedConfig) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("local client uses a POSIX shell")
	}
	hosts := map[string]config.Host{
		"a": {Local: true, Dir: t.TempDir()},
		"b": {Local: true, Dir: t.TempDir()},
	}
	return hosts, &config.ResolvedConfig{Project: &config.Config{Lock: config.LockConfig{
		Enabled: true, Timeout: 10 * time.Second, Stale: time.Minute, Dir: filepath.Join(t.TempDir(), "locks"),
	}}}
}

func subtasks(n int) []TaskInfo {
	tasks := make([]TaskInfo, n)
	for i := range tasks {
		tasks[i] = TaskInfo{Name: fmt.Sprintf("t%d", i), Index: i, Command: "true"}
	}
	return tasks
}

// runTasks runs the tasks and checks every one has a result.
func runTasks(t *testing.T, tasks []TaskInfo, hosts map[string]config.Host, resolved *config.ResolvedConfig, cfg Config) *Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	result, err := NewOrchestrator(tasks, hosts, []string{"a", "b"}, resolved, cfg).Run(ctx)
	require.NoError(t, err)
	require.NoError(t, ctx.Err(), "the run hung")
	require.Len(t, result.TaskResults, len(tasks), "every subtask is accounted for")
	return result
}

// firstHostCannotLock makes mkdir -p of lock.dir fail for the first host that
// gets there, after running the shell in before. set -C picks the first host,
// because uutils mkdir (Ubuntu 26) can tell two racing callers they both
// created a directory.
func firstHostCannotLock(t *testing.T, before string) {
	t.Helper()
	realMkdir, err := exec.LookPath("mkdir")
	require.NoError(t, err)
	bin, first := t.TempDir(), filepath.Join(t.TempDir(), "first")
	require.NoError(t, os.WriteFile(filepath.Join(bin, "mkdir"), []byte(fmt.Sprintf(`#!/bin/sh
if [ "$1" = -p ] && (set -C; : > %[2]q) 2>/dev/null; then
  %[3]s
  echo "mkdir: No space left on device" >&2
  exit 1
fi
exec %[1]q "$@"
`, realMkdir, first, before)), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// A host that can't create its lock fails in no time, so it would work
// through the queue while a good host is still syncing. Its subtask goes back
// to the queue instead, the host drops out, and the good host runs them all.
func TestOrchestrator_HostThatCannotLockHandsItsWorkOver(t *testing.T) {
	hosts, resolved := twoLocalHosts(t)

	firstHostCannotLock(t, "")

	var mu sync.Mutex
	var requeued []error
	result := runTasks(t, subtasks(20), hosts, resolved, Config{OnRequeue: func(_, _ string, _ RequeueReason, cause error) {
		mu.Lock()
		defer mu.Unlock()
		requeued = append(requeued, cause)
	}})

	assert.Equal(t, 20, result.Passed)
	assert.Len(t, result.HostsUsed, 1, "only the good host ran anything")
	require.Len(t, requeued, 1)
	assert.True(t, rrerrors.IsCode(requeued[0], rrerrors.ErrLockFailed), "got %v", requeued[0])
}

// With no host left to take over, each subtask fails with the lock error and
// its code, whichever way it got stuck: tried, still queued, or queued for a
// host that never got a worker.
func TestOrchestrator_NoHostCanLock(t *testing.T) {
	pinned := subtasks(3)
	for i := range pinned {
		pinned[i].AllowedHosts = []string{"b"}
	}
	tests := []struct {
		name  string
		tasks []TaskInfo
		cfg   Config
	}{
		{"all hosts", subtasks(20), Config{}},
		{"one worker", subtasks(5), Config{MaxParallel: 1}},
		{"pinned to one host", pinned, Config{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hosts, resolved := twoLocalHosts(t)
			lockBase := resolved.Project.Lock.Dir
			require.NoError(t, os.MkdirAll(lockBase, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(lockBase, "rr.lock"), nil, 0o644), "a file where the lock directory goes")

			result := runTasks(t, tt.tasks, hosts, resolved, tt.cfg)

			assert.Equal(t, len(tt.tasks), result.Failed)
			for _, tr := range result.TaskResults {
				assert.True(t, rrerrors.IsCode(tr.Error, rrerrors.ErrLockFailed), "%s: got %v", tr.TaskName, tr.Error)
			}
		})
	}
}

// A connection lost while taking the lock is a cause worth reporting too. No
// command can start here, because the home directory they start in is gone.
func TestOrchestrator_NoHostLeftAfterDroppedConnections(t *testing.T) {
	hosts, resolved := twoLocalHosts(t)
	t.Setenv("HOME", filepath.Join(t.TempDir(), "missing"))

	result := runTasks(t, subtasks(5), hosts, resolved, Config{})

	assert.Equal(t, 5, result.Failed)
	for _, tr := range result.TaskResults {
		assert.True(t, rrerrors.IsCode(tr.Error, rrerrors.ErrSSH), "%s: got %v", tr.TaskName, tr.Error)
	}
}

// assertInterrupted checks that the run has a result for every subtask and
// that the one named says the run stopped before it could start.
func assertInterrupted(t *testing.T, result *Result, total int, taskName string) {
	t.Helper()
	require.Len(t, result.TaskResults, total, "every subtask is accounted for")
	assert.Equal(t, total, result.Failed)
	for i := range result.TaskResults {
		if tr := &result.TaskResults[i]; tr.TaskName == taskName {
			assert.True(t, rrerrors.IsCode(tr.Error, rrerrors.ErrInterrupted), "got %v", tr.Error)
			assert.ErrorIs(t, tr.Error, context.Canceled)
			return
		}
	}
	t.Errorf("no result for %s: %v", taskName, result.TaskResults)
}

// Ctrl+C while a host's lock is failing stops the subtask there. Nobody is
// left to take it from the queue, so it's reported, not handed over.
func TestOrchestrator_CancelWhileLockFails(t *testing.T) {
	hosts, resolved := twoLocalHosts(t)
	dir := t.TempDir()
	started, cancelled := filepath.Join(dir, "started"), filepath.Join(dir, "cancelled")
	firstHostCannotLock(t, fmt.Sprintf(`touch %q; for i in $(seq 100); do [ -e %q ] && break; sleep 0.1; done`, started, cancelled))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for i := 0; i < 1000; i++ {
			if _, err := os.Stat(started); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
		_ = os.WriteFile(cancelled, nil, 0o644)
	}()
	var requeued []string
	cfg := Config{OnRequeue: func(task, _ string, _ RequeueReason, _ error) { requeued = append(requeued, task) }}
	result, err := NewOrchestrator(subtasks(1), hosts, []string{"a", "b"}, resolved, cfg).Run(ctx)

	require.NoError(t, err)
	assertInterrupted(t, result, 1, "t0")
	assert.Empty(t, requeued)
}

// Ctrl+C can also land just after a subtask went back to the queue, before
// another host took it.
func TestOrchestrator_CancelAfterRequeue(t *testing.T) {
	hosts, resolved := twoLocalHosts(t)
	firstHostCannotLock(t, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := Config{OnRequeue: func(string, string, RequeueReason, error) { cancel() }}
	result, err := NewOrchestrator(subtasks(1), hosts, []string{"a", "b"}, resolved, cfg).Run(ctx)

	require.NoError(t, err)
	assertInterrupted(t, result, 1, "t0")
}

// With fail_fast, a failure on one host can cancel the run just after another
// host dropped out. The subtask reported as moving off that host keeps its
// place in the result, though no host is left to take it. One that was only
// ever queued is left out, as fail_fast does with any subtask it never started.
func TestOrchestrator_FailFastKeepsTheRequeuedSubtask(t *testing.T) {
	for _, tt := range []struct {
		name     string
		requeued bool
	}{
		{"after the requeue", true},
		{"while the lock fails", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hosts, resolved := twoLocalHosts(t)
			dir := t.TempDir()
			ran, finish := filepath.Join(dir, "ran"), filepath.Join(dir, "finish")
			lockDir := filepath.Join(resolved.Project.Lock.Dir, "rr.lock")
			until := func(cond string) string {
				return fmt.Sprintf("for i in $(seq 100); do %s && break; sleep 0.1; done", cond)
			}
			// The good host's subtask runs until finish exists. The host has
			// then failed the run and left once its lock is gone.
			letGoodHostLeave := fmt.Sprintf("touch %q; ", finish) + until(fmt.Sprintf("[ ! -d %q ]", lockDir))
			goodHostBusy := until(fmt.Sprintf("[ -e %q ]", ran))

			cfg := Config{FailFast: true}
			var requeued []string
			cfg.OnRequeue = func(task, _ string, _ RequeueReason, _ error) {
				requeued = append(requeued, task)
				_ = exec.Command("sh", "-c", letGoodHostLeave).Run()
			}
			if tt.requeued {
				firstHostCannotLock(t, goodHostBusy)
			} else {
				firstHostCannotLock(t, goodHostBusy+"; "+letGoodHostLeave)
			}
			tasks := subtasks(2)
			for i := range tasks {
				tasks[i].Command = fmt.Sprintf("echo %s >> '%s'; %s; exit 1", tasks[i].Name, ran, until(fmt.Sprintf("[ -e '%s' ]", finish)))
			}

			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			result, err := NewOrchestrator(tasks, hosts, []string{"a", "b"}, resolved, cfg).Run(ctx)
			require.NoError(t, err)
			assert.False(t, result.Stopped, "nobody stopped the run")

			ranTasks, err := os.ReadFile(ran)
			require.NoError(t, err)
			failed, other := strings.TrimSpace(string(ranTasks)), "t1"
			if failed == "t1" {
				other = "t0"
			}
			if tt.requeued {
				assert.Equal(t, []string{other}, requeued)
				assertInterrupted(t, result, 2, other)
				assert.Zero(t, result.Skipped)
				return
			}
			assert.Empty(t, requeued)
			assert.Equal(t, 1, result.Skipped)
			require.Len(t, result.TaskResults, 1)
			assert.Equal(t, failed, result.TaskResults[0].TaskName)
		})
	}
}

// A connection that drops while taking the lock ran nothing on the host, so
// the host drops out like one that never connected, and the others run its work.
func TestOrchestrator_ConnectionDroppedWhileLockingHandsItsWorkOver(t *testing.T) {
	client := sshtesting.NewMockClient("a")
	client.SetCommandResponse(sshtesting.LockCommandPattern("make_dir"), sshtesting.CommandResponse{Error: errors.New("connection reset by peer")})
	hosts, resolved := twoLocalHosts(t)

	var causes []error
	orch := NewOrchestrator(subtasks(5), hosts, []string{"a", "b"}, resolved, Config{
		OnRequeue: func(_, _ string, _ RequeueReason, cause error) { causes = append(causes, cause) },
	})
	connectReal := orch.connect
	orch.connect = func(ctx context.Context, name string, h config.Host) (*host.Connection, error) {
		if name == "a" {
			return &host.Connection{Name: "a", Client: client}, nil
		}
		return connectReal(ctx, name, h)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	result, err := orch.Run(ctx)

	require.NoError(t, err)
	assert.Equal(t, 5, result.Passed)
	assert.Equal(t, []string{"b"}, result.HostsUsed)
	require.Len(t, causes, 1)
	assert.True(t, rrerrors.IsCode(causes[0], rrerrors.ErrSSH), "got %v", causes[0])
}

// unrecordingClient is a host that can't put matching commands on record, so
// they don't start.
type unrecordingClient struct {
	sshutil.SSHClient
	refuses string
}

func (c *unrecordingClient) ExecStreamContext(ctx context.Context, cmd string, stdout, stderr io.Writer) (int, error) {
	if strings.Contains(cmd, c.refuses) {
		return -1, rrerrors.New(rrerrors.ErrLockFailed, "The command didn't start", "Check the disk.")
	}
	return c.SSHClient.ExecStreamContext(ctx, cmd, stdout, stderr)
}

// A setup or command that the host can't record never ran, so it says nothing
// about the subtask. The host leaves, and the others run everything.
func TestOrchestrator_HostThatCannotRecordLeaves(t *testing.T) {
	// The names stay out of the markers: the hosts' directories have them.
	for name, refuses := range map[string]string{"setup": "FIRST=1", "command": "SECOND=1"} {
		t.Run(name, func(t *testing.T) {
			f := newLockFleet(t, time.Hour, "a", "b")
			f.wrap["a"] = func(client sshutil.SSHClient) sshutil.SSHClient {
				return &unrecordingClient{SSHClient: client, refuses: refuses}
			}
			f.dialing["b"] = func() { f.until("a leaves", f.requeued("a")) }
			result := f.run(t.Context(), Config{Setup: "FIRST=1"}, []string{"a", "b"},
				TaskInfo{Name: "one", Command: "SECOND=1"}, TaskInfo{Name: "two", Command: "SECOND=1"})

			assert.Equal(t, []string{"one@b", "two@b"}, ranOn(result))
			assert.Equal(t, map[string]RequeueReason{"a": LockFailed}, f.reasons)
			assert.True(t, rrerrors.IsCode(f.causes["a"], rrerrors.ErrLockFailed), "got %v", f.causes["a"])
		})
	}
}
