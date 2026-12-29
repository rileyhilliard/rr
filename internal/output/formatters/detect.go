package formatters

import (
	"regexp"
	"slices"
	"strings"

	"github.com/rileyhilliard/rr/internal/output"
)

// Detector interface for formatters that can detect their format.
type Detector interface {
	Detect(command string, output []byte) int
}

// TestSummary holds aggregate test counts extracted from raw output.
type TestSummary struct {
	Passed  int `json:"passed"`
	Failed  int `json:"failed"`
	Skipped int `json:"skipped"`
	Errors  int `json:"errors"`
	// NoTests is set when the runner explicitly reported running no tests.
	// Distinguishes "ran nothing" from "nothing failed" - without it, a
	// broken path filter looks identical to a clean suite.
	NoTests bool `json:"no_tests,omitempty"`
	// Incomplete means another run may be missing from the counts.
	Incomplete bool `json:"incomplete,omitempty"`
}

// intentionalZeroFlags are runner flags whose whole purpose is to produce zero
// executed tests. A run using one of these collected nothing by design, so
// reporting it as "ran no tests" would be noise. --passWithNoTests isn't one:
// it only tolerates a run without tests, and a filter that matched nothing is
// still worth reporting (rr reports it without changing the exit code).
var intentionalZeroFlags = []string{
	"--collect-only",
	"--co",
	"--fixtures",
	"--markers",
	"--listtests",
}

// hasIntentionalZeroFlag reports whether the command opted into a zero-test run.
func hasIntentionalZeroFlag(command string) bool {
	return hasAnyFlag(command, intentionalZeroFlags)
}

// nameFilterFlags select tests inside a file. A run using one where every test
// was skipped ran nothing the user asked for: the filter matched nothing.
var nameFilterFlags = []string{"-t", "--testnamepattern", "--test-name-pattern", "--test-skip-pattern", "--test-only"}

// commandAwareFormatter is a formatter whose counts depend on the command.
type commandAwareFormatter interface {
	// ReadCommand is called before the first line.
	ReadCommand(command, projectDir string)
	// Filtered reports whether the run selected tests inside files, also when
	// only the log shows it.
	Filtered() bool
}

// hasNameFilterFlag reports whether command selects tests inside a file.
func hasNameFilterFlag(command string) bool {
	return hasAnyFlag(command, nameFilterFlags)
}

// hasAnyFlag reports whether command has one of flags, which are lowercase, in
// any case, quoted or not, and written as "--flag" or "--flag=value".
//
// Matches whole tokens, not substrings: "--co" is a prefix of "--cov",
// "--color", "--config", and "--continue-on-collection-errors", so a substring
// check would silently disable no-tests detection for `pytest --cov=app -k typo`
// and most other real CI commands.
func hasAnyFlag(command string, flags []string) bool {
	for _, field := range strings.Fields(strings.ToLower(command)) {
		name, _, _ := strings.Cut(strings.Trim(field, `'"`), "=")
		if slices.Contains(flags, name) {
			return true
		}
	}
	return false
}

// summarize reads aggregate counts from a formatter that has already
// processed the output. ok is false when the output contained no
// recognizable test results.
func (r runResults) summarize(formatter output.Formatter, command string) (TestSummary, bool) {
	passed, failed, skipped, errs := r.passed, r.failed, r.skipped, r.errors
	filtered := hasNameFilterFlag(command)
	if aware, ok := formatter.(commandAwareFormatter); ok {
		filtered = aware.Filtered()
	}
	if passed+failed+errs == 0 && skipped > 0 {
		// Everything skipped. With a test-name filter (vitest/jest -t) that
		// means the filter matched nothing; without one it's a suite that
		// skips on purpose (describe.skip, skipIf(!process.env.DB_URL)).
		reporter, ok := formatter.(output.NoTestsReporter)
		noTests := ok && reporter.RanNothing() && filtered && !hasIntentionalZeroFlag(command)
		return TestSummary{Skipped: skipped, NoTests: noTests}, true
	}
	if passed+failed+skipped+errs == 0 {
		// All-zero counts are only meaningful when the runner explicitly said
		// it ran nothing. Otherwise this is unparseable output (or a non-test
		// command that merely mentions a framework), not a zero-test run.
		reporter, ok := formatter.(output.NoTestsReporter)
		if ok && reporter.RanNothing() && !hasIntentionalZeroFlag(command) {
			return TestSummary{NoTests: true}, true
		}
		return TestSummary{}, false
	}
	return TestSummary{Passed: passed, Failed: failed, Skipped: skipped, Errors: errs}, true
}

// detectorFormatter is a formatter that also implements detection.
type detectorFormatter interface {
	output.Formatter
	Detector
}

// signedFormatter is a formatter for a runner whose output has lines no other
// runner prints. It's recognized by where those lines are in the log, not by a
// confidence score.
type signedFormatter interface {
	output.Formatter
	// NamedIn reports whether the command runs this runner by name.
	NamedIn(command string) bool
	// Signature matches the lines only this runner prints.
	Signature() *regexp.Regexp
}

// scoredSignaturePattern matches the lines that show a pytest, go test, Jest or
// Vitest run in a log, their closing summaries above all.
var scoredSignaturePattern = regexp.MustCompile(`(?m)^(?:` +
	`\s*Test Files\s{2,}.*\(\d+\)\s*$` +
	`|\s*(?:PASS|FAIL)\s+\S` +
	`|(?:Test Suites|Tests):\s.*\d+ total` +
	`|=== RUN\s|\s*--- (?:PASS|FAIL|SKIP): ` +
	`|ok\s+\S+\s+(?:[\d.]+s|\(cached\))` +
	`|=+ test session starts =+$` +
	`|(?:=+ )?(?:\d+ \w+(?:, \d+ \w+)*|no tests ran) in [\d.]+s)`)

// detectFormatter returns the formatter for the framework that ran, or nil when
// none is recognized.
//
// A log can show two frameworks: tests that run another runner print its output
// first, and in a chain of commands the last one decides the exit code. Either
// way the framework whose lines come last in the log is the one to report.
func detectFormatter(command string, rawOutput []byte) output.Formatter {
	scored := bestScoredFormatter(command, rawOutput)
	signed, position := lastSignedFormatter(command, rawOutput)
	if signed == nil {
		return scored
	}
	if scored == nil || position > lastMatch(scoredSignaturePattern, rawOutput) {
		return signed
	}
	return scored
}

// lastSignedFormatter returns the signed formatter whose lines come last in the
// log, and their position. Without any such lines it returns the one the
// command names, with position -1, or nil.
func lastSignedFormatter(command string, rawOutput []byte) (last output.Formatter, position int) {
	position = -1
	for _, f := range []signedFormatter{
		NewPlaywrightFormatter(),
		NewNodeTestFormatter(),
		NewBunTestFormatter(),
	} {
		found := lastMatch(f.Signature(), rawOutput)
		if found > position || (last == nil && f.NamedIn(command)) {
			last, position = f, found
		}
	}
	return last, position
}

// lastMatch returns where the last match of pattern starts, or -1.
func lastMatch(pattern *regexp.Regexp, text []byte) int {
	matches := pattern.FindAllIndex(text, -1)
	if len(matches) == 0 {
		return -1
	}
	return matches[len(matches)-1][0]
}

// bestScoredFormatter returns the formatter most confident that it recognizes
// the command or its output, or nil if none is confident enough.
func bestScoredFormatter(command string, rawOutput []byte) output.Formatter {
	// Create each formatter once and use it for both detection and processing.
	// This avoids the overhead of creating formatters twice.
	formatters := []detectorFormatter{
		NewPytestFormatter(),
		NewGoTestFormatter(),
		NewJestFormatter(),
	}

	var bestFormatter output.Formatter
	bestScore := 0

	for _, f := range formatters {
		score := f.Detect(command, rawOutput)
		if score > bestScore {
			bestScore = score
			bestFormatter = f
		}
	}

	// Only return if we have a reasonable confidence
	if bestScore >= 50 {
		return bestFormatter
	}

	return nil
}
