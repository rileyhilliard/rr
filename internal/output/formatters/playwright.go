package formatters

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/rileyhilliard/rr/internal/output"
)

// playwrightTest is a test as Playwright's reporters name it: an optional
// project, the location of its declaration, and its describe path and title.
type playwrightTest struct {
	project string
	file    string
	line    int
	path    string
}

// playwrightFailure is one numbered block of Playwright's failure listing.
type playwrightFailure struct {
	// heading is the block's number and title. A second reporter in the same
	// log repeats it, while --repeat-each gives each repeat its own number.
	heading string
	title   string
	test    playwrightTest
	message []string
	// errorLine is where the test file itself failed, 0 until it's known.
	errorLine int
	// messageDone is set once the errors of the first attempt have passed.
	// What follows is attachments and the same errors again for each retry.
	messageDone bool
}

// PlaywrightFormatter parses the output of `playwright test` with the list,
// line or dot reporter.
type PlaywrightFormatter struct {
	earlier runResults

	// started is set by the header that opens a run.
	started  bool
	failures []playwrightFailure
	block    *playwrightFailure

	// counts holds the closing summary, keyed by its words ("did not run").
	// Nil until the summary is seen.
	counts map[string]int
	// listed holds the titles the summary lists under each of those words.
	listed      map[string][]string
	listing     string
	outerErrors int

	// loadErrors are files that failed before any test started.
	loadErrors   []output.TestFailure
	loadMessage  []string
	noTestsFound bool
}

// NewPlaywrightFormatter creates a Playwright output formatter.
func NewPlaywrightFormatter() *PlaywrightFormatter {
	return &PlaywrightFormatter{listed: make(map[string][]string)}
}

var (
	playwrightCommandPattern = regexp.MustCompile(`\bplaywright\s+test\b`)
	// The run header, a test's location line, the end of the summary, or the
	// message of a run that found nothing. Each is enough to know the runner.
	playwrightSignaturePattern = regexp.MustCompile(`(?m)^(?:` +
		`Running \d+ tests? using \d+ workers?\b` +
		`|\s{2,}(?:\d+\) )?(?:\[[^\]]+\] › )?\S+:\d+:\d+ › \S` +
		`|  \d+ passed \([\d.]+(?:ms|s|m|h)\)$` +
		`|Error: No tests found\.?$)`)

	// "Running 16 tests using 6 workers, shard 2 of 3"
	playwrightRunPattern = regexp.MustCompile(`^Running \d+ tests? using \d+ workers?\b`)
	// "  1) [chromium] › tests/cart.spec.ts:9:5 › checkout › pays ─────"
	playwrightBlockPattern = regexp.MustCompile(`^\s{2,3}(\d+\) (.+?))(?: ─+)?$`)
	playwrightTitlePattern = regexp.MustCompile(`^(?:\[([^\]]+)\] › )?(.+?):(\d+):\d+ › (.+)$`)
	// "  2 flaky" and "  2 passed (1.3s)"
	playwrightCountPattern  = regexp.MustCompile(`^  (\d+) (passed|failed|flaky|skipped|interrupted|did not run)(?: \(.+\))?$`)
	playwrightListedPattern = regexp.MustCompile(`^    (\S.*?)(?: ─+)?$`)
	// "  1 error was not a part of any test, see above for details"
	playwrightOuterErrorPattern = regexp.MustCompile(`^  (\d+) errors? (?:was|were) not a part of any test`)

	// The first line after the errors of an attempt.
	playwrightAfterErrorsPattern = regexp.MustCompile(`^\s{4}(?:attachment #\d+:|Error Context:|Retry #\d+ ─)`)
	playwrightCodeFramePattern   = regexp.MustCompile(`^\s*(?:>?\s*\d+ \||\|\s*\^)`)
	playwrightStackPattern       = regexp.MustCompile(`^\s+at \S`)

	playwrightNoTestsPattern   = regexp.MustCompile(`^Error: No tests found\.?$`)
	playwrightLoadErrorPattern = regexp.MustCompile(`^[\w$.]*Error: `)
	// "   at tests/cart.spec.ts:1", which follows the message of a load error.
	playwrightLoadLocationPattern = regexp.MustCompile(`^   at (\S.*):(\d+)$`)
)

// Name returns "playwright".
func (f *PlaywrightFormatter) Name() string {
	return "playwright"
}

// NamedIn reports whether command runs `playwright test`.
func (f *PlaywrightFormatter) NamedIn(command string) bool {
	return playwrightCommandPattern.MatchString(command)
}

// Signature matches lines only Playwright's reporters print.
func (f *PlaywrightFormatter) Signature() *regexp.Regexp {
	return playwrightSignaturePattern
}

// ProcessLine reads one line of output and returns it unchanged.
func (f *PlaywrightFormatter) ProcessLine(line string) string {
	switch {
	case playwrightRunPattern.MatchString(line):
		if f.finished() {
			earlier := resultsOf(f)
			f.Reset()
			f.earlier = earlier
		}
		f.started = true
	case (!f.started || f.finished()) && f.readLoadError(line):
	case f.readFailureBlock(line):
	default:
		f.readSummary(line)
	}
	return line
}

// finished reports whether the current run has ended.
func (f *PlaywrightFormatter) finished() bool {
	return f.counts != nil || f.noTestsFound
}

// readLoadError reads the output of a run that stopped before its first test.
func (f *PlaywrightFormatter) readLoadError(line string) bool {
	if playwrightNoTestsPattern.MatchString(line) {
		f.noTestsFound = true
		f.loadMessage = nil
		return true
	}
	if playwrightLoadErrorPattern.MatchString(line) {
		f.loadMessage = []string{line}
		return true
	}
	if f.loadMessage == nil {
		return false
	}
	location := playwrightLoadLocationPattern.FindStringSubmatch(line)
	if location == nil {
		f.loadMessage = append(f.loadMessage, line)
		return true
	}
	lineNumber, _ := strconv.Atoi(location[2])
	f.loadErrors = append(f.loadErrors, output.TestFailure{
		TestName: location[1],
		File:     location[1],
		Line:     lineNumber,
		Message:  joinMessage(f.loadMessage),
		// A spec file that didn't load is only in the stack trace.
		TestFileUnknown: true,
	})
	f.loadMessage = nil
	return true
}

// readFailureBlock reads the numbered failure blocks. It returns false for a
// line that isn't part of one.
func (f *PlaywrightFormatter) readFailureBlock(line string) bool {
	if heading := playwrightBlockPattern.FindStringSubmatch(line); heading != nil {
		if test, ok := parsePlaywrightTitle(heading[2]); ok {
			f.finishBlock()
			f.block = &playwrightFailure{heading: heading[1], title: heading[2], test: test}
			return true
		}
	}
	if f.block == nil {
		return false
	}
	if line != "" && !strings.HasPrefix(line, "    ") {
		f.finishBlock()
		return false
	}
	f.block.addLine(line)
	return true
}

// addLine adds a line of the block to its message, or takes the location from
// it. Code frames and stack traces stay out of the message.
func (b *playwrightFailure) addLine(line string) {
	switch {
	case b.messageDone:
	case playwrightAfterErrorsPattern.MatchString(line):
		b.messageDone = true
	case playwrightStackPattern.MatchString(line):
		if b.errorLine == 0 {
			b.errorLine = lineInFile(line, b.test.file)
		}
	case playwrightCodeFramePattern.MatchString(line):
	default:
		b.message = append(b.message, strings.TrimPrefix(line, "    "))
	}
}

// finishBlock records the block being read, if any, once per heading.
func (f *PlaywrightFormatter) finishBlock() {
	if f.block == nil {
		return
	}
	finished := *f.block
	f.block = nil
	for i := range f.failures {
		if f.failures[i].heading == finished.heading {
			return
		}
	}
	f.failures = append(f.failures, finished)
}

// readSummary reads the counts that close a run and the tests listed under
// them. Failures come first there, so when the start of the log is missing
// (`| tail -3`) they may be too, and the counts are left out.
func (f *PlaywrightFormatter) readSummary(line string) {
	if count := playwrightCountPattern.FindStringSubmatch(line); count != nil && f.started {
		if f.counts == nil {
			f.counts = make(map[string]int)
		}
		f.counts[count[2]], _ = strconv.Atoi(count[1])
		f.listing = count[2]
		return
	}
	if outer := playwrightOuterErrorPattern.FindStringSubmatch(line); outer != nil {
		f.outerErrors, _ = strconv.Atoi(outer[1])
		return
	}
	if f.listing == "" {
		return
	}
	listed := playwrightListedPattern.FindStringSubmatch(line)
	if listed == nil {
		f.listing = ""
		return
	}
	f.listed[f.listing] = append(f.listed[f.listing], listed[1])
}

// Summary describes the finished run in one line.
func (f *PlaywrightFormatter) Summary(exitCode int) string {
	return describeRun(f, exitCode)
}

// GetTestFailures implements output.TestSummaryProvider.
//
// Playwright prints a block for flaky and interrupted tests too, so the
// summary's lists decide which blocks are failures. In a log that was cut
// short before the summary, every block counts as one.
func (f *PlaywrightFormatter) GetTestFailures() []output.TestFailure {
	f.finishBlock()
	failures := append([]output.TestFailure{}, f.earlier.failures...)
	failures = append(failures, f.loadErrors...)
	for i := range f.failures {
		block := &f.failures[i]
		title := matchListedTitle(f.listed["failed"], block.title)
		if title == "" {
			if matchListedTitle(f.listed["flaky"], block.title) != "" ||
				matchListedTitle(f.listed["interrupted"], block.title) != "" {
				continue
			}
			title = block.title
		}
		// The block's title parsed when it was read, and the listed one is its prefix.
		test, _ := parsePlaywrightTitle(title)
		line := block.errorLine
		if line == 0 {
			line = test.line
		}
		failures = append(failures, output.TestFailure{
			TestName: test.name(),
			File:     test.file,
			Line:     line,
			Message:  joinMessage(block.message),
		})
	}
	return failures
}

// GetTestCounts implements output.TestSummaryProvider. A flaky test passed on
// a retry, so it counts as passed. Tests that never ran or were interrupted
// count as skipped: they neither passed nor failed.
func (f *PlaywrightFormatter) GetTestCounts() (passed, failed, skipped, errors int) {
	return f.earlier.passed + f.counts["passed"] + f.counts["flaky"],
		f.earlier.failed + f.counts["failed"],
		f.earlier.skipped + f.counts["skipped"] + f.counts["did not run"] + f.counts["interrupted"],
		f.earlier.errors + f.outerErrors + len(f.loadErrors)
}

// RanNothing implements output.NoTestsReporter. Playwright also says "No tests
// found" when the only matching file failed to load. The counts then have an
// error, which takes precedence.
func (f *PlaywrightFormatter) RanNothing() bool {
	passed, failed, _, _ := f.GetTestCounts()
	return f.noTestsFound && passed+failed == 0
}

// Reset clears all accumulated state.
func (f *PlaywrightFormatter) Reset() {
	*f = *NewPlaywrightFormatter()
}

// parsePlaywrightTitle splits "[project] › file:line:col › describe › title".
func parsePlaywrightTitle(title string) (playwrightTest, bool) {
	parts := playwrightTitlePattern.FindStringSubmatch(title)
	if parts == nil {
		return playwrightTest{}, false
	}
	line, err := strconv.Atoi(parts[3])
	if err != nil {
		return playwrightTest{}, false
	}
	return playwrightTest{project: parts[1], file: parts[2], line: line, path: parts[4]}, true
}

// name joins the project, describe path and title: "[chromium] > cart > pays".
func (t *playwrightTest) name() string {
	name := strings.ReplaceAll(t.path, " › ", " > ")
	if t.project == "" {
		return name
	}
	return "[" + t.project + "] > " + name
}

// matchListedTitle returns the title in listed that blockTitle belongs to, or
// "". A block's title can go on with the test.step that failed.
func matchListedTitle(listed []string, blockTitle string) string {
	longest := ""
	for _, title := range listed {
		if (title == blockTitle || strings.HasPrefix(blockTitle, title+" › ")) && len(title) > len(longest) {
			longest = title
		}
	}
	return longest
}
