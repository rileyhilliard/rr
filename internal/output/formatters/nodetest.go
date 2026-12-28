package formatters

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/rileyhilliard/rr/internal/output"
)

// NodeTestFormatter parses the output of `node --test`, with the spec reporter
// or as TAP (the default outside a terminal before Node 23). The totals and
// the spec reporter are read here, TAP results in nodetest_tap.go.
type NodeTestFormatter struct {
	// suites is the chain of open suites in the spec reporter's tree.
	suites []string
	// failedPaths maps a failed test's line in the tree to its full names. The
	// "failing tests" section repeats the line without the suites around it.
	failedPaths map[string][]string

	inFailingTests bool
	location       string
	failure        *nodeFailure
	specFailures   []output.TestFailure

	tap nodeTAPReader

	// pending collects totals until "duration_ms", the last one, confirms them.
	pending map[string]int
	// specTotals and tapTotals add up the runs in the log by the reporter that
	// printed them. One run can use both. Nil until a run has finished.
	specTotals map[string]int
	tapTotals  map[string]int

	// filtered is set when the command, or a script printed in the log ("> node
	// --test --test-only"), selects tests inside files. Passing tests that only
	// stand for a file then don't count.
	filtered bool
	files    nodeFiles
	// specPassed and tapPassed name the passing tests at the top level.
	specPassed []string
	tapPassed  []string
}

// NewNodeTestFormatter creates a node --test output formatter.
func NewNodeTestFormatter() *NodeTestFormatter {
	return &NodeTestFormatter{
		failedPaths: make(map[string][]string),
		pending:     make(map[string]int),
	}
}

var (
	nodeCommandPattern = regexp.MustCompile(`\bnode\s(?:[^;&|\n]*\s)?--test(?:[\s=;&|)'"]|$)`)
	// The script a package manager says it runs: "> node --test" or "$ node --test".
	nodeScriptPattern = regexp.MustCompile(`^[>$] `)
	// Two neighboring totals, a TAP subtest, or the spec reporter's list of
	// failures. Other TAP producers print totals too, but not "suites".
	nodeSignaturePattern = regexp.MustCompile(`(?m)^(?:[ℹ#] suites \d+\n[ℹ#] pass \d+$|# Subtest: \S|✖ failing tests:$)`)

	nodeTotalPattern    = regexp.MustCompile(`^[ℹ#] (tests|suites|pass|fail|cancelled|skipped|todo) (\d+)$`)
	nodeDurationPattern = regexp.MustCompile(`^[ℹ#] duration_ms [\d.]+$`)

	// "  ▶ totals" opens a suite in the tree.
	nodeSuitePattern = regexp.MustCompile(`^((?:  )*)▶ (.+)$`)
	// "    ✖ rounds (0.04ms)": a result, with its suites around it in the tree.
	nodeResultPattern  = regexp.MustCompile(`^((?:  )*)([✔✖﹣⚠]) (.+)$`)
	nodePassingPattern = regexp.MustCompile(`^[▶✔﹣] `)
	// What follows a test's name: its duration and a skip or todo note.
	nodeNameSuffixPattern = regexp.MustCompile(` \([\d.]+ms\)(?: # .*)?$`)
	nodeTodoPattern       = regexp.MustCompile(` # TODO\b.*$`)

	// "test at test/cart.test.js:8:5"
	nodeLocationPattern = regexp.MustCompile(`^test at (.+)$`)
)

// Name returns "nodetest".
func (f *NodeTestFormatter) Name() string {
	return "nodetest"
}

// NamedIn reports whether command runs `node --test`.
func (f *NodeTestFormatter) NamedIn(command string) bool {
	return nodeCommandPattern.MatchString(command)
}

// Signature matches lines only node's test runner prints.
func (f *NodeTestFormatter) Signature() *regexp.Regexp {
	return nodeSignaturePattern
}

// ReadCommand takes the filters and files the run was given.
func (f *NodeTestFormatter) ReadCommand(command, projectDir string) {
	f.files.projectDir = projectDir
	f.readScript(command)
}

func (f *NodeTestFormatter) readScript(command string) {
	f.filtered = f.filtered || hasNameFilterFlag(command)
	f.files.readCommand(command)
}

// Filtered reports whether the run selected tests inside files.
func (f *NodeTestFormatter) Filtered() bool {
	return f.filtered
}

// ProcessLine reads one line of output and returns it unchanged.
func (f *NodeTestFormatter) ProcessLine(line string) string {
	switch {
	case nodeScriptPattern.MatchString(line):
		if f.NamedIn(line) {
			f.readScript(line[len("> "):])
		}
	case f.readTotal(line):
	case line == "✖ failing tests:":
		f.finishFailure()
		f.inFailingTests = true
	case f.inFailingTests && !nodePassingPattern.MatchString(line):
		f.readFailingTest(line)
	case f.tap.readLine(line):
		if name, ok := passedTAPTest(line); ok {
			f.tapPassed = append(f.tapPassed, name)
		}
	default:
		// Anything but a failure means that another run has started.
		f.inFailingTests = false
		f.readTree(line)
	}
	return line
}

// readTotal reads the totals that close a run.
func (f *NodeTestFormatter) readTotal(line string) bool {
	if total := nodeTotalPattern.FindStringSubmatch(line); total != nil {
		f.pending[total[1]], _ = strconv.Atoi(total[2])
		return true
	}
	if !nodeDurationPattern.MatchString(line) || len(f.pending) == 0 {
		return false
	}
	totals := f.pending
	f.pending = make(map[string]int)
	if _, complete := totals["tests"]; !complete {
		// The first of the totals is missing, so the log lost its start
		// (`| tail -4`) and others may be missing too.
		return true
	}
	if strings.HasPrefix(line, "ℹ") {
		// The spec reporter lists a run's failures after its totals, so any
		// that are being read belong to an earlier run.
		f.finishFailure()
		f.inFailingTests = false
		f.specTotals = addTotals(f.specTotals, totals)
	} else {
		f.tapTotals = addTotals(f.tapTotals, totals)
	}
	return true
}

// addTotals adds a finished run's totals to those of the runs before it.
func addTotals(sum, run map[string]int) map[string]int {
	if sum == nil {
		return run
	}
	for name, count := range run {
		sum[name] += count
	}
	return sum
}

// total returns one of the totals. When both reporters printed it, the runs
// were the same ones and so are the numbers.
func (f *NodeTestFormatter) total(name string) int {
	return max(f.specTotals[name], f.tapTotals[name])
}

// readTree follows the spec reporter's tree of suites and results.
func (f *NodeTestFormatter) readTree(line string) {
	if suite := nodeSuitePattern.FindStringSubmatch(line); suite != nil {
		f.suites = append(f.suitesAbove(suite[1]), suite[2])
		return
	}
	result := nodeResultPattern.FindStringSubmatch(line)
	if result == nil {
		return
	}
	above := f.suitesAbove(result[1])
	name := nodeNameSuffixPattern.ReplaceAllString(result[3], "")
	if result[2] == "✔" && len(above) == 0 {
		f.specPassed = append(f.specPassed, name)
	}
	if result[2] == "✖" {
		path := strings.Join(append(append([]string{}, above...), name), " > ")
		f.failedPaths[result[3]] = append(f.failedPaths[result[3]], path)
	}
}

// suitesAbove returns the open suites that enclose a line with this indent.
func (f *NodeTestFormatter) suitesAbove(indent string) []string {
	depth := len(indent) / 2
	if depth > len(f.suites) {
		depth = len(f.suites)
	}
	return f.suites[:depth]
}

// readFailingTest reads the spec reporter's "failing tests" section: for each
// test a location, its line from the tree, and the indented error.
func (f *NodeTestFormatter) readFailingTest(line string) {
	if location := nodeLocationPattern.FindStringSubmatch(line); location != nil {
		f.finishFailure()
		f.location = location[1]
		return
	}
	if line == "" || strings.HasPrefix(line, "  ") {
		if f.failure != nil {
			f.failure.addSpecLine(strings.TrimPrefix(line, "  "))
		}
		return
	}
	result := nodeResultPattern.FindStringSubmatch(line)
	if result == nil {
		// Something else that wrote to the same log.
		return
	}
	f.finishFailure()
	if result[2] == "✖" && !nodeTodoPattern.MatchString(result[3]) {
		f.failure = &nodeFailure{name: f.takeFailedPath(result[3])}
		f.failure.setLocation(f.location)
	}
	f.location = ""
}

// takeFailedPath returns the full name of a failed test from its line. Lines
// that repeat are listed in the order the tree had them.
func (f *NodeTestFormatter) takeFailedPath(result string) string {
	paths := f.failedPaths[result]
	if len(paths) == 0 {
		return nodeNameSuffixPattern.ReplaceAllString(result, "")
	}
	f.failedPaths[result] = paths[1:]
	return paths[0]
}

// finishFailure records the failing test being read, if any.
func (f *NodeTestFormatter) finishFailure() {
	if f.failure == nil {
		return
	}
	if failure, ok := f.failure.testFailure(); ok {
		f.specFailures = append(f.specFailures, failure)
	}
	f.failure = nil
}

// Summary describes the finished run in one line.
func (f *NodeTestFormatter) Summary(exitCode int) string {
	return describeRun(f, exitCode)
}

// GetTestFailures implements output.TestSummaryProvider. A log with both
// reporters lists each failure twice, so only one of them is used.
func (f *NodeTestFormatter) GetTestFailures() []output.TestFailure {
	f.finishFailure()
	if len(f.specFailures) > 0 {
		return f.specFailures
	}
	return f.tap.failures
}

// passed returns how many tests passed. When a filter left no test in a file,
// node counts the file itself as one.
func (f *NodeTestFormatter) passed() int {
	passed := f.total("pass")
	if f.filtered {
		// With both reporters in the log, each lists the same files.
		passed -= max(f.files.count(f.specPassed), f.files.count(f.tapPassed))
	}
	return max(0, passed)
}

// GetTestCounts implements output.TestSummaryProvider. A cancelled test timed
// out or lost its parent, so it counts as failed. A todo counts as skipped.
// Node leaves suites out of its totals, so a suite whose own hook or body threw
// is only in the list of failures. Those count as errors.
func (f *NodeTestFormatter) GetTestCounts() (passed, failed, skipped, errors int) {
	failed = f.total("fail") + f.total("cancelled")
	if f.finished() {
		errors = max(0, len(f.GetTestFailures())-failed)
	}
	return f.passed(), failed, f.total("skipped") + f.total("todo"), errors
}

// RanNothing implements output.NoTestsReporter.
func (f *NodeTestFormatter) RanNothing() bool {
	passed, failed, _, errors := f.GetTestCounts()
	return f.finished() && passed+failed+errors == 0
}

// finished reports whether the log has the totals of at least one run.
func (f *NodeTestFormatter) finished() bool {
	return f.specTotals != nil || f.tapTotals != nil
}

// Reset clears all accumulated state.
func (f *NodeTestFormatter) Reset() {
	*f = *NewNodeTestFormatter()
}
