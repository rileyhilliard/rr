package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/parallel"
	"github.com/rileyhilliard/rr/internal/parallel/logs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

func TestFilterHostsByTag(t *testing.T) {
	tests := []struct {
		name      string
		hosts     map[string]config.Host
		hostOrder []string
		tag       string
		wantHosts []string
		wantOrder []string
	}{
		{
			name: "filters to matching tag",
			hosts: map[string]config.Host{
				"gpu-box":    {Tags: []string{"gpu", "linux"}},
				"cpu-server": {Tags: []string{"linux"}},
				"mac-mini":   {Tags: []string{"macos"}},
			},
			hostOrder: []string{"gpu-box", "cpu-server", "mac-mini"},
			tag:       "linux",
			wantHosts: []string{"gpu-box", "cpu-server"},
			wantOrder: []string{"gpu-box", "cpu-server"},
		},
		{
			name: "preserves order",
			hosts: map[string]config.Host{
				"host-a": {Tags: []string{"fast"}},
				"host-b": {Tags: []string{"fast"}},
				"host-c": {Tags: []string{"fast"}},
			},
			hostOrder: []string{"host-c", "host-a", "host-b"},
			tag:       "fast",
			wantHosts: []string{"host-c", "host-a", "host-b"},
			wantOrder: []string{"host-c", "host-a", "host-b"},
		},
		{
			name: "no matches returns empty",
			hosts: map[string]config.Host{
				"host-a": {Tags: []string{"linux"}},
				"host-b": {Tags: []string{"macos"}},
			},
			hostOrder: []string{"host-a", "host-b"},
			tag:       "windows",
			wantHosts: []string{},
			wantOrder: []string{},
		},
		{
			name:      "empty hosts returns empty",
			hosts:     map[string]config.Host{},
			hostOrder: []string{},
			tag:       "any",
			wantHosts: []string{},
			wantOrder: []string{},
		},
		{
			name: "host in order but not in map is skipped",
			hosts: map[string]config.Host{
				"existing": {Tags: []string{"target"}},
			},
			hostOrder: []string{"missing", "existing"},
			tag:       "target",
			wantHosts: []string{"existing"},
			wantOrder: []string{"existing"},
		},
		{
			name: "host with no tags is not matched",
			hosts: map[string]config.Host{
				"tagged":   {Tags: []string{"target"}},
				"untagged": {Tags: nil},
			},
			hostOrder: []string{"tagged", "untagged"},
			tag:       "target",
			wantHosts: []string{"tagged"},
			wantOrder: []string{"tagged"},
		},
		{
			name: "single host with matching tag",
			hosts: map[string]config.Host{
				"only-one": {Tags: []string{"special"}},
			},
			hostOrder: []string{"only-one"},
			tag:       "special",
			wantHosts: []string{"only-one"},
			wantOrder: []string{"only-one"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotHosts, gotOrder := filterHostsByTag(tt.hosts, tt.hostOrder, tt.tag)

			// Check host count
			assert.Len(t, gotHosts, len(tt.wantHosts))
			assert.Equal(t, tt.wantOrder, gotOrder)

			// Verify all expected hosts are present
			for _, name := range tt.wantHosts {
				_, ok := gotHosts[name]
				assert.True(t, ok, "expected host %s to be in filtered result", name)
			}
		})
	}
}

func TestFilterHostsByTag_PreservesHostData(t *testing.T) {
	// Verify that the filtered hosts retain their original data
	hosts := map[string]config.Host{
		"test-host": {
			SSH:  []string{"test.local", "test.vpn"},
			Dir:  "/home/user/project",
			Tags: []string{"target", "other"},
			Env: map[string]string{
				"KEY": "value",
			},
		},
	}
	hostOrder := []string{"test-host"}

	filtered, order := filterHostsByTag(hosts, hostOrder, "target")

	assert.Len(t, filtered, 1)
	assert.Equal(t, []string{"test-host"}, order)

	host := filtered["test-host"]
	assert.Equal(t, []string{"test.local", "test.vpn"}, host.SSH)
	assert.Equal(t, "/home/user/project", host.Dir)
	assert.Equal(t, []string{"target", "other"}, host.Tags)
	assert.Equal(t, "value", host.Env["KEY"])
}

// TestParallelTaskOptions_ArgsField verifies the Args field is present
// and carries through as expected (struct-level coverage for forward_args plumbing).
func TestParallelTaskOptions_ArgsField(t *testing.T) {
	opts := ParallelTaskOptions{
		TaskName: "test-backend",
		Args:     []string{"-k", "bond", "-v"},
	}
	assert.Equal(t, []string{"-k", "bond", "-v"}, opts.Args)
}

// TestForwardArgs_ConfigFieldPresent verifies the ForwardArgs field is on TaskConfig.
func TestForwardArgs_ConfigFieldPresent(t *testing.T) {
	task := config.TaskConfig{
		Parallel:    []string{"sub-a", "sub-b"},
		ForwardArgs: true,
	}
	assert.True(t, task.ForwardArgs)

	taskDefault := config.TaskConfig{
		Parallel: []string{"sub-a"},
	}
	assert.False(t, taskDefault.ForwardArgs, "ForwardArgs should default to false")
}

// TestParallelTask_RejectsArgsViaCobra verifies that a parallel task without
// forward_args rejects extra positional arguments with a descriptive error.
func TestParallelTask_RejectsArgsViaCobra(t *testing.T) {
	task := config.TaskConfig{
		Parallel: []string{"sub"},
	}
	cmd := createParallelTaskCommand("my-task", task)
	cmd.SetArgs([]string{"extra-arg"})
	execErr := cmd.Execute()
	require.Error(t, execErr)
	assert.Contains(t, execErr.Error(), "doesn't accept extra arguments")
	assert.Contains(t, execErr.Error(), "extra-arg")
	assert.Contains(t, execErr.Error(), "forward_args: true")
}

// TestBuildSubtaskInfos_ForwardArgsAppended verifies that when forward_args is true
// extra args are appended to each subtask's run command.
func TestBuildSubtaskInfos_ForwardArgsAppended(t *testing.T) {
	proj := &config.Config{
		Tasks: map[string]config.TaskConfig{
			"sub-a": {Run: "pytest tests/a"},
			"sub-b": {Run: "pytest tests/b"},
		},
	}
	parentTask := &config.TaskConfig{
		Parallel:    []string{"sub-a", "sub-b"},
		ForwardArgs: true,
	}
	args := []string{"-k", "bond", "-v"}

	infos, err := buildSubtaskInfos(proj, parentTask, []string{"sub-a", "sub-b"}, args, shardPolicy{})
	require.NoError(t, err)
	require.Len(t, infos, 2)
	assert.Equal(t, "pytest tests/a '-k' 'bond' '-v'", infos[0].Command)
	assert.Equal(t, "pytest tests/b '-k' 'bond' '-v'", infos[1].Command)
}

// TestBuildSubtaskInfos_ForwardArgsRejectsStepsSubtask verifies that forward_args
// produces a clear error when a subtask uses steps rather than a single run command.
func TestBuildSubtaskInfos_ForwardArgsRejectsStepsSubtask(t *testing.T) {
	proj := &config.Config{
		Tasks: map[string]config.TaskConfig{
			"multi-step": {Steps: []config.TaskStep{{Run: "step1"}, {Run: "step2"}}},
		},
	}
	parentTask := &config.TaskConfig{
		Parallel:    []string{"multi-step"},
		ForwardArgs: true,
	}

	_, err := buildSubtaskInfos(proj, parentTask, []string{"multi-step"}, []string{"-k", "bond"}, shardPolicy{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "uses steps and cannot accept forwarded args")
}

// TestBuildSubtaskInfos_NoForwardArgsIgnoresArgs verifies that when forward_args is
// false, extra args are not appended (they should have been rejected earlier by cobra).
func TestBuildSubtaskInfos_NoForwardArgsIgnoresArgs(t *testing.T) {
	proj := &config.Config{
		Tasks: map[string]config.TaskConfig{
			"sub-a": {Run: "pytest tests/a"},
		},
	}
	parentTask := &config.TaskConfig{
		Parallel:    []string{"sub-a"},
		ForwardArgs: false,
	}

	infos, err := buildSubtaskInfos(proj, parentTask, []string{"sub-a"}, []string{"-k", "bond"}, shardPolicy{})
	require.NoError(t, err)
	require.Len(t, infos, 1)
	assert.Equal(t, "pytest tests/a", infos[0].Command, "args should not be appended when forward_args is false")
}

// pytestFailureOutput returns realistic pytest output containing a failure.
func pytestFailureOutput(testName, file string, line int, message string) []byte {
	return []byte(fmt.Sprintf(`=================================== FAILURES ===================================
_________________________________ %s _________________________________

    def %s():
>       assert False
E       %s

%s:%d: AssertionError
=========================== short test summary info ============================
FAILED %s::%s - %s
============================== 1 failed, 2 passed ==============================
`, testName, testName, message, file, line, file, testName, message))
}

func TestExtractTaskFailures_PytestFailures(t *testing.T) {
	result := &parallel.Result{
		Passed: 1,
		Failed: 1,
		TaskResults: []parallel.TaskResult{
			{
				TaskName: "test-backend-api",
				Host:     "m1-linux",
				ExitCode: 0,
				Command:  "pytest tests/api",
				Output:   []byte("all passed"),
			},
			{
				TaskName: "test-backend-services",
				Host:     "m1-linux",
				ExitCode: 1,
				Command:  "cd backend && uv run pytest tests/services -qq --tb=short",
				Output:   pytestFailureOutput("test_reject_request", "tests/services/test_requests.py", 42, "AssertionError: expected 403, got 200"),
			},
		},
	}

	failures := parseTaskOutcomes(result, "").extractTaskFailures(result, "")
	require.Len(t, failures, 1)

	f := failures[0]
	assert.Equal(t, "test-backend-services", f["task"])
	assert.Equal(t, "m1-linux", f["host"])
	assert.Equal(t, 1, f["exit_code"])

	tests, ok := f["tests"].([]map[string]string)
	require.True(t, ok, "failures should contain structured test info")
	require.NotEmpty(t, tests)
	assert.Equal(t, "test_reject_request", tests[0]["name"])
	assert.Contains(t, tests[0]["file"], "tests/services/test_requests.py")
	assert.Contains(t, tests[0]["message"], "AssertionError")
}

func TestExtractTaskFailures_FallbackToOutputTail(t *testing.T) {
	result := &parallel.Result{
		Passed: 0,
		Failed: 1,
		TaskResults: []parallel.TaskResult{
			{
				TaskName: "build-frontend",
				Host:     "m4-mini",
				ExitCode: 1,
				Command:  "bun run build",
				Output:   []byte("Compiling...\nError: Cannot find module 'foo'\n  at /app/src/index.ts:5:1"),
			},
		},
	}

	failures := parseTaskOutcomes(result, "").extractTaskFailures(result, "")
	require.Len(t, failures, 1)

	f := failures[0]
	assert.Equal(t, "build-frontend", f["task"])
	_, hasTests := f["tests"]
	assert.False(t, hasTests, "non-test output should not produce structured tests")

	tail, ok := f["output_tail"].(string)
	require.True(t, ok, "non-test failures should include output_tail")
	assert.Contains(t, tail, "Cannot find module 'foo'")
}

func TestExtractTaskFailures_EmptyOutput(t *testing.T) {
	result := &parallel.Result{
		Failed: 1,
		TaskResults: []parallel.TaskResult{
			{
				TaskName: "timeout-task",
				Host:     "m1-linux",
				ExitCode: 1,
				Command:  "sleep 999",
				Output:   nil,
				Error:    fmt.Errorf("task timed out after 5m"),
			},
		},
	}

	failures := parseTaskOutcomes(result, "").extractTaskFailures(result, "")
	require.Len(t, failures, 1)

	f := failures[0]
	assert.Equal(t, "timeout-task", f["task"])
	assert.Equal(t, &JSONError{Code: ErrCodeUnknown, Message: "task timed out after 5m"}, f["error"])
	_, hasTests := f["tests"]
	assert.False(t, hasTests)
	_, hasTail := f["output_tail"]
	assert.False(t, hasTail)
}

// A subtask's error is the same {code, message, cause, suggestion} object as
// details.error elsewhere, not the pretty-printed text.
func TestExtractTaskFailures_StructuredError(t *testing.T) {
	cause := errors.WrapWithCode(&ssh.ExitMissingError{}, errors.ErrSSH,
		"Lost the connection before the command finished", "Run the command again.")
	result := &parallel.Result{
		Failed:      1,
		TaskResults: []parallel.TaskResult{{TaskName: "t1", Host: "m1-linux", ExitCode: -1, Error: cause}},
	}

	failures := parseTaskOutcomes(result, "").extractTaskFailures(result, "")
	require.Len(t, failures, 1)
	assert.Equal(t, &JSONError{
		Code:       "SSH_CONNECTION_FAILED",
		Message:    "Lost the connection before the command finished",
		Cause:      "wait: remote command exited without exit status or exit signal",
		Suggestion: "Run the command again.",
	}, failures[0]["error"])
}

func TestExtractTaskFailures_SkipsPassingTasks(t *testing.T) {
	result := &parallel.Result{
		Passed: 2,
		Failed: 0,
		TaskResults: []parallel.TaskResult{
			{TaskName: "test-a", ExitCode: 0, Command: "pytest"},
			{TaskName: "test-b", ExitCode: 0, Command: "pytest"},
		},
	}

	failures := parseTaskOutcomes(result, "").extractTaskFailures(result, "")
	assert.Empty(t, failures)
}

func TestExtractTaskFailures_TruncatesLongMessages(t *testing.T) {
	longMessage := strings.Repeat("x", maxFailureMessageLen+100)

	result := &parallel.Result{
		Failed: 1,
		TaskResults: []parallel.TaskResult{
			{
				TaskName: "test-long",
				Host:     "m1-linux",
				ExitCode: 1,
				Command:  "cd backend && uv run pytest tests -qq --tb=short",
				Output:   pytestFailureOutput("test_long_output", "tests/test_long.py", 10, longMessage),
			},
		},
	}

	failures := parseTaskOutcomes(result, "").extractTaskFailures(result, "")
	require.Len(t, failures, 1)

	tests, ok := failures[0]["tests"].([]map[string]string)
	require.True(t, ok)
	require.NotEmpty(t, tests)
	assert.LessOrEqual(t, len(tests[0]["message"]), maxFailureMessageLen+len(failureMessageElision))
	assert.Contains(t, tests[0]["message"], failureMessageElision)
}

func TestExtractTaskFailures_OutputTailCapped(t *testing.T) {
	lines := make([]string, 100)
	for i := range lines {
		lines[i] = fmt.Sprintf("line %d: some build output", i)
	}

	result := &parallel.Result{
		Failed: 1,
		TaskResults: []parallel.TaskResult{
			{
				TaskName: "build-fail",
				Host:     "m4-mini",
				ExitCode: 1,
				Command:  "make build",
				Output:   []byte(strings.Join(lines, "\n")),
			},
		},
	}

	failures := parseTaskOutcomes(result, "").extractTaskFailures(result, "")
	require.Len(t, failures, 1)

	tail, ok := failures[0]["output_tail"].(string)
	require.True(t, ok)
	tailLines := strings.Split(tail, "\n")
	assert.LessOrEqual(t, len(tailLines), maxOutputTailLines)
	assert.Contains(t, tail, "line 99")
	assert.NotContains(t, tail, "line 0:")
}

func TestRenderParallelResult_SkippedCannotSucceed(t *testing.T) {
	oldPretty := prettyMode
	defer func() { prettyMode = oldPretty }()
	prettyMode = false
	output := captureStderr(t, func() {
		assert.Equal(t, 1, renderParallelResult(&parallel.Result{Skipped: 1}, "", nil, "test", "", false))
	})
	var event PhaseEvent
	require.NoError(t, json.Unmarshal([]byte(output), &event))
	assert.Equal(t, "failed", event.Status)
	require.NotNil(t, event.ExitCode)
	assert.Equal(t, 1, *event.ExitCode)
	assert.NotContains(t, event.Details, "failures")
}

func TestRenderParallelResult_MachineMode_IncludesFailures(t *testing.T) {
	oldPretty := prettyMode
	defer func() { prettyMode = oldPretty }()
	prettyMode = false

	result := &parallel.Result{
		Passed:  1,
		Failed:  1,
		Skipped: 2,
		TaskResults: []parallel.TaskResult{
			{TaskName: "test-pass", ExitCode: 0, Command: "pytest"},
			{
				TaskName: "test-fail",
				Host:     "m1-linux",
				ExitCode: 1,
				Command:  "cd backend && uv run pytest tests -qq --tb=short",
				Output:   pytestFailureOutput("test_broken", "tests/test_broken.py", 7, "assert 1 == 2"),
			},
		},
	}

	output := captureStderr(t, func() {
		renderParallelResult(result, "", nil, "test", "", false)
	})

	var event PhaseEvent
	err := json.Unmarshal([]byte(output), &event)
	require.NoError(t, err, "machine-mode output should be valid JSON: %s", output)

	assert.Equal(t, "result", event.Type)
	assert.Equal(t, "failed", event.Status)

	assert.Equal(t, 4.0, event.Details["total"])
	assert.Equal(t, 2.0, event.Details["skipped"])
	failuresRaw, ok := event.Details["failures"]
	require.True(t, ok, "failed result must include 'failures' key in details")

	failuresJSON, err := json.Marshal(failuresRaw)
	require.NoError(t, err)

	var failures []map[string]interface{}
	err = json.Unmarshal(failuresJSON, &failures)
	require.NoError(t, err)
	require.Len(t, failures, 1)

	assert.Equal(t, "test-fail", failures[0]["task"])
	assert.Equal(t, "m1-linux", failures[0]["host"])
}

func TestRenderParallelResult_MachineMode_SuccessHasNoFailures(t *testing.T) {
	oldPretty := prettyMode
	defer func() { prettyMode = oldPretty }()
	prettyMode = false

	result := &parallel.Result{
		Passed: 2,
		Failed: 0,
		TaskResults: []parallel.TaskResult{
			{TaskName: "test-a", ExitCode: 0, Command: "pytest"},
			{TaskName: "test-b", ExitCode: 0, Command: "pytest"},
		},
	}

	output := captureStderr(t, func() {
		renderParallelResult(result, "", nil, "test", "", false)
	})

	var event PhaseEvent
	err := json.Unmarshal([]byte(output), &event)
	require.NoError(t, err)

	assert.Equal(t, "success", event.Status)
	assert.NotContains(t, event.Details, "skipped")
	assert.Equal(t, 2.0, event.Details["total"])
	_, hasFailures := event.Details["failures"]
	assert.False(t, hasFailures, "successful result should not include failures key")
}

// TestRenderParallelResult_MachineMode_NoTests pins how zero-test subtasks
// are reported: no_tests stays a bool, as for single runs, and the subtask
// names go in no_tests_tasks.
func TestRenderParallelResult_MachineMode_NoTests(t *testing.T) {
	withStructuredOutput(t)

	result := &parallel.Result{
		Passed: 2,
		TaskResults: []parallel.TaskResult{
			{TaskName: "shard-1", Command: "pytest tests/a", Output: []byte("collected 3 items\n\n===== 3 passed in 0.10s =====")},
			{TaskName: "shard-2", Command: "pytest tests/b -k typo", Output: []byte("collected 0 items\n\n===== no tests ran in 0.05s =====")},
		},
	}

	event := resultEvent(t, parseEvents(t, captureStderr(t, func() {
		renderParallelResult(result, "", nil, "test", "", false)
	})))

	assert.Equal(t, true, event.Details["no_tests"])
	assert.Equal(t, []interface{}{"shard-2"}, event.Details["no_tests_tasks"])
}

func TestBuildSubtaskInfos_PlaceholderSubstitution(t *testing.T) {
	proj := &config.Config{
		Tasks: map[string]config.TaskConfig{
			"test-py": {Run: "pytest {args:-.} -n 4 | grep -v PASS"},
		},
	}
	parentTask := &config.TaskConfig{
		Parallel:    []string{"test-py"},
		ForwardArgs: true,
	}

	infos, err := buildSubtaskInfos(proj, parentTask, []string{"test-py"}, []string{"tests/foo.py"}, shardPolicy{})
	require.NoError(t, err)
	require.Len(t, infos, 1)
	assert.Equal(t, "pytest 'tests/foo.py' -n 4 | grep -v PASS", infos[0].Command)
}

func TestBuildSubtaskInfos_PlaceholderDefaultWithoutArgs(t *testing.T) {
	proj := &config.Config{
		Tasks: map[string]config.TaskConfig{
			"test-py": {Run: "pytest {args:-.} -n 4"},
		},
	}
	// forward_args not even set: defaults still apply
	parentTask := &config.TaskConfig{
		Parallel: []string{"test-py"},
	}

	infos, err := buildSubtaskInfos(proj, parentTask, []string{"test-py"}, nil, shardPolicy{})
	require.NoError(t, err)
	require.Len(t, infos, 1)
	assert.Equal(t, "pytest . -n 4", infos[0].Command)
}

func TestBuildSubtaskInfos_CompoundSubtaskWithoutPlaceholderErrors(t *testing.T) {
	proj := &config.Config{
		Tasks: map[string]config.TaskConfig{
			"test-py": {Run: "pytest -n 4 | grep -v PASS"},
		},
	}
	parentTask := &config.TaskConfig{
		Parallel:    []string{"test-py"},
		ForwardArgs: true,
	}

	_, err := buildSubtaskInfos(proj, parentTask, []string{"test-py"}, []string{"tests/foo.py"}, shardPolicy{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "{args} placeholder")
}

// TestExtractTaskFailures_OutputTailIsPlainText: output_tail is read by
// agents and scripts, so the runner's colors are stripped from it.
func TestExtractTaskFailures_OutputTailIsPlainText(t *testing.T) {
	result := &parallel.Result{
		Failed: 1,
		TaskResults: []parallel.TaskResult{{
			TaskName: "build",
			Host:     "m4-mini",
			ExitCode: 1,
			Command:  "make build",
			Output:   []byte("\x1b[31mNo test files found, exiting with code 1\x1b[39m\n\x1b[2mfilter: \x1b[22m\x1b[33mfoo\x1b[39m\n"),
		}},
	}

	failures := parseTaskOutcomes(result, "").extractTaskFailures(result, "")
	require.Len(t, failures, 1)
	assert.Equal(t, "No test files found, exiting with code 1\nfilter: foo", failures[0]["output_tail"])
}

// Tests that construct results directly have no OnTaskDone callbacks.
func parseTaskOutcomes(result *parallel.Result, root string) taskReports {
	reports := make(taskReports, len(result.TaskResults))
	for i := range result.TaskResults {
		tr := &result.TaskResults[i]
		tr.TaskIndex = i
		reports[i].parse(*tr, root)
	}
	return reports
}

func renderParallelResult(result *parallel.Result, root string, writer *logs.LogWriter, name, reason string, repeated bool) int {
	return parseTaskOutcomes(result, root).renderParallelResult(result, writer, name, reason, repeated)
}

func reportTasks(cfg *parallel.Config, writer *logs.LogWriter, total int, root string) func() {
	return make(taskReports, total).reportTasks(cfg, writer, root)
}

func buildSubtaskInfos(proj *config.Config, parent *config.TaskConfig, names, args []string, policy shardPolicy) ([]parallel.TaskInfo, error) {
	subtasks := make([]config.Subtask, len(names))
	for i, name := range names {
		subtasks[i] = config.Subtask{Name: name}
	}
	plan, err := buildSubtaskPlan(proj, parent, subtasks, args, policy)
	if err != nil {
		return nil, err
	}
	return plan.tasks, nil
}

func TestLiveFailureDetails(t *testing.T) {
	withStructuredOutput(t)
	const vitest = "⎯⎯⎯ Failed Tests 1 ⎯⎯⎯\n FAIL  tests/a.test.ts > suite > fails\nAssertionError: bad\n ❯ tests/a.test.ts:4:13\n\n Test Files  1 failed (1)\n      Tests  1 failed (1)\n"
	const playwright = "Running 1 test using 1 worker\n\n  1) tests/a.spec.ts:8:1 › pays ──\n\n    TypeError: bad input\n\n  1 failed\n    tests/a.spec.ts:8:1 › pays ──\n"
	for _, tt := range []struct{ command, log, name, file, msg string }{
		{"vitest run", vitest, "suite > fails", "tests/a.test.ts:4", "AssertionError: bad"},
		{"playwright test", playwright, "pays", "tests/a.spec.ts:8", "TypeError: bad input"},
	} {
		t.Run(tt.command, func(t *testing.T) {
			var cfg parallel.Config
			reports := make(taskReports, 2)
			finish := reports.reportTasks(&cfg, nil, "")
			failed := parallel.TaskResult{TaskName: "unit", TaskIndex: 1, Host: "mini", Command: tt.command, Output: []byte(tt.log), Ran: true, ExitCode: 1}
			other := parallel.TaskResult{TaskName: "other", TaskIndex: 0, Ran: true}
			events := parseEvents(t, captureStderr(t, func() { cfg.OnTaskDone(failed) }))
			live := eventsWith(events, "exec", "failed")
			require.Len(t, live, 1)
			want := []interface{}{map[string]interface{}{"name": tt.name, "file": tt.file, "message": tt.msg}}
			assert.Equal(t, want, live[0].Details["tests"])
			assert.NotContains(t, live[0].Details, "output_tail")

			// The final report can use the parsed outcome even after the log is gone.
			failed.Output = nil
			result := &parallel.Result{Failed: 1, Passed: 1, TaskResults: []parallel.TaskResult{failed, other}}
			final := resultEvent(t, parseEvents(t, captureStderr(t, func() {
				cfg.OnTaskDone(other)
				finish()
				reports.renderParallelResult(result, nil, "group", "", false)
			})))
			assert.Equal(t, 1.0, final.Details["summary"].(map[string]interface{})["failed"])
			failures := final.Details["failures"].([]interface{})
			require.Len(t, failures, 1)
			assert.Equal(t, want, failures[0].(map[string]interface{})["tests"])
		})
	}
}

func TestLiveFailureLimitAndTail(t *testing.T) {
	withStructuredOutput(t)
	var log strings.Builder
	for i := range 7 {
		fmt.Fprintf(&log, "FAILED tests/a.py::test_%d - bad\n", i)
	}
	log.WriteString("7 failed in 0.10s\n")
	result := &parallel.Result{Passed: 1, Failed: 1, TaskResults: []parallel.TaskResult{
		{TaskName: "pipe", TaskIndex: 0, Ran: true, Command: "pytest | cat", Output: []byte(log.String())},
		{TaskName: "build", TaskIndex: 1, Ran: true, Command: "make", ExitCode: 2, Output: []byte("\x1b[31mmissing file\x1b[0m\n")},
	}}
	var cfg parallel.Config
	reports := make(taskReports, 2)
	finish := reports.reportTasks(&cfg, nil, "")
	events := parseEvents(t, captureStderr(t, func() {
		var workers sync.WaitGroup
		for _, tr := range result.TaskResults {
			workers.Go(func() { cfg.OnTaskDone(tr) })
		}
		workers.Wait()
		finish()
		reports.renderParallelResult(result, nil, "group", "", false)
	}))
	live := eventsWith(events, "exec", "failed")
	require.Len(t, live, 2)
	failures := resultEvent(t, events).Details["failures"].([]interface{})
	require.Len(t, failures, 2)
	pipe := failures[0].(map[string]interface{})
	tests := pipe["tests"].([]interface{})
	require.Len(t, tests, 7)
	assert.NotContains(t, pipe, "more_failures")
	for _, event := range live {
		if event.Details["task"] == "build" {
			assert.Equal(t, "missing file", event.Details["output_tail"])
			assert.Equal(t, failures[1].(map[string]interface{})["output_tail"], event.Details["output_tail"])
			continue
		}
		assert.Equal(t, true, event.Details["piped_exit_code"])
		assert.Equal(t, 0, *event.ExitCode)
		assert.Equal(t, tests[:5], event.Details["tests"])
		assert.Equal(t, 2.0, event.Details["more_failures"])
		assert.NotContains(t, event.Details, "rerun")
	}
}
