package formatters

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/rileyhilliard/rr/internal/output"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const pytestFailureLog = `============================= test session starts ==============================
collected 3 items

tests/test_math.py::test_add PASSED [33%]
tests/test_math.py::test_sub PASSED [66%]
tests/test_math.py::test_div FAILED [100%]

=================================== FAILURES ===================================
_________________________________ test_div _________________________________

    def test_div():
>       assert divide(1, 0) == 0
E       ZeroDivisionError: division by zero

tests/test_math.py:12: ZeroDivisionError
=========================== short test summary info ============================
FAILED tests/test_math.py::test_div - ZeroDivisionError: division by zero
========================= 1 failed, 2 passed in 0.03s ==========================
`

func TestParseRunOutcome(t *testing.T) {
	tests := []struct {
		name         string
		command      string
		log          string
		wantSummary  *TestSummary
		wantFailures int
		wantNoTests  bool
		wantPiped    bool
	}{
		{
			name:         "pytest with a failure",
			command:      "pytest tests/",
			log:          pytestFailureLog,
			wantSummary:  &TestSummary{Passed: 2, Failed: 1},
			wantFailures: 1,
		},
		{
			name:        "pytest collected nothing",
			command:     "pytest -k typo",
			log:         "collected 0 items\n\n===== no tests ran in 0.05s =====\n",
			wantSummary: &TestSummary{NoTests: true},
			wantNoTests: true,
		},
		{
			name:        "piped zero-test run",
			command:     "pytest -k typo | tail -5",
			log:         "collected 0 items\n\n===== no tests ran in 0.05s =====\n",
			wantSummary: &TestSummary{NoTests: true},
			wantNoTests: true,
			wantPiped:   true,
		},
		{
			name:        "collect-only in the effective command is intentional",
			command:     "pytest tests/ --collect-only",
			log:         "collected 0 items\n\n===== no tests ran in 0.05s =====\n",
			wantSummary: nil,
		},
		{
			name:        "pytest per-test lines",
			command:     "pytest tests/",
			log:         "collected 3 items\n\ntests/t.py::test_pass PASSED [33%]\ntests/t.py::test_fail FAILED [66%]\ntests/t.py::test_skip SKIPPED [100%]\n===== 1 failed, 1 passed, 1 skipped in 0.03s =====\n",
			wantSummary: &TestSummary{Passed: 1, Failed: 1, Skipped: 1},
		},
		{
			// -q/-qq emit no per-test lines and an undecorated summary;
			// counts must come from the bare summary line.
			name:        "pytest -qq bare summary",
			command:     "bash -c 'cd opendata && uv run pytest \"$@\" -n 4 --no-cov -qq --tb=short' rr tests/foo.py",
			log:         "bringing up nodes...\n5 passed in 4.20s\n",
			wantSummary: &TestSummary{Passed: 5},
		},
		{
			name:        "pytest -qq bare summary with failures",
			command:     "bash -c 'cd opendata && uv run pytest \"$@\" -n 4 --no-cov -qq --tb=short' rr tests/foo.py",
			log:         "bringing up nodes...\n2 failed, 3 passed, 1 skipped in 1.10s\n",
			wantSummary: &TestSummary{Passed: 3, Failed: 2, Skipped: 1},
		},
		{
			name:         "go test",
			command:      "go test ./...",
			log:          "=== RUN   TestExample\n--- PASS: TestExample (0.00s)\n=== RUN   TestFail\n    example_test.go:15: Expected 1, got 2\n--- FAIL: TestFail (0.00s)\nFAIL\nexit status 1\nFAIL\texample\t0.005s\n",
			wantSummary:  &TestSummary{Passed: 1, Failed: 1},
			wantFailures: 1,
		},
		{
			// A passing vitest/jest run used to yield no summary at all.
			name:        "jest passing run",
			command:     "bunx jest",
			log:         " PASS  src/utils.test.ts\n   ✓ works (2ms)\n\nTest Suites: 1 passed, 1 total\nTests:       5 passed, 5 total\n",
			wantSummary: &TestSummary{Passed: 5},
		},
		{
			name:    "unrecognized output",
			command: "make build",
			log:     "compiling...\ndone\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := ParseRunOutcome(tt.command, "", []byte(tt.log))
			assert.Equal(t, tt.wantSummary, o.Summary)
			assert.Len(t, o.Failures, tt.wantFailures)
			assert.Equal(t, tt.wantNoTests, o.NoTests)
			assert.Equal(t, tt.wantPiped, o.PipedExitCode)
		})
	}
}

// TestParseRunOutcome_FailureDetail checks failures keep file, line, and the
// full message: truncation is the renderer's job, not the parser's.
func TestParseRunOutcome_FailureDetail(t *testing.T) {
	long := strings.Repeat("x", 2000)
	log := strings.Replace(pytestFailureLog, "E       ZeroDivisionError: division by zero",
		"E       ZeroDivisionError: "+long, 1)

	o := ParseRunOutcome("pytest tests/", "", []byte(log))
	require.Len(t, o.Failures, 1)
	f := o.Failures[0]
	assert.Equal(t, "test_div", f.TestName)
	assert.Equal(t, "tests/test_math.py", f.File)
	assert.Equal(t, 12, f.Line)
	assert.Contains(t, f.Message, long)
}

func TestParseRunOutcome_PytestFailure(t *testing.T) {
	command := "pytest tests/"
	output := []byte(`
============================= test session starts ==============================
collected 3 items

tests/test_example.py::test_pass PASSED [33%]
tests/test_example.py::test_fail FAILED [66%]
tests/test_example.py::test_skip SKIPPED [100%]

=================================== FAILURES ===================================
_________________________________ test_fail ________________________________

    def test_fail():
>       assert 1 == 2
E       AssertionError: assert 1 == 2

tests/test_example.py:5: AssertionError
=========================== short test summary info ============================
FAILED tests/test_example.py::test_fail - AssertionError: assert 1 == 2
========================= 1 failed, 1 passed, 1 skipped in 0.03s ==========================
`)

	failures := ParseRunOutcome(command, "", output).Failures

	require.Len(t, failures, 1)
	assert.Equal(t, "test_fail", failures[0].TestName)
	assert.Equal(t, "tests/test_example.py", failures[0].File)
	assert.Equal(t, 5, failures[0].Line)
	assert.Contains(t, failures[0].Message, "AssertionError")
}

func TestParseRunOutcome_GoTestFailure(t *testing.T) {
	command := "go test ./..."
	output := []byte(`
=== RUN   TestExample
--- PASS: TestExample (0.00s)
=== RUN   TestFail
    example_test.go:15: Expected 1, got 2
--- FAIL: TestFail (0.00s)
FAIL
exit status 1
FAIL	example	0.005s
`)

	failures := ParseRunOutcome(command, "", output).Failures

	require.Len(t, failures, 1)
	assert.Equal(t, "TestFail", failures[0].TestName)
	assert.Contains(t, failures[0].Message, "Expected 1, got 2")
}

func TestParseRunOutcome_UnknownFormat(t *testing.T) {
	command := "some-random-command"
	output := []byte("Some random output that doesn't match any known test format")

	failures := ParseRunOutcome(command, "", output).Failures

	assert.Nil(t, failures)
}

// TestParseRunOutcome_NoTests is the regression suite for false-green test
// runs: a command that executed zero tests previously reported success with
// no signal at all in the envelope. The "must not flag" cases matter as much
// as the positive ones - flagging an intentional zero-test run
// (--collect-only or go test -run ^$)
// would be a false red.
func TestParseRunOutcome_NoTests(t *testing.T) {
	tests := []struct {
		name    string
		command string
		output  string
		want    bool
	}{
		{
			name:    "pytest decorated no tests ran",
			command: "uv run pytest tests/x.py -k classify",
			output:  "collected 0 items\n\n===== no tests ran in 0.05s =====",
			want:    true,
		},
		{
			name:    "pytest quiet bare no tests ran",
			command: "uv run pytest tests/x.py -q -k classify",
			output:  "no tests ran in 0.05s",
			want:    true,
		},
		{
			name:    "vitest reports no tests",
			command: "bunx vitest run tests/tracking.test.ts",
			output:  " Test Files  1 failed (1)\n      Tests  no tests",
			want:    true,
		},
		{
			name:    "go test where every package lacks tests",
			command: "go test ./...",
			output:  "?   \tgithub.com/example/a\t[no test files]\n?   \tgithub.com/example/b\t[no test files]",
			want:    true,
		},
		{
			name:    "pytest collect-only collects but runs nothing by design",
			command: "pytest --collect-only tests/",
			output:  "collected 12 items\n\n12 tests collected in 0.01s",
			want:    false,
		},
		{
			name:    "go test -run with a plain ok line ran tests",
			command: "go test ./internal/lock/... -run TestLock",
			output:  "ok  \tgithub.com/example/lock\t0.002s",
			want:    false,
		},
		{
			name:    "jest passWithNoTests tolerates zero tests, and they're still reported",
			command: "jest --passWithNoTests",
			output:  "No tests found, exiting with code 0",
			want:    true,
		},
		{
			name:    "vitest behind npm test finds no test file",
			command: "npm test -- 'test/missing.test.js'",
			output:  "No test files found, exiting with code 1\n\nfilter: test/missing.test.js\n",
			want:    true,
		},
		{
			name:    "vitest behind npm test finds no test file and passes",
			command: "npm test -- 'test/missing.test.js' '--passWithNoTests'",
			output:  " RUN  v3.2.7 /home/dev/shop\n\nNo test files found, exiting with code 0\n",
			want:    true,
		},
		{
			name:    "a quoted name filter matches no vitest test",
			command: "npm test -- '-t' 'ZZnone'",
			output:  " Test Files  3 skipped (3)\n      Tests  12 skipped (12)\n",
			want:    true,
		},
		{
			name:    "a quoted name filter matches no node test",
			command: "node --test '--test-name-pattern=ZZnone'",
			output:  "✔ test/cart.test.js (41.2ms)\nℹ tests 1\nℹ suites 0\nℹ pass 1\nℹ fail 0\nℹ cancelled 0\nℹ skipped 0\nℹ todo 0\nℹ duration_ms 48.1\n",
			want:    true,
		},
		{
			name:    "a pytest filter deselects every test",
			command: "pytest py -k typo",
			output:  "collected 3 items / 3 deselected / 0 selected\n\n============================ 3 deselected in 0.00s =============================\n",
			want:    true,
		},
		{
			name:    "a pytest filter deselects every test, quietly",
			command: "pytest py -q -k typo",
			output:  "\n3 deselected in 0.00s\n",
			want:    true,
		},
		{
			name:    "a pytest filter leaves only an expected failure",
			command: "pytest py -k known",
			output:  "collected 3 items / 2 deselected / 1 selected\n\n================== 2 deselected, 1 xfailed in 0.01s ==================\n",
			want:    false,
		},
		{
			name:    "pytest lists the tests a filter leaves",
			command: "pytest py -q --co -k typo",
			output:  "\nno tests collected (3 deselected) in 0.00s\n",
			want:    false,
		},
		{
			name:    "a jest name filter matches no test",
			command: "npx jest jst/a.test.js -t typo",
			output:  "Test Suites: 1 skipped, 0 of 1 total\nTests:       3 skipped, 3 total\nSnapshots:   0 total\nTime:        0.08 s, estimated 1 s\nRan all test suites matching jst/a.test.js with tests matching \"typo\".\n",
			want:    true,
		},
		{
			name:    "a jest suite that skips on purpose",
			command: "npx jest jst/a.test.js",
			output:  "Test Suites: 1 skipped, 0 of 1 total\nTests:       3 skipped, 3 total\n",
			want:    false,
		},
		{
			name:    "a jest file doesn't load and the filter skips the others",
			command: "npx jest -t typo",
			output:  "Test Suites: 1 failed, 1 skipped, 1 of 2 total\nTests:       3 skipped, 3 total\n",
			want:    false,
		},
		{
			name:    "a script that mentions missing tests is not a test run",
			command: "make report",
			output:  "docs: No tests found, see README\n",
			want:    false,
		},
		{
			name:    "passing pytest run",
			command: "pytest tests/",
			output:  "collected 3 items\n\n===== 3 passed in 0.10s =====",
			want:    false,
		},
		{
			name:    "all-skipped run is not a no-tests run",
			command: "pytest tests/",
			output:  "collected 3 items\n\n===== 3 skipped in 0.05s =====",
			want:    false,
		},
		{
			name:    "go test mixing no-test packages with real passes",
			command: "go test ./...",
			output:  "?   \tgithub.com/example/a\t[no test files]\nok  \tgithub.com/example/b\t0.002s",
			want:    false,
		},
		{
			name:    "installing pytest is not a test run",
			command: "pip install pytest",
			output:  "Successfully installed pytest-7.4.0",
			want:    false,
		},
		{
			name:    "grepping for pytest is not a test run",
			command: "grep -r pytest .",
			output:  "conftest.py:import pytest",
			want:    false,
		},
		{
			name:    "unrecognized command",
			command: "make build",
			output:  "building...",
			want:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ParseRunOutcome(tt.command, "", []byte(tt.output)).NoTests)
		})
	}
}

// testdata/vitest-failures.txt is a real `bun run test` log as rr records it:
// vitest 5's default reporter, colors on, one test failing an assertion and one
// file failing to load. The command names only the package script, so vitest
// has to be recognized from the output.
func TestParseRunOutcome_VitestDefaultReporter(t *testing.T) {
	log, err := os.ReadFile("testdata/vitest-failures.txt")
	require.NoError(t, err)

	o := ParseRunOutcome("bun install --frozen-lockfile && bun run test", "", log)

	require.NotNil(t, o.Summary)
	assert.Equal(t, TestSummary{Passed: 468, Failed: 1, Errors: 1}, *o.Summary)

	require.Len(t, o.Failures, 2)

	suite := o.Failures[0]
	assert.Equal(t, "tests/zz-rr-probe-suite.test.ts", suite.TestName)
	assert.Equal(t, "tests/zz-rr-probe-suite.test.ts", suite.File)
	assert.Equal(t, 3, suite.Line)
	assert.Equal(t, "Error: probe: suite failed to load", suite.Message)

	test := o.Failures[1]
	assert.Equal(t, "rr probe > fails on purpose", test.TestName)
	assert.Equal(t, "tests/zz-rr-probe.test.ts", test.File)
	assert.Equal(t, 8, test.Line)
	assert.True(t, strings.HasPrefix(test.Message,
		"AssertionError: expected { status: 200 } to deeply equal { status: 500 }"), test.Message)
	assert.Contains(t, test.Message, `+   "status": 200,`)
	assert.NotContains(t, test.Message, "\x1b[", "ANSI codes are stripped")
	assert.NotContains(t, test.Message, "expect({ status: 200 })", "the code frame is left out")
}

func TestParseRunOutcome_VitestPassing(t *testing.T) {
	log := "\x1b[32m✓\x1b[39m tests/a.test.ts (3 tests) 5ms\n" +
		"\n" +
		"\x1b[2m Test Files \x1b[22m \x1b[1m\x1b[32m1 passed\x1b[39m\x1b[22m\x1b[90m (1)\x1b[39m\n" +
		"\x1b[2m      Tests \x1b[22m \x1b[1m\x1b[32m2 passed\x1b[39m\x1b[22m\x1b[2m | \x1b[22m\x1b[33m1 skipped\x1b[39m\x1b[90m (3)\x1b[39m\n"

	o := ParseRunOutcome("npm test", "", []byte(log))

	require.NotNil(t, o.Summary)
	assert.Equal(t, TestSummary{Passed: 2, Skipped: 1}, *o.Summary)
	assert.Empty(t, o.Failures)
}

// testdata/vitest-interleaved.txt: vitest writes its summary to stdout and the
// failure listing to stderr, and the log interleaves them, so the summary can
// land between two failure blocks. Every block after it must still be read.
func TestParseRunOutcome_VitestSummaryInsideFailures(t *testing.T) {
	log, err := os.ReadFile("testdata/vitest-interleaved.txt")
	require.NoError(t, err)

	o := ParseRunOutcome("bun run test", "", log)

	require.NotNil(t, o.Summary)
	assert.Equal(t, TestSummary{Passed: 461, Failed: 6}, *o.Summary)
	require.Len(t, o.Failures, 6)
	last := o.Failures[5]
	assert.Equal(t, "errorResponse > leaves an upstream failure's detail out of the body", last.TestName)
	assert.Equal(t, "tests/errors.test.ts", last.File)
}

// A vitest -t filter that matches nothing skips every test and exits 0. That
// ran nothing, like pytest's "-k typo", so no_tests says so; the skip count
// stays in the summary.
func TestParseRunOutcome_VitestFilterMatchedNothing(t *testing.T) {
	log := " ↓ tests/a.test.ts (3 tests | 3 skipped)\n" +
		"\n" +
		" Test Files  1 skipped (1)\n" +
		"      Tests  3 skipped (3)\n"

	o := ParseRunOutcome(`bun run test -t "no such test"`, "", []byte(log))
	require.NotNil(t, o.Summary)
	assert.Equal(t, TestSummary{Skipped: 3, NoTests: true}, *o.Summary)
	assert.True(t, o.NoTests)

	// No name filter: a suite that skips everything on purpose
	// (describe.skip, skipIf(!process.env.DB_URL), todo-only) ran what was asked.
	log = " Test Files  1 skipped (1)\n      Tests  2 skipped | 1 todo (3)\n"
	o = ParseRunOutcome("bun run test", "", []byte(log))
	require.NotNil(t, o.Summary)
	assert.Equal(t, TestSummary{Skipped: 3}, *o.Summary)
	assert.False(t, o.NoTests)

	// Some tests ran: skips alongside passes are ordinary.
	log = " Test Files  1 passed (1)\n      Tests  1 passed | 2 skipped (3)\n"
	o = ParseRunOutcome("bun run test", "", []byte(log))
	assert.False(t, o.NoTests)
}

// In a vitest workspace each FAIL line starts with the project's label.
func TestParseRunOutcome_VitestWorkspaceProjectLabel(t *testing.T) {
	log := "⎯⎯⎯ Failed Tests 1 ⎯⎯⎯\n" +
		"\n" +
		" FAIL  |unit| tests/a.test.ts > suite > fails\n" +
		"AssertionError: expected 1 to be 2\n" +
		" ❯ tests/a.test.ts:4:13\n" +
		"⎯⎯⎯⎯⎯[1/1]⎯\n" +
		"\n" +
		" Test Files  1 failed (1)\n" +
		"      Tests  1 failed | 2 passed (3)\n"

	o := ParseRunOutcome("bun run test", "", []byte(log))

	require.Len(t, o.Failures, 1)
	assert.Equal(t, "suite > fails", o.Failures[0].TestName)
	assert.Equal(t, "tests/a.test.ts", o.Failures[0].File)
	assert.Equal(t, 4, o.Failures[0].Line)
	assert.Equal(t, "AssertionError: expected 1 to be 2", o.Failures[0].Message)
}

// A log with two runs (watch mode, a rerun) reports the last one: its counts
// and its failures, not the earlier run's.
func TestParseRunOutcome_VitestRepeatedRun(t *testing.T) {
	first := " RUN  v5.0.0 /repo\n" +
		"⎯⎯⎯ Failed Suites 1 ⎯⎯⎯\n" +
		" FAIL  tests/a.test.ts [ tests/a.test.ts ]\n" +
		"Error: bad import\n" +
		"⎯⎯⎯⎯⎯⎯[1/1]⎯\n" +
		" Test Files  1 failed (1)\n      Tests  1 failed | 1 passed | 2 skipped (4)\n"
	second := " RERUN  tests/a.test.ts x1\n" +
		" Test Files  1 passed (1)\n      Tests  2 passed | 2 skipped (4)\n"

	o := ParseRunOutcome("bun run test", "", []byte(first+second))

	require.NotNil(t, o.Summary)
	assert.Equal(t, TestSummary{Passed: 2, Skipped: 2}, *o.Summary)
	assert.Empty(t, o.Failures)
}

// A file that fails to load can leave vitest with "Tests  no tests". That's a
// suite error, not a run that collected nothing.
func TestParseRunOutcome_VitestFailedSuiteNoTests(t *testing.T) {
	log := "⎯⎯⎯ Failed Suites 1 ⎯⎯⎯\n" +
		" FAIL  tests/a.test.ts [ tests/a.test.ts ]\n" +
		"Error: Cannot find module './missing'\n" +
		"⎯⎯⎯⎯⎯⎯[1/1]⎯\n" +
		" Test Files  1 failed (1)\n" +
		"      Tests  no tests\n"

	o := ParseRunOutcome("bun run test", "", []byte(log))

	require.NotNil(t, o.Summary)
	assert.Equal(t, TestSummary{Errors: 1}, *o.Summary)
	assert.False(t, o.NoTests)
	require.Len(t, o.Failures, 1)
}

// Colors written with colons (ESC[38:2::255:0:0m) are stripped too.
func TestStripANSI_ColonParameters(t *testing.T) {
	in := "\x1b[38:2::255:0:0m Test Files \x1b[39m 1 passed (1)"
	assert.Equal(t, " Test Files  1 passed (1)", string(StripANSI([]byte(in))))
}

// The stdout summary can land inside a failure block before its location
// line. It isn't part of the failure's message.
func TestParseRunOutcome_VitestSummaryBeforeLocation(t *testing.T) {
	log := "⎯⎯⎯ Failed Tests 1 ⎯⎯⎯\n" +
		"\n" +
		" FAIL  tests/a.test.ts > s > fails\n" +
		"AssertionError: expected 1 to be 2\n" +
		"\n" +
		" Test Files  1 failed | 3 passed (4)\n" +
		"      Tests  1 failed | 9 passed (10)\n" +
		"   Start at  09:03:05\n" +
		"   Duration  6.76s (tests 43%)\n" +
		"\n" +
		"     Import  115 modules were evaluated 530 times\n" +
		"             ~494ms faster with isolate: false\n" +
		"\n" +
		" \u276f tests/a.test.ts:4:13\n" +
		"⎯⎯⎯⎯⎯⎯[1/1]⎯\n"

	o := ParseRunOutcome("bun run test", "", []byte(log))

	require.Len(t, o.Failures, 1)
	assert.Equal(t, "AssertionError: expected 1 to be 2", o.Failures[0].Message)
	assert.Equal(t, 4, o.Failures[0].Line)
	require.NotNil(t, o.Summary)
	assert.Equal(t, TestSummary{Passed: 9, Failed: 1}, *o.Summary)
}

// Vitest prints one error under consecutive FAIL headers when the tests
// failed the same way. Each of them gets that error.
func TestParseRunOutcome_VitestGroupedErrors(t *testing.T) {
	log := "⎯⎯⎯ Failed Tests 2 ⎯⎯⎯\n" +
		"\n" +
		" FAIL  tests/a.test.ts > s > one\n" +
		" FAIL  tests/a.test.ts > s > two\n" +
		"Error: boom\n" +
		" \u276f tests/a.test.ts:4:9\n" +
		"⎯⎯⎯⎯⎯⎯[1/1]⎯\n" +
		"\n" +
		" Test Files  1 failed (1)\n" +
		"      Tests  2 failed (2)\n"

	o := ParseRunOutcome("bun run test", "", []byte(log))

	require.Len(t, o.Failures, 2)
	for i, name := range []string{"s > one", "s > two"} {
		assert.Equal(t, name, o.Failures[i].TestName)
		assert.Equal(t, "Error: boom", o.Failures[i].Message)
		assert.Equal(t, 4, o.Failures[i].Line)
	}
}

// A suite that fails in a describe's beforeAll is listed under Failed Suites
// with the describe name, which is what the failure is called.
func TestParseRunOutcome_VitestFailedDescribe(t *testing.T) {
	log := "⎯⎯⎯ Failed Suites 1 ⎯⎯⎯\n" +
		"\n" +
		" FAIL  tests/a.test.ts > db suite\n" +
		"Error: connect ECONNREFUSED\n" +
		" \u276f tests/a.test.ts:3:5\n" +
		"⎯⎯⎯⎯⎯⎯[1/1]⎯\n" +
		"\n" +
		" Test Files  1 failed (1)\n" +
		"      Tests  2 passed (2)\n"

	o := ParseRunOutcome("bun run test", "", []byte(log))

	require.Len(t, o.Failures, 1)
	assert.Equal(t, "db suite", o.Failures[0].TestName)
	assert.Equal(t, "tests/a.test.ts", o.Failures[0].File)
	require.NotNil(t, o.Summary)
	assert.Equal(t, 1, o.Summary.Errors)
}

// testdata/gotest-failure.txt is a real `go test ./internal/lock/... -run
// TestItoa` log: without -v, go test prints a failing test's log lines after
// its --- FAIL line.
func TestParseRunOutcome_GoTestFailureLocation(t *testing.T) {
	fixture, err := os.ReadFile("testdata/gotest-failure.txt")
	require.NoError(t, err)

	tests := []struct {
		name string
		log  string
		want []output.TestFailure
	}{
		{
			name: "log lines after --- FAIL",
			log:  string(fixture),
			want: []output.TestFailure{
				{TestName: "TestItoa", File: "lock_test.go", Line: 170, Message: `itoa(-1) = "", want "-1"`},
			},
		},
		{
			name: "verbose: log lines before --- FAIL",
			log: "=== RUN   TestA\n" +
				"--- PASS: TestA (0.00s)\n" +
				"=== RUN   TestB\n" +
				"    math_test.go:15: expected 6, got 5\n" +
				"    math_test.go:16: expected 7, got 5\n" +
				"--- FAIL: TestB (0.00s)\n" +
				"FAIL\n" +
				"FAIL\tgithub.com/example/math\t0.005s\n",
			want: []output.TestFailure{
				{TestName: "TestB", File: "math_test.go", Line: 15, Message: "expected 6, got 5"},
			},
		},
		{
			name: "each failure keeps its own location",
			log: "--- FAIL: TestA (0.00s)\n" +
				"    a_test.go:10: a broke\n" +
				"--- FAIL: TestB (0.00s)\n" +
				"    b_test.go:20: b broke\n" +
				"FAIL\n" +
				"FAIL\tgithub.com/example/pkg\t0.005s\n",
			want: []output.TestFailure{
				{TestName: "TestA", File: "a_test.go", Line: 10, Message: "a broke"},
				{TestName: "TestB", File: "b_test.go", Line: 20, Message: "b broke"},
			},
		},
		{
			name: "subtest failure attributes to the parent",
			log: "--- FAIL: TestParent (0.00s)\n" +
				"    --- FAIL: TestParent/case (0.00s)\n" +
				"        p_test.go:5: case broke\n" +
				"FAIL\n" +
				"FAIL\tgithub.com/example/pkg\t0.005s\n",
			want: []output.TestFailure{
				{TestName: "TestParent", File: "p_test.go", Line: 5, Message: "case broke"},
			},
		},
		{
			// Real go test -v output: TestB's first line follows
			// `=== CONT TestB` with no `=== NAME TestB` before it.
			name: "verbose parallel: interleaved output goes to the test that printed it",
			log: "=== RUN   TestA\n" +
				"=== PAUSE TestA\n" +
				"=== RUN   TestB\n" +
				"=== PAUSE TestB\n" +
				"=== CONT  TestA\n" +
				"=== CONT  TestB\n" +
				"    x_test.go:4: b broke\n" +
				"=== NAME  TestA\n" +
				"    x_test.go:3: a broke\n" +
				"--- FAIL: TestA (0.03s)\n" +
				"=== NAME  TestB\n" +
				"    x_test.go:4: b again\n" +
				"--- FAIL: TestB (0.05s)\n" +
				"FAIL\n" +
				"FAIL\tgithub.com/example/pkg\t0.178s\n",
			want: []output.TestFailure{
				{TestName: "TestA", File: "x_test.go", Line: 3, Message: "a broke"},
				{TestName: "TestB", File: "x_test.go", Line: 4, Message: "b broke"},
			},
		},
		{
			// testify leaves the location line's message empty and prints
			// the details on the more-indented lines under it.
			name: "multi-line message under the location line",
			log: "--- FAIL: TestT (0.00s)\n" +
				"    x_test.go:5: \n" +
				"        \tError Trace:\tx_test.go:5\n" +
				"        \tError:      \tNot equal: \n" +
				"        \t            \texpected: 1\n" +
				"        \t            \tactual  : 2\n" +
				"    x_test.go:6: second assertion\n" +
				"FAIL\n" +
				"FAIL\tgithub.com/example/pkg\t0.005s\n",
			want: []output.TestFailure{
				{TestName: "TestT", File: "x_test.go", Line: 5, Message: "Error Trace:\tx_test.go:5\n" +
					"Error:      \tNot equal:\nexpected: 1\nactual  : 2"},
			},
		},
		{
			name: "no location line",
			log: "--- FAIL: TestPanics (0.00s)\n" +
				"panic: boom [recovered]\n" +
				"FAIL\tgithub.com/example/pkg\t0.005s\n",
			want: []output.TestFailure{
				{TestName: "TestPanics"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := ParseRunOutcome("go test ./...", "", []byte(tt.log))
			assert.Equal(t, tt.want, o.Failures)
		})
	}
}

// A PTY (--tty) ends lines with \r\n. The outcome must be the one the same
// output gives with \n endings: the counts, and failure names and messages
// with no trailing \r.
func TestParseRunOutcome_PTYLineEndings(t *testing.T) {
	tests := []struct {
		name    string
		command string
		log     string
	}{
		{name: "pytest", command: "pytest tests/", log: pytestFailureLog},
		{name: "pytest -qq bare summary", command: "pytest -qq tests/", log: "bringing up nodes...\n2 failed, 3 passed in 1.10s\n"},
		{
			name:    "go test",
			command: "go test ./...",
			log:     "=== RUN   TestOK\n--- PASS: TestOK (0.00s)\n=== RUN   TestFail\n    example_test.go:15: Expected 1\n        got 2\n--- FAIL: TestFail (0.00s)\nFAIL\nexit status 1\nFAIL\texample\t0.005s\n",
		},
		{
			name:    "jest",
			command: "bunx jest",
			log:     " FAIL  src/a.test.ts\n  ● suite › works\n\n    expect(1).toBe(2)\n\n      at src/a.test.ts:3:5\n\nTests:       1 failed, 1 total\n",
		},
		{name: "playwright", command: "npm test", log: string(readFixture(t, "playwright-list.txt"))},
		{name: "node --test", command: "npm test", log: string(readFixture(t, "nodetest-spec.txt"))},
		{name: "node --test, tap", command: "npm test", log: string(readFixture(t, "nodetest-tap.txt"))},
		{name: "bun test", command: "npm test", log: string(readFixture(t, "buntest.txt"))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := ParseRunOutcome(tt.command, "", []byte(tt.log))
			require.NotNil(t, want.Summary, "the \\n log must parse for the comparison to mean anything")

			got := ParseRunOutcome(tt.command, "", []byte(strings.ReplaceAll(tt.log, "\n", "\r\n")))
			assert.Equal(t, want, got)
		})
	}
}

// A run killed at any point before its summary has no counts, and never zeros.
func TestParseRunOutcome_CutShortBeforeSummary(t *testing.T) {
	tests := []struct {
		fixture string
		command string
		// summary is the first line of the counts.
		summary string
	}{
		{fixture: "playwright-list.txt", command: "playwright test", summary: "  3 failed\n"},
		{fixture: "playwright-line-color.txt", command: "playwright test", summary: "\x1b[31m  3 failed\x1b[39m\n"},
		{fixture: "nodetest-spec.txt", command: "node --test", summary: "ℹ tests 12\n"},
		{fixture: "nodetest-tap.txt", command: "node --test", summary: "# tests 12\n"},
		{fixture: "buntest.txt", command: "bun test", summary: " 2 pass\n"},
	}

	for _, tt := range tests {
		t.Run(tt.fixture, func(t *testing.T) {
			beforeSummary, _, found := strings.Cut(string(readFixture(t, tt.fixture)), tt.summary)
			require.True(t, found, "the fixture has no line %q", tt.summary)

			lines := strings.SplitAfter(beforeSummary, "\n")
			for end := range lines {
				o := ParseRunOutcome(tt.command, "", []byte(strings.Join(lines[:end+1], "")))
				require.Nil(t, o.Summary, "cut after line %d", end+1)
				require.False(t, o.NoTests, "cut after line %d", end+1)
			}
		})
	}
}

// `| tail -N` can cut off the counts of failed tests, or all but a few zeros.
// Whatever is left then has no counts, or all of them.
func TestParseRunOutcome_StartMissing(t *testing.T) {
	tests := []struct{ fixture, command string }{
		{fixture: "playwright-list.txt", command: "playwright test | tail"},
		{fixture: "playwright-dot.txt", command: "playwright test | tail"},
		{fixture: "nodetest-spec.txt", command: "node --test | tail"},
		{fixture: "nodetest-tap.txt", command: "node --test | tail"},
		{fixture: "buntest.txt", command: "bun test | tail"},
	}

	for _, tt := range tests {
		t.Run(tt.fixture, func(t *testing.T) {
			log := readFixture(t, tt.fixture)
			whole := ParseRunOutcome(tt.command, "", log).Summary
			require.NotNil(t, whole)

			lines := strings.SplitAfter(string(log), "\n")
			for start := range lines {
				o := ParseRunOutcome(tt.command, "", []byte(strings.Join(lines[start:], "")))
				require.False(t, o.NoTests, "from line %d", start+1)
				if o.Summary != nil {
					require.Equal(t, whole.Passed, o.Summary.Passed, "from line %d", start+1)
					require.Equal(t, whole.Failed, o.Summary.Failed, "from line %d", start+1)
				}
			}
		})
	}
}

func TestTotalSummary(t *testing.T) {
	ran := Outcome{Summary: &TestSummary{Passed: 3, Failed: 1, Skipped: 2, Errors: 1}}
	empty := Outcome{Summary: &TestSummary{NoTests: true}, NoTests: true}

	_, ok := TotalSummary([]Outcome{{}, {}})
	assert.False(t, ok, "no run had counts")

	total, ok := TotalSummary([]Outcome{ran, {}, empty, ran})
	assert.True(t, ok)
	assert.Equal(t, TestSummary{Passed: 6, Failed: 2, Skipped: 4, Errors: 2}, total)

	total, _ = TotalSummary([]Outcome{empty, empty})
	assert.Equal(t, TestSummary{NoTests: true}, total)
}

func TestParseRunOutcome_GoRunFilter(t *testing.T) {
	const (
		a       = "ok  \tdemo/a\t0.158s [no tests to run]\n"
		b       = "ok  \tdemo/b\t0.158s [no tests to run]\n"
		c       = "?   \tdemo/c\t[no test files]\n"
		failure = "--- FAIL: TestFail (0.00s)\nFAIL\nFAIL\tdemo/b\t0.070s\nFAIL\n"
	)
	tests := []struct {
		name, command, log string
		noTests, piped     bool
	}{
		{"one package", "go test ./a -run X", a, true, false},
		{"several packages", "go test ./a ./b -run=X", a + b, true, false},
		{"one match", "go test ./a ./b -run B", a + "ok  \tdemo/b\t0.068s\n", false, false},
		{"two dashes", "go test ./a --run X", a, true, false},
		{"two dashes and =", "go test ./a --test.run=X", a, true, false},
		{"no test files mixed in", "go test ./a ./c -test.run X", a + c, true, false},
		{"verbose", "go test ./a -v -run X", "testing: warning: no tests to run\nPASS\n" + a, true, false},
		{"quoted pattern", "go test ./a -run '^(X|Y)$' -count=1", a, true, false},
		{"cached", "go test ./a -test.run=X", "ok  \tdemo/a\t(cached) [no tests to run]\n", true, false},
		{"coverage", "go test ./a -cover -run X", "ok  \tdemo/a\t0.158s\tcoverage: 0.0% of statements [no tests to run]\n", true, false},
		{"intentional", "go test ./a -run '^$'", a, false, false},
		{"benchmark", "go test ./a -run '^$' -bench .", "PASS\nok  \tdemo/a\t0.066s\n", false, false},
		{"unfiltered", "go test ./empty", "ok  \tdemo/empty\t0.068s [no tests to run]\n", false, false},
		{"failure", "go test ./a ./b -run Fail", a + failure, false, false},
		{"pipe", "go test ./... -run X | tee log", a + b + c, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ParseRunOutcome(tt.command, "", []byte(tt.log))
			assert.Equal(t, tt.noTests, got.NoTests, "NoTests")
			assert.Equal(t, tt.piped, got.PipedExitCode, "PipedExitCode")
		})
	}
}

// The logs are what the runners printed for a small project, with the project's
// directory renamed.
func TestParseRunOutcome_TestFiles(t *testing.T) {
	location := func(f output.TestFailure) string {
		return fmt.Sprintf("%s at %s:%d in %q", f.TestName, f.File, f.Line, f.OwnFile())
	}
	for _, tt := range []struct {
		name, command, log string
		want               []string
	}{
		{"jest", "npx jest jst", "jest-failures.txt", []string{
			`Test suite failed to run at jst/load.test.js:1 in "jst/load.test.js"`,
			`c at jst/[id]/c.test.js:1 in "jst/[id]/c.test.js"`,
			`cart › adds at jst/a.test.js:1 in "jst/a.test.js"`,
			`top at jst/a.test.js:2 in "jst/a.test.js"`,
		}},
		{"pytest", "pytest py", "pytest-fixture-error.txt", []string{
			`test_x at py/tests/conftest.py:4 in "py/tests/test_a.py"`,
			`test_y at py/tests/test_a.py:9 in "py/tests/test_a.py"`,
		}},
		{"playwright", "npx playwright test pw/app", "playwright-load-error.txt", []string{
			`pw/lib/helper.ts at pw/lib/helper.ts:1 in ""`,
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			log, err := os.ReadFile("testdata/" + tt.log)
			require.NoError(t, err)
			var got []string
			for _, failure := range ParseRunOutcome(tt.command, "", log).Failures {
				got = append(got, location(failure))
			}
			assert.Equal(t, tt.want, got)
		})
	}

	t.Run("pytest without its short summary", func(t *testing.T) {
		log, err := os.ReadFile("testdata/pytest-fixture-error.txt")
		require.NoError(t, err)
		report, _, _ := strings.Cut(string(log), "=========================== short test summary")
		failures := ParseRunOutcome("pytest py", "", []byte(report)).Failures
		require.Len(t, failures, 2)
		assert.Equal(t, `test_x at py/tests/conftest.py:4 in ""`, location(failures[0]))
		assert.Equal(t, `test_y at py/tests/test_a.py:5 in "py/tests/test_a.py"`, location(failures[1]))
	})
}

func TestParseRunOutcome_JestSuiteNames(t *testing.T) {
	const block = "  ● adds\n\n    boom\n\n"
	for _, tt := range []struct{ name, suite, frame, want string }{
		{"slow suite", "jst/a.test.js (5.283 s)", "/home/dev/shop/jst/a.test.js:3:9", "jst/a.test.js:3"},
		{"memory", "jst/a.test.js (5.283 s, 40 MB heap size)", "jst/a.test.js:3:9", "jst/a.test.js:3"},
		{"project name", "unit jst/a.test.js", "jst/a.test.js:3:9", "jst/a.test.js:3"},
		{"space in the path", "our team/a.test.js", "our team/a.test.js:3:9", "our team/a.test.js:3"},
		{"failed in a helper", "jst/a.test.js", "jst/helper.js:3:9", "jst/a.test.js:0"},
		{"project name, failed in a helper", "unit jst/a.test.js", "jst/helper.js:3:9", ":0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			log := "FAIL " + tt.suite + "\n" + block + "      at Object.<anonymous> (" + tt.frame + ")\n\n" +
				"Test Suites: 1 failed, 1 total\nTests:       1 failed, 2 skipped, 1 todo, 4 passed, 8 total\n"
			o := ParseRunOutcome("npx jest", "", []byte(log))
			require.Len(t, o.Failures, 1)
			assert.Equal(t, tt.want, fmt.Sprintf("%s:%d", o.Failures[0].File, o.Failures[0].Line))
			assert.Equal(t, TestSummary{Passed: 4, Failed: 1, Skipped: 3}, *o.Summary)
		})
	}
}
