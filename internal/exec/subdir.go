package exec

import (
	"fmt"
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
	root := fromHome(projectDir)
	if rel, err := filepath.Rel(root, s.in(root)); err == nil && filepath.IsLocal(rel) {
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
	root := fromHome(projectDir)
	cd := "cd " + util.ShellQuotePreserveTilde(s.in(root))
	if !s.Explicit {
		// Braces keep the fallback confined to this cd.
		cd = fmt.Sprintf("{ %s 2>/dev/null || { cd %s && echo %s >&2; }; }",
			cd, util.ShellQuotePreserveTilde(root), util.ShellQuote(s.MissingWarning()))
	}
	return cd + " && " + ShellGroup(cmd)
}

// MissingWarning is the line a command prints on stderr when its inferred
// directory isn't on the host.
func (s Subdir) MissingWarning() string {
	return fmt.Sprintf("rr: warning: %s/ isn't on the remote (excluded from sync?), so this ran at the project root", s.Path)
}

// in joins the subdirectory to root. It doesn't clean the result: that would
// turn ~/../shared into shared.
func (s Subdir) in(root string) string {
	return strings.TrimRight(root, "/") + "/" + s.Path
}

// fromHome anchors a relative project dir to the home directory it's relative
// to, so a cd to it works from anywhere.
func fromHome(projectDir string) string {
	if strings.HasPrefix(projectDir, "/") || projectDir == "~" || strings.HasPrefix(projectDir, "~/") {
		return projectDir
	}
	return "~/" + projectDir
}
