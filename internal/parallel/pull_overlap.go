package parallel

import (
	"path"
	"strings"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/util"
)

// Whether the files of two pulls could be the same. It goes by the configured
// paths alone, so when it can't tell, they could. That goes for Report.xml and
// report.xml too, which are one file on a disk that ignores case (see util.FoldPath).

// wildcards start the part of a pull path that the host's shell expands.
const wildcards = "*?["

// pullsOverlap reports whether a file could belong to both pulls. A path
// without a wildcard stands for itself and everything inside it. One with a
// wildcard stands for everything that begins with the text before it.
func pullsOverlap(a, b []config.PullItem) bool {
	for _, itemA := range a {
		for _, itemB := range b {
			if sourcesOverlap(parsePullSource(itemA.Src), parsePullSource(itemB.Src)) {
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

func parsePullSource(src string) pullSource {
	src = util.FoldPath(src)
	source := pullSource{fixed: src}
	if i := strings.IndexAny(src, wildcards); i >= 0 {
		source.fixed, source.isGlob = src[:i], true
	}
	// A wildcard can be in the middle of a name, and only what's before that
	// name can be cleaned.
	dir, name := source.fixed, ""
	if source.isGlob {
		dir, name = path.Split(source.fixed)
	}
	dir = path.Clean(dir)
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
