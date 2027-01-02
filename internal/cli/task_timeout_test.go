package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
)

// A run or steps task is stopped at its timeout, reports 124 with the reason
// under details.error, and frees the host. The time spent waiting for the
// lock doesn't count.
func TestRunTask_Timeout(t *testing.T) {
	tests := []struct {
		name string
		task string
	}{
		{"run", "run: sleep 30"},
		{"steps", "steps:\n      - run: echo one\n      - run: sleep 30"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			projectDir, lockCfg := writeMachineLockConfigs(t, "[dev]")
			writeTimeoutTask(t, projectDir, lockCfg, "300ms", tt.task)
			t.Chdir(projectDir)
			defer lock.SetRetryIntervalForTesting(20 * time.Millisecond)()

			conn := host.NewLocalHostConnection("dev", config.Host{Local: true})
			other, err := lock.TryAcquire(conn, lockCfg, "rr test (other run)")
			require.NoError(t, err)
			time.AfterFunc(time.Second, func() { _ = other.Release() })

			var code int
			var events string
			start := time.Now()
			captureStdout(t, func() {
				events = captureStderr(t, func() {
					code, err = RunTask(TaskOptions{TaskName: "hang"})
				})
			})

			require.NoError(t, err, events)
			assert.Equal(t, 124, code, events)
			assert.Contains(t, events, "Task 'hang' was stopped after its 300ms timeout")
			assert.GreaterOrEqual(t, time.Since(start), time.Second, "it waited for the lock first")
			assert.Less(t, time.Since(start), 15*time.Second, "it didn't run to the end")
			assert.False(t, lock.IsLocked(conn, lockCfg), "the host is free again")
		})
	}
}

// A task that finishes inside its timeout is untouched by it.
func TestRunTask_FinishesBeforeTimeout(t *testing.T) {
	projectDir, lockCfg := writeMachineLockConfigs(t, "[dev]")
	writeTimeoutTask(t, projectDir, lockCfg, "1m", "run: exit 3")
	t.Chdir(projectDir)

	var code int
	var err error
	var events string
	captureStdout(t, func() {
		events = captureStderr(t, func() { code, err = RunTask(TaskOptions{TaskName: "hang"}) })
	})
	require.NoError(t, err, events)
	assert.Equal(t, 3, code, events)
	assert.NotContains(t, events, "timeout")
}

// A task that depends on others, or is one of several, is stopped by its own
// timeout too, and the result names the task that hit it.
func TestRunTask_TimeoutWithOtherTasks(t *testing.T) {
	tests := []struct {
		name  string
		tasks string
		want  string // reason in the events, when the path reports one
		code  int
	}{
		{
			name: "the whole depends run",
			tasks: `  build: {run: sleep 30}
  hang: {depends: [build], run: echo done, timeout: 300ms}`,
			want: "Task 'hang' was stopped after its 300ms timeout",
			code: 124,
		},
		{
			name: "a dependency's own",
			tasks: `  build: {run: sleep 30, timeout: 300ms}
  hang: {depends: [build], run: echo done}`,
			want: "Task 'build' was stopped after its 300ms timeout",
			code: 124,
		},
		{
			name: "a dependency's own, when the whole run's passes while it stops",
			tasks: `  build: {run: 'trap "" INT; sleep 30', timeout: 300ms}
  hang: {depends: [build], run: echo done, timeout: 1s}`,
			want: "Task 'build' was stopped after its 300ms timeout",
			code: 124,
		},
		{
			name: "a parallel subtask's own",
			tasks: `  slow: {run: sleep 30, timeout: 300ms}
  hang: {parallel: [slow]}`,
			want: `"exit_code":124`,
			code: 1,
		},
		{
			name: "a parallel subtask's own, shorter than the parallel task's",
			tasks: `  slow: {run: sleep 30, timeout: 300ms}
  hang: {parallel: [slow], timeout: 1m}`,
			want: `"exit_code":124`,
			code: 1,
		},
		{
			name: "the parallel task's, shorter than its subtask's own",
			tasks: `  slow: {run: sleep 30, timeout: 1m}
  hang: {parallel: [slow], timeout: 300ms}`,
			want: `"exit_code":124`,
			code: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			projectDir, lockCfg := writeMachineLockConfigs(t, "[dev]")
			writeTasks(t, projectDir, lockCfg, tt.tasks)
			t.Chdir(projectDir)

			var code int
			var err error
			var events string
			start := time.Now()
			captureStdout(t, func() {
				events = captureStderr(t, func() {
					if strings.Contains(tt.tasks, "parallel") {
						code, err = RunParallelTask(ParallelTaskOptions{TaskName: "hang"})
					} else {
						code, err = RunTask(TaskOptions{TaskName: "hang"})
					}
				})
			})
			require.NoError(t, err, events)
			assert.Equal(t, tt.code, code, events)
			assert.Contains(t, events, tt.want)
			assert.Less(t, time.Since(start), 15*time.Second)
			assert.False(t, lock.IsLocked(host.NewLocalHostConnection("dev", config.Host{Local: true}), lockCfg))
		})
	}
}

// A depends run whose timeout passes before anything starts isn't reported as
// completed.
func TestRunTask_TimeoutBeforeFirstDependency(t *testing.T) {
	projectDir, lockCfg := writeMachineLockConfigs(t, "[dev]")
	writeTasks(t, projectDir, lockCfg, `  build: {run: echo built}
  hang: {depends: [build], run: echo done, timeout: 1ns}`)
	t.Chdir(projectDir)
	prettyMode = true
	t.Cleanup(func() { prettyMode = false })

	var code int
	var err error
	var stderr string
	stdout := captureStdout(t, func() {
		stderr = captureStderr(t, func() { code, err = RunTask(TaskOptions{TaskName: "hang"}) })
	})
	require.NoError(t, err, stderr)
	assert.Equal(t, 124, code)
	assert.Contains(t, stdout, "Task 'hang' failed on dev")
	assert.NotContains(t, stdout, "completed on")
}

// Each --repeat run gets the timeout, so one that hangs every time ends.
func TestRunTaskRepeated_Timeout(t *testing.T) {
	projectDir, lockCfg := writeMachineLockConfigs(t, "[dev]")
	writeTimeoutTask(t, projectDir, lockCfg, "300ms", "run: sleep 30")
	t.Chdir(projectDir)

	var code int
	var err error
	var events string
	start := time.Now()
	captureStdout(t, func() {
		events = captureStderr(t, func() { code, err = runTaskRepeated("hang", nil, 2, "", "", nil, false, nil) })
	})
	require.NoError(t, err, events)
	assert.Equal(t, 1, code, events)
	assert.Contains(t, events, `"failed":2`)
	assert.Less(t, time.Since(start), 15*time.Second)
	assert.False(t, lock.IsLocked(host.NewLocalHostConnection("dev", config.Host{Local: true}), lockCfg))
}

func writeTimeoutTask(t *testing.T, projectDir string, lockCfg config.LockConfig, timeout, task string) {
	t.Helper()
	writeTasks(t, projectDir, lockCfg, "  hang:\n    timeout: "+timeout+"\n    "+task)
}

func writeTasks(t *testing.T, projectDir string, lockCfg config.LockConfig, tasks string) {
	t.Helper()
	project := `version: 1
hosts: [dev]
lock:
  dir: ` + lockCfg.Dir + `
  timeout: 30s
tasks:
` + tasks + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, ".rr.yaml"), []byte(project), 0o644))
}
