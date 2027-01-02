package sync

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/rileyhilliard/rr/internal/errors"
)

// PullInPlace is Pull for a command that ran in place (on a local host, or
// locally with --local or a fallback): its files are already on this
// machine, in srcDir, so pull patterns are copied from there with a local
// rsync. A destination that is srcDir itself is skipped, since the files are
// already there. A pattern that matches nothing is skipped and the rest are
// still copied, then the missing patterns are returned as an error, as rsync
// does on a remote (exit 23). It returns how many destinations got a copy,
// so the caller can report a pull that copied nothing as skipped. When ctx is
// done it stops the copy and returns an ErrInterrupted error, as Pull does.
func PullInPlace(ctx context.Context, srcDir string, opts PullOptions, progress io.Writer) (int, error) {
	if len(opts.Patterns) == 0 {
		return 0, nil
	}
	src, err := filepath.Abs(srcDir)
	if err != nil {
		return 0, errors.WrapWithCode(err, errors.ErrSync,
			fmt.Sprintf("Couldn't resolve %s", srcDir),
			"Check that the project directory exists.")
	}

	groups := groupByDest(opts.Patterns, opts.DefaultDest)
	dests := inPlaceDests(src, groups)
	if len(dests) == 0 {
		return 0, nil
	}

	rsyncPath, err := FindRsync()
	if err != nil {
		return 0, err
	}

	copied := 0
	var missing []string
	for _, dest := range dests {
		var sources []string
		for _, pattern := range groups[dest] {
			matches := inPlaceSources(src, pattern)
			if len(matches) == 0 {
				missing = append(missing, pattern)
				continue
			}
			sources = append(sources, matches...)
		}
		if len(sources) == 0 {
			continue
		}
		if err := os.MkdirAll(dest, 0o755); err != nil {
			return copied, errors.WrapWithCode(err, errors.ErrSync,
				fmt.Sprintf("Couldn't create destination directory %s", dest),
				"Check file permissions.")
		}
		// --checksum for the same reason as in BuildPullArgs.
		args := append([]string{"-a", "--checksum"}, opts.Flags...)
		args = append(args, nestedDestExcludes(sources, dest)...)
		args = append(args, sources...)
		args = append(args, filepath.Clean(dest)+string(filepath.Separator))
		if err := runRsyncPull(ctx, rsyncPath, args, "local", progress, neverRefused); err != nil {
			if ctx.Err() != nil {
				return copied, pullInterruptedError(ctx.Err(), src, "Copy them from there, or run the command again.")
			}
			return copied, err
		}
		copied++
	}
	if len(missing) > 0 {
		return copied, errors.New(errors.ErrSync,
			fmt.Sprintf("Nothing matches %s in %s", strings.Join(missing, ", "), src),
			"Check that the command wrote the file, and that the path is relative to the project directory.")
	}
	return copied, nil
}

// InPlaceCopyNeeded reports whether PullInPlace would copy anything: whether
// any of the pull's destinations is somewhere other than srcDir.
func InPlaceCopyNeeded(srcDir string, opts PullOptions) bool {
	src, err := filepath.Abs(srcDir)
	if err != nil {
		return true
	}
	return len(inPlaceDests(src, groupByDest(opts.Patterns, opts.DefaultDest))) > 0
}

// inPlaceDests returns the destinations in groups other than src, sorted.
func inPlaceDests(src string, groups map[string][]string) []string {
	dests := make([]string, 0, len(groups))
	for dest := range groups {
		if !sameDir(dest, src) {
			dests = append(dests, dest)
		}
	}
	sort.Strings(dests)
	return dests
}

// inPlaceSources expands pattern against dir the way the remote shell
// expands it for a remote pull, returning nothing when nothing matches. A
// trailing slash is kept, so "dir/" copies the directory's contents, as it
// does remotely.
//
// It goes name by name, because filepath.Glob and filepath.Join take link/.. out of
// a path, and a shell goes up from where the link leads.
func inPlaceSources(dir, pattern string) []string {
	matches := []string{dir}
	for _, name := range strings.Split(pattern, "/") {
		var next []string
		for _, at := range matches {
			next = append(next, inPlaceMatches(at, name)...)
		}
		matches = next
	}
	if strings.HasSuffix(pattern, "/") {
		for i := range matches {
			matches[i] += string(filepath.Separator)
		}
	}
	return matches
}

// inPlaceMatches returns what name, one name of a pull pattern, stands for in dir.
func inPlaceMatches(dir, name string) []string {
	switch {
	case name == "" || name == ".":
		return []string{dir}
	case name == "..":
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return nil
		}
		return []string{filepath.Dir(resolved)}
	case !strings.ContainsAny(name, `*?[\`):
		file := filepath.Join(dir, name)
		if _, err := os.Lstat(file); err != nil {
			return nil
		}
		return []string{file}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var matches []string
	for _, entry := range entries {
		if ok, err := filepath.Match(name, entry.Name()); err == nil && ok {
			matches = append(matches, filepath.Join(dir, entry.Name()))
		}
	}
	return matches
}

// nestedDestExcludes returns an rsync exclude for dest when it sits inside
// one of the source dirs, so a pull into a subdirectory of what it copies
// (a parallel subtask's reports/<task>_<n>/ under reports/) doesn't copy
// the previous run's copy into itself and nest one level deeper each run.
// The exclude is anchored at the transfer root: the dir itself for "dir/",
// its parent for "dir".
func nestedDestExcludes(sources []string, dest string) []string {
	destAbs, err := filepath.Abs(dest)
	if err != nil {
		return nil
	}
	destAbs = resolvePath(destAbs)
	var excludes []string
	for _, s := range sources {
		dir := resolvePath(s)
		if inside, err := filepath.Rel(dir, destAbs); err != nil || inside == "." || inside == ".." ||
			strings.HasPrefix(inside, ".."+string(filepath.Separator)) {
			continue
		}
		root := dir
		if !strings.HasSuffix(s, string(filepath.Separator)) {
			root = filepath.Dir(dir)
		}
		rel, err := filepath.Rel(root, destAbs)
		if err != nil {
			continue
		}
		excludes = append(excludes, "--exclude=/"+filepath.ToSlash(rel)+"/")
	}
	return excludes
}

// sameDir reports whether dest (relative to the cwd) is dir.
func sameDir(dest, dir string) bool {
	abs, err := filepath.Abs(dest)
	if err != nil {
		return false
	}
	return resolvePath(abs) == resolvePath(dir)
}

func resolvePath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}
