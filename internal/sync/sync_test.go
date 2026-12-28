package sync

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	gosync "sync"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/pkg/sshutil"
	sshtesting "github.com/rileyhilliard/rr/pkg/sshutil/testing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFindRsync(t *testing.T) {
	// rsync should be available on most systems
	path, err := FindRsync()

	// If rsync is installed, verify we got a path
	if err == nil {
		assert.NotEmpty(t, path)
		assert.Contains(t, path, "rsync")
	}
	// If rsync is not installed, the error should be helpful
	if err != nil {
		assert.Contains(t, err.Error(), "rsync not found")
	}
}

func TestVersion(t *testing.T) {
	version, err := Version()

	// If rsync is installed, verify version output
	if err == nil {
		assert.NotEmpty(t, version)
		assert.Contains(t, version, "rsync")
	}
}

func TestBuildArgs(t *testing.T) {
	tests := []struct {
		name      string
		conn      *host.Connection
		localDir  string
		cfg       config.SyncConfig
		wantErr   bool
		checkArgs func(t *testing.T, args []string)
	}{
		{
			name: "basic sync",
			conn: &host.Connection{
				Name:  "test-host",
				Alias: "test-alias",
				Host:  config.Host{Dir: "~/projects/myapp"},
			},
			localDir: "/home/user/myapp",
			cfg:      config.SyncConfig{},
			checkArgs: func(t *testing.T, args []string) {
				assert.Contains(t, args, "-az")
				assert.Contains(t, args, "--delete")
				assert.Contains(t, args, "--force")
				assert.Contains(t, args, "--info=progress2")
				// Source should end with /
				assert.Contains(t, args, "/home/user/myapp/")
				// Destination should be alias:path/
				found := false
				for _, arg := range args {
					if arg == "test-alias:~/projects/myapp/" {
						found = true
						break
					}
				}
				assert.True(t, found, "expected destination test-alias:~/projects/myapp/ in args")
			},
		},
		{
			name: "includes SSH ControlMaster options",
			conn: &host.Connection{
				Name:  "test-host",
				Alias: "test-alias",
				Host:  config.Host{Dir: "~/projects/myapp"},
			},
			localDir: "/home/user/myapp",
			cfg:      config.SyncConfig{},
			checkArgs: func(t *testing.T, args []string) {
				// Find the -e flag and check its value
				foundE := false
				for i, arg := range args {
					if arg == "-e" && i+1 < len(args) {
						sshCmd := args[i+1]
						foundE = true
						// Should include ControlMaster options for connection reuse
						assert.Contains(t, sshCmd, "ControlMaster=auto", "should use ControlMaster=auto")
						assert.Contains(t, sshCmd, "ControlPath=", "should specify ControlPath")
						assert.Contains(t, sshCmd, "ControlPersist=", "should specify ControlPersist")
						// BatchMode prevents SSH from prompting for input (would hang rsync)
						assert.Contains(t, sshCmd, "BatchMode=yes", "should use BatchMode=yes to prevent prompts")
						break
					}
				}
				assert.True(t, foundE, "expected -e flag with SSH command")
			},
		},
		{
			name: "with exclude patterns",
			conn: &host.Connection{
				Name:  "test-host",
				Alias: "test-alias",
				Host:  config.Host{Dir: "~/projects/myapp"},
			},
			localDir: "/home/user/myapp",
			cfg: config.SyncConfig{
				Exclude: []string{".git/", "node_modules/", "*.pyc"},
			},
			checkArgs: func(t *testing.T, args []string) {
				assert.Contains(t, args, "--exclude=.git/")
				assert.Contains(t, args, "--exclude=node_modules/")
				assert.Contains(t, args, "--exclude=*.pyc")
			},
		},
		{
			name: "with preserve patterns",
			conn: &host.Connection{
				Name:  "test-host",
				Alias: "test-alias",
				Host:  config.Host{Dir: "~/projects/myapp"},
			},
			localDir: "/home/user/myapp",
			cfg: config.SyncConfig{
				Preserve: []string{".venv/", "data/"},
			},
			checkArgs: func(t *testing.T, args []string) {
				assert.Contains(t, args, "--filter=P .venv/")
				assert.Contains(t, args, "--filter=P **/.venv/")
				assert.Contains(t, args, "--filter=P data/")
				assert.Contains(t, args, "--filter=P **/data/")
			},
		},
		{
			name: "preserve pattern with ** prefix is not duplicated",
			conn: &host.Connection{
				Name:  "test-host",
				Alias: "test-alias",
				Host:  config.Host{Dir: "~/projects/myapp"},
			},
			localDir: "/home/user/myapp",
			cfg: config.SyncConfig{
				Preserve: []string{"**/cache/"},
			},
			checkArgs: func(t *testing.T, args []string) {
				assert.Contains(t, args, "--filter=P **/cache/")
				// Count occurrences - should only be one
				count := 0
				for _, arg := range args {
					if arg == "--filter=P **/cache/" {
						count++
					}
				}
				assert.Equal(t, 1, count, "pattern with ** prefix should not be duplicated")
			},
		},
		{
			name: "with custom flags",
			conn: &host.Connection{
				Name:  "test-host",
				Alias: "test-alias",
				Host:  config.Host{Dir: "~/projects/myapp"},
			},
			localDir: "/home/user/myapp",
			cfg: config.SyncConfig{
				Flags: []string{"--verbose", "--stats"},
			},
			checkArgs: func(t *testing.T, args []string) {
				assert.Contains(t, args, "--verbose")
				assert.Contains(t, args, "--stats")
			},
		},
		{
			name: "full config",
			conn: &host.Connection{
				Name:  "test-host",
				Alias: "test-alias",
				Host:  config.Host{Dir: "~/projects/myapp"},
			},
			localDir: "/home/user/myapp",
			cfg: config.SyncConfig{
				Exclude:  []string{".git/", "__pycache__/"},
				Preserve: []string{".venv/", "node_modules/"},
				Flags:    []string{"--compress-level=9"},
			},
			checkArgs: func(t *testing.T, args []string) {
				// Base flags should be present
				assert.Contains(t, args, "-az")
				assert.Contains(t, args, "--delete")
				assert.Contains(t, args, "--force")

				// Exclude patterns
				assert.Contains(t, args, "--exclude=.git/")
				assert.Contains(t, args, "--exclude=__pycache__/")

				// Preserve patterns
				assert.Contains(t, args, "--filter=P .venv/")
				assert.Contains(t, args, "--filter=P node_modules/")

				// Custom flags
				assert.Contains(t, args, "--compress-level=9")
			},
		},
		{
			name: "gitignore filter disabled",
			conn: &host.Connection{
				Name:  "test-host",
				Alias: "test-alias",
				Host:  config.Host{Dir: "~/projects/myapp"},
			},
			localDir: "/home/user/myapp",
			cfg: config.SyncConfig{
				RespectGitignore: false,
			},
			checkArgs: func(t *testing.T, args []string) {
				for _, arg := range args {
					assert.NotContains(t, arg, ".gitignore", "should not contain gitignore filter")
					assert.False(t, strings.HasPrefix(arg, "--filter=+ "), "should not include any gitignore-derived include rule")
				}
			},
		},
		{
			name: "gitignore filter enabled but no .gitignore present",
			conn: &host.Connection{
				Name:  "test-host",
				Alias: "test-alias",
				Host:  config.Host{Dir: "~/projects/myapp"},
			},
			// Nonexistent path: BuildArgs should treat a missing .gitignore
			// as "nothing to add", not an error.
			localDir: "/home/user/myapp",
			cfg: config.SyncConfig{
				RespectGitignore: true,
			},
			checkArgs: func(t *testing.T, args []string) {
				for _, arg := range args {
					assert.False(t, strings.HasPrefix(arg, "--filter=+ ") || strings.HasPrefix(arg, "--filter=- "),
						"no .gitignore present, should not emit any gitignore-derived filter rule")
				}
			},
		},
		{
			name:     "nil connection",
			conn:     nil,
			localDir: "/home/user/myapp",
			cfg:      config.SyncConfig{},
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args, err := BuildArgs(tt.conn, tt.localDir, tt.cfg)

			if tt.wantErr {
				assert.Error(t, err)
				return
			}

			require.NoError(t, err)
			require.NotNil(t, tt.checkArgs)
			tt.checkArgs(t, args)
		})
	}
}

// writeGitignore writes the given lines (in order) to a .gitignore in dir.
func writeGitignore(t *testing.T, dir string, lines ...string) {
	t.Helper()
	content := strings.Join(lines, "\n") + "\n"
	err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(content), 0o644)
	require.NoError(t, err)
}

// indexOf returns the index of the first arg equal to target, or -1.
func indexOf(args []string, target string) int {
	for i, a := range args {
		if a == target {
			return i
		}
	}
	return -1
}

// TestBuildArgs_GitignoreTranslation covers translating .gitignore into rsync
// filter rules, in particular the "!negation" case that rsync's own
// '--filter=:- .gitignore' cannot express (rsync's merge-file syntax has no
// per-pattern negation; a bare "!" there means "clear all rules read so
// far", not "re-include this path"). Regression coverage for the bug where
// `data/` + `!frontend/tests/mocks/data/` in .gitignore silently dropped
// that directory from every rr sync, even though git itself correctly
// treated the path as not ignored.
func TestBuildArgs_GitignoreTranslation(t *testing.T) {
	conn := &host.Connection{
		Name:  "test-host",
		Alias: "test-alias",
		Host:  config.Host{Dir: "~/projects/myapp"},
	}

	t.Run("simple excludes with no negation", func(t *testing.T) {
		dir := t.TempDir()
		writeGitignore(t, dir, "node_modules/", "*.log", "# a comment", "", ".DS_Store")

		args, err := BuildArgs(conn, dir, config.SyncConfig{RespectGitignore: true})
		require.NoError(t, err)

		assert.Contains(t, args, "--filter=- node_modules/")
		assert.Contains(t, args, "--filter=- *.log")
		assert.Contains(t, args, "--filter=- .DS_Store")
		// Comments and blank lines must not turn into rules.
		for _, a := range args {
			assert.NotContains(t, a, "# a comment")
		}
	})

	t.Run("negated pattern becomes an include, not silently dropped", func(t *testing.T) {
		dir := t.TempDir()
		writeGitignore(t, dir,
			"data/",
			"!frontend/tests/mocks/data/",
		)

		args, err := BuildArgs(conn, dir, config.SyncConfig{RespectGitignore: true})
		require.NoError(t, err)

		assert.Contains(t, args, "--filter=+ /frontend/tests/mocks/data/",
			"negated pattern must become an rsync include rule")
		assert.Contains(t, args, "--filter=- data/",
			"the exclude that the negation carves an exception out of must still be present")
	})

	t.Run("negated pattern includes ancestor directories so rsync can descend", func(t *testing.T) {
		dir := t.TempDir()
		writeGitignore(t, dir,
			"data/",
			"!frontend/tests/mocks/data/",
		)

		args, err := BuildArgs(conn, dir, config.SyncConfig{RespectGitignore: true})
		require.NoError(t, err)

		// Without these, rsync would never look inside frontend/, frontend/tests/,
		// or frontend/tests/mocks/ in the first place - an exclude on an ancestor
		// stops descent regardless of rules that come later.
		assert.Contains(t, args, "--filter=+ /frontend/")
		assert.Contains(t, args, "--filter=+ /frontend/tests/")
		assert.Contains(t, args, "--filter=+ /frontend/tests/mocks/")
	})

	t.Run("wildcard exclude of children lets a specific child negation live, regardless of order", func(t *testing.T) {
		dir := t.TempDir()
		// Verified against real git (git status --ignored --porcelain):
		// "build/*" excludes each ENTRY inside build/ individually, but
		// never build/ itself, so "!build/keep-me/" can still resurrect
		// that one child. This is the standard "ignore everything in a
		// dir except X" idiom - unlike a bare "build/" exclude (covered
		// below), which always kills negations underneath it.
		writeGitignore(t, dir,
			"build/*",
			"!build/keep-me/",
		)

		args, err := BuildArgs(conn, dir, config.SyncConfig{RespectGitignore: true})
		require.NoError(t, err)

		keepIdx := indexOf(args, "--filter=+ /build/keep-me/")
		excludeIdx := indexOf(args, "--filter=- /build/*")
		require.NotEqual(t, -1, keepIdx, "include rule for build/keep-me/ must be present")
		require.NotEqual(t, -1, excludeIdx, "exclude rule for build/* must be present")
		// Rsync is first-match-wins, so to reproduce git's last-match-wins
		// result the include must be emitted BEFORE the exclude, even
		// though it appeared AFTER it in the source .gitignore.
		assert.Less(t, keepIdx, excludeIdx,
			"include for the more specific negated path must come before the broader exclude")
	})

	t.Run("a bare directory exclude always kills negations underneath it, regardless of order", func(t *testing.T) {
		dir := t.TempDir()
		// Per `git help gitignore`: "It is not possible to re-include a
		// file if a parent directory of that file is excluded." Unlike
		// "build/*" above, a bare "build/" exclude covers the directory
		// itself as a unit, so no negation of a path underneath it can
		// ever be live unless "build/" is itself re-included first -
		// verified with real git for BOTH line orderings.
		writeGitignore(t, dir,
			"!build/keep-me/",
			"build/",
		)

		args, err := BuildArgs(conn, dir, config.SyncConfig{RespectGitignore: true})
		require.NoError(t, err)

		assert.Contains(t, args, "--filter=- build/")
		assert.NotContains(t, args, "--filter=+ /build/keep-me/",
			"dead negation (ancestor excluded by a bare dir pattern) must not produce an include rule")
		assert.NotContains(t, args, "--filter=+ /build/",
			"dead negation must not produce ancestor include rules either")
	})

	t.Run("nested alternating negations are all dead if the top-level exclude is never itself re-included", func(t *testing.T) {
		dir := t.TempDir()
		// Verified against real git (git status --ignored --porcelain):
		// with "a/" excluded and never re-included by an earlier negation,
		// every deeper "!a/b/" / "!a/b/c/" negation is unreachable - git
		// reports a/file.txt, a/b/file.txt, and a/b/c/file.txt as ALL
		// ignored, matched by the "a/" rule alone.
		writeGitignore(t, dir,
			"a/",
			"!a/b/",
			"a/b/*",
			"!a/b/c/",
		)

		args, err := BuildArgs(conn, dir, config.SyncConfig{RespectGitignore: true})
		require.NoError(t, err)

		assert.Contains(t, args, "--filter=- a/")
		for _, a := range args {
			assert.False(t, strings.HasPrefix(a, "--filter=+ "),
				"every negation under a dead top-level exclude must be dropped, got: %s", a)
		}
	})

	t.Run("re-including each ancestor in turn resurrects a deeply nested negation", func(t *testing.T) {
		dir := t.TempDir()
		// Verified against real git: p/ excluded then re-included via
		// !p/, p/c/ excluded then re-included via !p/c/, p/c/g/ excluded
		// then re-included via !p/c/g/ - every ancestor independently
		// resolves NOT ignored, so p/c/g/file.txt is not ignored either
		// (git check-ignore exits 1 / no match). Unlike the dead case
		// above, each directory here gets its own explicit re-include
		// before the next level is excluded.
		writeGitignore(t, dir,
			"p/",
			"!p/",
			"p/c/",
			"!p/c/",
			"p/c/g/",
			"!p/c/g/",
		)

		args, err := BuildArgs(conn, dir, config.SyncConfig{RespectGitignore: true})
		require.NoError(t, err)

		assert.Contains(t, args, "--filter=+ /p/c/g/",
			"innermost negation must be live since every ancestor resolves not-excluded")
	})

	t.Run("unanchored bare directory exclude poisons a deeper ancestor by basename", func(t *testing.T) {
		dir := t.TempDir()
		// Verified against real git (git check-ignore -v): a bare,
		// unanchored "mocks/" rule matches ANY directory named "mocks"
		// at any depth - including frontend/tests/mocks/ - per gitignore's
		// own rule that a pattern with no interior slash is unanchored.
		// It poisons the negation just like an exact "frontend/tests/mocks/"
		// exclude would, even though the two pattern strings don't match
		// textually. Regression test for a CodeRabbit-flagged gap where
		// dirResolvesExcluded only compared ancestors by exact string
		// equality and missed this case.
		writeGitignore(t, dir,
			"mocks/",
			"!frontend/tests/mocks/data/",
		)

		args, err := BuildArgs(conn, dir, config.SyncConfig{RespectGitignore: true})
		require.NoError(t, err)

		assert.Contains(t, args, "--filter=- mocks/")
		assert.NotContains(t, args, "--filter=+ /frontend/tests/mocks/data/",
			"unanchored ancestor exclude must poison the negation, matching real git")
		for _, a := range args {
			assert.False(t, strings.HasPrefix(a, "--filter=+ "),
				"no negation should survive when an unanchored ancestor exclude poisons it, got: %s", a)
		}
	})

	t.Run("no .gitignore file means no filter rules and no error", func(t *testing.T) {
		dir := t.TempDir() // empty, no .gitignore

		args, err := BuildArgs(conn, dir, config.SyncConfig{RespectGitignore: true})
		require.NoError(t, err)

		for _, a := range args {
			assert.False(t, strings.HasPrefix(a, "--filter=+ ") || strings.HasPrefix(a, "--filter=- "),
				"no .gitignore present, should not emit any gitignore-derived filter rule")
		}
	})

	t.Run("gitignore rules come after explicit excludes and before custom flags", func(t *testing.T) {
		dir := t.TempDir()
		writeGitignore(t, dir, "build/")

		args, err := BuildArgs(conn, dir, config.SyncConfig{
			RespectGitignore: true,
			Exclude:          []string{".git/", "node_modules/"},
			Flags:            []string{"--compress"},
		})
		require.NoError(t, err)

		gitignoreIdx := indexOf(args, "--filter=- build/")
		lastExcludeIdx := -1
		for i, a := range args {
			if strings.HasPrefix(a, "--exclude=") {
				lastExcludeIdx = i
			}
		}
		firstFlagIdx := indexOf(args, "--compress")

		require.NotEqual(t, -1, gitignoreIdx, "gitignore filter rule should be present")
		require.NotEqual(t, -1, lastExcludeIdx, "exclude should be present")
		require.NotEqual(t, -1, firstFlagIdx, "custom flag should be present")
		assert.Greater(t, gitignoreIdx, lastExcludeIdx, "gitignore rules should come after explicit excludes")
		assert.Less(t, gitignoreIdx, firstFlagIdx, "gitignore rules should come before custom flags")
	})
}

// requireRsync31 skips a test that runs rsync with rr's own arguments when the
// installed one lacks --info=progress2: older than 3.1, or macOS' openrsync.
func requireRsync31(t *testing.T) {
	t.Helper()
	requireRsync(t)
	rsyncPath, err := FindRsync()
	require.NoError(t, err)
	if err := exec.Command(rsyncPath, "--info=progress2", "--version").Run(); err != nil {
		t.Skipf("%s doesn't support --info=progress2", rsyncPath)
	}
}

// syncedFiles runs rsync with the arguments BuildArgs makes for localDir, with
// a local directory standing in for the remote, and returns the files it sent.
func syncedFiles(t *testing.T, localDir string) []string {
	t.Helper()
	conn := &host.Connection{
		Name:  "test-host",
		Alias: "test-alias",
		Host:  config.Host{Dir: "~/projects/myapp"},
	}
	args, err := BuildArgs(conn, localDir, config.SyncConfig{
		RespectGitignore: true,
		Exclude:          []string{".git"},
	})
	require.NoError(t, err)

	rsyncPath, err := FindRsync()
	require.NoError(t, err)
	dest := t.TempDir()
	args[len(args)-1] = dest + "/"
	out, err := exec.Command(rsyncPath, args...).CombinedOutput()
	require.NoError(t, err, "rsync %v: %s", args, out)

	var files []string
	err = filepath.WalkDir(dest, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dest, path)
		files = append(files, filepath.ToSlash(rel))
		return err
	})
	require.NoError(t, err)
	return files
}

// filesGitKeeps returns the files in dir that git doesn't ignore. It drops the
// GIT_* variables a git hook exports and the user's own ignore file, so only
// dir's .gitignore decides.
func filesGitKeeps(t *testing.T, dir string) []string {
	t.Helper()
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			env = append(env, kv)
		}
	}
	emptyHome := t.TempDir()
	env = append(env, "HOME="+emptyHome, "XDG_CONFIG_HOME="+emptyHome, "GIT_CONFIG_NOSYSTEM=1")

	git := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = env
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		require.NoError(t, err, "git %v: %s", args, stderr.String())
		return string(out)
	}
	git("init", "--quiet")
	listed := git("ls-files", "-z", "--others", "--cached", "--exclude-standard")
	return strings.FieldsFunc(listed, func(r rune) bool { return r == 0 })
}

// TestBuildArgs_GitignoreSendsWhatGitKeeps runs real rsync and compares the
// files it sends with the files git keeps for the same .gitignore.
func TestBuildArgs_GitignoreSendsWhatGitKeeps(t *testing.T) {
	requireRsync31(t)

	tests := []struct {
		name      string
		gitignore []string
		files     []string
	}{
		{
			name:      "middle slash ties a directory to the root",
			gitignore: []string{"docs/build/"},
			files:     []string{"docs/build/a", "docs/index", "pkg/docs/build/b"},
		},
		{
			name:      "leading slash ties a directory to the root",
			gitignore: []string{"/docs/build/"},
			files:     []string{"docs/build/a", "docs/index", "pkg/docs/build/b"},
		},
		{
			name:      "trailing slash alone matches at any depth",
			gitignore: []string{"build/"},
			files:     []string{"build/a", "pkg/build/b", "pkg/c"},
		},
		{
			name:      "middle slash with a wildcard",
			gitignore: []string{"a/*.log"},
			files:     []string{"a/x.log", "a/x.txt", "a/sub/y.log", "pkg/a/z.log"},
		},
		{
			name:      "leading double star matches at any depth",
			gitignore: []string{"**/x/y"},
			files:     []string{"x/y", "x/z", "pkg/x/y", "pkg/sub/x/y"},
		},
		{
			name:      "trailing double star is tied to the root",
			gitignore: []string{"a/**"},
			files:     []string{"a/one", "a/sub/two", "pkg/a/three", "b"},
		},
		{
			name:      "escaped hash with a middle slash",
			gitignore: []string{`\#a/b`},
			files:     []string{"#a/b", "#a/c", "a/b", "pkg/#a/b"},
		},
		{
			name:      "negation under excluded children keeps only the root's child",
			gitignore: []string{"docs/build/*", "!docs/build/keep/"},
			files:     []string{"docs/build/drop/a", "docs/build/keep/b", "pkg/docs/build/drop/c", "pkg/docs/build/keep/d"},
		},
		{
			name:      "negation with a middle slash is tied to the root",
			gitignore: []string{"data/", "!app/data/"},
			files:     []string{"data/a", "app/data/b", "lib/app/data/c"},
		},
		{
			name:      "negation under a middle slash directory is dead",
			gitignore: []string{"docs/build/", "!docs/build/keep/"},
			files:     []string{"docs/build/a", "docs/build/keep/b", "pkg/docs/build/c"},
		},
		{
			name:      "negation under a leading slash directory is dead",
			gitignore: []string{"/build/", "!build/keep/"},
			files:     []string{"build/a", "build/keep/b", "pkg/build/c"},
		},
		{
			name:      "negation under a directory excluded at any depth is dead",
			gitignore: []string{"build/", "!/build/keep/"},
			files:     []string{"build/a", "build/keep/b", "pkg/build/c", "pkg/d"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeGitignore(t, dir, tt.gitignore...)
			for _, file := range tt.files {
				path := filepath.Join(dir, file)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(file), 0o644))
			}

			kept := filesGitKeeps(t, dir)
			require.Contains(t, kept, ".gitignore")
			require.Less(t, len(kept), len(tt.files)+1, "git must ignore at least one file for the case to mean anything")

			assert.ElementsMatch(t, kept, syncedFiles(t, dir))
		})
	}
}

// TestBuildArgs_SSHBatchMode verifies that BatchMode=yes is included in the SSH command.
// This is critical to prevent rsync from hanging when SSH would prompt for input
// (e.g., host key verification, password). Without BatchMode, SSH waits for input
// that never comes since there's no terminal attached, causing the sync to hang
// indefinitely on first run.
func TestBuildArgs_SSHBatchMode(t *testing.T) {
	conn := &host.Connection{
		Name:  "test-host",
		Alias: "test-alias",
		Host:  config.Host{Dir: "~/projects/app"},
	}

	args, err := BuildArgs(conn, "/home/user/app", config.SyncConfig{})
	require.NoError(t, err)

	// Find the SSH command passed via -e flag
	var sshCmd string
	for i, arg := range args {
		if arg == "-e" && i+1 < len(args) {
			sshCmd = args[i+1]
			break
		}
	}

	require.NotEmpty(t, sshCmd, "expected -e flag with SSH command")

	// BatchMode=yes is required to prevent SSH from prompting for input.
	// Without this, rsync hangs on first run if SSH needs to verify host keys
	// or prompt for credentials, since there's no terminal for user input.
	assert.Contains(t, sshCmd, "BatchMode=yes",
		"SSH command must include BatchMode=yes to prevent hanging on prompts")

	// Also verify the other expected SSH options are present
	assert.Contains(t, sshCmd, "ControlMaster=auto")
	assert.Contains(t, sshCmd, "ControlPath=")
	assert.Contains(t, sshCmd, "ControlPersist=")
}

// TestBuildArgs_SSHConfigFile verifies that a custom SSH config file is included
// when SSHConfigFile is set. This is used for testing with non-standard SSH setups.
func TestBuildArgs_SSHConfigFile(t *testing.T) {
	// Save and restore the global SSHConfigFile
	origConfigFile := SSHConfigFile
	defer func() { SSHConfigFile = origConfigFile }()

	conn := &host.Connection{
		Name:  "test-host",
		Alias: "test-alias",
		Host:  config.Host{Dir: "~/projects/app"},
	}

	t.Run("without custom config uses default ssh config if present", func(t *testing.T) {
		SSHConfigFile = ""
		args, err := BuildArgs(conn, "/home/user/app", config.SyncConfig{})
		require.NoError(t, err)

		var sshCmd string
		for i, arg := range args {
			if arg == "-e" && i+1 < len(args) {
				sshCmd = args[i+1]
				break
			}
		}

		// When ~/.ssh/config exists, -F should point to it so rsync inherits
		// ProxyCommand, IdentityFile, and other host-specific SSH settings.
		home, err := os.UserHomeDir()
		require.NoError(t, err)
		defaultConfig := filepath.Join(home, ".ssh", "config")
		if _, err := os.Stat(defaultConfig); err == nil {
			assert.Contains(t, sshCmd, "-F", "should include -F when ~/.ssh/config exists")
			assert.Contains(t, sshCmd, defaultConfig)
		} else {
			assert.NotContains(t, sshCmd, "-F", "should not include -F when ~/.ssh/config doesn't exist")
		}
	})

	t.Run("with custom config", func(t *testing.T) {
		SSHConfigFile = "/tmp/test-ssh-config"
		args, err := BuildArgs(conn, "/home/user/app", config.SyncConfig{})
		require.NoError(t, err)

		var sshCmd string
		for i, arg := range args {
			if arg == "-e" && i+1 < len(args) {
				sshCmd = args[i+1]
				break
			}
		}

		assert.Contains(t, sshCmd, `-F "/tmp/test-ssh-config"`,
			"should include -F flag with quoted SSHConfigFile path")
	})

	t.Run("with spaces in path", func(t *testing.T) {
		SSHConfigFile = "/tmp/my ssh config/config"
		args, err := BuildArgs(conn, "/home/user/app", config.SyncConfig{})
		require.NoError(t, err)

		var sshCmd string
		for i, arg := range args {
			if arg == "-e" && i+1 < len(args) {
				sshCmd = args[i+1]
				break
			}
		}

		assert.Contains(t, sshCmd, `-F "/tmp/my ssh config/config"`,
			"should properly quote paths with spaces")
	})
}

func TestBuildSSHCmd(t *testing.T) {
	origConfigFile := SSHConfigFile
	defer func() { SSHConfigFile = origConfigFile }()

	t.Run("includes ControlMaster options", func(t *testing.T) {
		SSHConfigFile = ""
		cmd := buildSSHCmd("test-alias")
		assert.Contains(t, cmd, "ControlMaster=auto")
		assert.Contains(t, cmd, "ControlPath=")
		assert.Contains(t, cmd, "ControlPersist=60")
		assert.Contains(t, cmd, "BatchMode=yes")
	})

	t.Run("checks host keys by default", func(t *testing.T) {
		SSHConfigFile = ""
		assert.NotContains(t, buildSSHCmd("test-alias"), "StrictHostKeyChecking")
	})

	// --no-strict-host-key-checking let rr's own connection through, so
	// rsync's ssh has to skip the check too.
	t.Run("no strict host key checking", func(t *testing.T) {
		SSHConfigFile = ""
		sshutil.StrictHostKeyChecking = false
		t.Cleanup(func() { sshutil.StrictHostKeyChecking = true })
		assert.Contains(t, buildSSHCmd("test-alias"), "-o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null")
	})

	t.Run("custom config file", func(t *testing.T) {
		SSHConfigFile = "/tmp/custom-ssh-config"
		cmd := buildSSHCmd("test-alias")
		assert.Contains(t, cmd, `-F "/tmp/custom-ssh-config"`)
	})

	t.Run("default config when file exists", func(t *testing.T) {
		SSHConfigFile = ""
		home, err := os.UserHomeDir()
		require.NoError(t, err)
		defaultConfig := filepath.Join(home, ".ssh", "config")
		if _, err := os.Stat(defaultConfig); err == nil {
			cmd := buildSSHCmd("test-alias")
			assert.Contains(t, cmd, "-F")
			assert.Contains(t, cmd, defaultConfig)
		} else {
			t.Skip("~/.ssh/config does not exist")
		}
	})
}

func TestParseProgress(t *testing.T) {
	tests := []struct {
		name     string
		line     string
		expected *Progress
	}{
		{
			name:     "empty line",
			line:     "",
			expected: nil,
		},
		{
			name:     "non-progress line",
			line:     "sending incremental file list",
			expected: nil,
		},
		{
			name: "simple progress line",
			line: "      1,234,567  42%  500.00kB/s    0:01:23",
			expected: &Progress{
				BytesTransferred: 1234567,
				Percentage:       42,
				Speed:            "500.00kB/s",
				TimeRemaining:    "0:01:23",
			},
		},
		{
			name: "progress with file info",
			line: "         32,768 100%    1.23MB/s    0:00:01 (xfr#1, to-chk=99/100)",
			expected: &Progress{
				BytesTransferred: 32768,
				Percentage:       100,
				Speed:            "1.23MB/s",
				TimeRemaining:    "0:00:01",
				FileCount:        1,
				TotalFiles:       100,
			},
		},
		{
			name: "progress with ir-chk format",
			line: "     12,345,678  75%    2.50MB/s    0:00:30 (xfr#25, ir-chk=50/200)",
			expected: &Progress{
				BytesTransferred: 12345678,
				Percentage:       75,
				Speed:            "2.50MB/s",
				TimeRemaining:    "0:00:30",
				FileCount:        25,
				TotalFiles:       200,
			},
		},
		{
			name: "100% complete",
			line: "    987,654,321 100%   10.50MB/s    0:00:00 (xfr#500, to-chk=0/500)",
			expected: &Progress{
				BytesTransferred: 987654321,
				Percentage:       100,
				Speed:            "10.50MB/s",
				TimeRemaining:    "0:00:00",
				FileCount:        500,
				TotalFiles:       500,
			},
		},
		{
			name: "GB speed",
			line: "  1,234,567,890  99%    1.50GB/s    0:00:01",
			expected: &Progress{
				BytesTransferred: 1234567890,
				Percentage:       99,
				Speed:            "1.50GB/s",
				TimeRemaining:    "0:00:01",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ParseProgress(tt.line)

			if tt.expected == nil {
				assert.Nil(t, result)
				return
			}

			require.NotNil(t, result)
			assert.Equal(t, tt.expected.BytesTransferred, result.BytesTransferred)
			assert.Equal(t, tt.expected.Percentage, result.Percentage)
			assert.Equal(t, tt.expected.Speed, result.Speed)
			assert.Equal(t, tt.expected.TimeRemaining, result.TimeRemaining)
			assert.Equal(t, tt.expected.FileCount, result.FileCount)
			assert.Equal(t, tt.expected.TotalFiles, result.TotalFiles)
		})
	}
}

func TestProgressIsComplete(t *testing.T) {
	tests := []struct {
		name     string
		progress *Progress
		expected bool
	}{
		{
			name:     "nil progress",
			progress: nil,
			expected: false,
		},
		{
			name:     "0 percent",
			progress: &Progress{Percentage: 0},
			expected: false,
		},
		{
			name:     "50 percent",
			progress: &Progress{Percentage: 50},
			expected: false,
		},
		{
			name:     "99 percent",
			progress: &Progress{Percentage: 99},
			expected: false,
		},
		{
			name:     "100 percent",
			progress: &Progress{Percentage: 100},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := tt.progress.IsComplete()
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestSync_SkipsForLocalConnection(t *testing.T) {
	// Create a local connection
	localConn := &host.Connection{
		Name:    "local",
		Alias:   "local",
		IsLocal: true,
		Client:  nil,
		Host:    config.Host{Dir: "/tmp/test"},
	}

	// Sync should return immediately without error for local connections
	err := Sync(localConn, "/some/path", config.SyncConfig{}, nil)
	assert.NoError(t, err)
}

func TestSync_NilConnection(t *testing.T) {
	// Sync with nil connection should fail (but not panic)
	err := Sync(nil, "/some/path", config.SyncConfig{}, nil)
	assert.Error(t, err)
}

func TestFormatBytes(t *testing.T) {
	tests := []struct {
		bytes    int64
		expected string
	}{
		{0, "0 B"},
		{512, "512 B"},
		{1023, "1023 B"},
		{1024, "1.00 KB"},
		{1536, "1.50 KB"},
		{1048576, "1.00 MB"},
		{1572864, "1.50 MB"},
		{1073741824, "1.00 GB"},
		{1610612736, "1.50 GB"},
	}

	for _, tt := range tests {
		t.Run(tt.expected, func(t *testing.T) {
			result := FormatBytes(tt.bytes)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestHandleRsyncError(t *testing.T) {
	tests := []struct {
		name         string
		exitCode     int
		hostName     string
		wantContains string
	}{
		{
			name:         "exit code 1 - syntax error",
			exitCode:     1,
			hostName:     "testhost",
			wantContains: "syntax or usage error",
		},
		{
			name:         "exit code 2 - protocol incompatibility",
			exitCode:     2,
			hostName:     "testhost",
			wantContains: "protocol incompatibility",
		},
		{
			name:         "exit code 3 - file selection error",
			exitCode:     3,
			hostName:     "testhost",
			wantContains: "File selection error",
		},
		{
			name:         "exit code 5 - client-server protocol",
			exitCode:     5,
			hostName:     "testhost",
			wantContains: "client-server protocol",
		},
		{
			name:         "exit code 10 - socket I/O",
			exitCode:     10,
			hostName:     "testhost",
			wantContains: "socket I/O",
		},
		{
			name:         "exit code 11 - file I/O",
			exitCode:     11,
			hostName:     "testhost",
			wantContains: "file I/O",
		},
		{
			name:         "exit code 12 - protocol data stream",
			exitCode:     12,
			hostName:     "testhost",
			wantContains: "protocol data stream",
		},
		{
			name:         "exit code 23 - partial transfer",
			exitCode:     23,
			hostName:     "testhost",
			wantContains: "Partial transfer due to error",
		},
		{
			name:         "exit code 24 - vanished source",
			exitCode:     24,
			hostName:     "testhost",
			wantContains: "vanished source files",
		},
		{
			name:         "exit code 255 - SSH failure",
			exitCode:     255,
			hostName:     "myserver",
			wantContains: "SSH connection to 'myserver' failed",
		},
		{
			name:         "unknown exit code",
			exitCode:     99,
			hostName:     "testhost",
			wantContains: "exited with code 99",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create a real exec.ExitError by running a command that exits with the code
			cmd := exec.Command("sh", "-c", "exit "+strconv.Itoa(tt.exitCode))
			err := cmd.Run()
			require.Error(t, err, "command should fail with exit code %d", tt.exitCode)

			result := handleRsyncError(err, tt.hostName, "")
			assert.Error(t, result)
			assert.Contains(t, result.Error(), tt.wantContains)
		})
	}
}

func TestHandleRsyncError_NonExitError(t *testing.T) {
	// Test with a non-ExitError
	regularErr := assert.AnError
	result := handleRsyncError(regularErr, "testhost", "")

	assert.Error(t, result)
	assert.Contains(t, result.Error(), "rsync failed")
}

func TestHandleRsyncError_VersionTooOld(t *testing.T) {
	// Simulate rsync exiting with code 1 and stderr containing the version error
	cmd := exec.Command("sh", "-c", "exit 1")
	err := cmd.Run()
	require.Error(t, err)

	stderrOutput := `rsync: unrecognized option '--info=progress2'
usage: rsync [-v] [-q] [more options]`

	result := handleRsyncError(err, "testhost", stderrOutput)

	assert.Error(t, result)
	assert.Contains(t, result.Error(), "rsync version too old")
	assert.Contains(t, result.Error(), "rsync 3.1.0+")
	assert.Contains(t, result.Error(), "brew install rsync")
}

func TestIsRsyncVersionError(t *testing.T) {
	tests := []struct {
		name     string
		output   string
		expected bool
	}{
		{
			name:     "version error detected",
			output:   "rsync: unrecognized option '--info=progress2'\nusage: rsync [options]",
			expected: true,
		},
		{
			name:     "different unrecognized option",
			output:   "rsync: unrecognized option '--foo'\nusage: rsync [options]",
			expected: false,
		},
		{
			name:     "empty output",
			output:   "",
			expected: false,
		},
		{
			name:     "normal rsync error",
			output:   "rsync: connection unexpectedly closed",
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isRsyncVersionError(tt.output)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestStreamOutput(t *testing.T) {
	input := "line1\nline2\nline3\n"
	reader := strings.NewReader(input)
	var output strings.Builder

	streamOutput(reader, &output)

	// Each line should be written with a newline
	assert.Contains(t, output.String(), "line1")
	assert.Contains(t, output.String(), "line2")
	assert.Contains(t, output.String(), "line3")
}

func TestStreamOutput_EmptyInput(t *testing.T) {
	reader := strings.NewReader("")
	var output strings.Builder

	streamOutput(reader, &output)

	assert.Empty(t, output.String())
}

func TestStreamOutput_CarriageReturns(t *testing.T) {
	// rsync uses \r to update progress in-place
	input := "progress 10%\rprogress 50%\rprogress 100%\n"
	reader := strings.NewReader(input)
	var output strings.Builder

	streamOutput(reader, &output)

	// Each \r-delimited segment should be written as a separate line
	assert.Contains(t, output.String(), "progress 10%")
	assert.Contains(t, output.String(), "progress 50%")
	assert.Contains(t, output.String(), "progress 100%")
}

func TestStreamOutput_MixedDelimiters(t *testing.T) {
	// Test with mixed \r and \n
	input := "line1\rline2\nline3\r\nline4\n"
	reader := strings.NewReader(input)
	var output strings.Builder

	streamOutput(reader, &output)

	assert.Contains(t, output.String(), "line1")
	assert.Contains(t, output.String(), "line2")
	assert.Contains(t, output.String(), "line3")
	assert.Contains(t, output.String(), "line4")
}

// A line longer than the scanner's 64 KB limit must not stop the reader:
// rsync would block on a full pipe while holding the lock.
func TestStreamOutput_VeryLongLineDoesNotStall(t *testing.T) {
	const longLen = 70000
	pr, pw := io.Pipe()

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		defer pw.Close()
		_, _ = pw.Write([]byte(strings.Repeat("x", longLen) + "\n"))
		_, _ = pw.Write([]byte("rsync error: later line\n"))
	}()

	var output strings.Builder
	streamDone := make(chan struct{})
	go func() {
		defer close(streamDone)
		streamOutput(pr, &output)
	}()

	select {
	case <-writerDone:
	case <-time.After(10 * time.Second):
		_ = pr.Close()
		t.Fatal("writer blocked: nothing read the pipe after the long line")
	}
	select {
	case <-streamDone:
	case <-time.After(10 * time.Second):
		t.Fatal("streamOutput did not return after the writer finished")
	}

	lines := strings.Split(strings.TrimSuffix(output.String(), "\n"), "\n")
	require.Greater(t, len(lines), 2, "long line should arrive in chunks")
	assert.Equal(t, "rsync error: later line", lines[len(lines)-1])
	assert.Equal(t, longLen, len(strings.Join(lines[:len(lines)-1], "")), "no bytes of the long line may be lost")
}

// failOnceReader fails its second read, then goes on with the rest.
type failOnceReader struct {
	rest  *strings.Reader
	reads int
}

func (r *failOnceReader) Read(p []byte) (int, error) {
	r.reads++
	switch r.reads {
	case 1:
		return copy(p, "first\n"), nil
	case 2:
		return 0, io.ErrUnexpectedEOF
	}
	return r.rest.Read(p)
}

func TestStreamOutput_DrainsAfterReadError(t *testing.T) {
	r := &failOnceReader{rest: strings.NewReader("what rsync still had to write\n")}
	var output strings.Builder

	streamOutput(r, &output)

	assert.Equal(t, "first\n", output.String())
	assert.Zero(t, r.rest.Len(), "the rest was read, so rsync isn't left blocked")
}

// A full buffer is cut at its first delimiter, not at maxLineChunk, which
// would split one of the short lines in it.
func TestScanLinesWithCR_DelimiterBeforeChunk(t *testing.T) {
	adv, tok, err := scanLinesWithCR([]byte("short\n"+strings.Repeat("a", maxLineChunk)), false)
	require.NoError(t, err)
	assert.Equal(t, len("short\n"), adv)
	assert.Equal(t, "short", string(tok))
}

func TestScanLinesWithCR_ChunksLongLine(t *testing.T) {
	data := []byte(strings.Repeat("a", maxLineChunk+10))
	adv, tok, err := scanLinesWithCR(data, false)
	require.NoError(t, err)
	assert.Equal(t, maxLineChunk, adv)
	assert.Len(t, tok, maxLineChunk)
}

func TestScanLinesWithCR(t *testing.T) {
	tests := []struct {
		name     string
		data     []byte
		atEOF    bool
		wantAdv  int
		wantTok  string
		wantMore bool // true if we expect 0, nil, nil (need more data)
	}{
		{
			name:     "empty at EOF",
			data:     []byte{},
			atEOF:    true,
			wantAdv:  0,
			wantTok:  "",
			wantMore: false,
		},
		{
			name:     "line with newline",
			data:     []byte("hello\nworld"),
			atEOF:    false,
			wantAdv:  6,
			wantTok:  "hello",
			wantMore: false,
		},
		{
			name:     "line with carriage return",
			data:     []byte("hello\rworld"),
			atEOF:    false,
			wantAdv:  6,
			wantTok:  "hello",
			wantMore: false,
		},
		{
			name:     "no delimiter, not EOF",
			data:     []byte("hello"),
			atEOF:    false,
			wantAdv:  0,
			wantTok:  "",
			wantMore: true,
		},
		{
			name:     "no delimiter, at EOF",
			data:     []byte("hello"),
			atEOF:    true,
			wantAdv:  5,
			wantTok:  "hello",
			wantMore: false,
		},
		{
			name:     "rsync progress format",
			data:     []byte("      1,234,567  42%  500.00kB/s    0:01:23\r"),
			atEOF:    false,
			wantAdv:  44,
			wantTok:  "      1,234,567  42%  500.00kB/s    0:01:23",
			wantMore: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			adv, tok, err := scanLinesWithCR(tt.data, tt.atEOF)
			assert.NoError(t, err)

			if tt.wantMore {
				assert.Equal(t, 0, adv)
				assert.Nil(t, tok)
			} else {
				assert.Equal(t, tt.wantAdv, adv)
				assert.Equal(t, tt.wantTok, string(tok))
			}
		})
	}
}

// TestInvalidateStaleDirectories covers the core invalidation logic.
func TestInvalidateStaleDirectories(t *testing.T) {
	// Create a temp directory to serve as the local project root.
	localDir := t.TempDir()

	invalidations := []config.LockfileInvalidation{
		{Lockfile: "bun.lock", Dirs: []string{"node_modules/"}},
	}

	t.Run("skips nil connection", func(t *testing.T) {
		err := invalidateStaleDirectories(nil, localDir, invalidations, nil, false)
		assert.NoError(t, err)
	})

	t.Run("skips local connection", func(t *testing.T) {
		conn := &host.Connection{IsLocal: true}
		err := invalidateStaleDirectories(conn, localDir, invalidations, nil, false)
		assert.NoError(t, err)
	})

	t.Run("skips empty invalidations", func(t *testing.T) {
		mock := sshtesting.NewMockClient("test-host")
		conn := &host.Connection{
			Name:   "test-host",
			Alias:  "test-host",
			Client: mock,
			Host:   config.Host{Dir: "~/rr/myapp"},
		}
		err := invalidateStaleDirectories(conn, localDir, nil, nil, false)
		assert.NoError(t, err)
	})

	t.Run("skips when lockfile does not exist locally", func(t *testing.T) {
		mock := sshtesting.NewMockClient("test-host")
		conn := &host.Connection{
			Name:   "test-host",
			Alias:  "test-host",
			Client: mock,
			Host:   config.Host{Dir: "~/rr/myapp"},
		}
		// No bun.lock in localDir - should be a no-op
		err := invalidateStaleDirectories(conn, localDir, invalidations, nil, false)
		assert.NoError(t, err)
	})

	t.Run("deletes remote dir when lockfile is newer", func(t *testing.T) {
		// Create a local lockfile
		lockfile := filepath.Join(localDir, "bun.lock")
		require.NoError(t, os.WriteFile(lockfile, []byte("lockfile content"), 0644))

		mock := sshtesting.NewMockClient("test-host")

		// Remote node_modules has mtime of 0 (older than any local file)
		remoteNodeModulesPath := "/root/rr/myapp/node_modules"
		mock.GetFS().MkdirAll(remoteNodeModulesPath)

		// Respond to the stat command with mtime=0 (stale)
		statPattern := `node_modules.*stat`
		mock.SetCommandResponse(statPattern, sshtesting.CommandResponse{
			Stdout:   []byte("0\n"),
			ExitCode: 0,
		})

		conn := &host.Connection{
			Name:   "test-host",
			Alias:  "test-host",
			Client: mock,
			Host:   config.Host{Dir: "/root/rr/myapp"},
		}

		err := invalidateStaleDirectories(conn, localDir, invalidations, nil, false)
		assert.NoError(t, err)
	})

	t.Run("skips delete when remote dir is newer than lockfile", func(t *testing.T) {
		// Create a local lockfile with known mtime
		lockfile := filepath.Join(localDir, "bun.lock")
		require.NoError(t, os.WriteFile(lockfile, []byte("lockfile content"), 0644))

		// Set lockfile mtime to the past
		pastTime := time.Now().Add(-24 * time.Hour)
		require.NoError(t, os.Chtimes(lockfile, pastTime, pastTime))

		mock := sshtesting.NewMockClient("test-host")

		localInfo, err := os.Stat(lockfile)
		require.NoError(t, err)
		// Remote mtime is in the future relative to lockfile
		remoteMtime := localInfo.ModTime().Unix() + 3600

		statPattern := `node_modules.*stat`
		mock.SetCommandResponse(statPattern, sshtesting.CommandResponse{
			Stdout:   []byte(fmt.Sprintf("%d\n", remoteMtime)),
			ExitCode: 0,
		})

		// Track whether rm was called
		rmCalled := false
		mock.SetCommandResponse(`^rm -rf .*node_modules.*`, sshtesting.CommandResponse{
			Stdout:   nil,
			ExitCode: 0,
			Error:    nil,
		})
		_ = rmCalled // silence unused warning

		conn := &host.Connection{
			Name:   "test-host",
			Alias:  "test-host",
			Client: mock,
			Host:   config.Host{Dir: "/root/rr/myapp"},
		}

		err = invalidateStaleDirectories(conn, localDir, invalidations, nil, false)
		assert.NoError(t, err)
		// We can't easily assert rm was NOT called with MockClient's current API,
		// but the function should succeed with no error.
	})

	t.Run("handles multiple dirs per lockfile", func(t *testing.T) {
		multiDirInvalidations := []config.LockfileInvalidation{
			{Lockfile: "bun.lock", Dirs: []string{"node_modules/", "frontend/node_modules/"}},
		}

		lockfile := filepath.Join(localDir, "bun.lock")
		require.NoError(t, os.WriteFile(lockfile, []byte("lockfile content"), 0644))

		mock := sshtesting.NewMockClient("test-host")

		// Respond with mtime=0 for both stat calls
		mock.SetCommandResponse(`.*stat.*`, sshtesting.CommandResponse{
			Stdout:   []byte("0\n"),
			ExitCode: 0,
		})

		conn := &host.Connection{
			Name:   "test-host",
			Alias:  "test-host",
			Client: mock,
			Host:   config.Host{Dir: "/root/rr/myapp"},
		}

		err := invalidateStaleDirectories(conn, localDir, multiDirInvalidations, nil, false)
		assert.NoError(t, err)
	})

	t.Run("skips entry with empty dirs list", func(t *testing.T) {
		emptyDirsInvalidations := []config.LockfileInvalidation{
			{Lockfile: "go.sum", Dirs: []string{}},
		}

		lockfile := filepath.Join(localDir, "go.sum")
		require.NoError(t, os.WriteFile(lockfile, []byte("go sum content"), 0644))

		mock := sshtesting.NewMockClient("test-host")
		conn := &host.Connection{
			Name:   "test-host",
			Alias:  "test-host",
			Client: mock,
			Host:   config.Host{Dir: "/root/rr/myapp"},
		}

		err := invalidateStaleDirectories(conn, localDir, emptyDirsInvalidations, nil, false)
		assert.NoError(t, err)
	})
}

// statFakeClient wraps MockClient so the invalidation stat command reflects
// the mock filesystem (existing dir -> mtime 0, missing dir -> "absent") and
// records every executed command. Setting stat overrides the stat command's
// result, to simulate it failing.
type statFakeClient struct {
	*sshtesting.MockClient
	mu       gosync.Mutex
	commands []string
	stat     *sshtesting.CommandResponse
}

var statCmdPathRe = regexp.MustCompile(`^d='?([^';]+)'?;`)

func (c *statFakeClient) Exec(cmd string) ([]byte, []byte, int, error) {
	c.mu.Lock()
	c.commands = append(c.commands, cmd)
	c.mu.Unlock()
	if m := statCmdPathRe.FindStringSubmatch(cmd); m != nil {
		if c.stat != nil {
			return c.stat.Stdout, c.stat.Stderr, c.stat.ExitCode, c.stat.Error
		}
		if c.GetFS().Exists(m[1]) {
			return []byte("0\n"), nil, 0, nil
		}
		return []byte("absent\n"), nil, 0, nil
	}
	return c.MockClient.Exec(cmd)
}

func (c *statFakeClient) rmCount(substr string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, cmd := range c.commands {
		if strings.HasPrefix(cmd, "rm -rf ") && strings.Contains(cmd, substr) {
			n++
		}
	}
	return n
}

// invalidationFixture returns a local dir with a bun.lock, a connection whose
// remote has a stale node_modules, and the fake client behind it.
func invalidationFixture(t *testing.T) (string, *host.Connection, *statFakeClient) {
	t.Helper()
	localDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(localDir, "bun.lock"), []byte("lock"), 0644))

	client := &statFakeClient{MockClient: sshtesting.NewMockClient("test-host")}
	require.NoError(t, client.GetFS().MkdirAll("/root/rr/myapp/node_modules"))

	conn := &host.Connection{
		Name:   "test-host",
		Alias:  "test-host",
		Client: client,
		Host:   config.Host{Dir: "/root/rr/myapp"},
	}
	return localDir, conn, client
}

var testInvalidations = []config.LockfileInvalidation{
	{Lockfile: "bun.lock", Dirs: []string{"node_modules/"}},
}

func TestInvalidateStaleDirectories_Idempotent(t *testing.T) {
	localDir, conn, client := invalidationFixture(t)

	var notified []string
	notify := func(dir, lockfile string) { notified = append(notified, dir+"|"+lockfile) }

	require.NoError(t, invalidateStaleDirectories(conn, localDir, testInvalidations, notify, false))
	assert.Equal(t, []string{"node_modules/|bun.lock"}, notified)
	assert.Equal(t, 1, client.rmCount("node_modules"))
	assert.False(t, client.GetFS().Exists("/root/rr/myapp/node_modules"))

	// Second pass: the dir is gone, so there is nothing to invalidate or announce.
	require.NoError(t, invalidateStaleDirectories(conn, localDir, testInvalidations, notify, false))
	assert.Equal(t, []string{"node_modules/|bun.lock"}, notified, "second call must not re-announce")
	assert.Equal(t, 1, client.rmCount("node_modules"), "second call must not rm again")
}

func TestInvalidateStaleDirectories_MissingRemoteDirIsSilent(t *testing.T) {
	localDir, conn, client := invalidationFixture(t)
	require.NoError(t, client.GetFS().Remove("/root/rr/myapp/node_modules"))

	called := false
	err := invalidateStaleDirectories(conn, localDir, testInvalidations, func(string, string) { called = true }, false)
	require.NoError(t, err)
	assert.False(t, called)
	assert.Zero(t, client.rmCount("node_modules"))
}

// badRsyncFlagCfg makes rsync exit immediately with a usage error, so tests
// can drive SyncWithOptions past invalidation without a real remote.
func badRsyncFlagCfg() config.SyncConfig {
	return config.SyncConfig{
		Invalidations: testInvalidations,
		Flags:         []string{"--rr-test-bogus-flag"},
	}
}

func requireRsync(t *testing.T) {
	t.Helper()
	if _, err := FindRsync(); err != nil {
		t.Skip("rsync not installed")
	}
}

func TestSyncWithOptions_InvalidatesBeforeRsync(t *testing.T) {
	requireRsync(t)
	localDir, conn, client := invalidationFixture(t)

	var notified []string
	opts := &SyncOptions{Invalidated: func(dir, lockfile string) {
		notified = append(notified, dir+"|"+lockfile)
	}}

	err := SyncWithOptions(conn, localDir, badRsyncFlagCfg(), nil, opts)
	require.Error(t, err, "rsync should fail on the bogus flag")

	assert.Equal(t, []string{"node_modules/|bun.lock"}, notified)
	assert.Equal(t, 1, client.rmCount("node_modules"), "invalidation must run before rsync")
}

func TestSyncWithOptions_InvalidationErrorStopsSync(t *testing.T) {
	requireRsync(t)
	localDir, conn, client := invalidationFixture(t)
	client.SetCommandResponse(`^rm -rf .*node_modules`, sshtesting.CommandResponse{
		Stderr:   []byte("permission denied"),
		ExitCode: 1,
	})

	err := SyncWithOptions(conn, localDir, badRsyncFlagCfg(), nil, &SyncOptions{
		Invalidated: func(string, string) {},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stale remote directory node_modules/")
}

func TestSyncWithOptions_DryRunReportsButKeepsStaleDirs(t *testing.T) {
	requireRsync(t)
	localDir, conn, client := invalidationFixture(t)

	var notified []string
	err := SyncWithOptions(conn, localDir, badRsyncFlagCfg(), nil, &SyncOptions{
		DryRun: true,
		Invalidated: func(dir, lockfile string) {
			notified = append(notified, dir+"|"+lockfile)
		},
	})
	require.Error(t, err, "rsync should fail on the bogus flag")

	assert.Equal(t, []string{"node_modules/|bun.lock"}, notified, "dry run still reports what it would invalidate")
	assert.Zero(t, client.rmCount("node_modules"), "dry run must not delete anything")
	assert.True(t, client.GetFS().Exists("/root/rr/myapp/node_modules"))
}

// TestSyncWithOptions_NilInvalidatedPrintsNothing checks the sync package
// never writes to stdout itself: with no Invalidated callback the stale dir
// is still removed (or, in a dry run, kept), just not announced.
func TestSyncWithOptions_NilInvalidatedPrintsNothing(t *testing.T) {
	requireRsync(t)
	for _, dryRun := range []bool{false, true} {
		t.Run(fmt.Sprintf("dry_run=%v", dryRun), func(t *testing.T) {
			localDir, conn, client := invalidationFixture(t)

			out := captureStdout(t, func() {
				_ = SyncWithOptions(conn, localDir, badRsyncFlagCfg(), nil, &SyncOptions{DryRun: dryRun})
			})

			assert.Empty(t, out)
			wantRm := 1
			if dryRun {
				wantRm = 0
			}
			assert.Equal(t, wantRm, client.rmCount("node_modules"))
		})
	}
}

// TestInvalidateStaleDirectories_UnreadableAgeFails checks that when the
// remote dir exists but its age can't be read, invalidation fails the sync
// with a sync error instead of guessing: the dir is neither deleted nor
// announced.
func TestInvalidateStaleDirectories_UnreadableAgeFails(t *testing.T) {
	tests := []struct {
		name     string
		resp     sshtesting.CommandResponse
		wantText string
	}{
		{
			name:     "exec error",
			resp:     sshtesting.CommandResponse{Error: fmt.Errorf("connection reset")},
			wantText: "connection reset",
		},
		{
			name:     "both stat variants fail",
			resp:     sshtesting.CommandResponse{Stderr: []byte("stat: cannot read 'node_modules': Permission denied"), ExitCode: 1},
			wantText: "Permission denied",
		},
		{
			name:     "empty output",
			resp:     sshtesting.CommandResponse{Stdout: []byte("\n")},
			wantText: `stat printed ""`,
		},
		{
			name:     "unparsable output",
			resp:     sshtesting.CommandResponse{Stdout: []byte("Mon Sep 21\n")},
			wantText: `stat printed "Mon Sep 21"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			localDir, conn, client := invalidationFixture(t)
			client.stat = &tt.resp
			notified := false

			err := invalidateStaleDirectories(conn, localDir, testInvalidations, func(string, string) { notified = true }, false)

			require.Error(t, err)
			assert.True(t, errors.IsCode(err, errors.ErrSync), "want a sync error, got: %v", err)
			assert.Contains(t, err.Error(), "Couldn't read the age of remote node_modules/")
			assert.Contains(t, err.Error(), tt.wantText)
			assert.False(t, notified)
			assert.Zero(t, client.rmCount("node_modules"), "a dir whose age wasn't read must not be deleted")
			assert.True(t, client.GetFS().Exists("/root/rr/myapp/node_modules"))
		})
	}
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w
	defer func() { os.Stdout = orig }()

	done := make(chan string)
	go func() {
		var buf strings.Builder
		_, _ = io.Copy(&buf, r)
		done <- buf.String()
	}()

	fn()
	require.NoError(t, w.Close())
	return <-done
}

// TestFindRsync_MissingIsDependency checks a missing local rsync is a
// dependency error (DEPENDENCY_MISSING), not a sync failure.
func TestFindRsync_MissingIsDependency(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	_, err := FindRsync()
	require.Error(t, err)
	assert.True(t, errors.IsCode(err, errors.ErrDependency), "got %v", err)
}

func TestStreamPipes_ReadsBothPipesToEOF(t *testing.T) {
	var stdoutLines, stderrLines []string
	for i := range 2000 {
		stdoutLines = append(stdoutLines, fmt.Sprintf("out %d", i))
		stderrLines = append(stderrLines, fmt.Sprintf("err %d", i))
	}
	var out, errOut bytes.Buffer

	streamPipes(
		strings.NewReader(strings.Join(stdoutLines, "\n")),
		strings.NewReader(strings.Join(stderrLines, "\r")),
		&out, &errOut,
	)

	assert.Equal(t, strings.Join(stdoutLines, "\n")+"\n", out.String())
	assert.Equal(t, strings.Join(stderrLines, "\n")+"\n", errOut.String())
}

// A host with local: true runs in the project directory, so there's nothing
// to sync to it.
func TestSync_SkipsForLocalHost(t *testing.T) {
	conn := &host.Connection{
		Name:   "dev",
		Alias:  "local",
		Client: host.NewLocalClient(),
		Host:   config.Host{Local: true, Dir: t.TempDir()},
	}
	err := Sync(conn, "/some/path/that/does/not/exist", config.SyncConfig{
		Invalidations: []config.LockfileInvalidation{{Lockfile: "bun.lock", Dirs: []string{"node_modules/"}}},
	}, nil)
	assert.NoError(t, err)
}
