package hook

import (
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rileyhilliard/rr/internal/config"
)

// This file picks the task that stands in for a command.

// match is a command that a task's 'replaces' entry covers.
type match struct {
	task  string
	entry config.ReplacedCommand
	// base is the directory the task's path arguments are relative to.
	base string
	// args are the command's words after the entry's.
	args []word

	// length is how many words the entry has, around is whether base is the
	// command's directory or above it, and depth is how deep base is. They
	// rank matches, in this order.
	length int
	around bool
	depth  int
}

// findMatch returns the best match for a command over all tasks: the entry
// with the most words, then the one whose directory is closest above the
// command's. dir and root have no symlinks in them.
func findMatch(cmd command, dir, root string, tasks map[string]config.TaskConfig) (match, bool) {
	var best match
	found := false
	for _, name := range slices.Sorted(maps.Keys(tasks)) {
		for _, entry := range tasks[name].Replaces {
			args, ok := argsAfter(entry.Words(), cmd)
			if !ok {
				continue
			}
			in := path.Clean("/" + filepath.ToSlash(entry.In))
			m := match{
				task: name, entry: entry, args: args,
				base:   filepath.Join(root, filepath.FromSlash(in)),
				length: len(entry.Words()),
				depth:  strings.Count(strings.TrimSuffix(in, "/"), "/"),
			}
			m.around = contains(m.base, dir)
			if in != "/" && !m.around && !pointInto(m.base, args, dir) {
				continue
			}
			if !found || m.beats(best) {
				best, found = m, true
			}
		}
	}
	return best, found
}

func (m match) beats(other match) bool {
	if m.length != other.length {
		return m.length > other.length
	}
	if m.around != other.around {
		return m.around
	}
	return m.depth > other.depth
}

// pointInto reports whether the arguments name paths and all of them are in
// base. A command over several directories isn't one directory's task.
func pointInto(base string, args []word, dir string) bool {
	paths := pathsIn(args, dir)
	for _, p := range paths {
		if !contains(base, p.abs) {
			return false
		}
	}
	return len(paths) > 0
}

// argsAfter returns what follows an entry's words in a command, or false when
// the command doesn't start with them. The entry can include the runners in
// front of the command, as in 'npx jest' or 'yarn test', or leave them out.
func argsAfter(entry []string, cmd command) ([]word, bool) {
	for skip := 0; skip <= len(cmd.runners); skip++ {
		front := cmd.runners[skip:]
		if len(entry) <= len(front) || !slices.Equal(entry[:len(front)], front) {
			continue
		}
		rest := entry[len(front):]
		if startsWith(cmd.words, rest) {
			return cmd.words[len(rest):], true
		}
	}
	return nil, false
}

// startsWith compares a command's first words. The program also matches by
// its last part, as in node_modules/.bin/vitest.
func startsWith(words []word, want []string) bool {
	if len(words) < len(want) {
		return false
	}
	for i, text := range want {
		matches := words[i].fixed() && words[i].text == text
		if i == 0 && !matches {
			matches = words[0].program() == text
		}
		if !matches {
			return false
		}
	}
	return true
}
