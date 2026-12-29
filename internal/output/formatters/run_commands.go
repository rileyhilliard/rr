package formatters

import (
	"regexp"
	"strings"

	"github.com/rileyhilliard/rr/internal/output"
	"mvdan.cc/sh/v3/syntax"
)

var runnerPatterns = map[string]*regexp.Regexp{
	jestRunner:       regexp.MustCompile(`(?:^|[\s/('"])(?:jest|vitest)(?:$|[\s)'"])`),
	goRunner:         regexp.MustCompile(`(?:^|[\s/('"])go\s+test(?:$|[\s)'"])`),
	pytestRunner:     regexp.MustCompile(`(?:^|[\s/('"])(?:pytest|py\.test)(?:$|[\s)'"])`),
	nodeRunner:       nodeCommandPattern,
	bunRunner:        bunCommandPattern,
	playwrightRunner: playwrightCommandPattern,
}

// runnerCommands keeps each invocation's flags with the run they apply to.
// A package manager can print the actual commands behind "npm test".
type runnerCommands map[string][]string

func commandsIn(command string, lines []string) runnerCommands {
	commands := make(runnerCommands)
	commands.add(command)
	for _, line := range lines {
		if nodeScriptPattern.MatchString(line) {
			commands.add(line[len("> "):])
		}
	}
	return commands
}

// clearNodeScripts blanks the script lines that node's formatter reads for
// flags. Each run already has its own command, and such a line has the flags
// of every command in the script.
func clearNodeScripts(lines []string) {
	for i, line := range lines {
		if nodeScriptPattern.MatchString(line) && nodeCommandPattern.MatchString(line) {
			lines[i] = ""
		}
	}
}

func (commands runnerCommands) add(command string) {
	parsed, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil {
		// A script echoed only in part can still name a runner.
		commands.addCall(command)
		return
	}
	syntax.Walk(parsed, func(node syntax.Node) bool {
		if call, ok := node.(*syntax.CallExpr); ok {
			commands.addCall(command[call.Pos().Offset():call.End().Offset()])
		}
		return true
	})
}

func (commands runnerCommands) addCall(call string) {
	for runner, pattern := range runnerPatterns {
		if pattern.MatchString(call) {
			commands[runner] = append(commands[runner], call)
		}
	}
}

type invocation struct {
	formatter output.Formatter
	command   string
	lines     []string
}

// selectRuns keeps the usual choice and runners explicitly named in a
// command. Another runner's output alone could come from a test.
func selectRuns(runs []logRun, lines []string, command, primary string, commands runnerCommands) ([]invocation, bool) {
	clearNodeScripts(lines)
	var selected []invocation
	incomplete := false
	for i, run := range runs {
		calls := commands[run.runner]
		if run.runner != primary && len(calls) == 0 {
			incomplete = true
			continue
		}
		call := command
		if len(calls) > 0 {
			call = calls[0]
			if len(calls) > 1 {
				commands[run.runner] = calls[1:]
			}
		}
		start, end := run.first, len(lines)
		if i == 0 {
			start = 0
		}
		if i+1 < len(runs) {
			end = runs[i+1].first
		}
		selected = append(selected, invocation{run.formatter(), call, lines[start:end]})
	}
	return selected, incomplete
}

func (r logRun) formatter() output.Formatter {
	switch r.runner {
	case bunRunner:
		return NewBunTestFormatter()
	case nodeRunner:
		return NewNodeTestFormatter()
	case playwrightRunner:
		return NewPlaywrightFormatter()
	case pytestRunner:
		return NewPytestFormatter()
	case goRunner:
		return NewGoTestFormatter()
	default:
		return NewJestFormatter()
	}
}
