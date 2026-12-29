package formatters

import (
	"regexp"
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

	// State tracking
	results        []PytestResult
	section        pytestSection
	currentFailure *pytestFailureBuilder
	reports        []pytestReport // the failures and errors with a block of their own
	summaryEntries []pytestSummaryEntry
	summaryLine    string

	// noTestsRan is set by pytest's explicit "no tests ran" summary.
	noTestsRan bool
	// collected holds the "collected N items" count; sawCollected records
	// whether such a line appeared at all.
	collected    int
	sawCollected bool
}

// pytestSection is the part of pytest's report being read.
type pytestSection int

const (
	pytestOther        pytestSection = iota
	pytestFailures                   // "=== FAILURES ===" or "=== ERRORS ===": one block per test
	pytestShortSummary               // "=== short test summary info ===": one line per test
)

// pytestFailureBuilder accumulates one test's block in the failures section.
type pytestFailureBuilder struct {
	pytestReport
	inCaptured bool // reading what the test printed, not the traceback
}

// pytestReport is one test's block in the failures or errors section.
type pytestReport struct {
	header  string // the test as the block's header names it: "TestClass.test_x[1]"
	isError bool   // a setup, teardown or collection error, not a failed test
	frames  []pytestFrame
	message []string // the "E" lines, without the E
}

// pytestFrame is a traceback entry's location.
type pytestFrame struct {
	file string
	line int
}

// pytestSummaryEntry is a FAILED or ERROR line of the short test summary.
type pytestSummaryEntry struct {
	isError bool
	file    string
	test    string // "TestClass::test_x[1]", empty for a file that didn't load
	message string // cut off by pytest to fit the terminal's width
}

// NewPytestFormatter creates a new pytest output formatter.
func NewPytestFormatter() *PytestFormatter {
	return &PytestFormatter{
		passedStyle:  lipgloss.NewStyle().Foreground(ui.ColorSuccess),
		failedStyle:  lipgloss.NewStyle().Foreground(ui.ColorError),
		skippedStyle: lipgloss.NewStyle().Foreground(ui.ColorWarning),
		errorStyle:   lipgloss.NewStyle().Foreground(ui.ColorError),
		results:      make([]PytestResult, 0),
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
	// or "tests/test_example.py:5: in test_fail" with --tb=short.
	pytestTracebackLocationPattern = regexp.MustCompile(`^(\S+\.\w+):(\d+):(?:\s.*)?$`)

	// Matches the error's lines: "E       AssertionError: Math is broken"
	pytestErrorLinePattern = regexp.MustCompile(`^E(\s.*)?$`)

	// Starts what the test printed: "------ Captured stdout call ------"
	pytestCapturedPattern = regexp.MustCompile(`^-+ Captured .+ -+$`)

	// Matches a line of the short summary: "FAILED tests/a.py::test_x - assert 1 == 2"
	pytestSummaryEntryPattern = regexp.MustCompile(`^(FAILED|ERROR) (.+)$`)

	// Matches summary line: 1 failed, 1 passed, 1 skipped in 0.03s. A run of a
	// minute or more adds the time in hours: "in 81.42s (0:01:21)".
	pytestSummaryPattern = regexp.MustCompile(`=+\s*(\d+\s+\w+(?:,\s*\d+\s+\w+)*)\s+in\s+[\d.]+s(?: \([^)]*\))?\s*=+`)

	// Quiet mode (-q/-qq) drops the ==== decoration and prints the bare
	// summary alone on a line: "5 passed in 4.20s".
	pytestBareSummaryPattern = regexp.MustCompile(`^\d+\s+\w+(?:,\s*\d+\s+\w+)*\s+in\s+[\d.]+s(?: \([^)]*\))?$`)

	// Extracts "<count> <word>" pairs from a summary line.
	pytestCountPairPattern = regexp.MustCompile(`(\d+)\s+(\w+)`)

	// Matches pytest's zero-result summary, decorated or bare: pytest prints
	// "no tests ran in 0.05s" with no leading count, so neither summary
	// pattern above matches it and the counters silently stay at zero.
	pytestNoTestsRanPattern = regexp.MustCompile(`(?:^|=\s*)no tests ran in [\d.]+s`)

	// Matches the collection count: "collected 0 items" / "collected 12 items".
	// A nonzero count means tests were found, which distinguishes an
	// intentional --collect-only run from one that matched nothing.
	pytestCollectedPattern = regexp.MustCompile(`collected (\d+) items?`)

	// Matches a section's title: "====== FAILURES ======"
	pytestSectionPattern = regexp.MustCompile(`^=+ (.+?) =+$`)
)

// ProcessLine transforms a single line of pytest output.
func (f *PytestFormatter) ProcessLine(line string) string {
	trimmed := strings.TrimSpace(line)

	if match := pytestSectionPattern.FindStringSubmatch(trimmed); match != nil {
		if f.startSection(match[1]) {
			return line
		}
	}

	// Check for summary line (decorated, or bare in -q/-qq mode). The
	// last one is pytest's own, whatever the tests printed before it.
	if pytestSummaryPattern.MatchString(trimmed) || pytestBareSummaryPattern.MatchString(trimmed) {
		f.summaryLine = trimmed
	}

	switch f.section {
	case pytestFailures:
		return f.processFailureLine(line, trimmed)
	case pytestShortSummary:
		if match := pytestSummaryEntryPattern.FindStringSubmatch(trimmed); match != nil {
			f.summaryEntries = append(f.summaryEntries, parsePytestSummaryEntry(match[1] == "ERROR", match[2]))
			return f.failedStyle.Render(line)
		}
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

		f.results = append(f.results, PytestResult{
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

	// "no tests ran" is pytest's explicit zero-result signal.
	if pytestNoTestsRanPattern.MatchString(trimmed) {
		f.noTestsRan = true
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

// startSection moves to the section with this title. It returns false for a
// title it doesn't know: the test's own output can look like one, so that ends
// the block being read but not the section.
func (f *PytestFormatter) startSection(title string) bool {
	switch title {
	case "FAILURES", "ERRORS":
		f.finishCurrentFailure()
		f.section = pytestFailures
	case "short test summary info":
		f.finishCurrentFailure()
		f.section = pytestShortSummary
	default:
		if f.section == pytestFailures {
			f.finishCurrentFailure()
		} else {
			f.section = pytestOther
		}
		return false
	}
	return true
}

// processFailureLine handles lines within the FAILURES and ERRORS sections.
func (f *PytestFormatter) processFailureLine(line, trimmed string) string {
	if match := pytestFailureHeaderPattern.FindStringSubmatch(trimmed); match != nil {
		f.finishCurrentFailure()
		f.currentFailure = &pytestFailureBuilder{pytestReport: pytestReport{header: match[1]}}
		if match := pytestErrorHeaderPattern.FindStringSubmatch(match[1]); match != nil {
			f.currentFailure.header, f.currentFailure.isError = match[1], true
		}
		return f.failedStyle.Render(line)
	}

	current := f.currentFailure
	if current == nil || current.inCaptured {
		return line
	}
	if pytestCapturedPattern.MatchString(trimmed) {
		current.inCaptured = true
		return line
	}

	if match := pytestTracebackLocationPattern.FindStringSubmatch(line); match != nil {
		if lineNum, err := strconv.Atoi(match[2]); err == nil {
			current.frames = append(current.frames, pytestFrame{file: match[1], line: lineNum})
		}
		return f.failedStyle.Render(line)
	}

	if match := pytestErrorLinePattern.FindStringSubmatch(line); match != nil {
		current.message = append(current.message, match[1])
		return f.errorStyle.Render(line)
	}

	return line
}

// finishCurrentFailure saves the current failure being built.
func (f *PytestFormatter) finishCurrentFailure() {
	if f.currentFailure != nil {
		f.reports = append(f.reports, f.currentFailure.pytestReport)
		f.currentFailure = nil
	}
}

// parsePytestSummaryEntry reads what follows FAILED or ERROR in the short
// test summary: "file::test - message".
func parsePytestSummaryEntry(isError bool, text string) pytestSummaryEntry {
	id, message := text, ""
	for from := 0; ; {
		at := strings.Index(text[from:], " - ")
		if at < 0 {
			break
		}
		at += from
		// A parameter can have a " - " of its own: "test_x[a - b] - message".
		if !strings.Contains(text[:at], "[") || strings.HasSuffix(text[:at], "]") {
			id, message = text[:at], text[at+len(" - "):]
			break
		}
		from = at + 1
	}
	file, test, _ := strings.Cut(id, "::")
	return pytestSummaryEntry{isError: isError, file: file, test: test, message: message}
}

// describes reports whether the entry is about the report's test. Headers
// don't say which file a test is in, so two files can have the same one.
func (e *pytestSummaryEntry) describes(r *pytestReport) bool {
	if e.isError != r.isError {
		return false
	}
	if e.test == "" {
		return r.header == e.file
	}
	return pytestTestID(r.header) == e.test
}

// pytestTestID turns a block header's "TestClass.test_x[1.5]" into the form
// pytest takes on the command line, "TestClass::test_x[1.5]".
func pytestTestID(header string) string {
	name, params := header, ""
	if at := strings.IndexByte(header, '['); at >= 0 {
		name, params = header[:at], header[at:]
	}
	if strings.ContainsAny(name, "/ ") {
		return header // a file that didn't load, or not a plain test name
	}
	return strings.ReplaceAll(name, ".", "::") + params
}

// failure describes the report's test. entry is its line in the short
// summary, nil when there's none.
func (r *pytestReport) failure(entry *pytestSummaryEntry) PytestFailure {
	failure := PytestFailure{TestName: pytestTestID(r.header), Message: dedentMessage(r.message)}
	if len(r.frames) > 0 {
		failure.File, failure.Line = r.frames[0].file, r.frames[0].line
	}
	if entry == nil {
		return failure
	}
	// The deepest entry in the test's own file is the line that failed. An
	// error in a fixture may have none there, and keeps the first.
	for _, frame := range r.frames {
		if frame.file == entry.file {
			failure.File, failure.Line = frame.file, frame.line
		}
	}
	if failure.File == "" {
		failure.File = entry.file
	}
	if failure.Message == "" {
		failure.Message = entry.message
	}
	return failure
}

// dedentMessage joins the lines of an error message, without the indentation
// they share with the first.
func dedentMessage(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	indent := lines[0][:indentOf(lines[0])]
	kept := make([]string, len(lines))
	for i, line := range lines {
		if rest, ok := strings.CutPrefix(line, indent); ok {
			line = rest
		}
		kept[i] = line
	}
	return joinMessage(kept)
}

// failures lists every failed test and error. The blocks have the details and
// the short summary has the file, and with --tb=no it's all there is.
func (f *PytestFormatter) failures() []PytestFailure {
	f.finishCurrentFailure()

	entries := make([]*pytestSummaryEntry, len(f.reports)) // each report's own
	var rest []PytestFailure
	for i := range f.summaryEntries {
		entry := &f.summaryEntries[i]
		at := f.reportFor(entry, entries)
		if at >= 0 {
			entries[at] = entry
			continue
		}
		name := entry.test
		if name == "" {
			name = entry.file
		}
		rest = append(rest, PytestFailure{TestName: name, File: entry.file, Message: entry.message})
	}

	failures := make([]PytestFailure, 0, len(f.reports)+len(rest))
	for i := range f.reports {
		failures = append(failures, f.reports[i].failure(entries[i]))
	}
	return append(failures, rest...)
}

// reportFor returns the index of the report that entry is about, or -1. Of
// several tests with the same name it takes one whose traceback is in entry's
// file, else the first. taken has the reports that already have an entry.
func (f *PytestFormatter) reportFor(entry *pytestSummaryEntry, taken []*pytestSummaryEntry) int {
	found := -1
	for i := range f.reports {
		if taken[i] != nil || !entry.describes(&f.reports[i]) {
			continue
		}
		for _, frame := range f.reports[i].frames {
			if frame.file == entry.file {
				return i
			}
		}
		if found < 0 {
			found = i
		}
	}
	return found
}

// Summary generates a final summary after command completion.
func (f *PytestFormatter) Summary(exitCode int) string {
	failures := f.failures()

	// Count results
	var passed, failed, skipped, errors int
	for _, r := range f.results {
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
	if len(f.results) == 0 && exitCode != 0 {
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

	for _, r := range f.results {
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
	results := make([]PytestResult, len(f.results))
	copy(results, f.results)
	return results
}

// Reset clears all accumulated state.
func (f *PytestFormatter) Reset() {
	f.results = f.results[:0]
	f.section = pytestOther
	f.currentFailure = nil
	f.reports = nil
	f.summaryEntries = nil
	f.summaryLine = ""
	f.noTestsRan = false
	f.collected = 0
	f.sawCollected = false
}

// RanNothing implements output.NoTestsReporter.
//
// True only on positive evidence from the output: pytest said "no tests ran",
// or it reported collecting zero items. A "collected N>0 items" line means
// tests were found, so an intentional --collect-only run reports false.
func (f *PytestFormatter) RanNothing() bool {
	if len(f.results) > 0 {
		return false
	}
	if passed, failed, skipped, errs := f.GetTestCounts(); passed+failed+skipped+errs > 0 {
		return false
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
		}
	}
	return failures
}

// GetTestCounts implements output.TestSummaryProvider.
// The final summary line has pytest's own counts. The per-test lines of a
// verbose run are the fallback, for a run that was cut off before it.
func (f *PytestFormatter) GetTestCounts() (passed, failed, skipped, errors int) {
	if f.summaryLine != "" {
		return parseSummaryCounts(f.summaryLine)
	}
	for _, r := range f.results {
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
