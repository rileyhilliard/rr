package config

import (
	"fmt"
	"maps"
	"path"
	"reflect"
	"slices"
	"strings"

	"github.com/go-viper/mapstructure/v2"

	"github.com/rileyhilliard/rr/internal/util"
)

// This file holds the rules for a task's 'replaces' list: the commands a
// developer or agent might type on their own machine that the task runs on a
// host instead. 'rr hook' reads the list to point them at the task.

// ReplacedCommand is a command a task stands in for. In YAML it's a string, or
// an object when the command belongs to one directory:
//
//	replaces: ["vitest run", {command: vitest, in: apps/web}]
type ReplacedCommand struct {
	// Command is the words the command starts with, such as "go test". Any
	// arguments may follow them.
	Command string `yaml:"command" mapstructure:"command"`

	// In is the directory the command is run from, relative to the project
	// root and with forward slashes. The task's path arguments are relative to
	// it. Empty means the project root, and the command counts anywhere in
	// the project.
	In string `yaml:"in,omitempty" mapstructure:"in"`
}

// Words returns the command's words.
func (r ReplacedCommand) Words() []string { return strings.Fields(r.Command) }

// replacedCommandDecodeHook reads the short form, a plain string. The object
// form needs no hook.
func replacedCommandDecodeHook() mapstructure.DecodeHookFunc {
	return func(from reflect.Type, to reflect.Type, data interface{}) (interface{}, error) {
		if to != reflect.TypeOf(ReplacedCommand{}) || from.Kind() != reflect.String {
			return data, nil
		}
		return ReplacedCommand{Command: reflect.ValueOf(data).String()}, nil
	}
}

// validateReplaces checks every task's 'replaces' list, and that no two tasks
// claim the same command in the same directory: there'd be no telling which
// one to suggest.
func validateReplaces(tasks map[string]TaskConfig) error {
	claimedBy := make(map[string]string)
	for _, name := range slices.Sorted(maps.Keys(tasks)) {
		for _, replaced := range tasks[name].Replaces {
			if err := validateReplacedCommand(name, replaced); err != nil {
				return err
			}
			claim := path.Clean("/"+replaced.In) + "\n" + strings.Join(replaced.Words(), " ")
			if other, taken := claimedBy[claim]; taken {
				return fmt.Errorf("tasks '%s' and '%s' both replace '%s' - keep it on one of them, or give each its own 'in' directory", other, name, replaced.Command)
			}
			claimedBy[claim] = name
		}
	}
	return nil
}

// commandRunners run the command that follows their options. npm isn't one: its
// options can be anywhere, and 'rr hook' reads them as typed.
var commandRunners = []string{"npx", "bunx", "pnpm", "yarn", "env", "timeout"}

// startsBeforeCommand reports whether the words start with something 'rr hook'
// skips to get to the command: a variable, or a runner's option or operand.
func startsBeforeCommand(words []string) bool {
	if strings.Contains(words[0], "=") {
		return true
	}
	if len(words) < 2 || !slices.Contains(commandRunners, words[0]) {
		return false
	}
	return strings.HasPrefix(words[1], "-") || words[0] == "timeout" || words[0] == "env" && strings.Contains(words[1], "=")
}

func validateReplacedCommand(taskName string, replaced ReplacedCommand) error {
	words := replaced.Words()
	if len(words) == 0 {
		return fmt.Errorf("task '%s' has an empty command in 'replaces' - give the words it starts with, like \"go test\"", taskName)
	}
	if util.IsCompoundCommand(replaced.Command) {
		return fmt.Errorf("task '%s' replaces '%s', which is more than one command - give only the words the command starts with, like \"go test\"", taskName, replaced.Command)
	}
	if words[0] == "rr" {
		return fmt.Errorf("task '%s' replaces '%s', which already runs through rr", taskName, replaced.Command)
	}
	if startsBeforeCommand(words) {
		return fmt.Errorf("task '%s' replaces '%s', but 'rr hook' skips variables, options and time limits in front of a command, so this never matches - start with the command itself, like \"vitest run\", and use {command: ..., in: apps/web} for one package", taskName, replaced.Command)
	}
	in := replaced.In
	if path.IsAbs(in) || strings.HasPrefix(in, "~") || strings.Contains(in, `\`) || path.Clean(in) == ".." || strings.HasPrefix(path.Clean(in), "../") {
		return fmt.Errorf("task '%s' replaces '%s' in '%s', but 'in' has to be a directory inside the project, relative to its root and with forward slashes, like apps/web", taskName, replaced.Command, in)
	}
	return nil
}
