package parallel

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/util"
)

// Whether the files of two pulls could be the same. It goes by the configured
// paths and the project's symlinks, so when it can't tell, they could. That goes for
// Report.xml and report.xml too, which are one file on a disk that ignores case (see
// util.FoldPath).

// wildcards start the part of a pull path that the host's shell expands.
const wildcards = "*?["

// pullSource is a pull's path in the project directory, as sourcesOverlap compares
// it. Every pull path is in there, also one that begins with / or ~.
type pullSource struct {
	anywhere bool   // it leads to a place that can't be compared
	fixed    string // folded, cleaned, up to the first wildcard; "" for the whole project directory
	isGlob   bool   // a wildcard follows
}

// pullsOverlap reports whether a file could belong to both of two tasks' pulls. A
// path without a wildcard stands for itself and everything inside it. One with a
// wildcard stands for everything that begins with the text before it.
func pullsOverlap(a, b []pullSource) bool {
	for _, sourceA := range a {
		for _, sourceB := range b {
			if sourcesOverlap(sourceA, sourceB) {
				return true
			}
		}
	}
	return false
}

// pullSources is where items are pulled from. projectDir is the project on this
// machine, which has the same symlinks as the synced one, or "" for the current
// directory.
func pullSources(items []config.PullItem, projectDir string) []pullSource {
	links := projectLinks{root: projectDir}
	if projectDir == "" {
		links.root = "."
	}
	sources := make([]pullSource, len(items))
	for i := range items {
		sources[i] = links.source(items[i].Src)
	}
	return sources
}

// projectLinks finds out where paths in the project at root lead through its symlinks.
type projectLinks struct{ root string }

func (l projectLinks) source(src string) pullSource {
	// What .. after a link leads to depends on who reads the path: a shell goes up
	// from where the link points, and a local pull takes both out of the text.
	if slices.Contains(strings.Split(src, "/"), "..") {
		return pullSource{anywhere: true}
	}
	// A wildcard can be in the middle of a name, and only what's before that
	// name can be cleaned.
	dir, name, rest := src, "", ""
	i := strings.IndexAny(src, wildcards)
	if i >= 0 {
		dir, name = path.Split(src[:i])
		rest = src[i:]
	}
	dir, ok := l.follow(dir)
	source := pullSource{fixed: util.FoldPath(path.Join(dir, name)), isGlob: i >= 0}
	if source.isGlob && name == "" && dir != "" {
		source.fixed += "/"
	}
	source.anywhere = !ok || source.isGlob && l.matchLeaves(source.fixed, dir, name+rest)
	return source
}

// matchLeaves reports whether something that the wildcards in pattern match in dir
// could be a symlink to what doesn't begin with fixed. Every name with a wildcard
// counts as one with * in the wildcard's place.
func (l projectLinks) matchLeaves(fixed, dir, pattern string) bool {
	if strings.Contains(pattern, "**") { // zsh goes any number of directories down
		_, err := os.Stat(filepath.Join(l.root, dir))
		return err == nil
	}
	for _, name := range strings.Split(pattern, "/") {
		if i := strings.IndexAny(name, wildcards); i >= 0 {
			name = name[:i] + "*"
		}
		dir = path.Join(dir, name)
		matches, err := fs.Glob(os.DirFS(l.root), dir)
		if err != nil {
			return true
		}
		for _, match := range matches {
			if target, ok := l.follow(match); !ok || !strings.HasPrefix(util.FoldPath(target), fixed) {
				return true
			}
		}
	}
	return false
}

// maxLinks is how many symlinks follow goes through, since they can form a circle.
const maxLinks = 40

// follow is the path rel with its symlinks replaced by what they point to, and ""
// for the project directory. That doesn't have to exist, since reports are often
// only on the host. It isn't ok when it leads out of the project, or to an absolute
// path: where that is depends on the machine.
func (l projectLinks) follow(rel string) (target string, ok bool) {
	done, left := "", strings.Split(rel, "/")
	for links := 0; len(left) > 0; {
		next := path.Join(done, left[0])
		left = left[1:]
		if next == ".." || strings.HasPrefix(next, "../") {
			return "", false
		}
		if next == "" || next == "." { // root itself can be a link, which doesn't matter
			done = ""
			continue
		}
		link, err := os.Readlink(filepath.Join(l.root, next))
		if err != nil {
			done = next
			continue
		}
		if links++; links > maxLinks || path.IsAbs(link) {
			return "", false
		}
		left = append(strings.Split(link, "/"), left...)
	}
	return done, true
}

func sourcesOverlap(a, b pullSource) bool {
	switch {
	case a.anywhere || b.anywhere:
		return true
	case a.isGlob && b.isGlob:
		return strings.HasPrefix(a.fixed, b.fixed) || strings.HasPrefix(b.fixed, a.fixed)
	case a.isGlob:
		return globOverlapsPath(a.fixed, b.fixed)
	case b.isGlob:
		return globOverlapsPath(b.fixed, a.fixed)
	default:
		return isInside(a.fixed, b.fixed) || isInside(b.fixed, a.fixed)
	}
}

// globOverlapsPath reports whether something that begins with prefix could be
// literal, inside it or around it.
func globOverlapsPath(prefix, literal string) bool {
	return strings.HasPrefix(literal, prefix) || isInside(prefix, literal)
}

// isInside reports whether name is dir or something in it, comparing whole path
// components.
func isInside(name, dir string) bool {
	return dir == "" || name == dir || strings.HasPrefix(name, strings.TrimSuffix(dir, "/")+"/")
}
