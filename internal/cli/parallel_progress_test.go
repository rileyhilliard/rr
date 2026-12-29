package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/parallel"
)

// A parallel run says when each subtask ends, and which log has a failed
// one's output, instead of staying silent until the last one is done.
func TestRunParallelTask_ReportsSubtasksAsTheyEnd(t *testing.T) {
	withStructuredOutput(t)
	projectDir, lockCfg := writeMachineLockConfigs(t, "[dev]")
	writeTasks(t, projectDir, lockCfg, `  bad:
    run: echo out; echo err >&2; exit 7
  good:
    run: echo fine
  hang:
    run: echo hanging; sleep 30
    timeout: 300ms
  all:
    parallel: [bad, good, hang]`)
	t.Chdir(projectDir)

	var code int
	var err error
	_, stderr := runCaptured(t, func() { code, err = RunParallelTask(ParallelTaskOptions{TaskName: "all"}) })
	require.NoError(t, err, stderr)
	assert.Equal(t, 1, code)
	events := parseEvents(t, stderr)
	result := resultEvent(t, events)

	started := eventsWith(events, "exec", "started")
	require.Len(t, started, 1, stderr)
	assert.Equal(t, 3.0, started[0].Details["total"])
	logDir := result.Details["log_dir"].(string)
	assert.Equal(t, logDir, started[0].Details["log_dir"], "the logs can be followed from the start")

	complete := eventsWith(events, "exec", "complete")
	require.Len(t, complete, 1, stderr)
	assert.Equal(t, "dev", complete[0].Host)
	assert.Equal(t, map[string]interface{}{"task": "good"}, complete[0].Details)

	failed := eventsWith(events, "exec", "failed")
	require.Len(t, failed, 2, stderr)
	byTask := map[string]PhaseEvent{}
	for _, ev := range failed {
		byTask[ev.Details["task"].(string)] = ev
	}
	bad, hang := byTask["bad"], byTask["hang"]
	require.NotNil(t, bad.ExitCode)
	assert.Equal(t, 7, *bad.ExitCode)
	badLog, readErr := os.ReadFile(bad.Details["log_file"].(string))
	require.NoError(t, readErr)
	assert.ElementsMatch(t, []string{"out", "err"}, strings.Fields(string(badLog)), "in the order they arrived")

	const timedOut = "Task 'hang' was stopped after its 300ms timeout"
	assert.Equal(t, timedOut, hang.Error)
	failures := map[string]map[string]interface{}{}
	for _, f := range result.Details["failures"].([]interface{}) {
		failure := f.(map[string]interface{})
		failures[failure["task"].(string)] = failure
	}
	require.Contains(t, failures, "hang")
	reason := failures["hang"]["error"].(map[string]interface{})
	assert.Equal(t, "COMMAND_FAILED", reason["code"])
	assert.Equal(t, timedOut, reason["message"])
	assert.NotEmpty(t, reason["suggestion"])
	assert.Equal(t, 124.0, failures["hang"]["exit_code"])
}

// A subtask's log fills while it runs. The subtask itself waits for its first
// line to show up there, so it only passes if it does.
func TestRunParallelTask_LogFillsWhileSubtaskRuns(t *testing.T) {
	const waitForOwnLog = `echo first; for i in $(seq 100); do grep -q first "$HOME"/.rr/logs/*/slow_0.log && exit 0; sleep 0.1; done; exit 1`
	for _, tt := range []struct {
		name  string
		local bool
	}{{"on a host", false}, {"--local", true}} {
		t.Run(tt.name, func(t *testing.T) {
			withStructuredOutput(t)
			projectDir, lockCfg := writeMachineLockConfigs(t, "[dev]")
			writeTasks(t, projectDir, lockCfg, "  slow:\n    run: '"+waitForOwnLog+"'\n  all:\n    parallel: [slow]")
			t.Chdir(projectDir)

			var code int
			var err error
			_, stderr := runCaptured(t, func() {
				code, err = RunParallelTask(ParallelTaskOptions{TaskName: "all", Local: tt.local})
			})
			require.NoError(t, err, stderr)
			assert.Equal(t, 0, code, stderr)
		})
	}
}

// Without logs there are none to point to, but the events still come.
func TestRunParallelTask_ReportsSubtasksWithoutLogs(t *testing.T) {
	withStructuredOutput(t)
	projectDir, lockCfg := writeMachineLockConfigs(t, "[dev]")
	writeTasks(t, projectDir, lockCfg, "  bad:\n    run: exit 7\n  all:\n    parallel: [bad]")
	t.Chdir(projectDir)

	_, stderr := runCaptured(t, func() { _, _ = RunParallelTask(ParallelTaskOptions{TaskName: "all", NoLogs: true}) })
	events := parseEvents(t, stderr)
	started, failed := eventsWith(events, "exec", "started"), eventsWith(events, "exec", "failed")
	require.Len(t, started, 1, stderr)
	assert.NotContains(t, started[0].Details, "log_dir")
	require.Len(t, failed, 1, stderr)
	assert.Equal(t, map[string]interface{}{"task": "bad"}, failed[0].Details)
	assert.NoDirExists(t, filepath.Join(os.Getenv("HOME"), ".rr", "logs"))
}

const pipedFailureLog = "FAILED tests/a.py::test_x - assert 1 == 2\n1 failed, 2 passed in 0.10s\n"

// A subtask whose failed tests are hidden by a pipe is reported with them, and
// the run isn't a success. Its exit code stays what the subtasks' say.
func TestRenderParallelResult_PipeHidesFailedTests(t *testing.T) {
	withStructuredOutput(t)
	result := &parallel.Result{
		Passed: 2,
		TaskResults: []parallel.TaskResult{
			{TaskName: "piped", Host: "dev", Command: "pytest tests | tail -2", Output: []byte("=== short test summary info ===\n" + pipedFailureLog)},
			{TaskName: "plain", Host: "dev", Command: "pytest tests", Output: []byte("3 passed in 0.10s\n")},
		},
	}

	var code int
	event := resultEvent(t, parseEvents(t, captureStderr(t, func() {
		code = renderParallelResult(result, "", nil, "test", "", false)
	})))

	assert.Equal(t, 0, code)
	assert.Equal(t, "failed", event.Status)
	assert.Equal(t, true, event.Details["piped_exit_code"])
	assert.Equal(t, []interface{}{"piped"}, event.Details["piped_exit_code_tasks"])
	failures := event.Details["failures"].([]interface{})
	require.Len(t, failures, 1)
	assert.Equal(t, "piped", failures[0].(map[string]interface{})["task"])
}

// Someone following the events learns about hidden failures there too, not
// only from the result.
func TestRunParallelTask_EventForHiddenFailure(t *testing.T) {
	withStructuredOutput(t)
	projectDir, lockCfg := writeMachineLockConfigs(t, "[dev]")
	writeTasks(t, projectDir, lockCfg, `  piped:
    run: 'sh -c "echo FAILED tests/a.py::test_x; echo 1 failed in 0.10s; exit 1; pytest" | tail -2'
  all:
    parallel: [piped]`)
	t.Chdir(projectDir)

	_, stderr := runCaptured(t, func() { _, _ = RunParallelTask(ParallelTaskOptions{TaskName: "all"}) })
	failed := eventsWith(parseEvents(t, stderr), "exec", "failed")
	require.Len(t, failed, 1, stderr)
	assert.Equal(t, 0, *failed[0].ExitCode)
	assert.Equal(t, true, failed[0].Details["piped_exit_code"])
	assert.NotEmpty(t, failed[0].Details["log_file"])
}

// Shards that reach no host fall back to one local run of the suite. That
// isn't a failure of each shard, so nothing says so.
func TestRunTask_ShardedFallbackReportsNoFailedShards(t *testing.T) {
	withStructuredOutput(t)
	projectDir, _ := writeRoutingConfigs(t, false, "hosts: [box]\nlocal_fallback: true")
	config, err := os.ReadFile(filepath.Join(projectDir, ".rr.yaml"))
	require.NoError(t, err)
	config = append(config, "  suite:\n    run: echo shard {shard} of {shards}\n    shards: 3\n"...)
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, ".rr.yaml"), config, 0o644))
	t.Chdir(projectDir)

	var code int
	_, stderr := runCaptured(t, func() { code, err = RunParallelTask(ParallelTaskOptions{TaskName: "suite", Shards: 3}) })
	require.NoError(t, err, stderr)
	assert.Equal(t, 0, code)
	events := parseEvents(t, stderr)
	assert.Empty(t, eventsWith(events, "exec", "failed"), stderr)
	assert.Equal(t, "success", resultEvent(t, events).Status)
}
