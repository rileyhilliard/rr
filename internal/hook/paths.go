package hook

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// This file finds the arguments that name files, and rewrites them for a
// command that runs in another directory of the project. It's the only part
// of the package that looks at the disk.

// nameOptions take a name or a pattern. Their value isn't a path, even when a
// file or directory happens to have that name.
var nameOptions = []string{
	"-t", "--testNamePattern", "--test-name-pattern", "-g", "--grep", "--grep-invert",
	"-k", "-m", "-p", "--project", "-run", "-skip", "-bench", "--filter", "--reporter", "--environment",
	"-tags", "--tags", "--selectProjects", "--mode", "--pool", "--env",
}

// selectorRe matches what can follow a path in an argument and picks tests in
// it: pytest's ::TestName, a line number, or Go's /... .
var selectorRe = regexp.MustCompile(`^(.+?)(::.*|(?::\d+)+|/\.\.\.)$`)

// pathArg is an argument that names something on disk.
type pathArg struct {
	option   string // "--config=" when the path is an option's value
	path     string // as typed
	selector string // what follows the path, see selectorRe
	abs      string
	// positional is false for a value of an option, or a word that may be one.
	positional bool
}

// findPath reads args[i] as a path in dir. It returns false when that path
// doesn't exist, or when the argument can't be one.
func findPath(args []word, i int, dir string) (pathArg, bool) {
	arg := args[i]
	if !arg.known {
		return pathArg{}, false
	}
	found := pathArg{path: arg.text, positional: true}
	if i > 0 && args[i-1].isOption() && !strings.Contains(args[i-1].text, "=") && args[i-1].text != "--" {
		if slices.Contains(nameOptions, args[i-1].text) {
			return pathArg{}, false
		}
		found.positional = false
	}
	if arg.isOption() {
		name, value, hasValue := strings.Cut(arg.text, "=")
		if !hasValue || slices.Contains(nameOptions, name) {
			return pathArg{}, false
		}
		found = pathArg{option: name + "=", path: value}
	}
	if found.path == "" {
		return pathArg{}, false
	}
	if found.locate(dir) {
		return found, true
	}
	parts := selectorRe.FindStringSubmatch(found.path)
	if parts == nil {
		return pathArg{}, false
	}
	found.path, found.selector = parts[1], parts[2]
	exists := found.locate(dir)
	return found, exists
}

// locate sets abs, and reports whether something is there.
func (p *pathArg) locate(dir string) bool {
	if filepath.IsAbs(p.path) {
		p.abs = filepath.Join(physical(filepath.Dir(p.path)), filepath.Base(p.path))
	} else {
		p.abs = filepath.Join(dir, p.path)
	}
	_, err := os.Stat(p.abs)
	return err == nil
}

// from returns the argument as it reads in base. A path typed with a leading
// ./ keeps one, since 'go test' takes internal/lock for a package of the
// standard library.
func (p *pathArg) from(base string) word {
	rel, err := filepath.Rel(base, p.abs)
	if err != nil {
		return literalWord(p.option + p.path + p.selector)
	}
	rel = filepath.ToSlash(rel)
	dotted := filepath.IsAbs(p.path) || strings.HasPrefix(p.path, ".")
	if dotted && rel != "." && !isAbove(rel) {
		rel = "./" + strings.TrimPrefix(rel, "./")
	}
	if strings.HasSuffix(p.path, "/") && !strings.HasSuffix(rel, "/") {
		rel += "/"
	}
	return literalWord(p.option + rel + p.selector)
}

// pathsIn returns the arguments that name something on disk, by index.
func pathsIn(args []word, dir string) map[int]pathArg {
	paths := make(map[int]pathArg)
	for i := range args {
		if p, ok := findPath(args, i, dir); ok {
			paths[i] = p
		}
	}
	return paths
}

// contains reports whether path is dir or below it. Both are absolute.
func contains(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && !isAbove(filepath.ToSlash(rel))
}

func isAbove(rel string) bool {
	return rel == ".." || strings.HasPrefix(rel, "../")
}

// physical resolves the symlinks in a directory's path, so that two spellings
// of it compare equal. A path that can't be resolved is returned as it is.
func physical(dir string) string {
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return resolved
	}
	return dir
}
