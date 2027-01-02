package hook

import (
	"slices"

	"github.com/rileyhilliard/rr/internal/config"
)

// This file fits a command's arguments to the task that replaces it: which ones
// its own command already has.

// argsMarker stands in for the arguments when a task's run command is read.
const argsMarker = "rr-hook-args"

// taskCommand is the command in a task's run that its args go to.
type taskCommand struct {
	command
	// before is how many of its words come before the args.
	before int
}

// commandWithArgs finds the command that gets the args in a run command. It
// returns false when there's none to be found, for example because the args go
// to a script's own variable.
func commandWithArgs(run string) (taskCommand, bool) {
	marked, hasPlace := config.ExpandArgs(run, []string{argsMarker})
	if !hasPlace {
		marked += " " + argsMarker
	}
	reader := &commandReader{getenv: func(string) string { return "" }}
	reader.read(marked, &scope{})
	for _, cmd := range reader.commands {
		for i, w := range cmd.words {
			if w.text == argsMarker {
				return taskCommand{command: cmd, before: i}, true
			}
		}
	}
	return taskCommand{}, false
}

// dropRepeated removes the leading args that the task's command already has
// in the same place. With 'replaces: vitest' on a task that runs 'vitest run',
// the 'run' of a typed 'vitest run a.test.ts' isn't an argument for the task.
func (t taskCommand) dropRepeated(args []word, entry []string) []word {
	own, ok := argsAfter(entry, command{runners: t.runners, words: t.words[:t.before]})
	if !ok {
		return args
	}
	for len(own) > 0 && len(args) > 0 && args[0].fixed() && args[0].text == own[0].text {
		own, args = own[1:], args[1:]
	}
	return args
}

// needsSeparator reports whether options reach the task's tool only after a
// '--': npm keeps the ones in front of it to itself.
func (t taskCommand) needsSeparator() bool {
	own := t.words[:t.before]
	return len(own) > 0 && own[0].program() == "npm" &&
		!slices.ContainsFunc(own, func(w word) bool { return w.text == "--" })
}
