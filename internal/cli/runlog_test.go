package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTailLines(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "output.log")

	t.Run("missing file returns nil", func(t *testing.T) {
		assert.Nil(t, tailLines(filepath.Join(dir, "nope.log"), 5))
	})

	t.Run("fewer lines than requested returns all", func(t *testing.T) {
		require.NoError(t, os.WriteFile(path, []byte("a\nb\n"), 0o644))
		assert.Equal(t, []string{"a", "b"}, tailLines(path, 10))
	})

	t.Run("returns last n lines", func(t *testing.T) {
		require.NoError(t, os.WriteFile(path, []byte("1\n2\n3\n4\n5\n"), 0o644))
		assert.Equal(t, []string{"4", "5"}, tailLines(path, 2))
	})

	t.Run("empty file returns nil", func(t *testing.T) {
		require.NoError(t, os.WriteFile(path, []byte(""), 0o644))
		assert.Nil(t, tailLines(path, 3))
	})

	t.Run("large file reads only the end", func(t *testing.T) {
		big := strings.Repeat("filler line\n", 200_000) // > maxTailReadBytes
		require.NoError(t, os.WriteFile(path, []byte(big+"last\n"), 0o644))
		lines := tailLines(path, 1)
		assert.Equal(t, []string{"last"}, lines)
	})
}

// TestAttachRunOutcomeNoTests pins that a run collecting zero tests is flagged
// in the result envelope. Without the no_tests detail such a run is reported
// exactly like a clean suite - the original false-green bug.
func TestAttachRunOutcomeNoTests(t *testing.T) {
	tests := []struct {
		name        string
		command     string
		logContents string
		wantNoTests bool
	}{
		{
			name:        "pytest collected nothing",
			command:     "uv run pytest tests/scripts/test_cluster.py -k classify",
			logContents: "collected 0 items\n\n===== no tests ran in 0.05s =====\n",
			wantNoTests: true,
		},
		{
			name:        "pytest ran tests",
			command:     "uv run pytest tests/",
			logContents: "collected 2 items\n\n===== 2 passed in 0.10s =====\n",
			wantNoTests: false,
		},
		{
			name:        "collect-only is an intentional zero-test run",
			command:     "uv run pytest --collect-only tests/",
			logContents: "collected 12 items\n\n12 tests collected in 0.01s\n",
			wantNoTests: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logPath := filepath.Join(t.TempDir(), "output.log")
			require.NoError(t, os.WriteFile(logPath, []byte(tt.logContents), 0o600))

			wf := &WorkflowContext{}
			attachRunOutcome(wf, tt.command, logPath, 0)

			noTests, present := wf.ResultDetails["no_tests"].(bool)
			if tt.wantNoTests {
				assert.True(t, present && noTests, "expected no_tests detail")
			} else {
				assert.False(t, present && noTests, "no_tests must not be set")
			}
		})
	}
}

// TestAttachRunOutcomePipedExitCode pins the caveat that explains why the exit
// code can't be trusted on a zero-test run: a pipe means the shell reported the
// last stage's status, not the runner's. The flag is advisory only - rr does not
// rewrite the command, since `cmd | grep -q` tolerates upstream failure on
// purpose.
func TestAttachRunOutcomePipedExitCode(t *testing.T) {
	const noTestsLog = "collected 0 items\n\n===== no tests ran in 0.05s =====\n"

	tests := []struct {
		name      string
		command   string
		log       string
		wantPiped bool
	}{
		{
			name:      "piped zero-test run",
			command:   "uv run pytest -k classify | tail -8",
			log:       noTestsLog,
			wantPiped: true,
		},
		{
			name:      "unpiped zero-test run",
			command:   "uv run pytest -k classify",
			log:       noTestsLog,
			wantPiped: false,
		},
		{
			name:      "pipe but tests actually ran",
			command:   "uv run pytest tests/ | tail -8",
			log:       "collected 2 items\n\n===== 2 passed in 0.10s =====\n",
			wantPiped: false,
		},
		{
			name:      "piped run with failed tests",
			command:   "uv run pytest tests/ | tail -8",
			log:       "collected 2 items\n\n===== 1 failed, 1 passed in 0.10s =====\n",
			wantPiped: true,
		},
		{
			name:      "logical or is not a pipe",
			command:   "uv run pytest -k classify || true",
			log:       noTestsLog,
			wantPiped: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logPath := filepath.Join(t.TempDir(), "output.log")
			require.NoError(t, os.WriteFile(logPath, []byte(tt.log), 0o600))

			wf := &WorkflowContext{}
			attachRunOutcome(wf, tt.command, logPath, 0)

			piped, present := wf.ResultDetails["piped_exit_code"].(bool)
			assert.Equal(t, tt.wantPiped, present && piped)
		})
	}
}

// A pipe can give a run with failed tests exit code 0. The result says it
// failed, lists the tests and says why the exit code doesn't.
func TestRunTask_PipeHidesFailedTests(t *testing.T) {
	const report = `printf '=== short test summary info ===\nFAILED tests/a.py::test_x - assert 1 == 2\n1 failed in 0.10s\n'`
	tests := []struct {
		name, run  string
		wantStatus string
		wantCode   int
		wantPiped  bool
	}{
		{"piped", "true pytest; (" + report + "; exit 1) | tail -5", "failed", 0, true},
		{"pipe that keeps the exit code", "true pytest; " + report + " | (cat; exit 1)", "failed", 1, false},
		{"passed", "true pytest; echo '1 passed in 0.10s' | tail -5", "success", 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withStructuredOutput(t)
			projectDir, lockCfg := writeMachineLockConfigs(t, "[dev]")
			writeTasks(t, projectDir, lockCfg, "  suite:\n    run: |-\n      "+tt.run)
			t.Chdir(projectDir)

			var code int
			var err error
			_, stderr := runCaptured(t, func() { code, err = RunTask(TaskOptions{TaskName: "suite"}) })
			require.NoError(t, err, stderr)
			assert.Equal(t, tt.wantCode, code, stderr)

			result := resultEvent(t, parseEvents(t, stderr))
			assert.Equal(t, tt.wantStatus, result.Status, stderr)
			piped, _ := result.Details["piped_exit_code"].(bool)
			assert.Equal(t, tt.wantPiped, piped)
			if tt.wantStatus == "failed" {
				assert.Len(t, result.Details["failures"], 1)
			}
		})
	}

	t.Run("--pretty", func(t *testing.T) {
		withPrettyOutput(t)
		projectDir, lockCfg := writeMachineLockConfigs(t, "[dev]")
		writeTasks(t, projectDir, lockCfg, "  suite:\n    run: |-\n      "+tests[0].run)
		t.Chdir(projectDir)
		stdout, stderr := runCaptured(t, func() { _, _ = RunTask(TaskOptions{TaskName: "suite"}) })
		assert.Contains(t, stdout+stderr, "Tests failed, but the exit code is 0")
	})
}

// TestAttachRunOutcomeFailures checks the JSON renderer of the shared
// outcome: failures only for failed runs, file:line joined, and messages
// truncated here (the parser keeps them whole).
func TestAttachRunOutcomeFailures(t *testing.T) {
	long := strings.Repeat("x", maxFailureMessageLen+200)
	log := "collected 1 item\n\n" +
		"tests/test_math.py::test_div FAILED [100%]\n\n" +
		"=================================== FAILURES ===================================\n" +
		"_________________________________ test_div _________________________________\n\n" +
		"E       ZeroDivisionError: " + long + "\n\n" +
		"tests/test_math.py:12: ZeroDivisionError\n" +
		"========================= 1 failed in 0.03s ==========================\n"
	logPath := filepath.Join(t.TempDir(), "output.log")
	require.NoError(t, os.WriteFile(logPath, []byte(log), 0o600))

	t.Run("failed run lists failures", func(t *testing.T) {
		wf := &WorkflowContext{}
		outcome := attachRunOutcome(wf, "pytest tests/", logPath, 1)

		require.Len(t, outcome.Failures, 1)
		assert.Contains(t, outcome.Failures[0].Message, long, "the parsed outcome keeps the full message")

		failures, ok := wf.ResultDetails["failures"].([]map[string]string)
		require.True(t, ok)
		require.Len(t, failures, 1)
		assert.Equal(t, "test_div", failures[0]["name"])
		assert.Equal(t, "tests/test_math.py:12", failures[0]["file"])
		assert.LessOrEqual(t, len(failures[0]["message"]), maxFailureMessageLen+len(failureMessageElision))
		assert.Contains(t, failures[0]["message"], failureMessageElision)
	})

	t.Run("passing run lists none", func(t *testing.T) {
		wf := &WorkflowContext{}
		attachRunOutcome(wf, "pytest tests/", logPath, 0)
		assert.NotContains(t, wf.ResultDetails, "failures")
	})
}

func TestTruncateFailureMessage(t *testing.T) {
	short := "AssertionError: expected 1 to be 2"
	assert.Equal(t, short, truncateFailureMessage(short))

	// A matcher that dumps a DOM node: the start says what was asserted, the
	// end says what was found. Both survive; the attribute noise between them
	// doesn't.
	long := "expected document not to contain element, found <button\n  class=\"" +
		strings.Repeat("inline-flex ", 100) + "\"\n>\n  Retry\n</button> instead"
	got := truncateFailureMessage(long)
	assert.LessOrEqual(t, len(got), maxFailureMessageLen+len(failureMessageElision))
	assert.True(t, strings.HasPrefix(got, "expected document not to contain element"))
	assert.True(t, strings.HasSuffix(got, "Retry\n</button> instead"))

	// Cutting inside a multi-byte character doesn't leave invalid UTF-8.
	assert.True(t, utf8.ValidString(truncateFailureMessage(strings.Repeat("⎯", maxFailureMessageLen))))
}

func TestNoTestsMessage(t *testing.T) {
	withStructuredOutput(t)
	const vitest = "No test files found, exiting with code 0\n"
	const playwright = "Error: No tests found.\n"
	const deselected = "collected 3 items / 3 deselected / 0 selected\n\n===== 3 deselected in 0.00s =====\n"
	for _, tt := range []struct{ command, log, selection, check string }{
		{"vitest run '-t' 'typo'", vitest, "-t 'typo'", "filter"},
		{"uv run pytest tests/ -k 'no match'", deselected, "'tests/' -k 'no match'", "path and the filter"},
		{"npx playwright test --grep typo", playwright, "--grep 'typo'", "filter"},
		{"playwright test --grep=x", playwright, "--grep 'x'", "filter"},
		{"vitest run 'src/not here.test.ts'", vitest, "'src/not here.test.ts'", "path"},
	} {
		t.Run(tt.command, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "run.log")
			require.NoError(t, os.WriteFile(path, []byte(tt.log), 0o600))
			wf := &WorkflowContext{}
			wf.AddResultDetail("message", "Saved the log.")
			attachRunOutcome(wf, tt.command, path, 0)
			stderr := captureStderr(t, func() { (&StructuredReporter{}).CommandComplete(0, "mini", 0, 0, wf.ResultDetails) })
			event := resultEvent(t, parseEvents(t, stderr))
			require.Equal(t, true, event.Details["no_tests"], stderr)
			assert.Equal(t, 0, *event.ExitCode)
			want := "Saved the log. No tests ran: nothing matched " + tt.selection + ". Check the " + tt.check + "."
			assert.Equal(t, want, event.Details["message"])
		})
	}
}

func TestTestSelection(t *testing.T) {
	for _, tt := range []struct{ command, want string }{
		{"go test ./... -run '^NoSuchTest$'", "'./...' -run '^NoSuchTest$'"},
		{"npx vitest run src/typo.test.ts -t adds", "'src/typo.test.ts' -t 'adds'"},
		{"playwright test pw/typo.spec.ts -g adds", "'pw/typo.spec.ts' -g 'adds'"},
		{"npx vitest@3.2.4 run typo", "'typo'"},
		{"vitest run --config vitest.unit.ts --reporter dot typo", "'typo'"},
		{"npx jest --silent jst/typo.test.js", "'jst/typo.test.js'"},
		// The words before the runner have flags and paths of their own.
		{"timeout -k 10 600 npx vitest run src/typo.test.ts", "'src/typo.test.ts'"},
		{"docker exec -t web npx vitest run src/typo.test.ts", "'src/typo.test.ts'"},
		// Nothing was chosen, or rr can't tell what was.
		{"vitest run --config vitest.unit.ts", ""},
		{"vitest run --project typo -t adds", ""},
		{"vitest run -- src/typo.test.ts", ""},
		{"vitest run -t", ""},
		{"go test ./cmd", ""},
		{"make -k test", ""},
		{"bash scripts/test.sh", ""},
		{"npm test -- -t typo", ""},
		{"docker exec jest npx vitest run typo", ""},
		{"pytest -k typo | tail", ""},
	} {
		t.Run(tt.command, func(t *testing.T) {
			got, _ := testSelection(tt.command)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestNoTestsPrettyAndJSON(t *testing.T) {
	shardedProject(t, "[dev]", `  unit:
    run: ./vitest run
`)
	require.NoError(t, os.WriteFile("vitest", []byte("#!/bin/sh\necho 'No test files found, exiting with code 0'\n"), 0o700))
	run := func() {
		code, err := RunTask(TaskOptions{TaskName: "unit", Args: []string{"-t", "typo"}})
		require.NoError(t, err)
		require.Zero(t, code)
	}
	_, stderr := runCaptured(t, run)
	details := resultEvent(t, parseEvents(t, stderr)).Details
	const want = "No tests ran: nothing matched -t 'typo'. Check the filter."
	assert.Equal(t, want, details["message"])
	withPrettyOutput(t)
	stdout, stderr := runCaptured(t, run)
	assert.Contains(t, stdout+stderr, want)
}
