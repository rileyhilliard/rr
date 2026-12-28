package parallel

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	rrerrors "github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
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

// A host that can't create its lock fails in no time, so it would work
// through the queue while a good host is still syncing. Its subtask goes back
// to the queue instead, the host drops out, and the good host runs them all.
func TestOrchestrator_HostThatCannotLockHandsItsWorkOver(t *testing.T) {
	hosts, resolved := twoLocalHosts(t)

	// mkdir -p of lock.dir fails for the first host that gets there.
	realMkdir, err := exec.LookPath("mkdir")
	require.NoError(t, err)
	bin, first := t.TempDir(), filepath.Join(t.TempDir(), "first")
	require.NoError(t, os.WriteFile(filepath.Join(bin, "mkdir"), []byte(fmt.Sprintf(`#!/bin/sh
if [ "$1" = -p ] && %[1]q %[2]q 2>/dev/null; then
  echo "mkdir: No space left on device" >&2
  exit 1
fi
exec %[1]q "$@"
`, realMkdir, first)), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	var mu sync.Mutex
	var requeued []error
	result := runTasks(t, subtasks(20), hosts, resolved, Config{OnRequeue: func(_, _ string, cause error) {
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

// A connection that drops while taking the lock ran nothing on the host, so
// the subtask moves to another host like one that never connected.
func TestHostWorker_ConnectionDroppedWhileLockingRequeues(t *testing.T) {
	client := sshtesting.NewMockClient("a")
	client.SetCommandResponse("^mkdir ", sshtesting.CommandResponse{Error: errors.New("connection reset by peer")})
	_, resolved := twoLocalHosts(t)
	worker := &hostWorker{
		orchestrator: &Orchestrator{resolved: resolved, syncedHosts: make(map[string]bool)},
		hostName:     "a",
		conn:         &host.Connection{Name: "a", Client: client},
	}

	result, requeue := worker.executeTaskWithRequeue(context.Background(), subtasks(1)[0])
	assert.True(t, requeue)
	assert.True(t, rrerrors.IsCode(result.Error, rrerrors.ErrSSH), "got %v", result.Error)
}
