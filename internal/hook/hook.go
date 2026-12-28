// Package hook decides whether a coding agent's shell command should go
// through rr instead. Claude Code and Codex run 'rr hook' before each shell
// command and pass it the command as JSON.
//
// It runs before every command an agent makes, so anything it can't judge is
// let through: a missed test run costs less than a blocked 'git commit'.
package hook

import (
	"fmt"
	"strings"

	"github.com/rileyhilliard/rr/internal/config"
)

// Input is everything a decision depends on, apart from which of the
// command's path arguments exist on disk.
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
// project's tasks. The first command in the line that a task replaces decides.
func Decide(in Input) Decision {
	if isOn(in.Getenv(localVar)) || in.Getenv("CI") != "" {
		return Decision{}
	}
	call, err := parsePayload(in.Payload)
	if err != nil {
		return unchecked(err)
	}
	if call.tool != shellTool {
		return Decision{}
	}
	session := resolveDir(in.Dir, call.dir)

	reader := &commandReader{getenv: in.Getenv}
	reader.read(call.command, &scope{dir: session})

	projects := projectCache{load: in.LoadProject}
	for _, cmd := range reader.commands {
		if cmd.dir == "" {
			continue
		}
		project := projects.at(cmd.dir)
		if project == nil {
			continue
		}
		s, ok := suggest(cmd, project)
		if !ok {
			continue
		}
		if home := projects.at(session); home == nil || physical(home.Root) != physical(project.Root) {
			s.enterDir = project.Root
		}
		s.partial = len(reader.commands) > 1
		return Decision{Refusal: s.message()}
	}
	if err := firstError(reader.err, projects.err); err != nil {
		return unchecked(err)
	}
	return Decision{}
}

// unchecked lets a command through and says why nothing was checked. The note
// is one line, whatever the error's own layout.
func unchecked(err error) Decision {
	reason := strings.TrimPrefix(strings.Join(strings.Fields(err.Error()), " "), "✗ ")
	return Decision{Note: fmt.Sprintf("let this command run without checking it: %s", reason)}
}

func firstError(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// projectCache loads each directory's project once, and keeps the first
// failure.
type projectCache struct {
	load  func(dir string) (*Project, error)
	byDir map[string]*Project
	err   error
}

// at returns the project that contains dir, or nil when there's none to use.
func (c *projectCache) at(dir string) *Project {
	if project, loaded := c.byDir[dir]; loaded {
		return project
	}
	project, err := c.load(dir)
	if err != nil {
		project = nil
		c.err = firstError(c.err, err)
	}
	if c.byDir == nil {
		c.byDir = make(map[string]*Project)
	}
	c.byDir[dir] = project
	return project
}
