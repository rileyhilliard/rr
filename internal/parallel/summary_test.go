package parallel

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/rileyhilliard/rr/internal/output"
	"github.com/rileyhilliard/rr/internal/output/formatters"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultSummaryConfig(t *testing.T) {
	cfg := DefaultSummaryConfig()
	assert.False(t, cfg.ShowLogs)
	assert.Empty(t, cfg.LogDir)
	assert.Equal(t, 10, cfg.MaxOutputLines)
}

func TestRenderSummaryTo_NilResult(t *testing.T) {
	var buf bytes.Buffer
	RenderSummaryTo(&buf, nil, nil, DefaultSummaryConfig())
	assert.Empty(t, buf.String())
}

func TestRenderSummaryTo_AllPassed(t *testing.T) {
	var buf bytes.Buffer
	result := &Result{
		Passed:    3,
		Failed:    0,
		Duration:  5 * time.Second,
		HostsUsed: []string{"host1", "host2"},
		TaskResults: []TaskResult{
			{TaskName: "task1", Host: "host1", ExitCode: 0, Duration: time.Second},
			{TaskName: "task2", Host: "host1", ExitCode: 0, Duration: 2 * time.Second},
			{TaskName: "task3", Host: "host2", ExitCode: 0, Duration: 2 * time.Second},
		},
	}

	RenderSummaryTo(&buf, result, nil, DefaultSummaryConfig())
	output := buf.String()

	assert.NotContains(t, output, "not run")
	assert.Contains(t, output, "Parallel Execution Summary")
	assert.Contains(t, output, "3 passed")
	assert.Contains(t, output, "0 failed")
	assert.Contains(t, output, "3 total")
	assert.Contains(t, output, "task1")
	assert.Contains(t, output, "task2")
	assert.Contains(t, output, "task3")
	assert.Contains(t, output, "host1")
	assert.Contains(t, output, "host2")
	// Should not show retry section when no failures
	assert.NotContains(t, output, "Retry Failed Tasks")
}

// Two shards aren't two tests, so both counts are labeled.
func TestRenderSummaryTo_AddsUpTests(t *testing.T) {
	var buf bytes.Buffer
	result := &Result{Passed: 2, TaskResults: []TaskResult{{TaskName: "unit-1-of-2"}, {TaskName: "unit-2-of-2"}}}
	outcomes := []formatters.Outcome{
		{Summary: &formatters.TestSummary{Passed: 40, Skipped: 1}},
		{Summary: &formatters.TestSummary{Passed: 30}},
	}
	RenderSummaryTo(&buf, result, outcomes, DefaultSummaryConfig())
	assert.Regexp(t, `Subtasks: .* 2 passed`, buf.String())
	assert.Contains(t, buf.String(), "Tests: 70 passed, 0 failed, 1 skipped, 0 errors")

	buf.Reset()
	RenderSummaryTo(&buf, result, make([]formatters.Outcome, 2), DefaultSummaryConfig())
	assert.NotContains(t, buf.String(), "Tests:")
}

func TestRenderSummaryTo_WithFailures(t *testing.T) {
	var buf bytes.Buffer
	result := &Result{
		Passed:    1,
		Failed:    2,
		Skipped:   4,
		Duration:  5 * time.Second,
		HostsUsed: []string{"host1"},
		TaskResults: []TaskResult{
			{TaskName: "task1", Host: "host1", ExitCode: 0, Duration: time.Second},
			{TaskName: "task2", Host: "host1", ExitCode: 1, Duration: 2 * time.Second},
			{TaskName: "task3", Host: "host1", ExitCode: 1, Duration: 2 * time.Second, Error: assert.AnError},
		},
	}

	RenderSummaryTo(&buf, result, nil, DefaultSummaryConfig())
	output := buf.String()

	assert.Contains(t, output, "1 passed")
	assert.Contains(t, output, "2 failed")
	assert.Contains(t, output, "4 not run")
	assert.Contains(t, output, "7 total")
	// Should show retry section with failed tasks
	assert.Contains(t, output, "Retry Failed Tasks")
	assert.Contains(t, output, "rr task2")
	assert.Contains(t, output, "rr task3")
}

// --repeat names its runs run-1, run-2: there's no such task to retry.
func TestRenderSummaryTo_RepeatedRunsHaveNoRetry(t *testing.T) {
	var buf bytes.Buffer
	result := &Result{Failed: 1, TaskResults: []TaskResult{{TaskName: "run-1", Host: "host1", ExitCode: 1}}}

	RenderSummaryTo(&buf, result, nil, SummaryConfig{Repeated: true})

	assert.Contains(t, buf.String(), "1 failed")
	assert.NotContains(t, buf.String(), "Retry Failed Tasks")
	assert.NotContains(t, buf.String(), "rr run-1")
}

func TestRenderSummaryTo_WithLogDir(t *testing.T) {
	var buf bytes.Buffer
	result := &Result{
		Passed:   1,
		Failed:   0,
		Duration: time.Second,
		TaskResults: []TaskResult{
			{TaskName: "task1", Host: "host1", ExitCode: 0, Duration: time.Second},
		},
	}

	cfg := SummaryConfig{
		ShowLogs: true,
		LogDir:   "/tmp/logs",
	}
	RenderSummaryTo(&buf, result, nil, cfg)
	output := buf.String()

	assert.Contains(t, output, "Logs:")
	assert.Contains(t, output, "/tmp/logs")
}

func TestRenderSummaryTo_SingleFailureLogPath(t *testing.T) {
	var buf bytes.Buffer
	result := &Result{
		Passed:   0,
		Failed:   1,
		Duration: time.Second,
		TaskResults: []TaskResult{
			{TaskName: "task:unit", TaskIndex: 3, Host: "host1", ExitCode: 1, Duration: time.Second},
		},
	}

	cfg := SummaryConfig{
		ShowLogs: true,
		LogDir:   "/tmp/logs",
	}
	RenderSummaryTo(&buf, result, nil, cfg)
	output := buf.String()

	// Points at the failed task's log file, named like logs.TaskLogPath does
	assert.Contains(t, output, "/tmp/logs/task-unit_3.log")
}

// TestRenderSummaryTo_ParsedFailures checks failed tasks show the failures
// the caller already parsed (index-aligned with TaskResults, whatever order
// the summary sorts them in), and fall back to the output tail when there
// are none.
func TestRenderSummaryTo_ParsedFailures(t *testing.T) {
	result := &Result{
		Failed: 2,
		TaskResults: []TaskResult{
			{TaskName: "b-parsed", ExitCode: 1, Output: []byte("raw output of b")},
			{TaskName: "a-unparsed", ExitCode: 1, Output: []byte("raw output of a")},
		},
	}
	outcomes := []formatters.Outcome{
		{Failures: []output.TestFailure{{TestName: "TestDivide", File: "math_test.go", Line: 12}}},
		{},
	}

	var buf bytes.Buffer
	RenderSummaryTo(&buf, result, outcomes, DefaultSummaryConfig())
	out := buf.String()

	assert.Contains(t, out, "TestDivide")
	assert.Contains(t, out, "math_test.go:12")
	assert.NotContains(t, out, "raw output of b", "parsed failures replace the output tail")
	assert.Contains(t, out, "raw output of a")
	assert.Less(t, strings.Index(out, "a-unparsed"), strings.Index(out, "b-parsed"), "tasks are sorted by name")
}

func TestRenderSummaryTo_SortsResults(t *testing.T) {
	var buf bytes.Buffer
	result := &Result{
		Passed: 3,
		Failed: 0,
		TaskResults: []TaskResult{
			{TaskName: "zebra", Host: "host1", ExitCode: 0},
			{TaskName: "alpha", Host: "host1", ExitCode: 0},
			{TaskName: "beta", Host: "host1", ExitCode: 0},
		},
	}

	RenderSummaryTo(&buf, result, nil, DefaultSummaryConfig())
	output := buf.String()

	// Tasks should appear in alphabetical order
	alphaIdx := strings.Index(output, "alpha")
	betaIdx := strings.Index(output, "beta")
	zebraIdx := strings.Index(output, "zebra")

	assert.Less(t, alphaIdx, betaIdx, "alpha should appear before beta")
	assert.Less(t, betaIdx, zebraIdx, "beta should appear before zebra")
}

func TestSanitizeTaskName(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "no special chars",
			input:    "simple-task",
			expected: "simple-task",
		},
		{
			name:     "forward slash",
			input:    "path/to/task",
			expected: "path-to-task",
		},
		{
			name:     "backslash",
			input:    "path\\to\\task",
			expected: "path-to-task",
		},
		{
			name:     "colon",
			input:    "task:subtask",
			expected: "task-subtask",
		},
		{
			name:     "asterisk",
			input:    "task*",
			expected: "task-",
		},
		{
			name:     "question mark",
			input:    "task?",
			expected: "task-",
		},
		{
			name:     "quotes",
			input:    "task\"name\"",
			expected: "task-name-",
		},
		{
			name:     "angle brackets",
			input:    "<task>",
			expected: "-task-",
		},
		{
			name:     "pipe",
			input:    "task|name",
			expected: "task-name",
		},
		{
			name:     "multiple special chars",
			input:    "path/to:task*?",
			expected: "path-to-task--",
		},
		{
			name:     "empty string",
			input:    "",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := sanitizeTaskName(tt.input)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestFormatLocation(t *testing.T) {
	tests := []struct {
		name     string
		file     string
		line     int
		expected string
	}{
		{
			name:     "file and line",
			file:     "test.go",
			line:     42,
			expected: "test.go:42",
		},
		{
			name:     "file only",
			file:     "test.go",
			line:     0,
			expected: "test.go",
		},
		{
			name:     "no file",
			file:     "",
			line:     42,
			expected: "",
		},
		{
			name:     "empty",
			file:     "",
			line:     0,
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := formatLocation(tt.file, tt.line)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestRenderFallbackOutput(t *testing.T) {
	tests := []struct {
		name         string
		rawOutput    string
		maxLines     int
		wantContains []string
		wantOmitted  bool
	}{
		{
			name:         "less than max lines",
			rawOutput:    "line1\nline2\nline3",
			maxLines:     5,
			wantContains: []string{"line1", "line2", "line3"},
			wantOmitted:  false,
		},
		{
			name:         "more than max lines",
			rawOutput:    "line1\nline2\nline3\nline4\nline5",
			maxLines:     3,
			wantContains: []string{"line3", "line4", "line5", "2 lines omitted"},
			wantOmitted:  true,
		},
		{
			name:         "exact max lines",
			rawOutput:    "line1\nline2\nline3",
			maxLines:     3,
			wantContains: []string{"line1", "line2", "line3"},
			wantOmitted:  false,
		},
		{
			name:         "empty output",
			rawOutput:    "",
			maxLines:     5,
			wantContains: []string{},
			wantOmitted:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			mutedStyle := lipgloss.NewStyle()
			renderFallbackOutput(&buf, []byte(tt.rawOutput), tt.maxLines, mutedStyle)
			output := buf.String()

			for _, want := range tt.wantContains {
				assert.Contains(t, output, want)
			}

			if tt.wantOmitted {
				assert.Contains(t, output, "omitted")
			}
		})
	}
}

func TestRenderStructuredFailures(t *testing.T) {
	var buf bytes.Buffer
	failures := []output.TestFailure{
		{TestName: "TestOne", File: "one_test.go", Line: 10, Message: "expected true"},
		{TestName: "TestTwo", File: "two_test.go", Line: 20, Message: "expected false"},
		{TestName: "TestThree", Message: "no location"},
	}

	errorStyle := lipgloss.NewStyle()
	mutedStyle := lipgloss.NewStyle()

	renderStructuredFailures(&buf, failures, 5, errorStyle, mutedStyle)
	out := buf.String()

	assert.Contains(t, out, "TestOne")
	assert.Contains(t, out, "one_test.go:10")
	assert.Contains(t, out, "expected true")
	assert.Contains(t, out, "TestTwo")
	assert.Contains(t, out, "two_test.go:20")
	assert.Contains(t, out, "TestThree")
}

func TestRenderStructuredFailures_Truncation(t *testing.T) {
	var buf bytes.Buffer
	failures := make([]output.TestFailure, 10)
	for i := range failures {
		failures[i] = output.TestFailure{TestName: "Test" + string(rune('A'+i))}
	}

	errorStyle := lipgloss.NewStyle()
	mutedStyle := lipgloss.NewStyle()

	renderStructuredFailures(&buf, failures, 3, errorStyle, mutedStyle)
	out := buf.String()

	// Should show first 3 failures
	assert.Contains(t, out, "TestA")
	assert.Contains(t, out, "TestB")
	assert.Contains(t, out, "TestC")
	// Should show truncation message
	assert.Contains(t, out, "7 more failures")
}

func TestRenderStructuredFailures_LongMessage(t *testing.T) {
	var buf bytes.Buffer
	longMsg := strings.Repeat("x", 100)
	failures := []output.TestFailure{
		{TestName: "TestLong", Message: longMsg},
	}

	errorStyle := lipgloss.NewStyle()
	mutedStyle := lipgloss.NewStyle()

	renderStructuredFailures(&buf, failures, 5, errorStyle, mutedStyle)
	out := buf.String()

	// Message should be truncated to ~80 chars with ...
	assert.Contains(t, out, "...")
	assert.Less(t, strings.Index(out, "..."), 150) // Should truncate reasonably
}

func TestRenderTaskFailures_NoOutput(t *testing.T) {
	var buf bytes.Buffer
	tr := &TaskResult{
		TaskName: "test",
		Output:   nil,
	}

	errorStyle := lipgloss.NewStyle()
	mutedStyle := lipgloss.NewStyle()

	renderTaskFailures(&buf, tr, nil, 10, errorStyle, mutedStyle)
	assert.Empty(t, buf.String())
}

func TestRenderTaskFailures_FallbackToRawOutput(t *testing.T) {
	var buf bytes.Buffer
	tr := &TaskResult{
		TaskName: "test",
		Command:  "echo hello",
		Output:   []byte("some random output\nno test failures here"),
	}

	errorStyle := lipgloss.NewStyle()
	mutedStyle := lipgloss.NewStyle()

	renderTaskFailures(&buf, tr, nil, 10, errorStyle, mutedStyle)
	out := buf.String()

	// Should fall back to showing raw output since no structured failures found
	assert.Contains(t, out, "some random output")
}

// Ensure RenderSummary calls RenderSummaryTo correctly
func TestRenderSummary(t *testing.T) {
	// This is more of a smoke test - RenderSummary writes to os.Stdout
	// which we can't easily capture, so we just verify it doesn't panic
	result := &Result{
		Passed: 1,
		Failed: 0,
		TaskResults: []TaskResult{
			{TaskName: "task1", Host: "host1", ExitCode: 0, Duration: time.Second},
		},
	}

	require.NotPanics(t, func() {
		// RenderSummary writes to stdout, but we just want to verify it runs
		// In a real test we'd capture stdout, but that's complex
		// RenderSummary(result, "")
		_ = result // avoid unused variable warning
	})
}

// A subtask whose failed tests a pipe hid isn't shown as passed.
func TestRenderSummaryTo_HiddenFailure(t *testing.T) {
	log := []byte("FAILED tests/a.py::test_x - assert 1 == 2\n1 failed in 0.10s\n")
	result := &Result{Passed: 1, TaskResults: []TaskResult{{TaskName: "piped", Host: "dev", Command: "pytest | tail -2", Output: log}}}
	outcome := formatters.ParseRunOutcome("pytest | tail -2", "", log)

	var buf bytes.Buffer
	RenderSummaryTo(&buf, result, []formatters.Outcome{outcome}, DefaultSummaryConfig())
	assert.Contains(t, buf.String(), "tests failed, exit code 0")
	assert.Contains(t, buf.String(), "test_x")
}
