package formatters

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func readPytestLog(t *testing.T, name string) string {
	t.Helper()
	log, err := os.ReadFile(filepath.Join("testdata", "pytest-"+name+".txt"))
	require.NoError(t, err)
	return string(log)
}

// pytestOutcome parses log and renders the failures as "file:line name", and
// the counts as "passed/failed/errors".
func pytestOutcome(command, log string) (failures []string, counts string) {
	o := ParseRunOutcome(command, "", []byte(log))
	for _, f := range o.Failures {
		failures = append(failures, fmt.Sprintf("%s:%d %s", f.File, f.Line, f.TestName))
	}
	if o.Summary == nil {
		return failures, ""
	}
	return failures, fmt.Sprintf("%d/%d/%d", o.Summary.Passed, o.Summary.Failed, o.Summary.Errors)
}

var threeFailures = []string{
	"two/test_fail.py:5 test_a",
	"two/test_fail.py:9 TestC::test_b[a - b]",
	"two/test_fail.py:10 test_c",
}

// The logs are pytest 9's own output.
func TestPytestReportStyles(t *testing.T) {
	tests := []struct {
		log      string
		failures []string
		counts   string
	}{
		{"cov", threeFailures, "0/3/0"}, // the coverage report has a header like a failure's
		{"ra", threeFailures, "1/3/0"},  // so do the passed tests that -rA lists
		{"qq", threeFailures, "0/3/0"},  // no line with the counts
		{"native", threeFailures, "0/3/0"},
		{"line", []string{
			"two/test_fail.py:5 test_a",
			"two/test_fail.py:0 TestC::test_b[a - b]", // it only names the helper's line
			"two/test_fail.py:10 test_c",
		}, "0/3/0"},
		{"rn", []string{ // no short summary to say which file the test is in
			"two/test_fail.py:5 test_a",
			"two/test_fail.py:9 TestC::test_b[a - b]",
			"two/test_fail.py:10 test_c",
		}, "0/3/0"},
		{"sub", []string{
			"two/test_sub.py:4 test_s [msg] (i=0)",
			"two/test_sub.py:4 test_s [msg] (i=1)",
			"two/test_sub.py:0 test_s",
			"two/test_sub.py:8 U::test_sub (i=0)",
		}, "1/4/0"},
		{"doct", []string{"mod.py:3 mod.f"}, "0/1/0"},
		{"crash", []string{"two/test_crash.py:0 test_crash"}, "1/1/0"},
		{"nested", []string{ // the first test prints a whole failed pytest run
			"two/test_nested.py:4 test_nested",
			"two/test_nested.py:6 test_second",
		}, "0/2/0"},
	}
	for _, tt := range tests {
		t.Run(tt.log, func(t *testing.T) {
			failures, counts := pytestOutcome("pytest", readPytestLog(t, tt.log))
			assert.Equal(t, tt.failures, failures)
			assert.Equal(t, tt.counts, counts)
		})
	}
}

func TestPytestMessageOfNativeTraceback(t *testing.T) {
	for _, name := range []string{"native", "line"} {
		o := ParseRunOutcome("pytest", "", []byte(readPytestLog(t, name)))
		require.Len(t, o.Failures, 3)
		assert.Contains(t, o.Failures[1].Message, "AssertionError: helper says no", name)
		assert.Equal(t, "ValueError: call failed", o.Failures[2].Message, name)
	}
}

// What's left of the output after a pipe still names the failed tests.
func TestPytestFailuresWithoutSummaryTitle(t *testing.T) {
	lines := strings.Split(strings.TrimSpace(readPytestLog(t, "cov")), "\n")
	unlocated := []string{"two/test_fail.py:0 test_a", "two/test_fail.py:0 TestC::test_b[a - b]", "two/test_fail.py:0 test_c"}

	failures, counts := pytestOutcome("pytest | tail -4", strings.Join(lines[len(lines)-4:], "\n"))
	assert.Equal(t, unlocated, failures)
	assert.Equal(t, "0/3/0", counts)

	failures, counts = pytestOutcome("pytest | grep FAILED", strings.Join(lines[len(lines)-4:len(lines)-1], "\n"))
	assert.Equal(t, unlocated, failures)
	assert.Equal(t, "0/3/0", counts)
}

func TestPytestSeveralRunsInOneLog(t *testing.T) {
	failed, passed := readPytestLog(t, "cov"), "=== test session starts ===\ncollected 2 items\n\n=== 2 passed in 0.01s ===\n"
	noSummary := readPytestLog(t, "rn")
	captured := "=== FAILURES ===\n___ test_z ___\n\na.py:1: AssertionError\n--- Captured stdout call ---\nhi\n=== 1 failed in 0.01s ===\n"

	for _, tt := range []struct {
		name, log string
		failures  int
		counts    string
	}{
		{"failed, then passed", failed + passed, 3, "2/3/0"},
		{"passed, then failed", passed + failed, 3, "2/3/0"},
		{"both failed, no short summary", noSummary + noSummary, 6, "0/6/0"},
		{"captured output last, then passed", captured + passed, 1, "2/1/0"},
		{"quiet runs", "FAILED a.py::test_x\n1 failed in 0.1s\n.. [100%]\n2 passed in 0.1s\n", 1, "2/1/0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			failures, counts := pytestOutcome("pytest a; pytest b", tt.log)
			assert.Len(t, failures, tt.failures)
			assert.Equal(t, tt.counts, counts)
		})
	}
}

func TestPytestIgnoresLookalikeOutput(t *testing.T) {
	log := readPytestLog(t, "cov")
	const printed = "=== 5 passed in 0.10s ===\nERROR a.py - no\n10 rows in 0.5s\n"

	for name, log := range map[string]string{
		"failed test's output":     strings.Replace(log, "\nnoise\n", "\n"+printed, 1),
		"output while it runs, -s": strings.Replace(log, "\ntwo/test_fail.py FFF", "\n"+printed+"two/test_fail.py FFF", 1),
	} {
		failures, counts := pytestOutcome("pytest", log)
		assert.Equal(t, threeFailures, failures, name)
		assert.Equal(t, "0/3/0", counts, name)
	}

	// A fake header ends the block, so details can go missing, but not tests.
	o := ParseRunOutcome("pytest", "", []byte(strings.Replace(log, "\nnoise\n", "\n___ fake_header ___\n"+printed, 1)))
	require.Len(t, o.Failures, 3)
	assert.Equal(t, "TestC::test_b[a - b]", o.Failures[1].TestName)
	assert.Equal(t, 3, o.Summary.Failed)
	assert.Zero(t, o.Summary.Passed)
}
