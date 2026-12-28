package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/rileyhilliard/rr/internal/util"
)

// ExpandTilde replaces ~ or ~/path with the user's home directory.
// Does not support ~username syntax - just ~ for the current user.
// Use this for LOCAL paths only. Remote paths should keep ~ for the remote shell.
func ExpandTilde(path string) string {
	if path == "" {
		return path
	}

	// Handle ~/path
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return path // Return unchanged if we can't get home
		}
		return filepath.Join(home, path[2:])
	}

	// Handle standalone ~
	if path == "~" {
		home, err := os.UserHomeDir()
		if err != nil {
			return path
		}
		return home
	}

	return path
}

// Expand replaces variables in a string with their values.
// Supported variables:
//   - ${PROJECT} - git repo name or project directory name
//   - ${USER}    - current username
//   - ${HOME}    - user's home directory (LOCAL - use ExpandRemote for remote paths)
//
// Note: Does NOT expand ~ - use ExpandTilde for local paths if needed.
// For remote paths (like host.Dir), use ExpandRemote instead.
func Expand(s string) string {
	if s == "" {
		return s
	}

	// Get values lazily to avoid unnecessary work
	result := s

	if strings.Contains(result, "${PROJECT}") {
		result = strings.ReplaceAll(result, "${PROJECT}", getProject())
	}

	if strings.Contains(result, "${USER}") {
		result = strings.ReplaceAll(result, "${USER}", getUser())
	}

	if strings.Contains(result, "${HOME}") {
		result = strings.ReplaceAll(result, "${HOME}", getHome())
	}

	return result
}

// ExpandRemote replaces variables in a string intended for a remote host.
// Unlike Expand, this keeps ${HOME} and ~ as ~ so the remote shell expands them.
// Supported variables:
//   - ${PROJECT} - git repo name or project directory name (from local context)
//   - ${USER}    - current username (from local context)
//   - ${HOME}    - expands to ~ (for remote shell to expand)
//   - ~          - kept as ~ (for remote shell to expand)
func ExpandRemote(s string) string {
	if s == "" {
		return s
	}

	result := s

	if strings.Contains(result, "${PROJECT}") {
		result = strings.ReplaceAll(result, "${PROJECT}", getProject())
	}

	if strings.Contains(result, "${USER}") {
		result = strings.ReplaceAll(result, "${USER}", getUser())
	}

	// For remote paths, ${HOME} becomes ~ so the remote shell expands it
	if strings.Contains(result, "${HOME}") {
		result = strings.ReplaceAll(result, "${HOME}", "~")
	}

	return result
}

// argsPlaceholderRe matches {{args}} (escaped literal), {args}, and
// {args:-default}. Defaults cannot contain '}' - the match stops at the
// first closing brace.
var argsPlaceholderRe = regexp.MustCompile(`\{\{args\}\}|\{args(:-([^}]*))?\}`)

// ExpandArgs substitutes {args} / {args:-default} placeholders in a task run
// string. Extra args are shell-quoted before substitution. With no args,
// {args} becomes empty and {args:-default} inserts the default verbatim
// (author-controlled, not quoted). {{args}} escapes to the literal {args}.
// The second return value reports whether any (unescaped) placeholder was
// found, so callers can decide between substitution and legacy append.
func ExpandArgs(run string, args []string) (string, bool) {
	if !strings.Contains(run, "{args") && !strings.Contains(run, "{{args}}") {
		return run, false
	}

	found := false
	quoted := util.ShellQuoteJoin(args)
	result := argsPlaceholderRe.ReplaceAllStringFunc(run, func(m string) string {
		if m == "{{args}}" {
			return "{args}"
		}
		found = true
		if len(args) > 0 {
			return quoted
		}
		sub := argsPlaceholderRe.FindStringSubmatch(m)
		if len(sub) > 2 {
			return sub[2] // default value (empty for bare {args})
		}
		return ""
	})
	return result, found
}

// ExpandHost expands variables in a Host configuration.
// Uses ExpandRemote for Dir since it's a remote path.
func ExpandHost(h Host) Host {
	h.Dir = ExpandRemote(h.Dir)
	return h
}

// WorktreeInfo describes the git worktree containing the project.
type WorktreeInfo struct {
	IsLinked bool   // true when this is a linked worktree, not the main checkout
	Name     string // sanitized worktree directory basename (linked only)
	TopLevel string // absolute path of the worktree root
}

// projectFacts holds the facts behind ${PROJECT}. Only the facts are cached,
// never the final name: the worktree-isolation flag is read per call because
// global config loads (and could expand strings) before the project config
// that carries sync.worktree_isolation is available.
type projectFacts struct {
	baseName string
	worktree WorktreeInfo
}

// fallbackProjectName is ${PROJECT} when no directory has a usable name.
const fallbackProjectName = "project"

var (
	// projectMu guards projectRoot and cachedFacts.
	projectMu sync.Mutex
	// projectRoot is the directory holding the loaded project config, empty
	// when there is none. The current directory stands in for it then.
	projectRoot string
	// cachedFacts are the facts of projectRoot, nil until first needed.
	cachedFacts *projectFacts

	// worktreeIsolationDisabled: zero value (false) means isolation is ON,
	// so the default applies before any config is loaded.
	worktreeIsolationDisabled atomic.Bool
)

// SetWorktreeIsolation enables or disables per-worktree remote directories.
// Call after loading the project config; safe to call at any time because
// the final project name is computed per expansion.
func SetWorktreeIsolation(enabled bool) {
	worktreeIsolationDisabled.Store(!enabled)
}

// setProjectRoot makes dir, the directory holding the project config, the one
// ${PROJECT} and DetectWorktree describe, so they are the same from every
// directory of a project. An empty dir means there is no project config. Facts
// already cached for another directory are dropped, because something may have
// expanded ${PROJECT} before the config was found.
func setProjectRoot(dir string) {
	if dir != "" {
		// A relative --config path. If the current directory is unknown, the
		// path as given still leads there.
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
	}

	projectMu.Lock()
	defer projectMu.Unlock()
	if dir == projectRoot {
		return
	}
	projectRoot = dir
	cachedFacts = nil
}

// resetProjectCache clears the project root and its facts. Test hook only.
func resetProjectCache() {
	projectMu.Lock()
	defer projectMu.Unlock()
	projectRoot = ""
	cachedFacts = nil
	worktreeIsolationDisabled.Store(false)
}

// gitOutput runs git in dir (the current directory when empty) and returns
// its trimmed output.
func gitOutput(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// DetectWorktree reports whether the project is in a linked git worktree. The
// project is the directory holding the loaded project config, or the current
// directory without one. Returns the zero value outside a git repository.
func DetectWorktree() WorktreeInfo {
	projectMu.Lock()
	root := projectRoot
	projectMu.Unlock()
	return detectWorktreeIn(root)
}

// detectWorktreeIn is DetectWorktree for dir (the current directory when
// empty).
func detectWorktreeIn(dir string) WorktreeInfo {
	paths, ok := gitPathsIn(dir)
	if !ok {
		return WorktreeInfo{}
	}

	if sameDir(paths.gitDir, paths.commonDir) {
		// Main checkout: --git-dir and --git-common-dir are the same .git
		return WorktreeInfo{TopLevel: paths.topLevel}
	}

	return WorktreeInfo{
		IsLinked: true,
		Name:     sanitizeWorktreeName(filepath.Base(paths.topLevel)),
		TopLevel: paths.topLevel,
	}
}

// GitCommonDir returns the git directory shared by every worktree of the
// clone containing dir, or "" outside a git checkout.
func GitCommonDir(dir string) string {
	paths, _ := gitPathsIn(dir)
	return paths.commonDir
}

// gitPaths is where git keeps a checkout and its data. gitDir is the
// checkout's own, commonDir the one it shares with the clone's other worktrees.
type gitPaths struct {
	gitDir    string
	commonDir string
	topLevel  string
}

// gitPathsIn returns the paths of the checkout containing dir (the current
// directory when empty). ok is false outside a git checkout.
func gitPathsIn(dir string) (paths gitPaths, ok bool) {
	out, err := gitOutput(dir, "rev-parse", "--git-dir", "--git-common-dir", "--show-toplevel")
	if err != nil {
		return gitPaths{}, false
	}
	lines := strings.Split(out, "\n")
	if len(lines) < 3 {
		return gitPaths{}, false
	}
	return gitPaths{
		gitDir:    gitPathFrom(dir, strings.TrimSpace(lines[0])),
		commonDir: gitPathFrom(dir, strings.TrimSpace(lines[1])),
		topLevel:  strings.TrimSpace(lines[2]),
	}, true
}

// gitPathFrom returns a path git printed while running in dir as one that
// works from the current directory. A relative path is joined as text, without
// filepath.Join's cleaning: git's ".." is relative to the real directory, so
// when dir is a symlink only the OS can resolve it.
func gitPathFrom(dir, path string) string {
	if dir == "" || filepath.IsAbs(path) {
		return path
	}
	return dir + string(filepath.Separator) + path
}

// sameDir reports whether a and b are the same directory, whatever symlinks
// lead to them. If either can't be read, it compares the paths as text.
func sameDir(a, b string) bool {
	aInfo, aErr := os.Stat(a)
	bInfo, bErr := os.Stat(b)
	if aErr == nil && bErr == nil {
		return os.SameFile(aInfo, bInfo)
	}
	return absOrClean(a) == absOrClean(b)
}

// absOrClean returns path as a cleaned absolute path, or only cleaned when the
// current directory is unknown.
func absOrClean(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return filepath.Clean(path)
}

// sanitizeWorktreeName restricts a worktree basename to filesystem- and
// shell-safe characters for use in remote directory names.
func sanitizeWorktreeName(name string) string {
	var b strings.Builder
	for _, c := range name {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '.', c == '_', c == '-':
			b.WriteRune(c)
		default:
			b.WriteRune('-')
		}
	}
	const maxLen = 40
	s := b.String()
	if len(s) > maxLen {
		s = s[:maxLen]
	}
	return s
}

// loadProjectFacts returns the project's name and worktree info, computing
// them on first use.
func loadProjectFacts() projectFacts {
	projectMu.Lock()
	defer projectMu.Unlock()
	if cachedFacts == nil {
		cachedFacts = &projectFacts{
			baseName: projectBaseNameIn(projectRoot),
			worktree: detectWorktreeIn(projectRoot),
		}
	}
	return *cachedFacts
}

// projectBaseNameIn names the project whose config is in root (empty without
// a project config): the git repo's name, else the directory's.
func projectBaseNameIn(root string) string {
	name := getGitRepoName(root)
	if name == "" {
		name = projectDirName(root)
	}
	switch name {
	case "", ".", "..", string(filepath.Separator):
		// Not a directory name of its own (a project in /, for one). It would
		// make ~/rr/${PROJECT} the parent of every project, or a directory
		// above that, and a sync deletes what isn't its own.
		return fallbackProjectName
	}
	return name
}

// projectDirName returns root's own name, or the current directory's when root
// is empty. Empty when the current directory is unknown.
func projectDirName(root string) string {
	if root != "" {
		return filepath.Base(root)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return filepath.Base(cwd)
}

// getProject returns the project name for ${PROJECT} expansion.
// Priority: git repo name > project root's directory name > current
// directory's name (only without a project config). In a linked git worktree with
// worktree isolation enabled (the default), the name is suffixed with the
// worktree basename ("repo@branch-dir") so each worktree syncs to its own
// remote directory instead of clobbering the main checkout's.
func getProject() string {
	facts := loadProjectFacts()
	if facts.worktree.IsLinked && !worktreeIsolationDisabled.Load() && facts.worktree.Name != "" {
		return facts.baseName + "@" + facts.worktree.Name
	}
	return facts.baseName
}

// ProjectName returns the expanded ${PROJECT} value for the project's tree
// ("<repo>" in the main checkout, "<repo>@<worktree>" in a linked worktree
// when isolation is on).
func ProjectName() string {
	return getProject()
}

// ProjectBaseName returns the repository name without any worktree suffix.
func ProjectBaseName() string {
	return loadProjectFacts().baseName
}

// ListWorktreeNames returns the sanitized basenames of every worktree of the
// repository containing dir (main checkout included). ok is false when git
// could not list them, in which case callers must not treat any remote
// directory as stale.
func ListWorktreeNames(dir string) (names map[string]bool, ok bool) {
	cmd := exec.Command("git", "-C", dir, "worktree", "list", "--porcelain")
	out, err := cmd.Output()
	if err != nil {
		return nil, false
	}
	names = make(map[string]bool)
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.HasPrefix(line, "worktree ") {
			continue
		}
		path := strings.TrimSpace(strings.TrimPrefix(line, "worktree "))
		if path == "" {
			continue
		}
		names[sanitizeWorktreeName(filepath.Base(path))] = true
	}
	return names, true
}

// getGitRepoName extracts the name of the repository containing dir from git
// remote origin.
func getGitRepoName(dir string) string {
	// Try to get remote URL
	url, err := gitOutput(dir, "remote", "get-url", "origin")
	if err == nil {
		if name := extractRepoName(url); name != "" {
			return name
		}
	}

	// No git remote, or one that names no repo (a clone of /path/to/repo/.git):
	// name it after the main checkout's directory.
	return mainCheckoutName(dir)
}

// mainCheckoutName returns the directory name of the main checkout of dir's
// repository, the same from every linked worktree (--show-toplevel would give
// the worktree's own directory). Empty outside a git repository.
func mainCheckoutName(dir string) string {
	out, err := gitOutput(dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	commonDir := filepath.Clean(out)
	if err != nil || !filepath.IsAbs(commonDir) {
		// git older than 2.31 has no --path-format. rev-parse echoes an
		// unknown flag and exits 0, so the output (not the exit code) tells:
		// fall back to the current checkout's directory.
		return checkoutName(dir)
	}
	base := filepath.Base(commonDir)
	if base == ".git" {
		// <main checkout>/.git
		return filepath.Base(filepath.Dir(commonDir))
	}
	if strings.HasSuffix(base, ".git") && isBareRepository(dir) {
		// A bare repository ("repo.git"). A separate git dir can be named
		// "x.git" too, so the suffix alone doesn't say.
		return strings.TrimSuffix(base, ".git")
	}
	// A git dir stored elsewhere (--separate-git-dir, a submodule's
	// .git/modules/<name>) is named for the store, not the project: use the
	// current checkout's directory, as before.
	return checkoutName(dir)
}

// isBareRepository reports whether dir's repository is bare.
func isBareRepository(dir string) bool {
	out, err := gitOutput(dir, "rev-parse", "--is-bare-repository")
	return err == nil && out == "true"
}

// checkoutName returns the directory name of the checkout containing dir (a
// linked worktree's own directory). Empty outside a git repository.
func checkoutName(dir string) string {
	top, err := gitOutput(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return ""
	}
	return filepath.Base(top)
}

// extractRepoName parses repo name from various git URL formats.
func extractRepoName(url string) string {
	// Handle SSH URLs: git@github.com:user/repo.git
	if strings.Contains(url, ":") && !strings.Contains(url, "://") {
		parts := strings.Split(url, ":")
		if len(parts) == 2 {
			path := parts[1]
			return strings.TrimSuffix(filepath.Base(path), ".git")
		}
	}

	// Handle HTTPS URLs: https://github.com/user/repo.git
	// and other URL formats
	name := filepath.Base(url)
	return strings.TrimSuffix(name, ".git")
}

// getUser returns the current username for ${USER} expansion.
func getUser() string {
	// Try USER env var first (most common)
	if user := os.Getenv("USER"); user != "" {
		return user
	}

	// Try LOGNAME (POSIX standard)
	if user := os.Getenv("LOGNAME"); user != "" {
		return user
	}

	// Try USERNAME (Windows)
	if user := os.Getenv("USERNAME"); user != "" {
		return user
	}

	// Last resort: whoami command
	cmd := exec.Command("whoami")
	out, err := cmd.Output()
	if err != nil {
		return "user"
	}
	return strings.TrimSpace(string(out))
}

// getHome returns the home directory for ${HOME} expansion.
func getHome() string {
	if home, err := os.UserHomeDir(); err == nil {
		return home
	}

	// Fallback to HOME env var
	if home := os.Getenv("HOME"); home != "" {
		return home
	}

	return "~"
}
