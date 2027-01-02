package parallel

import (
	"os"
	"path"
	"path/filepath"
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

// pullSource is a pull's path on the host, as sourcesOverlap compares it.
type pullSource struct {
	root   string // where the path starts: "/", a home such as "~", or "" for the project directory
	fixed  string // folded, cleaned, up to the first wildcard; "" for the whole project directory
	isGlob bool   // a wildcard follows
}

// pullSources is where items are pulled from. projectDir is the project on this
// machine, which has the same symlinks as the synced one.
func pullSources(items []config.PullItem, projectDir string) []pullSource {
	sources := make([]pullSource, len(items))
	for i := range items {
		sources[i] = parsePullSource(items[i].Src, projectDir)
	}
	return sources
}

func parsePullSource(src, projectDir string) pullSource {
	source := pullSource{}
	// A wildcard can be in the middle of a name, and only what's before that
	// name can be cleaned.
	dir, name := src, ""
	if i := strings.IndexAny(src, wildcards); i >= 0 {
		source.isGlob = true
		dir, name = path.Split(src[:i])
	}
	if !strings.HasPrefix(src, "/") && !strings.HasPrefix(src, "~") {
		dir = followLinks(projectDir, dir)
	}
	dir, name = util.FoldPath(path.Clean(dir)), util.FoldPath(name)
	switch {
	case dir == ".":
		source.fixed = name
	case source.isGlob && dir != "/":
		source.fixed = dir + "/" + name
	default:
		source.fixed = dir + name
	}
	switch {
	case strings.HasPrefix(source.fixed, "/"):
		source.root = "/"
	case strings.HasPrefix(source.fixed, "~"):
		source.root, _, _ = strings.Cut(source.fixed, "/")
	}
	return source
}

// maxLinks is how many symlinks followLinks goes through, since they can form a
// circle.
const maxLinks = 40

// followLinks is the path rel in root with its symlinks replaced by what they point
// to. That doesn't have to exist, since reports are often only on the host. A link
// to an absolute path makes the result absolute.
func followLinks(root, rel string) string {
	done, left := "", strings.Split(rel, "/")
	for links := 0; len(left) > 0; {
		next := path.Join(done, left[0])
		left = left[1:]
		if next == "" || next == "." { // root itself can be a link, which doesn't matter
			done = next
			continue
		}
		target, err := os.Readlink(filepath.Join(root, next))
		switch {
		case err != nil || links == maxLinks:
			done = next
		case path.IsAbs(target):
			return path.Join(append([]string{target}, left...)...)
		default:
			links++
			left = append(strings.Split(target, "/"), left...)
		}
	}
	return done
}

// leavesProject reports whether the path goes up out of the directory it starts
// in, so that it could end up anywhere.
func (p pullSource) leavesProject() bool {
	return p.fixed == ".." || strings.HasPrefix(p.fixed, "../")
}

func sourcesOverlap(a, b pullSource) bool {
	switch {
	case a.root != b.root || a.leavesProject() || b.leavesProject():
		return true // the project directory could be anywhere under the other root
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
