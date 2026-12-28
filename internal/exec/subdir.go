package exec

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/util"
)

// Subdir is the directory an ad-hoc command runs in, relative to the project
// root. The zero value is no directory of its own: the command runs wherever
// setup left the shell.
type Subdir struct {
	Path     string // slash-separated; empty for none
	Explicit bool   // from --cwd, rather than inferred from the caller's directory
}

// Check rejects a subdirectory that isn't under projectDir, the project root
// on the machine the command runs on.
func (s Subdir) Check(projectDir string) error {
	_, root := splitHome(projectDir)
	if rel, err := filepath.Rel(root, path.Join(root, s.Path)); err == nil && filepath.IsLocal(rel) {
		return nil
	}
	if s.Explicit {
		return errors.New(errors.ErrConfig,
			fmt.Sprintf("--cwd '%s' escapes the remote project root", s.Path),
			"use a path relative to the project root without '..' components")
	}
	return errors.New(errors.ErrConfig,
		fmt.Sprintf("subdirectory '%s' escapes the remote project root", s.Path),
		"run rr from inside the project, or pass --cwd with a path under the project root")
}

// Enter prefixes cmd with a cd into the subdirectory of projectDir. The path
// is built from projectDir, so it holds wherever setup left the shell. Callers
// Check it against the same projectDir first.
//
// A --cwd that isn't there stops cmd from running. An inferred directory may
// not exist on the host (excluded from sync), and it's implicit, so it must
// never turn a working command into a failure: that cd warns on stderr and
// cmd runs at the project root, which setup may have left. Without the warning
// its output would look like a normal run in the subdirectory.
func (s Subdir) Enter(projectDir, cmd string) string {
	if s.Path == "" {
		return cmd
	}
	home, root := splitHome(projectDir)
	cd := "cd " + util.ShellQuotePreserveTilde(home+path.Join(root, s.Path))
	if !s.Explicit {
		// Braces keep the fallback confined to this cd.
		cd = fmt.Sprintf("{ %s 2>/dev/null || { cd %s && echo %s >&2; }; }",
			cd, util.ShellQuotePreserveTilde(home+root), util.ShellQuote(s.MissingWarning()))
	}
	return cd + " && " + ShellGroup(cmd)
}

// MissingWarning is the line a command prints on stderr when its inferred
// directory isn't on the host.
func (s Subdir) MissingWarning() string {
	return fmt.Sprintf("rr: warning: %s/ isn't on the remote (excluded from sync?), so this ran at the project root", s.Path)
}

// splitHome splits a project dir into "~/" and the path under it, or "" and
// the path when it's absolute. A relative dir is relative to home too, so
// anchoring it there makes a cd to it work from anywhere. The ~ is kept apart
// because to the path functions it's an ordinary name: they'd turn ~/../shared
// into shared.
func splitHome(projectDir string) (home, rest string) {
	if strings.HasPrefix(projectDir, "/") || filepath.IsAbs(projectDir) {
		return "", projectDir
	}
	if projectDir == "~" {
		return "~/", ""
	}
	return "~/", strings.TrimPrefix(projectDir, "~/")
}
