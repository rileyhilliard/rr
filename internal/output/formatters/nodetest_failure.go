package formatters

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/rileyhilliard/rr/internal/output"
)

// nodeFailure is a failed test being read from either reporter.
type nodeFailure struct {
	name    string
	file    string
	line    int
	message []string
	// errorLine is where the test file itself failed, 0 until it's known.
	errorLine int
	// inStack is set once the stack trace began, which ends the message.
	inStack bool
}

var (
	nodePositionPattern = regexp.MustCompile(`^(.+?):(\d+):\d+$`)
	nodeStackPattern    = regexp.MustCompile(`^\s+at .*(?::\d+:\d+\)?|\(<anonymous>\)|\(index \d+\))(?: \{)?$`)
	// A parent whose only problem is a failed child, which is listed itself.
	nodeSubtestsFailedPattern = regexp.MustCompile(`^\d+ subtests? failed$`)
)

// setLocation takes the "file:line:column" where the test is declared.
func (n *nodeFailure) setLocation(position string) {
	if parts := nodePositionPattern.FindStringSubmatch(position); parts != nil {
		n.file = parts[1]
		n.line, _ = strconv.Atoi(parts[2])
	}
}

// addSpecLine adds a line of the printed error, whose message ends where the
// stack trace begins.
func (n *nodeFailure) addSpecLine(line string) {
	if nodeStackPattern.MatchString(line) {
		n.inStack = true
		n.addStackLine(line)
		return
	}
	if !n.inStack {
		n.message = append(n.message, line)
	}
}

// addStackLine looks for the failing line of the test file in a stack trace.
func (n *nodeFailure) addStackLine(line string) {
	if n.errorLine == 0 {
		n.errorLine = lineInFile(line, n.file)
	}
}

// testFailure returns the finished failure. ok is false for a parent that
// failed only because of its children.
func (n *nodeFailure) testFailure() (failure output.TestFailure, ok bool) {
	message := unquoteNode(joinMessage(n.message))
	if nodeSubtestsFailedPattern.MatchString(message) {
		return output.TestFailure{}, false
	}
	line := n.errorLine
	if line == 0 {
		line = n.line
	}
	return output.TestFailure{TestName: n.name, File: n.file, Line: line, Message: message}, true
}

// unquoteNode removes the quotes node puts around an error that is a plain
// string, such as 'test timed out after 50ms'.
func unquoteNode(message string) string {
	last := len(message) - 1
	if last < 1 || message[0] != message[last] || !strings.ContainsRune("'\"`", rune(message[0])) {
		return message
	}
	return message[1:last]
}
