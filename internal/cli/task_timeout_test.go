package cli

import (
	"os"
	"path/filepath"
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

func writeTimeoutTask(t *testing.T, projectDir string, lockCfg config.LockConfig, timeout, task string) {
	t.Helper()
	project := `version: 1
hosts: [dev]
lock:
  dir: ` + lockCfg.Dir + `
  timeout: 30s
tasks:
  hang:
    timeout: ` + timeout + `
    ` + task + `
`
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, ".rr.yaml"), []byte(project), 0o644))
}
