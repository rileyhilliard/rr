package formatters

import (
	"regexp"
	"strings"
)

// A run starts at its first recognizable line. The counts close it for
// nesting, but failures can still follow them, right up to the next run.
type logRun struct {
	runner string
	first  int
	closed int // line after the closing counts, or zero if they never came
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
	testOutput
	counts
)

// findRuns pairs a runner's start with its own counts. A test can print
// another runner's entire report between those two lines.
func findRuns(lines []string) ([]logRun, bool) {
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
		if !started || marker == header {
			index = len(runs)
			runs = append(runs, logRun{runner: name, first: i})
			open[name] = index
		}
		if marker == counts {
			runs[index].closed = i + 1
			delete(open, name)
		}
	}
	return outerRuns(runs, lines)
}

// outerRuns leaves out a report enclosed by another suite. Clear its lines
// too, since different runners use some of the same failure and test marks.
func outerRuns(runs []logRun, lines []string) ([]logRun, bool) {
	var outer []logRun
	nested := false
	for _, run := range runs {
		if len(outer) > 0 {
			prev := &outer[len(outer)-1]
			if prev.runner != run.runner && run.closed != 0 && run.closed <= prev.closed {
				clear(lines[run.first:run.closed])
				nested = true
				continue
			}
			if sameReport(*prev, run, lines) {
				prev.closed = run.closed
				continue
			}
		}
		outer = append(outer, run)
	}
	return outer, nested
}

// Go reports each package, Playwright prints several count lines, and
// pytest recognizes its own repeated and captured summaries.
func sameReport(prev, run logRun, lines []string) bool {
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
			// In the spec reporter, results can follow the totals.
			return true
		}
		// One node invocation can print both the spec and TAP reports.
		return prev.closed > 0 && run.closed > 0 && lines[prev.closed-1][0] != lines[run.closed-1][0]
	case jestRunner:
		return repeatedSummary(prev, run, lines)
	}
	return false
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
	nodeStartLine   = regexp.MustCompile(`^(?:TAP version \d+|# Subtest: |[ℹ#] tests \d+|▶ |[✔﹣] .+ \([\d.]+ms\))`)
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
	case nodeDurationPattern.MatchString(line):
		return nodeRunner, counts
	case pytestStartLine.MatchString(line):
		return pytestRunner, header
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
	case vitestFileSummaryPattern.MatchString(line), jestSuiteSummaryPattern.MatchString(line),
		jestSuitePassPattern.MatchString(line), jestFailureHeaderPattern.MatchString(line):
		return jestRunner, testOutput
	case jestSuiteFailPattern.MatchString(line) && !strings.Contains(line, " > ") && !strings.Contains(line, " [ "):
		// Vitest's "FAIL file > test" can follow its closing counts.
		return jestRunner, testOutput
	}
	return "", testOutput
}
