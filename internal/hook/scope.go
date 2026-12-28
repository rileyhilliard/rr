package hook

import (
	"path/filepath"
	"strings"
)

// This file keeps track of the shell state a command runs in, as far as it
// can be known without running the shell.

// scope is the shell state that decides how later commands run.
type scope struct {
	dir   string // empty once it's unknown
	local bool   // RR_LOCAL is on
}

// oneOf walks branches of which one runs, or none. If any of them changes
// directory, nobody can say where the commands after them run.
func (sc *scope) oneOf(branches ...func(*scope)) {
	moved := false
	for _, branch := range branches {
		inner := sc.subshell()
		branch(inner)
		moved = moved || inner.dir != sc.dir
	}
	if moved {
		sc.dir = ""
	}
}

// subshell returns a copy of the state, whose changes stay in it.
func (sc *scope) subshell() *scope {
	inner := *sc
	return &inner
}

// changedDir is the directory after 'cd args' in dir, or empty when it can't
// be known.
func changedDir(dir, home string, args []word) string {
	for len(args) > 0 && args[0].isOption() && args[0].text != "-" {
		args = args[1:]
	}
	if len(args) == 0 {
		return home
	}
	target := args[0]
	if len(args) > 1 || !target.fixed() || target.text == "" || target.text == "-" || strings.HasPrefix(target.text, "+") {
		return ""
	}
	if filepath.IsAbs(target.text) {
		return filepath.Clean(target.text)
	}
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, target.text)
}
