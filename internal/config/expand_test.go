package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExpandRemote(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "empty string",
			input:    "",
			expected: "",
		},
		{
			name:     "HOME expands to tilde",
			input:    "${HOME}/rr/project",
			expected: "~/rr/project",
		},
		{
			name:     "PROJECT expands",
			input:    "~/rr/${PROJECT}",
			expected: "~/rr/" + getProject(), // Uses current project
		},
		{
			name:     "USER expands",
			input:    "/home/${USER}/rr",
			expected: "/home/" + os.Getenv("USER") + "/rr",
		},
		{
			name:     "tilde unchanged",
			input:    "~/projects/app",
			expected: "~/projects/app",
		},
		{
			name:     "absolute path unchanged",
			input:    "/opt/app/data",
			expected: "/opt/app/data",
		},
		{
			name:     "multiple variables",
			input:    "${HOME}/rr/${PROJECT}",
			expected: "~/rr/" + getProject(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ExpandRemote(tt.input)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestExpand_vs_ExpandRemote(t *testing.T) {
	// Expand should use local HOME
	localHome, _ := os.UserHomeDir()
	expandResult := Expand("${HOME}/test")
	assert.Equal(t, localHome+"/test", expandResult)

	// ExpandRemote should use ~ for remote shell expansion
	expandRemoteResult := ExpandRemote("${HOME}/test")
	assert.Equal(t, "~/test", expandRemoteResult)
}

func TestExpandArgs(t *testing.T) {
	tests := []struct {
		name      string
		run       string
		args      []string
		expected  string
		hasHolder bool
	}{
		{
			name:      "no placeholder no args",
			run:       "pytest tests/",
			args:      nil,
			expected:  "pytest tests/",
			hasHolder: false,
		},
		{
			name:      "no placeholder with args returns unchanged",
			run:       "pytest tests/",
			args:      []string{"-k", "foo"},
			expected:  "pytest tests/",
			hasHolder: false,
		},
		{
			name:      "placeholder mid pipeline",
			run:       "pytest {args} -n 4 | grep -v PASS",
			args:      []string{"tests/foo.py"},
			expected:  "pytest 'tests/foo.py' -n 4 | grep -v PASS",
			hasHolder: true,
		},
		{
			name:      "bare placeholder empty args",
			run:       "pytest {args} -n 4",
			args:      nil,
			expected:  "pytest  -n 4",
			hasHolder: true,
		},
		{
			name:      "default used when no args",
			run:       "pytest {args:-.} -n 4",
			args:      nil,
			expected:  "pytest . -n 4",
			hasHolder: true,
		},
		{
			name:      "default overridden by args",
			run:       "pytest {args:-.} -n 4",
			args:      []string{"tests/a.py", "tests/b.py"},
			expected:  "pytest 'tests/a.py' 'tests/b.py' -n 4",
			hasHolder: true,
		},
		{
			name:      "args are shell quoted",
			run:       "pytest {args}",
			args:      []string{"-k", "a b", "it's"},
			expected:  `pytest '-k' 'a b' 'it'\''s'`,
			hasHolder: true,
		},
		{
			name:      "multiple placeholders",
			run:       "echo {args} && pytest {args}",
			args:      []string{"x"},
			expected:  "echo 'x' && pytest 'x'",
			hasHolder: true,
		},
		{
			name:      "escaped placeholder stays literal",
			run:       "jq '{{args}}' file.json",
			args:      []string{"ignored"},
			expected:  "jq '{args}' file.json",
			hasHolder: false,
		},
		{
			name:      "empty default",
			run:       "pytest {args:-}",
			args:      nil,
			expected:  "pytest ",
			hasHolder: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, found := ExpandArgs(tt.run, tt.args)
			assert.Equal(t, tt.expected, got)
			assert.Equal(t, tt.hasHolder, found)
		})
	}
}

func TestSanitizeWorktreeName(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"plain name unchanged", "feature-x", "feature-x"},
		{"dots and underscores kept", "my.branch_2", "my.branch_2"},
		{"slashes and spaces replaced", "feat/US-123 fix", "feat-US-123-fix"},
		{"non-ascii replaced", "héllo", "h-llo"},
		{"capped at 40 chars", strings.Repeat("a", 50), strings.Repeat("a", 40)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, sanitizeWorktreeName(tt.input))
		})
	}
}

// clearGitEnv unsets GIT_* variables for the rest of the test. Git hooks
// (e.g. lefthook's pre-push running these tests) export GIT_DIR and friends;
// inherited, they point both the fixture's `git init` and the code under
// test at the developer's real repository, which then gets re-initialized
// as bare.
func clearGitEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		if k, _, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(k, "GIT_") {
			t.Setenv(k, "") // registers restore of the original value
			require.NoError(t, os.Unsetenv(k))
		}
	}
}

// setupWorktreeRepo builds a real git repo with one linked worktree and
// returns (mainDir, worktreeDir). The origin remote pins the repo name to
// "myrepo" so ${PROJECT} assertions are deterministic.
func setupWorktreeRepo(t *testing.T) (string, string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	clearGitEnv(t)

	base := t.TempDir()
	mainDir := filepath.Join(base, "myrepo")
	require.NoError(t, os.MkdirAll(mainDir, 0o755))

	git := func(dir string, args ...string) {
		t.Helper()
		full := append([]string{"-c", "user.name=test", "-c", "user.email=test@test", "-c", "commit.gpgsign=false"}, args...)
		cmd := exec.Command("git", full...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
	}

	git(mainDir, "init", "-q")
	git(mainDir, "remote", "add", "origin", "git@example.com:user/myrepo.git")
	require.NoError(t, os.WriteFile(filepath.Join(mainDir, "README"), []byte("x"), 0o644))
	git(mainDir, "add", "README")
	git(mainDir, "commit", "-q", "-m", "init")

	wtDir := filepath.Join(base, "myrepo-feature.x")
	git(mainDir, "worktree", "add", "-q", "-b", "feature-x", wtDir)

	return mainDir, wtDir
}

func TestDetectWorktree(t *testing.T) {
	mainDir, wtDir := setupWorktreeRepo(t)
	newProjectCache(t)

	t.Run("main checkout is not linked", func(t *testing.T) {
		t.Chdir(mainDir)
		wt := DetectWorktree()
		assert.False(t, wt.IsLinked)
		assert.Empty(t, wt.Name)
		wantTop, err := filepath.EvalSymlinks(mainDir)
		require.NoError(t, err)
		gotTop, err := filepath.EvalSymlinks(wt.TopLevel)
		require.NoError(t, err)
		assert.Equal(t, wantTop, gotTop)
	})

	t.Run("linked worktree detected with sanitized name", func(t *testing.T) {
		t.Chdir(wtDir)
		wt := DetectWorktree()
		assert.True(t, wt.IsLinked)
		assert.Equal(t, "myrepo-feature.x", wt.Name)
	})

	t.Run("outside a repo returns zero value", func(t *testing.T) {
		t.Chdir(t.TempDir())
		assert.Equal(t, WorktreeInfo{}, DetectWorktree())
	})
}

func TestGetProject_WorktreeIsolation(t *testing.T) {
	mainDir, wtDir := setupWorktreeRepo(t)

	t.Run("main checkout name is never suffixed", func(t *testing.T) {
		t.Chdir(mainDir)
		resetProjectCache()
		t.Cleanup(resetProjectCache)
		assert.Equal(t, "myrepo", getProject())
	})

	t.Run("linked worktree gets suffix by default", func(t *testing.T) {
		t.Chdir(wtDir)
		resetProjectCache()
		t.Cleanup(resetProjectCache)
		assert.Equal(t, "myrepo@myrepo-feature.x", getProject())
	})

	t.Run("SetWorktreeIsolation toggles after facts are cached", func(t *testing.T) {
		t.Chdir(wtDir)
		resetProjectCache()
		t.Cleanup(resetProjectCache)

		// Prime the facts cache with isolation on (mirrors LoadGlobal
		// running before the project config is read).
		assert.Equal(t, "myrepo@myrepo-feature.x", getProject())

		SetWorktreeIsolation(false)
		assert.Equal(t, "myrepo", getProject())

		SetWorktreeIsolation(true)
		assert.Equal(t, "myrepo@myrepo-feature.x", getProject())
	})
}

// Without an origin remote the name comes from the checkout directory. In a
// linked worktree that must still be the main checkout's directory: the
// worktree's own directory name would give every worktree a different
// unsuffixed name (isolation off no longer shares one remote dir), and two
// repos with same-named worktrees one shared name.
func TestGetProject_NoRemoteWorktreeUsesMainCheckoutName(t *testing.T) {
	mainDir, wtDir := setupWorktreeRepo(t)
	cmd := exec.Command("git", "remote", "remove", "origin")
	cmd.Dir = mainDir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)

	t.Run("main checkout", func(t *testing.T) {
		t.Chdir(mainDir)
		resetProjectCache()
		t.Cleanup(resetProjectCache)
		assert.Equal(t, "myrepo", getProject())
	})

	t.Run("linked worktree, isolation on", func(t *testing.T) {
		t.Chdir(wtDir)
		resetProjectCache()
		t.Cleanup(resetProjectCache)
		assert.Equal(t, "myrepo@myrepo-feature.x", getProject())
	})

	t.Run("linked worktree, isolation off", func(t *testing.T) {
		t.Chdir(wtDir)
		resetProjectCache()
		t.Cleanup(resetProjectCache)
		SetWorktreeIsolation(false)
		assert.Equal(t, "myrepo", getProject())
	})

	// git before 2.31 doesn't know --path-format: rev-parse echoes the flag
	// and exits 0, so the name must fall back instead of using that output.
	t.Run("git without --path-format", func(t *testing.T) {
		realGit, err := exec.LookPath("git")
		require.NoError(t, err)
		shimDir := t.TempDir()
		shim := "#!/bin/sh\n" +
			"if [ \"$1\" = rev-parse ] && [ \"$2\" = --path-format=absolute ]; then\n" +
			"  shift 2; echo --path-format=absolute; exec " + realGit + " rev-parse \"$@\"\n" +
			"fi\n" +
			"exec " + realGit + " \"$@\"\n"
		require.NoError(t, os.WriteFile(filepath.Join(shimDir, "git"), []byte(shim), 0o755))
		t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		t.Chdir(mainDir)
		resetProjectCache()
		t.Cleanup(resetProjectCache)
		assert.Equal(t, "myrepo", getProject())
	})
}

// A git dir stored elsewhere (--separate-git-dir) is named for the store, so a
// remote-less repo keeps its checkout directory's name.
func TestGetProject_NoRemoteSeparateGitDir(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	clearGitEnv(t)
	root := t.TempDir()
	checkout := filepath.Join(root, "myproj")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "store"), 0o755))
	cmd := exec.Command("git", "init", "--separate-git-dir="+filepath.Join(root, "store", "abc"), checkout)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)

	t.Chdir(checkout)
	resetProjectCache()
	t.Cleanup(resetProjectCache)
	assert.Equal(t, "myproj", getProject())

	// A separate git dir named like a bare repo ("store.git") isn't one.
	other := filepath.Join(root, "otherproj")
	cmd = exec.Command("git", "init", "--separate-git-dir="+filepath.Join(root, "store", "other.git"), other)
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)

	t.Chdir(other)
	resetProjectCache()
	assert.Equal(t, "otherproj", getProject())
}

// TestLoad_WorktreeIsolationEscapeHatch is the end-to-end regression test:
// a project config with worktree_isolation: false must yield the unsuffixed
// remote dir even though expansion could have happened earlier with the
// default (on) setting.
func TestLoad_WorktreeIsolationEscapeHatch(t *testing.T) {
	_, wtDir := setupWorktreeRepo(t)
	t.Chdir(wtDir)
	resetProjectCache()
	t.Cleanup(resetProjectCache)

	// Default: isolation on, suffixed name.
	assert.Equal(t, "~/rr/myrepo@myrepo-feature.x", ExpandRemote("~/rr/${PROJECT}"))

	cfgPath := filepath.Join(wtDir, ".rr.yaml")
	content := "version: 1\nhost: mini\nsync:\n  worktree_isolation: false\n"
	require.NoError(t, os.WriteFile(cfgPath, []byte(content), 0o644))

	cfg, err := Load(cfgPath)
	require.NoError(t, err)
	require.NotNil(t, cfg.Sync.WorktreeIsolation)
	assert.False(t, *cfg.Sync.WorktreeIsolation)

	// The escape hatch must apply to expansions after project load.
	assert.Equal(t, "~/rr/myrepo", ExpandRemote("~/rr/${PROJECT}"))
}

func TestListWorktreeNames(t *testing.T) {
	mainDir, wtDir := setupWorktreeRepo(t)

	t.Run("lists the main checkout and every linked worktree", func(t *testing.T) {
		names, ok := ListWorktreeNames(mainDir)
		require.True(t, ok)
		assert.True(t, names["myrepo"], "main checkout: %v", names)
		assert.True(t, names["myrepo-feature.x"], "linked worktree: %v", names)
	})

	t.Run("same set from inside a linked worktree", func(t *testing.T) {
		names, ok := ListWorktreeNames(wtDir)
		require.True(t, ok)
		assert.True(t, names["myrepo"])
		assert.True(t, names["myrepo-feature.x"])
	})

	t.Run("not ok outside a repo, so nothing is judged stale", func(t *testing.T) {
		names, ok := ListWorktreeNames(t.TempDir())
		assert.False(t, ok)
		assert.Nil(t, names)
	})
}

// newProjectCache isolates a test from project facts other tests cached.
func newProjectCache(t *testing.T) {
	t.Helper()
	resetProjectCache()
	t.Cleanup(resetProjectCache)
}

// mkdirs creates root/rel and returns its path.
func mkdirs(t *testing.T, root, rel string) string {
	t.Helper()
	dir := filepath.Join(root, rel)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	return dir
}

// Outside git, the name has to come from the project, not from where rr was
// started: two projects' src/ directories would otherwise share ~/rr/src, and
// a sync of one deletes the other's files there.
func TestLoadResolved_ProjectNameOutsideGit(t *testing.T) {
	tests := []struct {
		name string
		cwd  string
		want string
	}{
		{name: "project root", cwd: "myapp", want: "~/rr/myapp"},
		{name: "subdirectory", cwd: "myapp/src", want: "~/rr/myapp"},
		{name: "nested subdirectory", cwd: "myapp/src/deep", want: "~/rr/myapp"},
		{name: "no project config uses the current directory", cwd: "plain/src", want: "~/rr/src"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			base := t.TempDir()
			cwd := mkdirs(t, base, tt.cwd)
			writeRRYAML(t, mkdirs(t, base, "myapp"))
			t.Chdir(cwd)
			newProjectCache(t)
			// Something may expand ${PROJECT} before the project config
			// loads. That answer must not outlive the load.
			ExpandRemote("~/rr/${PROJECT}")

			_, err := LoadResolved("")
			require.NoError(t, err)

			assert.Equal(t, tt.want, ExpandRemote("~/rr/${PROJECT}"))
		})
	}
}

// A project loaded earlier in the process doesn't name a directory that has
// no project config.
func TestLoadResolved_NoProjectConfigDropsEarlierProject(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	base := t.TempDir()
	config := writeRRYAML(t, mkdirs(t, base, "myapp"))
	t.Chdir(mkdirs(t, base, "plain"))
	newProjectCache(t)

	_, err := LoadResolved(config)
	require.NoError(t, err)
	require.Equal(t, "myapp", ProjectName())

	_, err = LoadResolved("")
	require.NoError(t, err)
	assert.Equal(t, "plain", ProjectName())
}

// --config picks the project, so the name and the worktree come from the
// directory holding that file, not from the repo rr was started in. Prune
// lists the worktrees of the same directory: a name from another repo would
// make it judge that repo's remote directories by the wrong worktrees.
func TestLoadResolved_ExplicitConfigFromAnotherRepo(t *testing.T) {
	base := gitRepo(t)
	other := filepath.Join(base, "other")
	initRepo(t, other)
	otherWorktree := filepath.Join(base, "other-wt")
	git(t, other, "worktree", "add", "-q", "-b", "wt", otherWorktree)

	// Beside the repos rather than inside base, which is a repo itself.
	outside, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	plain := mkdirs(t, outside, "plain")
	writeRRYAML(t, plain)
	repo := filepath.Join(outside, "myrepo")
	initRepo(t, repo)
	writeRRYAML(t, repo)
	worktree := filepath.Join(outside, "myrepo-wt")
	git(t, repo, "worktree", "add", "-q", "-b", "wt", worktree)
	writeRRYAML(t, worktree)

	tests := []struct {
		name         string
		root         string
		want         string
		wantWorktree WorktreeInfo
	}{
		{name: "outside git", root: plain, want: "plain"},
		{name: "main checkout", root: repo, want: "myrepo", wantWorktree: WorktreeInfo{TopLevel: repo}},
		{name: "linked worktree", root: worktree, want: "myrepo@myrepo-wt",
			wantWorktree: WorktreeInfo{IsLinked: true, Name: "myrepo-wt", TopLevel: worktree}},
	}
	for _, tt := range tests {
		for _, relative := range []bool{false, true} {
			name := tt.name + ", absolute path"
			if relative {
				name = tt.name + ", relative path"
			}
			t.Run(name, func(t *testing.T) {
				t.Chdir(otherWorktree)
				newProjectCache(t)
				explicit := filepath.Join(tt.root, ConfigFileName)
				if relative {
					var err error
					explicit, err = filepath.Rel(otherWorktree, explicit)
					require.NoError(t, err)
				}

				_, err := LoadResolved(explicit)
				require.NoError(t, err)

				assert.Equal(t, tt.want, ProjectName())
				assert.Equal(t, tt.wantWorktree, DetectWorktree())
			})
		}
	}
}

// A config that doesn't parse still says which project this is, so rr doctor
// shows where it syncs rather than where the current directory would.
func TestLoad_InvalidConfigStillNamesProject(t *testing.T) {
	base := t.TempDir()
	config := filepath.Join(mkdirs(t, base, "myapp"), ConfigFileName)
	require.NoError(t, os.WriteFile(config, []byte("version: [1\n"), 0o644))
	t.Chdir(mkdirs(t, base, "myapp/src"))
	newProjectCache(t)
	require.Equal(t, "~/rr/src", ExpandRemote("~/rr/${PROJECT}"), "named before the config is found")

	_, err := Load(config)
	require.Error(t, err)

	assert.Equal(t, "myapp", ProjectName())
}

// worktree_isolation: false belongs to the project that sets it. If isolation
// stayed off for the next project, a worktree of that one would sync over its
// main checkout's remote directory.
func TestLoadResolved_WorktreeIsolationDoesNotCarryOver(t *testing.T) {
	setup := func(t *testing.T) (isolationOff, worktree string) {
		t.Helper()
		parent := filepath.Dir(gitRepo(t))
		repo := filepath.Join(parent, "myrepo")
		initRepo(t, repo)
		worktree = filepath.Join(parent, "feature")
		git(t, repo, "worktree", "add", "-q", "-b", "feature", worktree)

		isolationOff = filepath.Join(mkdirs(t, parent, "shared"), ConfigFileName)
		require.NoError(t, os.WriteFile(isolationOff,
			[]byte("version: 1\nsync:\n  worktree_isolation: false\n"), 0o644))
		t.Chdir(worktree)
		newProjectCache(t)
		return isolationOff, worktree
	}

	t.Run("to a project without the key", func(t *testing.T) {
		isolationOff, worktree := setup(t)
		writeRRYAML(t, worktree)

		_, err := LoadResolved(isolationOff)
		require.NoError(t, err)
		_, err = LoadResolved("")
		require.NoError(t, err)

		assert.Equal(t, "myrepo@feature", ProjectName())
	})

	t.Run("to no project config", func(t *testing.T) {
		isolationOff, _ := setup(t)

		_, err := LoadResolved(isolationOff)
		require.NoError(t, err)
		resolved, err := LoadResolved("")
		require.NoError(t, err)
		require.Empty(t, resolved.ProjectRoot)

		assert.Equal(t, "myrepo@feature", ProjectName())
	})
}

// A relative --config path names the same project as no flag at all, and keeps
// naming it after the process changes directory: the name is only looked up
// when something first expands it.
func TestLoadResolved_RelativeConfigPath(t *testing.T) {
	tests := []struct {
		name     string
		cwd      string
		explicit string
	}{
		{name: "in the current directory", cwd: "myapp", explicit: ".rr.yaml"},
		{name: "in the parent directory", cwd: "myapp/src", explicit: "../.rr.yaml"},
		{name: "in a sibling directory", cwd: "elsewhere", explicit: "../myapp/.rr.yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			base := t.TempDir()
			writeRRYAML(t, mkdirs(t, base, "myapp"))
			t.Chdir(mkdirs(t, base, tt.cwd))
			newProjectCache(t)

			_, err := LoadResolved(tt.explicit)
			require.NoError(t, err)
			t.Chdir(t.TempDir())

			assert.Equal(t, "myapp", ProjectName())
		})
	}
}

// A repo keeps its own name when .rr.yaml sits in one of its subdirectories:
// renaming it to the subdirectory would move every such project to a new
// remote directory.
func TestLoadResolved_ConfigInRepoSubdirectoryKeepsRepoName(t *testing.T) {
	parent := filepath.Dir(gitRepo(t))
	repo := filepath.Join(parent, "myrepo")
	initRepo(t, repo)
	worktree := filepath.Join(parent, "feature")
	git(t, repo, "worktree", "add", "-q", "-b", "feature", worktree)

	origins := []struct {
		name string
		url  string
		base string
	}{
		{name: "no origin", base: "myrepo"},
		{name: "origin", url: "git@example.com:user/upstream.git", base: "upstream"},
		{name: "origin that names no repo", url: filepath.Join(parent, "up", ".git"), base: "myrepo"},
	}
	for _, origin := range origins {
		base := origin.base
		if origin.url != "" {
			git(t, repo, "config", "remote.origin.url", origin.url)
		}
		for checkout, want := range map[string]string{repo: base, worktree: base + "@feature"} {
			writeRRYAML(t, mkdirs(t, checkout, "app"))
			for _, cwd := range []string{"app", "app/src"} {
				t.Run(origin.name+", "+want+" from "+cwd, func(t *testing.T) {
					t.Chdir(mkdirs(t, checkout, cwd))
					newProjectCache(t)

					_, err := LoadResolved("")
					require.NoError(t, err)

					assert.Equal(t, want, ProjectName())
					assert.Equal(t, base, ProjectBaseName())
				})
			}
		}
	}
}

// The main checkout is never a linked worktree, whatever path leads to it.
// git prints --git-dir with symlinks resolved and --git-common-dir relative to
// the real directory, so neither text nor a lexical join compares them.
func TestProjectName_ThroughSymlink(t *testing.T) {
	parent := filepath.Dir(gitRepo(t))
	repo := filepath.Join(parent, "real", "myapp")
	initRepo(t, repo)
	worktree := filepath.Join(parent, "real", "feature")
	git(t, repo, "worktree", "add", "-q", "-b", "feature", worktree)
	require.NoError(t, os.Symlink("real", filepath.Join(parent, "link")))
	for _, checkout := range []string{repo, worktree} {
		mkdirs(t, checkout, "sub/deep")
		shortcut := filepath.Join(parent, filepath.Base(checkout)+"-sub")
		require.NoError(t, os.Symlink(filepath.Join(checkout, "sub"), shortcut))
	}

	tests := []struct {
		name string
		cwd  string
		want string
	}{
		{name: "main checkout root", cwd: "link/myapp", want: "myapp"},
		{name: "main checkout subdirectory", cwd: "link/myapp/sub", want: "myapp"},
		{name: "link to a main checkout subdirectory", cwd: "myapp-sub", want: "myapp"},
		{name: "linked worktree root", cwd: "link/feature", want: "myapp@feature"},
		{name: "linked worktree subdirectory", cwd: "link/feature/sub", want: "myapp@feature"},
		{name: "link to a linked worktree subdirectory", cwd: "feature-sub", want: "myapp@feature"},
	}
	for _, tt := range tests {
		t.Run(tt.name+", no project config", func(t *testing.T) {
			t.Chdir(filepath.Join(parent, tt.cwd))
			newProjectCache(t)
			assert.Equal(t, tt.want, ProjectName())
		})
		t.Run(tt.name+", project config there", func(t *testing.T) {
			config := writeRRYAML(t, filepath.Join(parent, tt.cwd))
			t.Cleanup(func() { _ = os.Remove(config) })
			t.Chdir(filepath.Join(parent, tt.cwd))
			newProjectCache(t)

			_, err := LoadResolved("")
			require.NoError(t, err)
			assert.Equal(t, tt.want, ProjectName())
		})
	}
}

// Some projects have no directory name to use. Taken literally, "/" or ".."
// would put the project's remote directory above every other project's.
func TestProjectName_NoUsableName(t *testing.T) {
	// fakeGit puts a git on PATH that answers as in a repo whose checkout is /,
	// which a test can't create.
	fakeGit := func(t *testing.T) {
		t.Helper()
		dir := t.TempDir()
		script := `#!/bin/sh
case "$*" in
  "rev-parse --git-dir --git-common-dir --show-toplevel") printf '/.git\n/.git\n/\n' ;;
  "rev-parse --path-format=absolute --git-common-dir") echo /.git ;;
  *) exit 1 ;;
esac
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755))
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	}

	tests := []struct {
		name  string
		setup func(t *testing.T)
	}{
		{name: "current directory is /, no project config", setup: func(t *testing.T) {
			t.Chdir("/")
		}},
		{name: "project config in /", setup: func(t *testing.T) {
			t.Chdir(t.TempDir())
			setProjectRoot("/")
		}},
		{name: "repo at / without an origin", setup: func(t *testing.T) {
			fakeGit(t)
			t.Chdir(t.TempDir())
		}},
		{name: "origin is a parent directory", setup: func(t *testing.T) {
			repo := gitRepo(t)
			git(t, repo, "remote", "add", "origin", "..")
			t.Chdir(repo)
		}},
		{name: "origin is the current directory", setup: func(t *testing.T) {
			repo := gitRepo(t)
			git(t, repo, "remote", "add", "origin", ".")
			t.Chdir(repo)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newProjectCache(t)
			tt.setup(t)
			assert.Equal(t, "project", ProjectName())
		})
	}
}

// Directories that can't be read are compared as text.
func TestSameDir_UnreadablePaths(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "gone")
	assert.True(t, sameDir(missing+"/sub/../.git", missing+"/.git"))
	assert.False(t, sameDir(missing+"/a", missing+"/b"))
}

// Repos whose git dir isn't <checkout>/.git keep their names from the root
// and from a subdirectory.
func TestLoadResolved_UnusualGitDirsKeepNames(t *testing.T) {
	source := gitRepo(t)
	parent := filepath.Dir(source)

	bare := filepath.Join(parent, "service.git")
	git(t, parent, "clone", "-q", "--bare", source, bare)
	git(t, bare, "remote", "remove", "origin")
	bareWorktree := filepath.Join(parent, "bare-wt")
	git(t, bare, "worktree", "add", "-q", "-b", "wt", bareWorktree)

	super := filepath.Join(parent, "super")
	initRepo(t, super)
	git(t, super, "-c", "protocol.file.allow=always", "submodule", "add", "-q", source, "libs/widget")
	submodule := filepath.Join(super, "libs", "widget")
	git(t, submodule, "remote", "remove", "origin")

	tests := []struct {
		name string
		root string
		want string
	}{
		{name: "bare repo", root: bare, want: "service"},
		// Not named for the bare repo: git calls no worktree bare.
		{name: "worktree of a bare repo", root: bareWorktree, want: "bare-wt@bare-wt"},
		{name: "submodule", root: submodule, want: "widget"},
	}
	for _, tt := range tests {
		writeRRYAML(t, tt.root)
		for _, cwd := range []string{".", "sub"} {
			t.Run(tt.name+" from "+cwd, func(t *testing.T) {
				t.Chdir(mkdirs(t, tt.root, cwd))
				newProjectCache(t)

				_, err := LoadResolved("")
				require.NoError(t, err)
				assert.Equal(t, tt.want, ProjectName())
			})
		}
	}
}
