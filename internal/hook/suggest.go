package hook

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rileyhilliard/rr/internal/config"
)

// This file builds the rr command to run instead, and the message about it.

// scriptRunners are the package managers that take '--' between their own
// arguments and the script's.
var scriptRunners = []string{"npm", "yarn", "pnpm", "bun"}

// npmQuietOptions only change what npm itself prints.
var npmQuietOptions = []string{"-s", "--silent", "-q", "--quiet", "--if-present"}

// npmDirOptions make npm run the script of another package.
var npmDirOptions = []string{"-w", "--workspace", "-ws", "--workspaces", "--prefix", "-C"}

// suggestion is the rr command that does what a local command would have.
type suggestion struct {
	task     string
	replaced string // the 'replaces' entry that matched
	args     []word
	shards   int    // how many shards it runs as, 0 for one command
	enterDir string // the project, when the session isn't in it
	notes    []string
	partial  bool // the command line has other commands too
}

// suggest returns the rr command for cmd, or false when cmd should run as it
// is.
func suggest(cmd command, project *Project) (suggestion, bool) {
	dir, root := physical(cmd.dir), physical(project.Root)
	tasks := project.Config.Tasks
	m, ok := findMatch(cmd, dir, root, tasks)
	if !ok || onlyAsks(m.args) || needsThisMachine(m.entry, m.args) {
		return suggestion{}, false
	}
	args, ok := scriptArgs(m.entry, m.args)
	if !ok || leavesProject(args, dir, root) {
		return suggestion{}, false
	}

	task := tasks[m.task]
	s := suggestion{task: m.task, replaced: m.entry.Command}
	switch {
	case config.TakesArgs(m.task, tasks):
		s.args = m.fitArgs(args, &task, dir, root)
		s.notes = placeNotes(args, dir, root, m)
	case len(args) > 0:
		s.notes = []string{"It can't take arguments, so it runs all of its tests."}
	}
	if len(cmd.vars) > 0 {
		s.notes = append(s.notes, fmt.Sprintf("rr doesn't pass on the variables set in front: %s.", strings.Join(cmd.vars, ", ")))
	}
	if len(s.args) == 0 && config.IsShardedTask(&task) {
		s.shards = task.Shards
	}
	return s, true
}

// fitArgs turns the arguments typed in dir into the ones to give the task.
func (m match) fitArgs(args []word, task *config.TaskConfig, dir, root string) []word {
	own, found := commandWithArgs(task.SingleRun())
	if found {
		args = own.dropRepeated(args, m.entry.Words())
	}
	args = rebase(args, dir, m.base, root)
	if found && own.needsSeparator() && slices.ContainsFunc(args, word.isOption) {
		args = append([]word{literalWord("--")}, args...)
	}
	return args
}

// onlyAsks reports whether the arguments make the command print something
// about itself or its tests instead of running them. A lone -v is a version
// flag, but next to other arguments it's 'go test -v' or 'pytest -v'.
func onlyAsks(args []word) bool {
	if len(args) == 1 && args[0].text == "-v" {
		return true
	}
	return slices.ContainsFunc(args, func(w word) bool {
		switch w.text {
		case "-h", "--help", "-V", "--version", "--list", "--listTests":
			return true
		}
		return false
	})
}

// localOptions change files in the project or need the caller's screen or
// keyboard, which a run on a host can't do for them.
var localOptions = []string{
	"--update", "-update", "--updateSnapshot", "--update-snapshots", "--test-update-snapshots", "--snapshot-update",
	"--debug", "--headed", "--watch", "--watchAll", "--pdb", "--clearCache",
}

// localInTheseRunners are local options that mean something else to other
// programs: 'mocha -u tdd' picks an interface, 'python -u' stops buffering. A
// package manager's script is taken for one of these runners.
var (
	localInTheseRunners = []string{"-u", "--ui"}
	theseRunners        = []string{"vitest", "jest", "playwright", "bun", "npm", "pnpm", "yarn"}
)

// needsThisMachine reports whether one of the arguments only makes sense where
// the command was typed.
func needsThisMachine(entry config.ReplacedCommand, args []word) bool {
	isTheseRunners := slices.ContainsFunc(entry.Words(), func(w string) bool { return slices.Contains(theseRunners, w) })
	return slices.ContainsFunc(args, func(w word) bool {
		option, value, _ := strings.Cut(w.text, "=")
		isLocal := slices.Contains(localOptions, option) || isTheseRunners && slices.Contains(localInTheseRunners, option)
		return isLocal && value != "false"
	})
}

// scriptArgs returns the arguments a package manager would pass to the script
// it runs, without the '--' in front of them. Other commands keep theirs. It
// returns false when the script is another package's.
func scriptArgs(entry config.ReplacedCommand, args []word) ([]word, bool) {
	program := entry.Words()[0]
	if !slices.Contains(scriptRunners, program) {
		return args, true
	}
	own, script := args, []word(nil)
	if i := slices.IndexFunc(args, func(w word) bool { return w.text == "--" }); i >= 0 {
		own, script = args[:i], args[i+1:]
	}
	if program == "npm" {
		var passed []word
		for _, w := range own {
			option, _, _ := strings.Cut(w.text, "=")
			if slices.Contains(npmDirOptions, option) {
				return nil, false
			}
			if !slices.Contains(npmQuietOptions, option) {
				passed = append(passed, w)
			}
		}
		own = passed
	}
	return slices.Concat(own, script), true
}

// leavesProject reports whether an argument names a file outside the project.
// rr doesn't sync those, so the tests in one can only run here, and so can the
// ones that need a config there. A path that belongs to another option, like a
// report's, doesn't count.
func leavesProject(args []word, dir, root string) bool {
	for i, p := range pathsIn(args, dir) {
		option := strings.TrimSuffix(p.option, "=")
		if option == "" && i > 0 {
			option = args[i-1].text
		}
		if (p.positional || slices.Contains(configOptions, option)) && !contains(root, p.abs) {
			return true
		}
	}
	return false
}

// configOptions name the file a test runner reads its configuration from.
var configOptions = []string{"-c", "--config"}

// rebase rewrites the path arguments typed in dir for a command that runs in
// base. Everything else stays as typed, and so does a path outside the
// project, like /dev/null.
func rebase(args []word, dir, base, root string) []word {
	paths := pathsIn(args, dir)
	rebased := slices.Clone(args)
	for i, p := range paths {
		if contains(root, p.abs) && (dir != base || filepath.IsAbs(p.path)) {
			rebased[i] = p.from(base)
		}
	}
	return rebased
}

// placeNotes says what the caller has to know when the command was typed in
// another directory than the one the task's paths are relative to.
func placeNotes(args []word, dir, root string, m match) []string {
	if dir == m.base {
		return nil
	}
	baseName := "the project root"
	if m.base != root {
		baseName = m.entry.In
	}
	paths := pathsIn(args, dir)
	var notes []string
	unresolved := false
	for i, w := range args {
		if _, isPath := paths[i]; !isPath && !w.fixed() {
			unresolved = true
			notes = append(notes, fmt.Sprintf("%s is as you typed it. If it's a path, make it relative to %s.", w.typed, baseName))
		}
	}
	if len(paths) == 0 && !unresolved && contains(m.base, dir) {
		here, err := filepath.Rel(root, dir)
		if err == nil {
			notes = append(notes, fmt.Sprintf("It runs in %s, not only in %s. To keep to that directory, add its path.", baseName, filepath.ToSlash(here)))
		}
	}
	return notes
}

// command is the command line to run.
func (s *suggestion) command() string {
	task := literalWord(s.task)
	parts := []string{"rr", task.quoted()}
	if slices.ContainsFunc(s.args, word.isOption) {
		// Without it, rr reads the options as its own.
		parts = append(parts, "--")
	}
	for _, arg := range s.args {
		parts = append(parts, arg.quoted())
	}
	line := strings.Join(parts, " ")
	if s.enterDir != "" {
		dir := literalWord(s.enterDir)
		line = fmt.Sprintf("cd %s && %s", dir.quoted(), line)
	}
	return line
}

// message tells the agent what to run and why.
func (s *suggestion) message() string {
	var b strings.Builder
	b.WriteString("Run this through rr so it uses the shared test machines")
	if s.shards > 0 {
		fmt.Fprintf(&b, ", where the suite runs as %d shards", s.shards)
	}
	fmt.Fprintf(&b, ":\n  %s\n", s.command())
	if s.partial {
		fmt.Fprintf(&b, "That replaces only '%s'. Keep the rest of your command line around it.\n", s.replaced)
	}
	for _, note := range s.notes {
		fmt.Fprintf(&b, "%s\n", note)
	}
	fmt.Fprintf(&b, "The '%s' task replaces '%s' here (.rr.yaml). To run it on this machine anyway, put %s=1 in front.", s.task, s.replaced, localVar)
	return b.String()
}
