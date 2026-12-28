package formatters

import (
	"regexp"
	"slices"
	"strconv"

	"github.com/rileyhilliard/rr/internal/output"
)

// bunError is the error bun printed most recently. Bun prints a test's error
// before the "(fail)" line that names the test.
type bunError struct {
	message []string
	line    int
	// reading is set while lines still belong to the message.
	reading bool
}

// BunTestFormatter parses the output of `bun test`.
type BunTestFormatter struct {
	earlier runResults
	// uncounted is set once an earlier run failed tests and printed no counts,
	// as with --bail. The log's totals aren't known then.
	uncounted bool

	file      string
	lastError bunError
	// betweenTests is set inside an "Unhandled error between tests" section,
	// which is how bun reports a file that failed to load.
	betweenTests bool
	failures     []output.TestFailure
	// afterFailure is set on the line right after a "(fail)" line, where
	// recent versions of bun say that the test timed out.
	afterFailure bool

	// pending collects counts until the "Ran N tests" line confirms them.
	pending      map[string]int
	counts       map[string]int
	noTestsFound bool
}

// NewBunTestFormatter creates a bun test output formatter.
func NewBunTestFormatter() *BunTestFormatter {
	return &BunTestFormatter{pending: make(map[string]int)}
}

var (
	// `bun test`, with only flags in between. `bun run test` runs a package
	// script instead, often Vitest.
	bunCommandPattern   = regexp.MustCompile(`(?:^|[\s;&|(/'"])bun(?:\s+-\S+)*\s+test(?:$|[\s;&|)'"])`)
	bunSignaturePattern = regexp.MustCompile(`(?m)^(?:bun test v\d|Ran \d+ tests? across \d+ files?\.)`)

	bunRunPattern  = regexp.MustCompile(`^bun test v\d`)
	bunFilePattern = regexp.MustCompile(`^(?:::group::)?(\S.*\.[cm]?[jt]sx?):$`)
	// "(fail) checkout > pays [0.63ms]", or "✗ checkout > pays [0.63ms]" when
	// bun prints colors. The other markers follow the same rule.
	bunFailPattern   = regexp.MustCompile(`^(?:\(fail\)|✗) (.+?)(?: \[[\d.]+m?s\])?$`)
	bunResultPattern = regexp.MustCompile(`^(?:\((?:pass|skip|todo)\)|[✓»✎]) `)
	// "  ^ this test timed out after 50ms."
	bunFailureNotePattern = regexp.MustCompile(`^  \^ (.+)$`)

	bunBetweenTestsPattern = regexp.MustCompile(`^# Unhandled error between tests`)
	bunSectionRulePattern  = regexp.MustCompile(`^-{20,}$`)
	bunCodeFramePattern    = regexp.MustCompile(`^\s*\d+ \| ?`)
	bunCaretPattern        = regexp.MustCompile(`^\s*\^$`)
	bunErrorPattern        = regexp.MustCompile(`^(?:error|[\w$.]*(?:Error|Exception)): `)
	bunStackPattern        = regexp.MustCompile(`^\s+at \S.*:\d+`)

	bunCountPattern = regexp.MustCompile(`^ ?(\d+) (pass|fail|skip|todo)$`)
	bunRanPattern   = regexp.MustCompile(`^Ran \d+ tests? across \d+ files?\.`)
	// No file to run, no file matching the filters, or no test matching -t.
	bunNoTestsPattern = regexp.MustCompile(`^(?:error: 0 test files matching ` +
		`|The following filters did not match any test files` +
		`|error: regex .+ matched 0 tests\.` +
		`|No tests found!)`)
)

// Name returns "buntest".
func (f *BunTestFormatter) Name() string {
	return "buntest"
}

// NamedIn reports whether command runs `bun test`.
func (f *BunTestFormatter) NamedIn(command string) bool {
	return bunCommandPattern.MatchString(command)
}

// Signature matches lines only bun's test runner prints.
func (f *BunTestFormatter) Signature() *regexp.Regexp {
	return bunSignaturePattern
}

// ProcessLine reads one line of output and returns it unchanged.
func (f *BunTestFormatter) ProcessLine(line string) string {
	if f.afterFailure {
		f.afterFailure = false
		f.addFailureNote(line)
	}
	switch {
	case bunRunPattern.MatchString(line):
		if f.counts != nil || len(f.failures) > 0 {
			earlier, uncounted := resultsOf(f), f.uncounted || f.counts == nil
			f.Reset()
			f.earlier, f.uncounted = earlier, uncounted
		}
	case bunNoTestsPattern.MatchString(line):
		f.noTestsFound = true
	case bunRanPattern.MatchString(line):
		f.confirmCounts()
	case f.readResult(line), f.readCount(line):
	default:
		f.readError(line)
	}
	return line
}

// readResult reads the lines that separate one test's output from the next.
func (f *BunTestFormatter) readResult(line string) bool {
	if fail := bunFailPattern.FindStringSubmatch(line); fail != nil {
		f.recordFailure(fail[1])
		f.afterFailure = true
		return true
	}
	if bunResultPattern.MatchString(line) {
		f.lastError = bunError{}
		return true
	}
	if file := bunFilePattern.FindStringSubmatch(line); file != nil {
		f.file = file[1]
		f.betweenTests = false
		f.lastError = bunError{}
		return true
	}
	if bunBetweenTestsPattern.MatchString(line) {
		f.betweenTests = true
		f.lastError = bunError{}
		return true
	}
	if f.betweenTests && bunSectionRulePattern.MatchString(line) {
		if len(f.lastError.message) > 0 {
			f.recordFailure(f.file)
			f.betweenTests = false
		}
		return true
	}
	return false
}

// recordFailure records a failure in the current file with the last error.
func (f *BunTestFormatter) recordFailure(name string) {
	f.failures = append(f.failures, output.TestFailure{
		TestName: name,
		File:     f.file,
		Line:     f.lastError.line,
		Message:  joinMessage(f.lastError.message),
	})
	f.lastError = bunError{}
}

// addFailureNote gives the last failure the note under it as its message,
// unless an error was printed above it.
func (f *BunTestFormatter) addFailureNote(line string) {
	note := bunFailureNotePattern.FindStringSubmatch(line)
	last := &f.failures[len(f.failures)-1]
	if note != nil && last.Message == "" {
		last.Message = note[1]
	}
}

// readError follows the errors printed between results. A later error replaces
// an earlier one, since only the last is sure to belong to the failing test:
// the ones before it may come from the test's own console output.
func (f *BunTestFormatter) readError(line string) {
	switch {
	case bunStackPattern.MatchString(line):
		f.lastError.reading = false
		if f.lastError.line == 0 {
			f.lastError.line = lineInFile(line, f.file)
		}
	case bunCodeFramePattern.MatchString(line):
		f.lastError.reading = false
	case bunCaretPattern.MatchString(line):
		// The caret under a code frame comes right before the error it's for.
		f.lastError = bunError{reading: true}
	case f.lastError.reading:
		f.lastError.message = append(f.lastError.message, line)
	case bunErrorPattern.MatchString(line):
		f.lastError = bunError{message: []string{line}, reading: true}
	}
}

// readCount reads one line of the closing summary, such as " 2 pass".
func (f *BunTestFormatter) readCount(line string) bool {
	count := bunCountPattern.FindStringSubmatch(line)
	if count == nil {
		return false
	}
	f.pending[count[2]], _ = strconv.Atoi(count[1])
	return true
}

// confirmCounts takes the counts printed above the "Ran N tests" line. With
// --bail bun prints that line without any, and in a log that lost its start
// (`| tail -3`) some are missing. "pass" is always there and comes first.
func (f *BunTestFormatter) confirmCounts() {
	if _, complete := f.pending["pass"]; complete {
		f.counts = f.pending
	}
	f.pending = make(map[string]int)
}

// Summary describes the finished run in one line.
func (f *BunTestFormatter) Summary(exitCode int) string {
	return describeRun(f, exitCode)
}

// GetTestFailures implements output.TestSummaryProvider.
func (f *BunTestFormatter) GetTestFailures() []output.TestFailure {
	if len(f.earlier.failures) == 0 {
		return f.failures
	}
	return append(slices.Clone(f.earlier.failures), f.failures...)
}

// GetTestCounts implements output.TestSummaryProvider. There are no separate
// errors: bun already counts a file that failed to load as a failed test, on
// top of the "1 error" line it prints.
func (f *BunTestFormatter) GetTestCounts() (passed, failed, skipped, errors int) {
	if f.uncounted {
		return 0, 0, 0, 0
	}
	return f.earlier.passed + f.counts["pass"],
		f.earlier.failed + f.counts["fail"],
		f.earlier.skipped + f.counts["skip"] + f.counts["todo"],
		0
}

// RanNothing implements output.NoTestsReporter. Older versions of bun report a
// -t filter that matched nothing as every test skipped.
func (f *BunTestFormatter) RanNothing() bool {
	passed, failed, _, _ := f.GetTestCounts()
	return passed+failed == 0 && !f.uncounted && (f.counts != nil || f.noTestsFound)
}

// Reset clears all accumulated state.
func (f *BunTestFormatter) Reset() {
	*f = *NewBunTestFormatter()
}
