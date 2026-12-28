// Package hook decides whether a coding agent's shell command should go
// through rr instead. Claude Code and Codex run 'rr hook' before each shell
// command and pass it the command as JSON.
package hook

import (
	_ "mvdan.cc/sh/v3/syntax" // the shell parser Decide is built on

	"github.com/rileyhilliard/rr/internal/config"
)

// Input is everything a decision depends on.
type Input struct {
	// Payload is the JSON the agent wrote to the hook's stdin.
	Payload []byte
	// Dir is the hook's working directory, used when the payload names none.
	Dir string
	// Getenv reads an environment variable of the hook process.
	Getenv func(name string) string
	// LoadProject returns the project that contains dir, or nil when there is
	// none or it can't use rr.
	LoadProject func(dir string) (*Project, error)
}

// Project is a project whose tasks can stand in for local commands.
type Project struct {
	// Root is the absolute path of the directory with the project's config.
	Root string
	// Config is the project's validated config.
	Config *config.Config
}

// Decision is what the agent should do with its command.
type Decision struct {
	// Refusal tells the agent what to run instead. Empty lets the command run.
	Refusal string
	// Note says why a command was let through without being checked, such as
	// one that can't be parsed. Empty when there's nothing to say.
	Note string
}

// Decide checks one shell command against the 'replaces' lists of its
// project's tasks.
func Decide(in Input) Decision {
	return Decision{}
}
