package formatters

import (
	"path"
	"regexp"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/pattern"
	"mvdan.cc/sh/v3/syntax"
)

// Node reports a file in which it ran no test as a passing test named after the
// file. Its output doesn't say which passing tests those are, so nodeFiles
// tells them by name: they are paths node looks for, or was told to run.
type nodeFiles struct {
	// given matches the files, directories and globs in the node command.
	given []*regexp.Regexp
	// literal holds the same arguments as they were written.
	literal map[string]bool
}

const nodeFileExtension = `\.[cm]?[jt]sx?`

// nodeDefaultFilePattern matches the files node runs when it's given none, and
// "*.spec.js", which scripts often add.
var nodeDefaultFilePattern = regexp.MustCompile(
	`(?:^|/)(?:(?:[^/]+[._-]test|test-[^/]*|test|[^/]+\.spec)|test/.+)` + nodeFileExtension + `$`)

// nodePatternFlags take a test-name pattern, which can be the next word.
var nodePatternFlags = map[string]bool{"--test-name-pattern": true, "--test-skip-pattern": true}

// readCommand adds the files a command passes to node, directly or through a
// package script ("npm test -- a.js").
func (n *nodeFiles) readCommand(command string) {
	parsed, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil {
		// The default patterns still apply.
		return
	}
	syntax.Walk(parsed, func(node syntax.Node) bool {
		if call, ok := node.(*syntax.CallExpr); ok {
			n.readArgs(call.Args)
		}
		return true
	})
}

// readArgs reads the words after "--test" or "--" in one command.
func (n *nodeFiles) readArgs(words []*syntax.Word) {
	noVariables := &expand.Config{Env: expand.ListEnviron()}
	started, previous := false, ""
	for _, word := range words {
		arg, err := expand.Literal(noVariables, word)
		if err != nil {
			previous = ""
			continue
		}
		isValue := nodePatternFlags[previous]
		previous = arg
		switch {
		case arg == "--test" || arg == "--":
			started = true
		case started && !isValue && arg != "" && !strings.HasPrefix(arg, "-"):
			n.add(path.Clean(arg))
		}
	}
}

func (n *nodeFiles) add(arg string) {
	if n.literal == nil {
		n.literal = make(map[string]bool)
	}
	n.literal[arg] = true
	// node also expands the braces in "src/**/*.{test,spec}.js".
	word := &syntax.Word{Parts: []syntax.WordPart{&syntax.Lit{Value: arg}}}
	syntax.SplitBraces(word)
	for choice, err := range expand.BracesSeq(nil, word) {
		if err != nil {
			return
		}
		glob, err := pattern.Regexp(choice.Lit(), pattern.Filenames)
		if err != nil {
			continue
		}
		// Older versions of node print absolute paths, and run every script in
		// a directory they're given.
		given, err := regexp.Compile(`^(?:/.*/)?(?:` + glob + `)(?:/.+` + nodeFileExtension + `)?$`)
		if err == nil {
			n.given = append(n.given, given)
		}
	}
}

// include reports whether a passing test's name is one of the files.
func (n *nodeFiles) include(name string) bool {
	if n.literal[name] {
		return true
	}
	// "loads config.test.js" is a test's title, "test/my cart.test.js" a file.
	if first, _, _ := strings.Cut(name, "/"); strings.ContainsAny(first, " \t") {
		return false
	}
	for _, given := range n.given {
		if given.MatchString(name) {
			return true
		}
	}
	return nodeDefaultFilePattern.MatchString(name)
}

// count returns how many of the names are files.
func (n *nodeFiles) count(names []string) int {
	files := 0
	for _, name := range names {
		if n.include(name) {
			files++
		}
	}
	return files
}
