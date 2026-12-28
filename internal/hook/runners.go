package hook

import (
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// This file looks past programs that only run another command, like
// 'timeout 60', 'npx' and 'sh -c', to the command they run.

// shells are the programs whose -c argument is read as more shell source.
var shells = []string{"sh", "bash", "zsh", "dash"}

// runner is a program that runs the command in its arguments.
type runner struct {
	name []string
	// valueOptions take the next word as their value.
	valueOptions []string
	// operands is how many words stand between the options and the command.
	operands int
	// dirOptions make the command run in another directory, which leaves it
	// unjudged.
	dirOptions []string
	// lookupOptions only print something about the command.
	lookupOptions []string
	// assigns is true when variables can stand in front of the command.
	assigns bool
}

var runners = []runner{
	{name: []string{"env"}, valueOptions: []string{"-u", "--unset"}, dirOptions: []string{"-C", "--chdir"}, assigns: true},
	{name: []string{"time"}, valueOptions: []string{"-o", "--output", "-f", "--format"}},
	{name: []string{"timeout"}, valueOptions: []string{"-k", "--kill-after", "-s", "--signal"}, operands: 1},
	{name: []string{"nohup"}},
	{name: []string{"command"}, lookupOptions: []string{"-v", "-V"}},
	{name: []string{"exec"}, valueOptions: []string{"-a"}},
	{name: []string{"nice"}, valueOptions: []string{"-n", "--adjustment"}},
	{name: []string{"caffeinate"}, valueOptions: []string{"-t", "-w"}},
	{name: []string{"npx"}, valueOptions: []string{"-p", "--package", "-c", "--call"}, dirOptions: []string{"-w", "--workspace", "-ws", "--workspaces", "--prefix"}},
	{name: []string{"bunx"}, valueOptions: []string{"-p", "--package"}},
	{name: []string{"bun", "x"}, valueOptions: []string{"-p", "--package"}},
	{name: []string{"pnpm", "exec"}, dirOptions: []string{"-C", "--dir"}},
	{name: []string{"pnpm", "dlx"}, valueOptions: []string{"--package"}, dirOptions: []string{"-C", "--dir"}},
	{name: []string{"pnpm"}, dirOptions: []string{"-C", "--dir", "-F", "--filter", "-r", "--recursive", "-w", "--workspace-root"}},
	{name: []string{"yarn"}, dirOptions: []string{"--cwd"}},
}

// unwrapped is a command with the runners in front of it taken off.
type unwrapped struct {
	// runners are the runners' names, without their options.
	runners []string
	// env holds the variables 'env' sets.
	env map[string]string
	// words are the command itself.
	words []word
	// judged is false when the command doesn't run, or runs in a directory
	// that a runner's option picks.
	judged bool
}

// unwrap takes the runners off the front of a command.
func unwrap(words []word) unwrapped {
	run := unwrapped{words: words, judged: true}
	for {
		r := runnerAt(run.words)
		if r == nil {
			return run
		}
		run.runners = append(run.runners, r.name...)
		run.words = run.words[len(r.name):]
		run.skipOptions(r)
		if r.assigns {
			run.takeAssigns()
		}
		run.words = run.words[min(r.operands, len(run.words)):]
	}
}

func runnerAt(words []word) *runner {
	for i := range runners {
		name := runners[i].name
		if len(words) < len(name) || words[0].program() != name[0] {
			continue
		}
		if len(name) == 1 || words[1].text == name[1] {
			return &runners[i]
		}
	}
	return nil
}

func (u *unwrapped) skipOptions(r *runner) {
	for len(u.words) > 0 && u.words[0].isOption() {
		option, _, hasValue := strings.Cut(u.words[0].text, "=")
		u.words = u.words[1:]
		if option == "--" {
			return
		}
		if slices.Contains(r.dirOptions, option) || slices.Contains(r.lookupOptions, option) {
			u.judged = false
		}
		takesNext := slices.Contains(r.valueOptions, option) || slices.Contains(r.dirOptions, option)
		if takesNext && !hasValue && len(u.words) > 0 {
			u.words = u.words[1:]
		}
	}
}

func (u *unwrapped) takeAssigns() {
	for len(u.words) > 0 {
		name, value, found := strings.Cut(u.words[0].text, "=")
		if !u.words[0].known {
			name, value, found = strings.Cut(u.words[0].typed, "=")
		}
		if !found || !syntax.ValidName(name) {
			return
		}
		if u.env == nil {
			u.env = make(map[string]string)
		}
		u.env[name] = value
		u.words = u.words[1:]
	}
}

// scriptArg returns the index of the program text in 'sh -c text', or 0 when
// the shell runs something else. The options in front of it can be combined
// and can take a value, as in 'bash -euo pipefail -c text'.
func scriptArg(words []word) int {
	readsText := false
	for i := 1; i < len(words); i++ {
		option := words[i].text
		if !words[i].isOption() {
			if readsText {
				return i
			}
			return 0
		}
		if strings.HasPrefix(option, "--") {
			if option == "--rcfile" || option == "--init-file" {
				i++
			}
			continue
		}
		readsText = readsText || strings.Contains(option, "c")
		if strings.HasSuffix(option, "o") {
			i++
		}
	}
	return 0
}
