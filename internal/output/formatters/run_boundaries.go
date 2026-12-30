package formatters

import (
	"regexp"
	"slices"
	"strings"
)

// A run starts at its first recognizable line. The counts close it for
// nesting, but failures can still follow them, right up to the next run.
type logRun struct {
	runner string
	first  int
	closed int   // line after the closing counts, or zero if they never came
	marks  []int // lines that show or hint at the runner
	sure   bool
	proof  int // when sure, the first line that only this runner prints
}

// sureBefore reports whether the run had certainly started by line.
func (r logRun) sureBefore(line int) bool {
	return r.sure && r.proof < line
}

const (
	jestRunner       = "jest"
	goRunner         = "gotest"
	pytestRunner     = "pytest"
	bunRunner        = "buntest"
	nodeRunner       = "nodetest"
	playwrightRunner = "playwright"
)

type runMarker int

const (
	header runMarker = iota
	rerun
	hint // other programs print such lines too
	testOutput
	counts
)

// logLayout is what findRuns made of a log.
type logLayout struct {
	runs    []logRun
	cleared bool // a run printed inside another one was taken out of the lines
	unsure  bool // the enclosing run may have started after the one taken out
}

// findRuns pairs a runner's start with its own counts. A test can print
// another runner's entire report between those two lines.
func findRuns(lines []string, commands runnerCommands) logLayout {
	var runs []logRun
	open := make(map[string]int)
	for i, line := range lines {
		name, marker := markRun(line)
		if name == "" {
			continue
		}
		index, started := open[name]
		last := len(runs) - 1
		if marker == rerun && last >= 0 && runs[last].runner == name {
			// Watch mode belongs to the same command and uses its filters.
			runs[last].closed = 0
			open[name] = last
			continue
		}
		if started && jestTestSummaryPattern.MatchString(line) && vitestRunHeaderPattern.MatchString(lines[runs[index].first]) {
			continue // a test printed it: Vitest's own summary looks different
		}
		if !started || marker == header {
			index = len(runs)
			runs = append(runs, logRun{runner: name, first: i})
			open[name] = index
		}
		run := &runs[index]
		run.marks = append(run.marks, i)
		if marker != hint && !run.sure {
			run.sure, run.proof = true, i
		}
		if marker == counts {
			run.closed = i + 1
			delete(open, name)
		}
	}
	return outerRuns(settleHints(runs, commands), lines, commands)
}

// settleHints drops runs that nothing but hints speak for, unless the command
// names a run of that runner that isn't there yet. A hint can also come before
// another run that the command names, as when a build prints
// "✔ Built client (300ms)" like node does. Then the hinted run starts after it.
func settleHints(runs []logRun, commands runnerCommands) []logRun {
	missing := make(map[string]int)
	for runner, calls := range commands {
		missing[runner] = len(calls)
	}
	for _, run := range runs {
		if run.sure {
			missing[run.runner]--
		}
	}
	runs = slices.DeleteFunc(runs, func(run logRun) bool {
		return !run.sure && missing[run.runner] <= 0
	})
	seen := make(map[string]int)
	for i, inner := range runs {
		if inner.closed == 0 || seen[inner.runner] >= len(commands[inner.runner]) {
			continue
		}
		seen[inner.runner]++
		for j := range runs[:i] {
			outer := &runs[j]
			if outer.runner != inner.runner && outer.first < inner.first &&
				inner.closed <= outer.closed && !outer.sureBefore(inner.first) {
				next, _ := slices.BinarySearch(outer.marks, inner.closed)
				outer.first = outer.marks[next]
			}
		}
	}
	slices.SortFunc(runs, func(a, b logRun) int { return a.first - b.first })
	return runs
}

// outerRuns leaves out a report enclosed by another suite. Clear its lines
// too, since different runners use some of the same failure and test marks.
func outerRuns(runs []logRun, lines []string, commands runnerCommands) logLayout {
	var layout logLayout
	seen := make(map[string]int)
	for _, run := range runs {
		if len(layout.runs) > 0 {
			prev := &layout.runs[len(layout.runs)-1]
			if prev.runner != run.runner && run.closed != 0 && run.closed <= prev.closed {
				clear(lines[run.first:run.closed])
				layout.cleared = true
				if !prev.sureBefore(run.first) && len(commands[prev.runner]) == 0 {
					layout.unsure = true
				}
				continue
			}
			if sameReport(*prev, run, lines, len(commands[run.runner]) > seen[run.runner]) {
				prev.closed = run.closed
				prev.marks = append(prev.marks, run.marks...)
				continue
			}
		}
		seen[run.runner]++
		layout.runs = append(layout.runs, run)
	}
	return layout
}

// Go reports each package, Playwright prints several count lines, and
// pytest recognizes its own repeated and captured summaries. more says that
// the command names another run of the runner, which this can be.
func sameReport(prev, run logRun, lines []string, more bool) bool {
	if prev.runner != run.runner {
		return false
	}
	first := lines[run.first]
	switch run.runner {
	case goRunner:
		return true
	case playwrightRunner:
		return playwrightCountPattern.MatchString(first)
	case pytestRunner:
		return prev.closed == 0 || !pytestStartLine.MatchString(first)
	case nodeRunner:
		if run.closed == 0 && nodeResultPattern.MatchString(first) {
			// In the spec reporter, results can follow the totals. A build
			// prints "✔ Built client (300ms)", so one line isn't another run.
			return !more || len(run.marks) == 1
		}
		// One node invocation can print both the spec and TAP reports.
		return prev.closed > 0 && run.closed > 0 && lines[prev.closed-1][0] != lines[run.closed-1][0]
	case jestRunner:
		return lateHeader(prev, run, lines) || repeatedSummary(prev, run, lines)
	}
	return false
}

// Vitest says on stderr that it found no test files, which can come before the
// header it printed on stdout.
func lateHeader(prev, run logRun, lines []string) bool {
	return len(prev.marks) == 1 && strings.HasPrefix(lines[prev.first], "No test files found") &&
		len(run.marks) == 1 && vitestRunHeaderPattern.MatchString(lines[run.first])
}

// A second copy of the same summary, without any new test output, is
// common when two reporters write to the same log.
func repeatedSummary(prev, run logRun, lines []string) bool {
	if prev.closed == 0 || run.closed == 0 || lines[prev.closed-1] != lines[run.closed-1] {
		return false
	}
	for _, line := range lines[prev.closed:run.first] {
		if jestTestPassPattern.MatchString(line) || jestTestFailPattern.MatchString(line) {
			return false
		}
	}
	first := lines[run.first]
	if jestTestSummaryPattern.MatchString(first) || vitestTestSummaryPattern.MatchString(first) {
		return true
	}
	return prev.closed >= 2 && first == lines[prev.closed-2] &&
		(jestSuiteSummaryPattern.MatchString(first) || vitestFileSummaryPattern.MatchString(first))
}

var (
	// A TAP "ok 1 - adds" and Jest's "FAIL file" aren't Go packages.
	goPackageLine   = regexp.MustCompile(`^(?:ok|FAIL)\s+\S+\s+(?:[\d.]+s|\(cached\)|\[.+ failed\])`)
	pytestStartLine = regexp.MustCompile(`^=+ test session starts =+$`)
	// Quiet pytest has no header: its dots or the first report section open it.
	pytestQuietLine = regexp.MustCompile(`^(?:[.FEsxX]+ +\[ *\d+%\]|=+ (?:FAILURES|ERRORS|short test summary info) =+)$`)
	nodeStartLine   = regexp.MustCompile(`^(?:TAP version \d+|# Subtest: |[ℹ#] tests \d+)`)
	nodeHintLine    = regexp.MustCompile(`^(?:▶ |[✔﹣] .+ \([\d.]+ms\))`)
	jestTestFile    = regexp.MustCompile(`\.(?:test|spec)\.\w|__tests__/`)
)

// markRun uses the runners' own line patterns. In particular, a suite line
// in Jest and a test in Go can start a report or be part of an open one.
func markRun(line string) (string, runMarker) {
	switch {
	case vitestRunHeaderPattern.MatchString(line):
		if strings.HasPrefix(strings.TrimSpace(line), "RERUN") {
			return jestRunner, rerun
		}
		return jestRunner, header
	case bunRunPattern.MatchString(line):
		return bunRunner, testOutput
	case bunRanPattern.MatchString(line), bunNoTestsPattern.MatchString(line):
		return bunRunner, counts
	case playwrightRunPattern.MatchString(line):
		return playwrightRunner, testOutput
	case playwrightCountPattern.MatchString(line), playwrightNoTestsPattern.MatchString(line):
		return playwrightRunner, counts
	case nodeStartLine.MatchString(line):
		return nodeRunner, testOutput
	case nodeHintLine.MatchString(line):
		return nodeRunner, hint
	case nodeDurationPattern.MatchString(line):
		return nodeRunner, counts
	case pytestStartLine.MatchString(line):
		return pytestRunner, header
	case pytestQuietLine.MatchString(line):
		return pytestRunner, testOutput
	case strings.Contains(line, "::") && pytestResultPattern.MatchString(line):
		return pytestRunner, testOutput
	case isPytestCounts(line), pytestNoTestsRanPattern.MatchString(line):
		return pytestRunner, counts
	case runPattern.MatchString(line):
		return goRunner, testOutput
	case goPackageLine.MatchString(line), pkgNoTestPattern.MatchString(line),
		passPattern.MatchString(line), failPattern.MatchString(line), skipPattern.MatchString(line):
		return goRunner, counts
	default:
		return markJest(line)
	}
}

func markJest(line string) (string, runMarker) {
	switch {
	case vitestTestSummaryPattern.MatchString(line), jestTestSummaryPattern.MatchString(line), jestNoTestsPattern.MatchString(line), jestNoTestsFoundPattern.MatchString(line):
		return jestRunner, counts
	case vitestFileSummaryPattern.MatchString(line), jestSuiteSummaryPattern.MatchString(line):
		return jestRunner, testOutput
	case jestSuiteFailPattern.MatchString(line) && (strings.Contains(line, " > ") || strings.Contains(line, " [ ")):
		return "", testOutput // Vitest's "FAIL file > test" can follow its closing counts.
	case jestSuitePassPattern.MatchString(line), jestSuiteFailPattern.MatchString(line), jestFailureHeaderPattern.MatchString(line):
		if jestTestFile.MatchString(line) {
			return jestRunner, testOutput
		}
		return jestRunner, hint
	}
	return "", testOutput
}
