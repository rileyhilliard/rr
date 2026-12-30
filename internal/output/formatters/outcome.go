package formatters

import (
	"bytes"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/rileyhilliard/rr/internal/output"
	"github.com/rileyhilliard/rr/internal/util"
)

// Outcome is what a finished run's output says about its tests. It's parsed
// once from the run log and rendered twice: into result details for
// structured output and into the failure block for --pretty.
type Outcome struct {
	// Summary holds aggregate counts. Nil when no test framework was
	// recognized or the output had no parseable results.
	Summary *TestSummary
	// Failures lists failed tests with their full messages. Renderers
	// truncate as they see fit.
	Failures []output.TestFailure
	// NoTests is set when the runner explicitly reported running no tests.
	NoTests bool
	// PipedExitCode is set on a run with no tests or with failed ones whose
	// command pipes its output (see util.PipeHidesExitCode), so a runner that
	// failed upstream can still exit 0.
	PipedExitCode bool
}

// HidesFailure reports whether tests failed although the command exited with
// exitCode 0, because the runner's own exit code was lost in a pipe.
func (o Outcome) HidesFailure(exitCode int) bool {
	return exitCode == 0 && o.PipedExitCode && o.Summary != nil && o.Summary.Failed+o.Summary.Errors > 0
}

// TotalSummary adds up the test counts of several runs. ok is false when none
// of them had any. NoTests is set only when no run ran a test.
func TotalSummary(outcomes []Outcome) (total TestSummary, ok bool) {
	total.NoTests = true
	for i := range outcomes {
		s := outcomes[i].Summary
		if s == nil {
			continue
		}
		ok = true
		total.Passed += s.Passed
		total.Failed += s.Failed
		total.Skipped += s.Skipped
		total.Errors += s.Errors
		total.NoTests = total.NoTests && s.NoTests
		total.Incomplete = total.Incomplete || s.Incomplete
	}
	if !ok {
		return TestSummary{}, false
	}
	return total, true
}

// ansiEscapePattern matches ANSI CSI escape sequences (colors, cursor moves):
// ESC [, parameter bytes (0x30-0x3F, which includes the ":" in
// "38:2::255:0:0"), intermediate bytes (0x20-0x2F), a final byte (0x40-0x7E).
var ansiEscapePattern = regexp.MustCompile(`\x1b\[[\x30-\x3f]*[\x20-\x2f]*[\x40-\x7e]`)

// StripANSI removes ANSI escape sequences (colors, cursor moves) from output.
func StripANSI(b []byte) []byte {
	return ansiEscapePattern.ReplaceAll(b, nil)
}

// framePositionPattern matches the position that ends a stack trace line:
// ":10:18", ":10:18)" or ":10".
var framePositionPattern = regexp.MustCompile(`:(\d+)(?::\d+)?\)?$`)

// lineInFile returns the line number a stack trace line points to when it
// points into file, and 0 otherwise. Runners name a test file relative to the
// project, while stack traces have absolute paths.
func lineInFile(frame, file string) int {
	position := framePositionPattern.FindStringSubmatchIndex(frame)
	if position == nil || file == "" {
		return 0
	}
	before, ok := strings.CutSuffix(frame[:position[0]], file)
	if !ok || (before != "" && !strings.ContainsAny(before[len(before)-1:], "/( ")) {
		return 0
	}
	line, err := strconv.Atoi(frame[position[2]:position[3]])
	if err != nil {
		return 0
	}
	return line
}

// joinMessage joins the lines of a failure message, with no blank lines around
// it and at most one in a row inside, where a code frame was left out.
func joinMessage(lines []string) string {
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimRight(line, " \t")
		if line == "" && (len(kept) == 0 || kept[len(kept)-1] == "") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

// describeRun is the one-line summary of a finished test run.
func describeRun(provider output.TestSummaryProvider, exitCode int) string {
	passed, failed, skipped, errs := provider.GetTestCounts()
	if passed+failed+skipped+errs == 0 {
		if exitCode == 0 {
			return ""
		}
		return fmt.Sprintf("Tests failed with exit code %d", exitCode)
	}
	return fmt.Sprintf("%d passed, %d failed, %d skipped, %d errors", passed, failed, skipped, errs)
}

// ParseRunOutcome reads the tests run by a command and its scripts.
// It returns a zero Outcome when no framework matches.
// projectDir is the local copy of the project, or "" when there is none.
func ParseRunOutcome(command, projectDir string, log []byte) Outcome {
	var o Outcome
	// Runners color their output when the remote gives them a TTY; the
	// patterns match plain text.
	log = StripANSI(log)
	// A PTY (rr run --tty) ends lines with \r\n. Lines are split on \n, so
	// without this every line keeps a \r, which patterns anchored on $ miss
	// and failure names and messages carry.
	log = bytes.ReplaceAll(log, []byte("\r\n"), []byte("\n"))
	lines := strings.Split(string(log), "\n")
	commands := commandsIn(command, lines)
	layout := findRuns(lines, commands)
	runs := layout.runs
	if layout.cleared {
		// A report printed by a test can outscore the suite that ran it.
		log = []byte(strings.Join(lines, "\n"))
	}
	formatter := detectFormatter(command, log)
	if len(runs) < 2 {
		if formatter == nil {
			return o
		}
		o = invocation{formatter, command, lines}.parse(projectDir)
		if o.Summary != nil {
			o.Summary.Incomplete = layout.unsure
		}
	} else {
		primary := ""
		if formatter != nil {
			primary = formatter.Name()
		}
		selected, incomplete := selectRuns(runs, lines, command, primary, commands)
		o = combineRuns(selected, projectDir, incomplete || layout.unsure)
	}
	if s := o.Summary; s != nil {
		o.NoTests = s.NoTests
		o.PipedExitCode = (s.NoTests || s.Failed+s.Errors > 0) && util.PipeHidesExitCode(command)
	}
	return o
}

func (run invocation) parse(projectDir string) Outcome {
	if aware, ok := run.formatter.(commandAwareFormatter); ok {
		aware.ReadCommand(run.command, projectDir)
	}
	for _, line := range run.lines {
		run.formatter.ProcessLine(line)
	}
	provider, ok := run.formatter.(output.TestSummaryProvider)
	if !ok {
		return Outcome{}
	}
	results := resultsOf(provider)
	o := Outcome{Failures: results.failures}
	if summary, ok := results.summarize(run.formatter, run.command); ok {
		o.Summary = &summary
	}
	return o
}

func combineRuns(runs []invocation, projectDir string, incomplete bool) Outcome {
	var combined Outcome
	outcomes := make([]Outcome, 0, len(runs))
	for _, run := range runs {
		o := run.parse(projectDir)
		if o.Summary == nil && !hasIntentionalZeroFlag(run.command) {
			incomplete = true
		}
		outcomes = append(outcomes, o)
		combined.Failures = append(combined.Failures, o.Failures...)
	}
	if total, ok := TotalSummary(outcomes); ok {
		total.Incomplete = total.Incomplete || incomplete
		combined.Summary = &total
	}
	return combined
}
