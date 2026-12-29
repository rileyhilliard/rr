package formatters

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rileyhilliard/rr/internal/output"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPytestFormatterName(t *testing.T) {
	f := NewPytestFormatter()
	assert.Equal(t, "pytest", f.Name())
}

func TestPytestDetect(t *testing.T) {
	f := NewPytestFormatter()

	tests := []struct {
		name     string
		command  string
		output   string
		expected int
	}{
		{
			name:     "command contains pytest",
			command:  "pytest tests/",
			output:   "",
			expected: 100,
		},
		{
			name:     "command contains pytest with args",
			command:  "python -m pytest -v tests/",
			output:   "",
			expected: 100,
		},
		{
			name:     "output contains collected items",
			command:  "python run_tests.py",
			output:   "collected 5 items\n",
			expected: 80,
		},
		{
			name:     "output contains test session starts",
			command:  "python run_tests.py",
			output:   "============================= test session starts ==============================",
			expected: 80,
		},
		{
			name:     "no pytest indicators",
			command:  "go test ./...",
			output:   "ok  github.com/example/pkg 0.123s",
			expected: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			score := f.Detect(tt.command, []byte(tt.output))
			assert.Equal(t, tt.expected, score)
		})
	}
}

func TestPytestProcessLineTestResults(t *testing.T) {
	f := NewPytestFormatter()

	tests := []struct {
		name           string
		line           string
		expectedStatus string
		expectedName   string
		expectedFile   string
	}{
		{
			name:           "passed test",
			line:           "tests/test_example.py::test_pass PASSED                                  [ 33%]",
			expectedStatus: "PASSED",
			expectedName:   "test_pass",
			expectedFile:   "tests/test_example.py",
		},
		{
			name:           "failed test",
			line:           "tests/test_example.py::test_fail FAILED                                  [ 66%]",
			expectedStatus: "FAILED",
			expectedName:   "test_fail",
			expectedFile:   "tests/test_example.py",
		},
		{
			name:           "skipped test",
			line:           "tests/test_example.py::test_skip SKIPPED                                 [100%]",
			expectedStatus: "SKIPPED",
			expectedName:   "test_skip",
			expectedFile:   "tests/test_example.py",
		},
		{
			name:           "error test",
			line:           "tests/test_example.py::test_error ERROR                                  [ 50%]",
			expectedStatus: "ERROR",
			expectedName:   "test_error",
			expectedFile:   "tests/test_example.py",
		},
		{
			name:           "nested class test",
			line:           "tests/test_auth.py::TestLogin::test_valid_credentials PASSED             [ 25%]",
			expectedStatus: "PASSED",
			expectedName:   "test_valid_credentials",
			expectedFile:   "tests/test_auth.py",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f.Reset()
			f.ProcessLine(tt.line)

			results := f.GetResults()
			require.Len(t, results, 1)
			assert.Equal(t, tt.expectedStatus, results[0].Status)
			assert.Equal(t, tt.expectedName, results[0].Name)
			assert.Equal(t, tt.expectedFile, results[0].File)
		})
	}
}

func TestPytestProcessLinePassthrough(t *testing.T) {
	f := NewPytestFormatter()

	// Lines that should pass through unchanged (structurally)
	lines := []string{
		"============================= test session starts ==============================",
		"platform darwin -- Python 3.11.0, pytest-7.4.0",
		"collected 3 items",
		"",
		"plugins: cov-4.1.0",
	}

	for _, line := range lines {
		result := f.ProcessLine(line)
		// Lines should contain original content (may have styling applied)
		assert.Contains(t, result, line)
	}
}

func TestPytestProcessLineWithANSI(t *testing.T) {
	f := NewPytestFormatter()

	// ANSI codes should pass through
	ansiLine := "\033[32mtests/test_example.py::test_pass PASSED\033[0m"
	result := f.ProcessLine(ansiLine)
	assert.Contains(t, result, "\033[32m")
}

// Sample full pytest output for integration-style testing
const samplePytestOutput = `============================= test session starts ==============================
platform darwin -- Python 3.11.0, pytest-7.4.0
collected 3 items

tests/test_example.py::test_pass PASSED                                  [ 33%]
tests/test_example.py::test_fail FAILED                                  [ 66%]
tests/test_example.py::test_skip SKIPPED                                 [100%]

=================================== FAILURES ===================================
_________________________________ test_fail ____________________________________

    def test_fail():
>       assert 1 == 2, "Math is broken"
E       AssertionError: Math is broken
E       assert 1 == 2

tests/test_example.py:5: AssertionError
=========================== short test summary info ============================
FAILED tests/test_example.py::test_fail - AssertionError: Math is broken
========================= 1 failed, 1 passed, 1 skipped in 0.03s ==============`

func TestPytestFullOutputParsing(t *testing.T) {
	f := NewPytestFormatter()

	// Process all lines
	for _, line := range strings.Split(samplePytestOutput, "\n") {
		f.ProcessLine(line)
	}

	// Verify results
	results := f.GetResults()
	require.Len(t, results, 3)

	// Check individual results
	assert.Equal(t, "test_pass", results[0].Name)
	assert.Equal(t, "PASSED", results[0].Status)

	assert.Equal(t, "test_fail", results[1].Name)
	assert.Equal(t, "FAILED", results[1].Status)

	assert.Equal(t, "test_skip", results[2].Name)
	assert.Equal(t, "SKIPPED", results[2].Status)

	// Check summary
	summary := f.GetSummary()
	assert.Equal(t, 1, summary.Passed)
	assert.Equal(t, 1, summary.Failed)
	assert.Equal(t, 1, summary.Skipped)
	assert.Equal(t, 0, summary.Errors)

	// Check failure details
	require.Len(t, summary.Failures, 1)
	failure := summary.Failures[0]
	assert.Equal(t, "test_fail", failure.TestName)
	assert.Equal(t, "tests/test_example.py", failure.File)
	assert.Equal(t, 5, failure.Line)
	assert.Contains(t, failure.Message, "AssertionError")
	assert.Contains(t, failure.Message, "Math is broken")
}

func TestPytestAllPassingTests(t *testing.T) {
	f := NewPytestFormatter()

	passingOutput := `============================= test session starts ==============================
platform darwin -- Python 3.11.0, pytest-7.4.0
collected 2 items

tests/test_example.py::test_one PASSED                                   [ 50%]
tests/test_example.py::test_two PASSED                                   [100%]

============================== 2 passed in 0.01s ===============================`

	for _, line := range strings.Split(passingOutput, "\n") {
		f.ProcessLine(line)
	}

	summary := f.GetSummary()
	assert.Equal(t, 2, summary.Passed)
	assert.Equal(t, 0, summary.Failed)
	assert.Empty(t, summary.Failures)

	// Summary should be empty for passing tests
	summaryStr := f.Summary(0)
	assert.Empty(t, summaryStr)
}

func TestPytestAllSkippedTests(t *testing.T) {
	f := NewPytestFormatter()

	skippedOutput := `============================= test session starts ==============================
platform darwin -- Python 3.11.0, pytest-7.4.0
collected 2 items

tests/test_example.py::test_one SKIPPED                                  [ 50%]
tests/test_example.py::test_two SKIPPED                                  [100%]

============================== 2 skipped in 0.01s ==============================`

	for _, line := range strings.Split(skippedOutput, "\n") {
		f.ProcessLine(line)
	}

	summary := f.GetSummary()
	assert.Equal(t, 0, summary.Passed)
	assert.Equal(t, 0, summary.Failed)
	assert.Equal(t, 2, summary.Skipped)
	assert.Empty(t, summary.Failures)
}

func TestPytestNoTestsCollected(t *testing.T) {
	f := NewPytestFormatter()

	noTestsOutput := `============================= test session starts ==============================
platform darwin -- Python 3.11.0, pytest-7.4.0
collected 0 items

============================== no tests ran in 0.00s ===========================`

	for _, line := range strings.Split(noTestsOutput, "\n") {
		f.ProcessLine(line)
	}

	summary := f.GetSummary()
	assert.Equal(t, 0, summary.Passed)
	assert.Equal(t, 0, summary.Failed)
	assert.Equal(t, 0, summary.Skipped)
	assert.Empty(t, summary.Failures)

	results := f.GetResults()
	assert.Empty(t, results)

	// Zero counts alone can't distinguish "ran nothing" from "nothing failed",
	// which is what let a broken path filter report success. RanNothing is the
	// signal that separates them.
	assert.True(t, f.RanNothing(), "pytest reported no tests ran")
}

func TestPytestMultipleFailures(t *testing.T) {
	f := NewPytestFormatter()

	multiFailOutput := `============================= test session starts ==============================
platform darwin -- Python 3.11.0, pytest-7.4.0
collected 3 items

tests/test_example.py::test_one FAILED                                   [ 33%]
tests/test_example.py::test_two FAILED                                   [ 66%]
tests/test_example.py::test_three PASSED                                 [100%]

=================================== FAILURES ===================================
_________________________________ test_one _____________________________________

    def test_one():
>       assert False
E       AssertionError

tests/test_example.py:2: AssertionError
_________________________________ test_two _____________________________________

    def test_two():
>       assert 1 == 2
E       AssertionError: assert 1 == 2

tests/test_example.py:5: AssertionError
=========================== short test summary info ============================
FAILED tests/test_example.py::test_one - AssertionError
FAILED tests/test_example.py::test_two - AssertionError: assert 1 == 2
========================= 2 failed, 1 passed in 0.02s =========================`

	for _, line := range strings.Split(multiFailOutput, "\n") {
		f.ProcessLine(line)
	}

	summary := f.GetSummary()
	assert.Equal(t, 1, summary.Passed)
	assert.Equal(t, 2, summary.Failed)
	require.Len(t, summary.Failures, 2)

	assert.Equal(t, "test_one", summary.Failures[0].TestName)
	assert.Equal(t, "tests/test_example.py", summary.Failures[0].File)
	assert.Equal(t, 2, summary.Failures[0].Line)

	assert.Equal(t, "test_two", summary.Failures[1].TestName)
	assert.Equal(t, "tests/test_example.py", summary.Failures[1].File)
	assert.Equal(t, 5, summary.Failures[1].Line)
}

func TestPytestSummaryWithFailedExitCode(t *testing.T) {
	f := NewPytestFormatter()

	// Process some failing output
	for _, line := range strings.Split(samplePytestOutput, "\n") {
		f.ProcessLine(line)
	}

	summaryStr := f.Summary(1)
	assert.Contains(t, summaryStr, "Failures:")
	assert.Contains(t, summaryStr, "test_fail")
}

func TestPytestSummaryNoResultsWithFailedExitCode(t *testing.T) {
	f := NewPytestFormatter()

	// No test results parsed, but command failed
	summaryStr := f.Summary(1)
	assert.Contains(t, summaryStr, "pytest failed with exit code 1")
}

func TestPytestReset(t *testing.T) {
	f := NewPytestFormatter()

	// Process some output
	f.ProcessLine("tests/test_example.py::test_pass PASSED [ 33%]")
	assert.Len(t, f.GetResults(), 1)

	// Reset and verify
	f.Reset()
	assert.Empty(t, f.GetResults())
	assert.Empty(t, f.GetSummary().Failures)
}

func TestPytestParametrizedTests(t *testing.T) {
	f := NewPytestFormatter()

	// Parametrized tests have different format
	parametrizedOutput := `============================= test session starts ==============================
collected 3 items

tests/test_math.py::test_add[1-2-3] PASSED                               [ 33%]
tests/test_math.py::test_add[2-3-5] PASSED                               [ 66%]
tests/test_math.py::test_add[0-0-0] PASSED                               [100%]

============================== 3 passed in 0.01s ===============================`

	for _, line := range strings.Split(parametrizedOutput, "\n") {
		f.ProcessLine(line)
	}

	results := f.GetResults()
	require.Len(t, results, 3)
	assert.Equal(t, "test_add[1-2-3]", results[0].Name)
	assert.Equal(t, "PASSED", results[0].Status)
}

func TestPytestErrorTests(t *testing.T) {
	f := NewPytestFormatter()

	// ERROR is different from FAILED - usually collection/setup errors
	errorOutput := `============================= test session starts ==============================
collected 2 items

tests/test_example.py::test_one ERROR                                    [ 50%]
tests/test_example.py::test_two PASSED                                   [100%]

============================== 1 error, 1 passed in 0.02s ======================`

	for _, line := range strings.Split(errorOutput, "\n") {
		f.ProcessLine(line)
	}

	summary := f.GetSummary()
	assert.Equal(t, 1, summary.Passed)
	assert.Equal(t, 1, summary.Errors)
	assert.Equal(t, 0, summary.Failed)
}

func TestPytestGetResultsReturnsCopy(t *testing.T) {
	f := NewPytestFormatter()
	f.ProcessLine("tests/test_example.py::test_pass PASSED [ 33%]")

	results1 := f.GetResults()
	results2 := f.GetResults()

	// Modifying one shouldn't affect the other
	results1[0].Status = "MODIFIED"
	assert.Equal(t, "PASSED", results2[0].Status)
}

func TestPytestGetSummaryReturnsCopy(t *testing.T) {
	f := NewPytestFormatter()
	for _, line := range strings.Split(samplePytestOutput, "\n") {
		f.ProcessLine(line)
	}

	summary1 := f.GetSummary()
	summary2 := f.GetSummary()

	// Modifying one shouldn't affect the other
	summary1.Failures[0].TestName = "MODIFIED"
	assert.Equal(t, "test_fail", summary2.Failures[0].TestName)
}

func TestPytestImplementsTestSummaryProvider(t *testing.T) {
	f := NewPytestFormatter()

	// Process the sample output with failures
	for _, line := range strings.Split(samplePytestOutput, "\n") {
		f.ProcessLine(line)
	}

	// Verify it implements the interface
	failures := f.GetTestFailures()
	require.Len(t, failures, 1)

	assert.Equal(t, "test_fail", failures[0].TestName)
	assert.Equal(t, "tests/test_example.py", failures[0].File)
	assert.Equal(t, 5, failures[0].Line)
	assert.Contains(t, failures[0].Message, "AssertionError")

	// Test counts
	passed, failed, skipped, errors := f.GetTestCounts()
	assert.Equal(t, 1, passed)
	assert.Equal(t, 1, failed)
	assert.Equal(t, 1, skipped)
	assert.Equal(t, 0, errors)
}

func TestPytestGetTestFailuresEmpty(t *testing.T) {
	f := NewPytestFormatter()

	passingOutput := `============================= test session starts ==============================
tests/test_example.py::test_one PASSED                                   [ 50%]
tests/test_example.py::test_two PASSED                                   [100%]
============================== 2 passed in 0.01s ===============================`

	for _, line := range strings.Split(passingOutput, "\n") {
		f.ProcessLine(line)
	}

	failures := f.GetTestFailures()
	assert.Empty(t, failures)

	passed, failed, skipped, errors := f.GetTestCounts()
	assert.Equal(t, 2, passed)
	assert.Equal(t, 0, failed)
	assert.Equal(t, 0, skipped)
	assert.Equal(t, 0, errors)
}

func TestPytestRanNothing(t *testing.T) {
	tests := []struct {
		name  string
		lines []string
		want  bool
	}{
		{
			name:  "decorated no tests ran",
			lines: []string{"collected 0 items", "===== no tests ran in 0.05s ====="},
			want:  true,
		},
		{
			name:  "bare no tests ran from quiet mode",
			lines: []string{"no tests ran in 0.05s"},
			want:  true,
		},
		{
			name:  "collected zero items alone",
			lines: []string{"collected 0 items"},
			want:  true,
		},
		{
			name:  "collect-only collected tests but ran none",
			lines: []string{"collected 12 items", "12 tests collected in 0.01s"},
			want:  false,
		},
		{
			name:  "passing run",
			lines: []string{"collected 3 items", "===== 3 passed in 0.10s ====="},
			want:  false,
		},
		{
			name:  "all skipped still ran the collection",
			lines: []string{"collected 3 items", "===== 3 skipped in 0.05s ====="},
			want:  false,
		},
		{
			name:  "no pytest output at all",
			lines: []string{"building..."},
			want:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := NewPytestFormatter()
			for _, line := range tt.lines {
				f.ProcessLine(line)
			}
			assert.Equal(t, tt.want, f.RanNothing())
		})
	}
}

func TestPytestRanNothingResetClears(t *testing.T) {
	f := NewPytestFormatter()
	f.ProcessLine("no tests ran in 0.05s")
	require.True(t, f.RanNothing())

	f.Reset()
	assert.False(t, f.RanNothing(), "Reset must clear the no-tests state")
}

func parsePytestFixture(t *testing.T, name string) Outcome {
	t.Helper()
	log, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	return ParseRunOutcome("pytest", "", log)
}

// TestPytestListsEveryFailure runs real pytest output: the number of failures
// listed has to match pytest's own count of failed tests and errors.
func TestPytestListsEveryFailure(t *testing.T) {
	const seeded, classes = "scripts/tests/test_zz_seeded.py", "t/test_cls.py"
	tests := []struct {
		name, fixture string
		wantSummary   TestSummary
		want          []output.TestFailure
	}{
		{
			name:        "parametrized test and fixture error with --tb=short",
			fixture:     "pytest-short.txt",
			wantSummary: TestSummary{Passed: 3, Failed: 4, Errors: 1},
			want: []output.TestFailure{
				{TestName: "test_uses_fixture", File: seeded, Line: 8, Message: "RuntimeError: fixture could not connect to db at localhost:5432"},
				{TestName: "test_param[3]", File: seeded, Line: 18, Message: "assert 3 < 3"},
				{TestName: "test_raises", File: seeded, Line: 14, Message: "KeyError: 'customer_id'"},
				{TestName: "test_dict", File: seeded, Line: 11, Message: "AssertionError: assert {'a': 1, 'b':... 3], 'c': 'x'} == {'a': 1, 'b':... 4], 'c': 'x'}\n\n" +
					"  Omitting 2 identical items, use -vv to show\n  Differing items:\n  {'b': [1, 2, 3]} != {'b': [1, 2, 4]}\n  Use -v to get more diff"},
				{TestName: "test_compare", File: seeded, Line: 10, Message: "AssertionError: assert 6 == 7\n +  where 6 = total([{'price': 2, 'qty': 3}])"},
			},
		},
		{
			name:        "test classes and parameters with spaces",
			fixture:     "pytest-classes-long.txt",
			wantSummary: TestSummary{Failed: 4},
			want: []output.TestFailure{
				{TestName: "TestOrder::test_total", File: classes, Line: 4, Message: "AssertionError: order total is wrong\nassert 6 == 7"},
				{TestName: "TestGroup::TestInner::test_deep", File: classes, Line: 7, Message: "ValueError: deep"},
				{TestName: "test_names[a b]", File: classes, Line: 9, Message: "AssertionError: assert 'a b' == 'zz'\n\n  - zz\n  + a b"},
				{TestName: `test_names[\xfc]`, File: classes, Line: 9, Message: "AssertionError: assert 'ü' == 'zz'\n\n  - zz\n  + ü"},
			},
		},
		{
			name:        "file that fails to import",
			fixture:     "pytest-collect-error.txt",
			wantSummary: TestSummary{Errors: 1},
			want: []output.TestFailure{
				{TestName: seeded, File: seeded, Line: 1, Message: "ModuleNotFoundError: No module named 'nope_mod'"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := parsePytestFixture(t, tt.fixture)
			require.NotNil(t, o.Summary)
			assert.Equal(t, tt.wantSummary, *o.Summary)
			assert.Equal(t, tt.want, o.Failures)
		})
	}
}

func TestPytestFailureDetails(t *testing.T) {
	tests := []struct {
		name string
		log  string
		want []output.TestFailure
	}{
		{
			name: "only the short summary, with a dash in a parameter",
			log: `=== short test summary info ===
SKIPPED [1] tests/a.py:3: no database
FAILED tests/a.py::TestA::test_x[a - b] - assert 1 == 2
FAILED tests/a.py::test_no_message
ERROR tests/b.py - NameError: name 'x' is not defined
2 failed, 1 skipped, 1 error in 0.10s`,
			want: []output.TestFailure{
				{TestName: "TestA::test_x[a - b]", File: "tests/a.py", Message: "assert 1 == 2"},
				{TestName: "test_no_message", File: "tests/a.py"},
				{TestName: "tests/b.py", File: "tests/b.py", Message: "NameError: name 'x' is not defined"},
			},
		},
		{
			name: "same test name in two files",
			log: `=== FAILURES ===
___ test_x ___
tests/b.py:2: in test_x
E   assert 1 == 2
___ test_x ___
tests/a.py:9: in test_x
E   assert 3 == 4
=== short test summary info ===
FAILED tests/a.py::test_x - assert 3 == 4
FAILED tests/b.py::test_x - assert 1 == 2
2 failed in 0.10s`,
			want: []output.TestFailure{
				{TestName: "test_x", File: "tests/b.py", Line: 2, Message: "assert 1 == 2"},
				{TestName: "test_x", File: "tests/a.py", Line: 9, Message: "assert 3 == 4"},
			},
		},
		{
			name: "failure in a helper points to the test",
			log: `=== FAILURES ===
___ test_x ___

    def test_x():
>       load()

tests/a.py:5: 
_ _ _ _ _ _ _ _ _

    def load():
>       raise ValueError("bad")
E       ValueError: bad

src/load.py:12: ValueError
=== short test summary info ===
FAILED tests/a.py::test_x - ValueError: bad
=== 1 failed in 0.10s ===`,
			want: []output.TestFailure{{TestName: "test_x", File: "tests/a.py", Line: 5, Message: "ValueError: bad"}},
		},
		{
			name: "what a test printed isn't read as its error",
			log: `=== FAILURES ===
___ test_x ___
tests/a.py:5: in test_x
E   assert 1 == 2
----- Captured stdout call -----
=== banner ===
E   not an error
other.py:99: not a location
___ TestB.test_y ___
tests/a.py:8: in test_y
E   assert 3 == 4
=== warnings summary ===
tests/a.py:8: DeprecationWarning
=== short test summary info ===
FAILED tests/a.py::test_x - assert 1 == 2
FAILED tests/a.py::TestB::test_y - assert 3 == 4
=== 2 failed in 0.10s ===`,
			want: []output.TestFailure{
				{TestName: "test_x", File: "tests/a.py", Line: 5, Message: "assert 1 == 2"},
				{TestName: "TestB::test_y", File: "tests/a.py", Line: 8, Message: "assert 3 == 4"},
			},
		},
		{
			name: "no short summary",
			log: `=== FAILURES ===
___ TestB.test_y[1.5] ___
tests/a.py:8: in test_y
E   assert 3 == 4
=== 1 failed in 0.10s ===`,
			want: []output.TestFailure{{TestName: "TestB::test_y[1.5]", File: "tests/a.py", Line: 8, Message: "assert 3 == 4"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := ParseRunOutcome("pytest", "", []byte(tt.log))
			require.NotNil(t, o.Summary)
			assert.Equal(t, tt.want, o.Failures)
		})
	}
}

// TestPytestCountsOfLongRun: from a minute on, pytest adds the time in hours
// to its summary line.
func TestPytestCountsOfLongRun(t *testing.T) {
	want := TestSummary{Passed: 2278, Failed: 2}
	for _, line := range []string{
		"2 failed, 2278 passed in 81.42s (0:01:21)",
		"======= 2 failed, 2278 passed in 81.42s (0:01:21) =======",
		"2 failed, 2278 passed in 90061.00s (1 day, 1:01:01)",
	} {
		o := ParseRunOutcome("pytest", "", []byte(line))
		require.NotNil(t, o.Summary, line)
		assert.Equal(t, want, *o.Summary, line)
	}
}
