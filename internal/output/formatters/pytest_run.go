package formatters

import (
	"slices"
	"strconv"
	"strings"
)

// pytestSection is the part of pytest's report being read.
type pytestSection int

const (
	pytestOther        pytestSection = iota
	pytestFailures                   // "=== FAILURES ===" or "=== ERRORS ===": one block per test
	pytestPasses                     // "=== PASSES ===" (-rP): the same, for tests that didn't fail
	pytestShortSummary               // "=== short test summary info ===": one line per test
)

// pytestRun is what the log says about one pytest run.
type pytestRun struct {
	results    []PytestResult
	reports    []pytestReport // the failures and errors with a block of their own
	lines      []pytestReport // the failures of --tb=line, which don't name the test
	entries    []pytestSummaryEntry
	started    bool   // "test session starts" was there, which -q leaves out
	summarized bool   // the short test summary's title was there
	counts     string // the line that ends the run: "1 failed, 2 passed in 0.03s"
	done       bool   // that line was read, and wasn't something a test printed
}

// pytestFailureBuilder accumulates one test's block in the failures section.
type pytestFailureBuilder struct {
	pytestReport
	inCaptured bool // reading what the test printed, not the traceback
	native     bool // reading a traceback in Python's own format
}

// pytestReport is one test's block in the failures or errors section.
type pytestReport struct {
	header  string // the test as the block's header names it: "TestClass.test_x[1]"
	isError bool   // a setup, teardown or collection error, not a failed test
	frames  []pytestFrame
	message []string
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

// newPytestFailureBuilder starts the block with this header.
func newPytestFailureBuilder(header string) *pytestFailureBuilder {
	builder := &pytestFailureBuilder{}
	if match := pytestErrorHeaderPattern.FindStringSubmatch(header); match != nil {
		header, builder.isError = match[1], true
	}
	builder.header = strings.TrimPrefix(header, "[doctest] ")
	return builder
}

// pytestFrames appends the location that a pattern matched: file, then line.
func pytestFrames(frames []pytestFrame, match []string) []pytestFrame {
	line, err := strconv.Atoi(match[2])
	if err != nil {
		return frames
	}
	return append(frames, pytestFrame{file: match[1], line: line})
}

// in reports whether the frame is in file, as the short summary names it.
// Some traceback styles have absolute paths.
func (fr pytestFrame) in(file string) bool {
	return fr.file == file || strings.HasSuffix(fr.file, "/"+file)
}

// parsePytestSummaryLine reads a line of the short test summary. ok is false
// for one that isn't about a failure.
func parsePytestSummaryLine(line string) (entry pytestSummaryEntry, ok bool) {
	if match := pytestSubtestEntryPattern.FindStringSubmatch(line); match != nil {
		entry = parsePytestSummaryEntry(match[3])
		// The way the header of its block has it: "test_x [msg] (i=0)".
		entry.test += " " + strings.TrimSpace(match[1]+match[2])
		return entry, true
	}
	if match := pytestSummaryEntryPattern.FindStringSubmatch(line); match != nil {
		entry = parsePytestSummaryEntry(match[2])
		entry.isError = match[1] == "ERROR"
		return entry, true
	}
	return entry, false
}

// parsePytestSummaryEntry reads "file::test - message".
func parsePytestSummaryEntry(text string) pytestSummaryEntry {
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
	return pytestSummaryEntry{file: file, test: test, message: message}
}

// name is the test the entry is about, or the file that didn't load.
func (e *pytestSummaryEntry) name() string {
	if e.test == "" {
		return e.file
	}
	return e.test
}

// describes reports whether the entry is about the report's test. Headers
// don't say which file a test is in, so two files can have the same one. The
// header is only the file when it didn't load, or when the test took down its
// xdist worker.
func (e *pytestSummaryEntry) describes(r *pytestReport) bool {
	if e.isError != r.isError {
		return false
	}
	return r.header == e.file || r.header == e.test || pytestTestID(r.header) == e.test
}

// pytestTestID turns a block header's "TestClass.test_x[1.5]" into the form
// pytest takes on the command line, "TestClass::test_x[1.5]".
func pytestTestID(header string) string {
	name, rest := header, ""
	if at := strings.IndexAny(header, "[ "); at >= 0 {
		name, rest = header[:at], header[at:]
	}
	if strings.Contains(name, "/") {
		return header // a file that didn't load
	}
	return strings.ReplaceAll(name, ".", "::") + rest
}

// failure describes the report's test. entry is its line in the short
// summary, nil when there's none.
func (r *pytestReport) failure(entry *pytestSummaryEntry) PytestFailure {
	failure := PytestFailure{TestName: pytestTestID(r.header), Message: dedentMessage(r.message)}
	for _, frame := range r.frames {
		if !strings.Contains(frame.file, "/site-packages/") {
			failure.File, failure.Line = frame.file, frame.line
			break
		}
	}
	if entry == nil {
		// An error's traceback starts in the fixture, a failure's in the test.
		failure.TestFileUnknown = r.isError
		return failure
	}

	failure.TestName = entry.name()
	// The deepest entry in the test's own file is the line that failed. An
	// error in a fixture may have none there, and keeps the first.
	for _, frame := range r.frames {
		if frame.in(entry.file) {
			failure.File, failure.Line = entry.file, frame.line
		}
	}
	if failure.File == "" {
		failure.File = entry.file
	}
	if failure.File != entry.file {
		failure.TestFile = entry.file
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

// empty reports whether nothing of the run has been read yet.
func (r *pytestRun) empty() bool {
	return len(r.results)+len(r.reports)+len(r.lines)+len(r.entries) == 0 && r.counts == "" && !r.summarized
}

// repeats reports whether r is the end of the earlier run printed again.
func (r *pytestRun) repeats(earlier *pytestRun) bool {
	if r.started || len(r.reports) > 0 || len(r.entries)+len(r.results) == 0 {
		return false
	}
	if len(r.results) > 0 && r.counts != "" {
		return false
	}
	if r.counts != "" && strings.Trim(r.counts, "= ") != strings.Trim(earlier.counts, "= ") {
		return false
	}
	for i := range r.entries {
		if !slices.ContainsFunc(earlier.entries, func(e pytestSummaryEntry) bool {
			return e.file == r.entries[i].file && e.test == r.entries[i].test
		}) {
			return false
		}
	}
	for _, result := range r.results {
		if !slices.Contains(earlier.results, result) {
			return false
		}
	}
	return true
}

// failures lists every failed test and error, and says how many are errors.
// The blocks have the details and the short summary has the file, and with
// --tb=no it's all there is.
func (r *pytestRun) failures() (failures []PytestFailure, errors int) {
	entries := make([]*pytestSummaryEntry, len(r.reports)) // each report's own
	listed := map[bool]int{}                               // by isError
	var rest []*pytestSummaryEntry
	for i := range r.entries {
		entry := &r.entries[i]
		listed[entry.isError]++
		if at := r.reportFor(entry, entries); at >= 0 {
			entries[at] = entry
		} else {
			rest = append(rest, entry)
		}
	}

	// When the summary has as many as pytest counted, a block it doesn't have
	// is something else that looks like one.
	_, wantFailed, _, wantErrors := parseSummaryCounts(r.counts)
	want := map[bool]int{false: wantFailed, true: wantErrors}
	for i := range r.reports {
		report := &r.reports[i]
		if entries[i] == nil && r.counts != "" && listed[report.isError] >= want[report.isError] {
			continue
		}
		failures = append(failures, report.failure(entries[i]))
		if report.isError {
			errors++
		}
	}
	for i, entry := range rest {
		report := pytestReport{}
		if len(r.lines) == len(rest) { // both are in the order the tests ran
			report.message = r.lines[i].message
			if frame := r.lines[i].frames[0]; frame.in(entry.file) {
				report.frames = r.lines[i].frames
			}
		}
		failures = append(failures, report.failure(entry))
		if entry.isError {
			errors++
		}
	}
	return failures, errors
}

// reportFor returns the index of the report that entry is about, or -1. Of
// several tests with the same name it takes one whose traceback is in entry's
// file, else the first. taken has the reports that already have an entry.
func (r *pytestRun) reportFor(entry *pytestSummaryEntry, taken []*pytestSummaryEntry) int {
	found := -1
	for i := range r.reports {
		if taken[i] != nil || !entry.describes(&r.reports[i]) {
			continue
		}
		for _, frame := range r.reports[i].frames {
			if frame.in(entry.file) {
				return i
			}
		}
		if found < 0 {
			found = i
		}
	}
	return found
}

// counted returns the run's test counts. pytest's own are on the line that
// ends it. A run without that line was cut off, or had -qq: then the per-test
// lines of a verbose run count, or else the failures.
func (r *pytestRun) counted() (passed, failed, skipped, errors int) {
	if r.counts != "" {
		return parseSummaryCounts(r.counts)
	}
	for _, result := range r.results {
		switch result.Status {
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
	if failed+errors == 0 {
		var failures []PytestFailure
		failures, errors = r.failures()
		failed = len(failures) - errors
	}
	return passed, failed, skipped, errors
}
