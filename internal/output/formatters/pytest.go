package formatters

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/rileyhilliard/rr/internal/output"
	"github.com/rileyhilliard/rr/internal/ui"
)

// PytestResult represents the result of a single pytest test.
type PytestResult struct {
	Name   string
	File   string
	Status string // PASSED, FAILED, SKIPPED, ERROR
}

// PytestFailure represents a test failure with details.
type PytestFailure struct {
	TestName string
	File     string
	Line     int
	Message  string
	// As in output.TestFailure.
	TestFile        string
	TestFileUnknown bool
}

// PytestSummary contains the overall test run summary.
type PytestSummary struct {
	Passed   int
	Failed   int
	Skipped  int
	Errors   int
	Failures []PytestFailure
}

// PytestFormatter processes pytest output for display.
type PytestFormatter struct {
	passedStyle  lipgloss.Style
	failedStyle  lipgloss.Style
	skippedStyle lipgloss.Style
	errorStyle   lipgloss.Style

	// State tracking. A log can have several pytest runs in a row.
	finished       []*pytestRun
	run            *pytestRun // the one being read
	section        pytestSection
	title          string // the section's
	currentFailure *pytestFailureBuilder
	nested         bool // reading a whole pytest run that a test printed

	// noTestsRan is set by pytest's explicit "no tests ran" summary.
	noTestsRan bool
	// collected holds the "collected N items" count; sawCollected records
	// whether such a line appeared at all.
	collected    int
	sawCollected bool
}

// NewPytestFormatter creates a new pytest output formatter.
func NewPytestFormatter() *PytestFormatter {
	return &PytestFormatter{
		passedStyle:  lipgloss.NewStyle().Foreground(ui.ColorSuccess),
		failedStyle:  lipgloss.NewStyle().Foreground(ui.ColorError),
		skippedStyle: lipgloss.NewStyle().Foreground(ui.ColorWarning),
		errorStyle:   lipgloss.NewStyle().Foreground(ui.ColorError),
		run:          &pytestRun{},
	}
}

// Name returns "pytest".
func (f *PytestFormatter) Name() string {
	return "pytest"
}

// Detect returns a confidence score for pytest output.
// Returns 100 if command contains "pytest", 80 if output contains pytest markers.
func (f *PytestFormatter) Detect(command string, output []byte) int {
	if strings.Contains(command, "pytest") {
		return 100
	}
	outputStr := string(output)
	if strings.Contains(outputStr, "collected") && strings.Contains(outputStr, "items") {
		return 80
	}
	if strings.Contains(outputStr, "test session starts") {
		return 80
	}
	return 0
}

// Regex patterns for parsing pytest output
var (
	// Matches: tests/test_example.py::test_pass PASSED [ 33%]
	pytestResultPattern = regexp.MustCompile(`^(.+?::\w+(?:\[.*\])?)\s+(PASSED|FAILED|SKIPPED|ERROR)\s*(?:\[.*\])?$`)

	// Matches a block's header: "______ TestMath.test_add[1 2] ______", or
	// "____ ERROR at setup of test_add ____" in the errors section.
	pytestFailureHeaderPattern = regexp.MustCompile(`^_+ (.*[^_\s].*) _+$`)
	pytestErrorHeaderPattern   = regexp.MustCompile(`^ERROR (?:at (?:setup|teardown) of|collecting) (.+)$`)

	// Matches a traceback entry's location: "tests/test_example.py:5: AssertionError",
	// or "tests/test_example.py:5: in test_fail" with --tb=short. With --tb=line
	// it's all a failure has: "/abs/tests/test_example.py:5: assert 1 == 2".
	pytestTracebackLocationPattern = regexp.MustCompile(`^(\S[^:]*\.\w+):(\d+):(?:\s(.*))?$`)

	// Python's own traceback, with --tb=native.
	pytestNativeTracebackPattern = regexp.MustCompile(`^Traceback \(most recent call last\):$`)
	pytestNativeFramePattern     = regexp.MustCompile(`^\s+File "(.+)", line (\d+)`)

	// Matches the error's lines: "E       AssertionError: Math is broken"
	pytestErrorLinePattern = regexp.MustCompile(`^E(\s.*)?$`)

	// Starts what the test printed: "------ Captured stdout call ------"
	pytestCapturedPattern = regexp.MustCompile(`^-+ Captured .+ -+$`)

	// Matches a line of the short summary: "FAILED tests/a.py::test_x - assert 1 == 2"
	pytestSummaryEntryPattern = regexp.MustCompile(`^(FAILED|ERROR) (.+)$`)

	// Matches a failed subtest there, which has its description first:
	// "SUBFAILED[msg] (i=0) tests/a.py::test_x - assert 1 == 2", or
	// "[msg] (i=0) SUBFAIL tests/a.py::test_x - ..." from the plugin that
	// pytest 8 needs for subtests.
	pytestSubtestEntryPattern = regexp.MustCompile(`^(?:SUBFAILED(.+?)|([\[(].*?) SUBFAIL) (\S+\.\w+::.+)$`)

	// Matches a line of the short summary well enough to know it without the
	// section's title, which "| tail -4" and "| grep FAILED" cut off.
	pytestLooseEntryPattern = regexp.MustCompile(`^(?:(?:FAILED|ERROR) \S+\.py(?:::| - |$)|SUBFAILED.+ \S+\.py::|[\[(].* SUBFAIL \S+\.py::)`)

	// Matches the line with the run's counts: "1 failed, 1 passed in 0.03s". A
	// run of a minute or more adds the time in hours: "in 81.42s (0:01:21)".
	// Quiet mode (-q) drops the ==== around it.
	pytestCountsPattern = regexp.MustCompile(`^(?:=+ )?\d+ \w+(?: \w+)?(?:, \d+ \w+(?: \w+)?)* in [\d.]+s(?: \([^)]*\))?(?: =+)?$`)

	// Matches that line when -k or -m left no test: "3 deselected in 0.00s".
	pytestAllDeselectedPattern = regexp.MustCompile(`^(?:=+ )?\d+ deselected(?:, \d+ warnings?)? in `)

	// Matches a count every such line has one of, so that a test printing
	// "10 rows in 0.5s" doesn't look like the end of a run.
	pytestKnownCountPattern = regexp.MustCompile(`\d+ (?:passed|failed|skipped|deselected|xfailed|xpassed|warnings?|errors?|rerun)\b`)

	// Extracts "<count> <word>" pairs from a summary line.
	pytestCountPairPattern = regexp.MustCompile(`(\d+)\s+(\w+)`)

	// Matches pytest's zero-result summary, decorated or bare: pytest prints
	// "no tests ran in 0.05s" with no leading count, so the pattern above
	// doesn't match it and the counters silently stay at zero.
	pytestNoTestsRanPattern = regexp.MustCompile(`(?:^|=\s*)no tests ran in [\d.]+s`)

	// Matches the collection count: "collected 0 items" / "collected 12 items".
	// A nonzero count means tests were found, which distinguishes an
	// intentional --collect-only run from one that matched nothing.
	pytestCollectedPattern = regexp.MustCompile(`collected (\d+) items?`)

	// Matches a section's title: "====== FAILURES ======"
	pytestSectionPattern = regexp.MustCompile(`^=+ (.+?) =+$`)

	// Matches the titles that can follow the failures.
	pytestAfterFailuresPattern = regexp.MustCompile(`^(?:tests coverage|warnings summary.*|slowest .*durations|rerun test summary info)$`)
)

// ProcessLine transforms a single line of pytest output.
func (f *PytestFormatter) ProcessLine(line string) string {
	trimmed := strings.TrimSpace(line)
	endsRun := isPytestCounts(trimmed) || pytestNoTestsRanPattern.MatchString(trimmed)

	if f.nested {
		f.nested = !endsRun
		return line
	}
	if endsRun {
		f.endRun(trimmed)
	} else if match := pytestSectionPattern.FindStringSubmatch(trimmed); match != nil {
		if f.startSection(match[1]) {
			return line
		}
	}

	untitled := f.section != pytestShortSummary && !f.inCaptured() && pytestLooseEntryPattern.MatchString(line)
	if untitled && (f.run.done || f.run.summarized) {
		f.startRun()
	}
	if untitled || f.section == pytestShortSummary {
		if entry, ok := parsePytestSummaryLine(line); ok {
			f.run.entries = append(f.run.entries, entry)
			return f.failedStyle.Render(line)
		}
	}
	if f.section == pytestFailures || f.section == pytestPasses {
		return f.processFailureLine(line, trimmed)
	}

	// Parse test result lines
	if match := pytestResultPattern.FindStringSubmatch(trimmed); match != nil {
		testPath := match[1]
		status := match[2]

		// Extract file and test name
		parts := strings.Split(testPath, "::")
		file := ""
		testName := testPath
		if len(parts) >= 2 {
			file = parts[0]
			testName = parts[len(parts)-1]
		}

		if f.run.done {
			f.startRun()
		}
		f.run.results = append(f.run.results, PytestResult{
			Name:   testName,
			File:   file,
			Status: status,
		})

		// Style based on status
		switch status {
		case "PASSED":
			return f.passedStyle.Render(line)
		case "FAILED":
			return f.failedStyle.Render(line)
		case "SKIPPED":
			return f.skippedStyle.Render(line)
		case "ERROR":
			return f.errorStyle.Render(line)
		}
	}

	// Record the collection count so an intentional collect-only run (which
	// collects tests but runs none) isn't mistaken for one that matched nothing.
	if m := pytestCollectedPattern.FindStringSubmatch(trimmed); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil {
			f.collected = n
			f.sawCollected = true
		}
	}

	// Pass through ANSI codes and other lines unchanged
	return line
}

// isPytestCounts reports whether line is the one that ends a run with its counts.
func isPytestCounts(line string) bool {
	return pytestCountsPattern.MatchString(line) && pytestKnownCountPattern.MatchString(line)
}

// inCaptured reports whether a failed test's own output is being read. It can
// look like anything, pytest's report included.
func (f *PytestFormatter) inCaptured() bool {
	return f.currentFailure != nil && f.currentFailure.inCaptured
}

// startRun begins another pytest run in the same log.
func (f *PytestFormatter) startRun() {
	f.run.done = f.run.counts != ""
	f.finishCurrentFailure()
	f.finished = append(f.finished, f.run)
	f.run = &pytestRun{}
	f.section = pytestOther
}

// endRun takes the line with a run's counts. In a failed test's output it's
// only pytest's own if nothing else of the run follows: without a short
// summary (-rN), that output is the last thing before the counts.
func (f *PytestFormatter) endRun(counts string) {
	// With -rP the last thing before the counts is a passed test's output, so
	// a second line with counts is another run's.
	if f.run.done || (f.section == pytestPasses && f.run.counts != "") {
		f.startRun()
	}
	f.run.counts = counts
	if f.inCaptured() {
		return
	}
	f.run.done = true
	f.noTestsRan = f.noTestsRan || pytestNoTestsRanPattern.MatchString(counts)
	f.finishCurrentFailure()
	f.section = pytestOther
}

// startSection moves to the section with this title. It returns false for a
// title it doesn't know, which can be a plugin's or something a test printed.
func (f *PytestFormatter) startSection(title string) bool {
	next := pytestOther
	switch {
	case title == "test session starts":
		if f.inCaptured() && f.run.counts == "" {
			f.nested = true
		} else {
			if !f.run.empty() {
				f.startRun()
			}
			f.run.started = true
		}
		return true
	case title == "FAILURES" || title == "ERRORS":
		if f.inCaptured() && f.run.counts == "" && (title == f.title || title == "ERRORS" || f.section == pytestPasses) {
			f.nested = true // the order is ERRORS, FAILURES, PASSES, each once
			return true
		}
		next = pytestFailures
	case title == "PASSES" || title == "XPASSES" || title == "XFAILURES":
		next = pytestPasses
	case title == "short test summary info":
		next = pytestShortSummary
	case pytestAfterFailuresPattern.MatchString(title):
	default:
		// It can also be part of a message in the short summary.
		if f.section != pytestShortSummary && !f.inCaptured() {
			f.finishCurrentFailure()
		}
		return false
	}

	if f.run.done && f.run.started && len(f.run.reports)+len(f.run.entries) == 0 {
		// Most likely this run goes on, and a test printed the counts.
		f.run.done, f.run.counts = false, ""
	} else if f.run.done || f.run.summarized {
		f.startRun()
	}
	f.finishCurrentFailure()
	f.section, f.title = next, title
	if next == pytestShortSummary {
		// Entries from before the title are something the tests printed.
		f.run.summarized, f.run.entries = true, nil
	}
	return true
}

// processFailureLine handles lines within the FAILURES and ERRORS sections,
// and within PASSES, whose blocks are read only to know what the tests printed.
func (f *PytestFormatter) processFailureLine(line, trimmed string) string {
	if match := pytestFailureHeaderPattern.FindStringSubmatch(trimmed); match != nil {
		f.finishCurrentFailure()
		f.currentFailure = newPytestFailureBuilder(match[1])
		return f.failedStyle.Render(line)
	}

	current := f.currentFailure
	if current == nil {
		// --tb=line has no headers, only a line per failure.
		if match := pytestTracebackLocationPattern.FindStringSubmatch(line); match != nil {
			f.run.lines = append(f.run.lines, pytestReport{frames: pytestFrames(nil, match), message: match[3:4]})
			return f.failedStyle.Render(line)
		}
		return line
	}
	if current.inCaptured {
		return line
	}
	if pytestCapturedPattern.MatchString(trimmed) {
		current.inCaptured = true
		return line
	}
	if match := pytestErrorLinePattern.FindStringSubmatch(line); match != nil {
		current.message = append(current.message, match[1])
		return f.errorStyle.Render(line)
	}
	if match := pytestTracebackLocationPattern.FindStringSubmatch(line); match != nil {
		current.frames = pytestFrames(current.frames, match)
		return f.failedStyle.Render(line)
	}

	if pytestNativeTracebackPattern.MatchString(line) {
		// Of chained exceptions, the last is the one that failed the test.
		current.native, current.message = true, nil
	} else if current.native {
		if match := pytestNativeFramePattern.FindStringSubmatch(line); match != nil {
			current.frames = pytestFrames(current.frames, match)
		} else if line != "" && (indentOf(line) == 0 || len(current.message) > 0) {
			current.message = append(current.message, line)
		}
	}
	return line
}

// finishCurrentFailure saves the current failure being built.
func (f *PytestFormatter) finishCurrentFailure() {
	if f.currentFailure == nil {
		return
	}
	if f.section == pytestFailures {
		f.run.reports = append(f.run.reports, f.currentFailure.pytestReport)
	}
	f.currentFailure = nil
	if !f.run.done {
		f.run.counts = "" // the test printed them: more of the run follows
	}
}

// runs returns every pytest run in the log so far. "pytest | tee out; grep
// FAILED out" shows one twice, which counts once.
func (f *PytestFormatter) runs() []*pytestRun {
	run := *f.run
	if f.currentFailure != nil && f.section == pytestFailures {
		run.reports = append(run.reports[:len(run.reports):len(run.reports)], f.currentFailure.pytestReport)
	}
	var runs []*pytestRun
	for _, next := range append(f.finished[:len(f.finished):len(f.finished)], &run) {
		if !slices.ContainsFunc(runs, next.repeats) {
			runs = append(runs, next)
		}
	}
	return runs
}

// failures lists every failed test and error.
func (f *PytestFormatter) failures() []PytestFailure {
	var failures []PytestFailure
	for _, run := range f.runs() {
		found, _ := run.failures()
		failures = append(failures, found...)
	}
	return failures
}

// Summary generates a final summary after command completion.
func (f *PytestFormatter) Summary(exitCode int) string {
	failures := f.failures()

	// Count results
	var passed, failed, skipped, errors int
	results := f.GetResults()
	for _, r := range results {
		switch r.Status {
		case "PASSED":
			passed++
		case "FAILED":
			failed++
		case "SKIPPED":
			skipped++
		case "ERROR":
			errors++
		}
	}

	// If we have no results but command failed, return generic message
	if len(results) == 0 && exitCode != 0 {
		return f.failedStyle.Render("pytest failed with exit code " + strconv.Itoa(exitCode))
	}

	// No summary needed if all passed
	if failed == 0 && errors == 0 && exitCode == 0 {
		return ""
	}

	// Build summary with failure details
	var sb strings.Builder

	if len(failures) > 0 {
		sb.WriteString("\n")
		sb.WriteString(f.failedStyle.Render("Failures:"))
		sb.WriteString("\n")

		for _, fail := range failures {
			location := fail.File
			if fail.Line > 0 {
				location += ":" + strconv.Itoa(fail.Line)
			}
			sb.WriteString(f.failedStyle.Render("  - " + fail.TestName))
			if location != "" {
				sb.WriteString(" (" + location + ")")
			}
			if fail.Message != "" {
				sb.WriteString("\n    " + fail.Message)
			}
			sb.WriteString("\n")
		}
	}

	return sb.String()
}

// GetSummary returns a structured summary of test results.
func (f *PytestFormatter) GetSummary() *PytestSummary {
	summary := &PytestSummary{Failures: f.failures()}

	for _, r := range f.GetResults() {
		switch r.Status {
		case "PASSED":
			summary.Passed++
		case "FAILED":
			summary.Failed++
		case "SKIPPED":
			summary.Skipped++
		case "ERROR":
			summary.Errors++
		}
	}

	return summary
}

// GetResults returns all parsed test results.
func (f *PytestFormatter) GetResults() []PytestResult {
	results := []PytestResult{}
	for _, run := range f.runs() {
		results = append(results, run.results...)
	}
	return results
}

// Reset clears all accumulated state.
func (f *PytestFormatter) Reset() {
	f.finished = nil
	f.run = &pytestRun{}
	f.section = pytestOther
	f.currentFailure = nil
	f.nested = false
	f.noTestsRan = false
	f.collected = 0
	f.sawCollected = false
}

// RanNothing implements output.NoTestsReporter.
//
// True only on positive evidence from the output: pytest said "no tests ran",
// it reported collecting zero items, or its filters deselected all it
// collected. Otherwise a "collected N>0 items" line means
// tests were found, so an intentional --collect-only run reports false.
func (f *PytestFormatter) RanNothing() bool {
	if len(f.GetResults()) > 0 {
		return false
	}
	if passed, failed, skipped, errs := f.GetTestCounts(); passed+failed+skipped+errs > 0 {
		return false
	}
	runs := f.runs()
	if !slices.ContainsFunc(runs, func(run *pytestRun) bool { return !pytestAllDeselectedPattern.MatchString(run.counts) }) {
		return true
	}
	if f.sawCollected && f.collected > 0 {
		return false
	}
	return f.noTestsRan || (f.sawCollected && f.collected == 0)
}

// GetTestFailures implements output.TestSummaryProvider.
// Returns the list of test failures collected during processing.
func (f *PytestFormatter) GetTestFailures() []output.TestFailure {
	parsed := f.failures()
	failures := make([]output.TestFailure, len(parsed))
	for i, pf := range parsed {
		failures[i] = output.TestFailure{
			TestName: pf.TestName,
			File:     pf.File,
			Line:     pf.Line,
			Message:  pf.Message,

			TestFile:        pf.TestFile,
			TestFileUnknown: pf.TestFileUnknown,
		}
	}
	return failures
}

// GetTestCounts implements output.TestSummaryProvider.
// The counts of several runs are added up.
func (f *PytestFormatter) GetTestCounts() (passed, failed, skipped, errors int) {
	for _, run := range f.runs() {
		p, fa, s, e := run.counted()
		passed, failed, skipped, errors = passed+p, failed+fa, skipped+s, errors+e
	}
	return
}

// parseSummaryCounts extracts test counts from a pytest summary line like
// "2 failed, 3 passed, 1 skipped in 1.10s". Unknown categories (xfailed,
// deselected, warnings, ...) are ignored.
func parseSummaryCounts(line string) (passed, failed, skipped, errors int) {
	for _, m := range pytestCountPairPattern.FindAllStringSubmatch(line, -1) {
		n, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		switch m[2] {
		case "passed":
			passed += n
		case "failed":
			failed += n
		case "skipped":
			skipped += n
		case "error", "errors":
			errors += n
		}
	}
	return
}
