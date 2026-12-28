package formatters

import (
	"regexp"
	"strings"

	"github.com/rileyhilliard/rr/internal/output"
)

// nodeTAPReader reads failed tests from node's TAP reporter. Each level of
// nesting indents by four spaces, and a result line is followed by a YAML
// block with the error:
//
//	# Subtest: checkout
//	    # Subtest: pays
//	    not ok 1 - pays
//	      ---
//	      failureType: 'testCodeFailure'
//	      error: |-
//	        Expected values to be strictly equal:
//	      ...
type nodeTAPReader struct {
	// names is the chain of open subtests, the current one last.
	names    []string
	failure  *nodeFailure
	failures []output.TestFailure

	// yamlIndent is the indentation of the open failure's YAML keys.
	yamlIndent string
	// block is the key whose indented lines are being read, "" for none.
	block string
}

var (
	tapVersionPattern = regexp.MustCompile(`^TAP version \d+$`)
	tapSubtestPattern = regexp.MustCompile(`^((?: {4})*)# Subtest: (.+)$`)
	// "    not ok 1 - pays # TODO later"
	tapResultPattern    = regexp.MustCompile(`^((?: {4})*)(not )?ok \d+ - (.+)$`)
	tapDirectivePattern = regexp.MustCompile(` # (?:SKIP|TODO)\b.*$`)
	tapYAMLKeyPattern   = regexp.MustCompile(`^(\w+): (.*)$`)
	tapUnescaper        = strings.NewReplacer(`\\`, `\`, `\#`, `#`)
)

// readLine reads one line of the log. It returns false for a line that isn't
// part of a TAP result.
func (r *nodeTAPReader) readLine(line string) bool {
	if tapVersionPattern.MatchString(line) {
		*r = nodeTAPReader{failures: r.failures} // a run starts, after any others in the log
		return true
	}
	if subtest := tapSubtestPattern.FindStringSubmatch(line); subtest != nil {
		depth := min(len(subtest[1])/4, len(r.names))
		r.names = append(r.names[:depth], tapUnescaper.Replace(subtest[2]))
		return true
	}
	if result := tapResultPattern.FindStringSubmatch(line); result != nil {
		r.startResult(result[1], result[2] != "", result[3])
		return true
	}
	if r.failure == nil {
		return false
	}
	return r.readYAML(line)
}

// startResult opens a failure for a result that is one. A failed todo test is
// not: node doesn't fail the run for it.
func (r *nodeTAPReader) startResult(indent string, failed bool, description string) {
	depth := min(len(indent)/4+1, len(r.names))
	r.names = r.names[:depth]
	r.failure = nil
	r.block = ""
	if !failed || tapDirectivePattern.MatchString(description) {
		return
	}
	r.failure = &nodeFailure{name: strings.Join(r.names, " > ")}
	r.yamlIndent = indent + "  "
}

// readYAML reads the YAML block of the open failure.
func (r *nodeTAPReader) readYAML(line string) bool {
	content, indented := strings.CutPrefix(line, r.yamlIndent)
	switch {
	case !indented && strings.TrimSpace(line) != "":
		// Another reporter's output, in the middle of the block.
		return false
	case content == "...":
		if failure, ok := r.failure.testFailure(); ok {
			r.failures = append(r.failures, failure)
		}
		r.failure = nil
	case r.block != "" && (strings.HasPrefix(content, "  ") || strings.TrimSpace(content) == ""):
		r.readBlockLine(strings.TrimPrefix(content, "  "))
	default:
		r.readKey(content)
	}
	return true
}

// readKey reads a "key: value" line, or the start of a multi-line value.
func (r *nodeTAPReader) readKey(content string) {
	r.block = ""
	key := tapYAMLKeyPattern.FindStringSubmatch(content)
	if key == nil {
		return
	}
	switch {
	case key[2] == "|-":
		r.block = key[1]
	case key[1] == "location":
		r.failure.setLocation(unquoteNode(key[2]))
	case key[1] == "error":
		r.failure.message = []string{key[2]}
	}
}

// readBlockLine reads one line of a multi-line value.
func (r *nodeTAPReader) readBlockLine(line string) {
	switch r.block {
	case "error":
		r.failure.message = append(r.failure.message, line)
	case "stack":
		r.failure.addStackLine(line)
	}
}

// passedTAPTest returns the name of the test when line is the result of one that
// passed at the top level.
func passedTAPTest(line string) (name string, ok bool) {
	result := tapResultPattern.FindStringSubmatch(line)
	if result == nil {
		return "", false
	}
	if nested, failed := result[1] != "", result[2] != ""; nested || failed {
		return "", false
	}
	return tapUnescaper.Replace(result[3]), true
}
