package cli

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/lock"
	"github.com/rileyhilliard/rr/internal/parallel"
)

// A parallel or repeated --local run that finds the local host locked says so
// while it waits: one lock/waiting event naming the holder, the same event a
// single run emits. When the wait times out it warns that the host dropped
// out, and every subtask fails with LOCK_HELD.
func TestParallelRuns_LockWaitReportsHolder(t *testing.T) {
	tests := []struct {
		name string
		run  func() (int, error)
	}{
		{name: "parallel task", run: func() (int, error) {
			return RunParallelTask(ParallelTaskOptions{TaskName: "pair", Local: true, NoLogs: true})
		}},
		{name: "rr run --repeat", run: func() (int, error) { return runRepeated("true", 2, "", "", nil, true, "", nil) }},
		{name: "rr <task> --repeat", run: func() (int, error) { return runTaskRepeated("one", nil, 2, "", "", nil, true, nil) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withStructuredOutput(t)
			projectDir, lockCfg := writeMachineLockConfigs(t, "[box]")
			t.Chdir(projectDir)
			defer lock.SetRetryIntervalForTesting(20 * time.Millisecond)()
			holdMachineLock(t, lockCfg)

			var code int
			var err error
			stdout, events := runCaptured(t, func() { code, err = tt.run() })
			require.NoError(t, err, events)
			assert.Equal(t, 1, code, events)
			assert.Empty(t, stdout, "structured mode prints no plain text")

			waiting := phaseEvents(t, events, "lock", "waiting")
			require.Len(t, waiting, 1, "one wait on one host, however many subtasks: %s", events)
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

			warned := phaseEvents(t, events, "lock", "warn")
			require.Len(t, warned, 1, events)
			assert.Equal(t, "dev", warned[0].Host)
			assert.Contains(t, warned[0].Details["message"], "dev takes no subtasks in this run: Lock timeout after 300ms")

			failures, ok := resultEvent(t, parseEvents(t, events)).Details["failures"].([]interface{})
			require.True(t, ok, events)
			require.Len(t, failures, 2)
			for _, f := range failures {
				failure := f.(map[string]interface{})
				assert.Equal(t, "dev", failure["host"])
				assert.Equal(t, "LOCK_HELD", failure["error"].(map[string]interface{})["code"])
			}
		})
	}
}

// With --pretty the wait, the drop-out and each failed subtask are lines in
// the run's own output, so the live display can't overwrite them.
func TestRunParallelTask_PrettyLockTimeout(t *testing.T) {
	withPrettyOutput(t)
	projectDir, lockCfg := writeMachineLockConfigs(t, "[box]")
	t.Chdir(projectDir)
	defer lock.SetRetryIntervalForTesting(20 * time.Millisecond)()
	holdMachineLock(t, lockCfg)

	stdout, stderr := runCaptured(t, func() {
		_, _ = RunParallelTask(ParallelTaskOptions{TaskName: "pair", Local: true, NoLogs: true, Verbose: true})
	})
	progress, _, found := strings.Cut(stdout, "Parallel Execution Summary")
	require.True(t, found, stdout)
	assert.Contains(t, progress, "dev is locked, waiting: 'rr test (other run)'")
	assert.Contains(t, progress, "dev takes no subtasks in this run: Lock timeout after 300ms")
	assert.Contains(t, progress, "one on dev")
	assert.Contains(t, progress, "two on dev")
	assert.NotContains(t, stderr, "takes no subtasks")
}

// Ctrl+C while a parallel or repeated --local run waits for the local host's lock stops
// the run with INTERRUPTED and exit 130, like a single run, not exit 1 with
// failed subtasks an agent would retry. No subtask runs.
func TestParallelRuns_InterruptedLockWaitExits130(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "parallel task", args: []string{"pair", "--local", "--no-logs"}},
		{name: "rr run --repeat", args: []string{"run", "--local", "--repeat", "2", "touch ran"}},
		{name: "rr <task> --repeat", args: []string{"one", "--local", "--repeat", "2"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { testInterruptedLockWait(t, tt.args) })
	}
}

func testInterruptedLockWait(t *testing.T, args []string) {
	t.Helper()
	projectDir, lockDir := writeLocalHostConfigs(t)
	lockBase := filepath.Dir(lockDir)
	marker := filepath.Join(projectDir, "ran")
	project := `version: 1
hosts: [dev]
lock:
  timeout: ` + queueLockTimeout.String() + `
  dir: ` + lockBase + `
tasks:
  pair:
    parallel: [one, two]
  one:
    run: touch '` + marker + `'
  two:
    run: touch '` + marker + `'
`
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, ".rr.yaml"), []byte(project), 0o644))
	lockCfg := config.LockConfig{Enabled: true, Timeout: queueLockTimeout, Stale: 10 * time.Minute, Dir: lockBase}
	holdLocalHostLock(t, lockCfg)

	p := startRR(t, projectDir, args...)
	require.Eventually(t, func() bool {
		return strings.Contains(p.stderr.String(), `"phase":"lock","status":"waiting"`)
	}, 10*time.Second, 20*time.Millisecond, "the run waits for the held lock")
	require.NoError(t, p.cmd.Process.Signal(syscall.SIGINT))

	err := p.wait(t, 10*time.Second)
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, p.stderr.String())
	assert.Equal(t, 130, exitErr.ExitCode(), p.stderr.String())

	// The error envelope is the indented JSON after the event lines.
	stderr := p.stderr.String()
	start := strings.LastIndex(stderr, "\n{\n")
	require.GreaterOrEqual(t, start, 0, "an error envelope: %s", stderr)
	var env JSONEnvelope
	require.NoError(t, json.Unmarshal([]byte(stderr[start:]), &env), stderr)
	require.NotNil(t, env.Error, stderr)
	assert.Equal(t, ErrCodeInterrupted, env.Error.Code)
	assert.NotContains(t, stderr, `"type":"result"`, "no result event: no subtask ran")
	_, statErr := os.Stat(marker)
	assert.True(t, os.IsNotExist(statErr), "no subtask ran")
}

// Ctrl+C while subtasks run stops the run with exit 130, and the result and the
// subtask's event say it was interrupted. It used to be exit 1 with
// "UNKNOWN: context canceled", which reads like a failure to retry.
func TestParallelRuns_InterruptedSubtaskExits130(t *testing.T) {
	for name, args := range map[string][]string{
		"parallel task":      {"pair", "--local", "--no-logs"},
		"rr run --repeat":    {"run", "--local", "--repeat", "2", "echo $$ > started; exec sleep 60"},
		"rr <task> --repeat": {"one", "--local", "--repeat", "2"},
	} {
		t.Run(name, func(t *testing.T) {
			projectDir, lockDir := writeLocalHostConfigs(t)
			started := filepath.Join(projectDir, "started")
			project := `version: 1
hosts: [dev]
lock:
  dir: ` + filepath.Dir(lockDir) + `
tasks:
  pair:
    parallel: [one, two]
  one:
    run: echo $$ > '` + started + `'; exec sleep 60
  two:
    run: echo $$ > '` + started + `'; exec sleep 60
`
			require.NoError(t, os.WriteFile(filepath.Join(projectDir, ".rr.yaml"), []byte(project), 0o644))

			p := startRR(t, projectDir, args...)
			require.Eventually(t, func() bool {
				_, err := os.Stat(started)
				return err == nil
			}, 10*time.Second, 20*time.Millisecond, "a subtask runs")
			require.NoError(t, p.cmd.Process.Signal(syscall.SIGINT))

			err := p.wait(t, 15*time.Second)
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr, p.stderr.String())
			assert.Equal(t, 130, exitErr.ExitCode(), p.stderr.String())

			events := parseEvents(t, p.stderr.String())
			result := resultEvent(t, events)
			require.NotNil(t, result.ExitCode)
			assert.Equal(t, 130, *result.ExitCode)
			assert.Equal(t, "failed", result.Status)
			assert.Equal(t, ErrCodeInterrupted, result.Details["error"].(map[string]interface{})["code"])
			var stopped []string
			for _, event := range eventsWith(events, "exec", "failed") {
				if event.ExitCode != nil && *event.ExitCode == 130 {
					stopped = append(stopped, event.Error)
				}
			}
			require.Len(t, stopped, 1, "one subtask ran")
			assert.Regexp(t, `^Stopped while '[a-z]+(-\d)?' was running$`, stopped[0])
		})
	}
}

// A stopped parallel run is INTERRUPTED only when no subtask had started. If any subtask ran or failed another way, the run's
// result is reported as usual, since "nothing ran" would be false.
func TestInterruptedBeforeRunning(t *testing.T) {
	waited := parallel.TaskResult{TaskName: "one", ExitCode: 1, Error: lock.InterruptedError("dev", context.Canceled)}
	ran := parallel.TaskResult{TaskName: "two", ExitCode: 0}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name    string
		ctx     context.Context
		results []parallel.TaskResult
		want    bool
	}{
		{name: "all waited, stopped", ctx: cancelled, results: []parallel.TaskResult{waited, waited}, want: true},
		{name: "all waited, not stopped", ctx: context.Background(), results: []parallel.TaskResult{waited}},
		{name: "one ran", ctx: cancelled, results: []parallel.TaskResult{waited, ran}},
		{name: "no results", ctx: cancelled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := interruptedBeforeRunning(tt.ctx, &parallel.Result{TaskResults: tt.results})
			if !tt.want {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, 130, errorExitCode(err))
			assert.Equal(t, ErrCodeInterrupted, ErrorToJSON(err).Code)
		})
	}
}
