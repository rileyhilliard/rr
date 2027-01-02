package sync

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/util"
	"github.com/rileyhilliard/rr/pkg/sshutil"
	sshtesting "github.com/rileyhilliard/rr/pkg/sshutil/testing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pruneHostFixture is a host with this project's directory on it, and a local
// git repository without linked worktrees to prune from.
type pruneHostFixture struct {
	conn     *host.Connection
	parent   string // the host directory all the synced ones are in
	localDir string
}

func newPruneHost(t *testing.T) pruneHostFixture {
	t.Helper()
	localDir := t.TempDir()
	out, err := exec.Command("git", "-C", localDir, "init", "-q").CombinedOutput()
	require.NoError(t, err, string(out))
	conn := shellHostConn(t, "sh", config.ProjectName())
	return pruneHostFixture{conn: conn, parent: filepath.Dir(conn.Host.Dir), localDir: localDir}
}

// goneWorktree adds a directory for a worktree that doesn't exist, and returns
// its name.
func (f pruneHostFixture) goneWorktree(t *testing.T, worktree string) string {
	t.Helper()
	name := config.ProjectBaseName() + "@" + worktree
	require.NoError(t, os.Mkdir(filepath.Join(f.parent, name), 0o755))
	return name
}

func (f pruneHostFixture) prune(t *testing.T, opts PruneOptions) (pruned, reported []PrunedDir, err error) {
	t.Helper()
	opts.Pruned = func(p PrunedDir) { reported = append(reported, p) }
	pruned, err = Prune(f.conn, f.localDir, opts)
	return pruned, reported, err
}

func writeMarkerFile(t *testing.T, dir string, marker SourceMarker) {
	t.Helper()
	data, err := json.Marshal(marker)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, sourceMarkerFile), data, 0o644))
}

func TestPrune_RemovesAndReports(t *testing.T) {
	f := newPruneHost(t)
	first, second := f.goneWorktree(t, "gone-1"), f.goneWorktree(t, "gone-2")
	require.NoError(t, os.Mkdir(filepath.Join(f.parent, "unrelated"), 0o755))
	want := []PrunedDir{
		{Dir: f.parent + "/" + first, Reason: PruneWorktreeGone},
		{Dir: f.parent + "/" + second, Reason: PruneWorktreeGone},
	}
	before := dirNames(t, f.parent)

	pruned, reported, err := f.prune(t, PruneOptions{DryRun: true})
	require.NoError(t, err)
	assert.Equal(t, want, pruned)
	assert.Equal(t, want, reported)
	assert.Equal(t, before, dirNames(t, f.parent), "a dry run changes nothing")

	pruned, reported, err = f.prune(t, PruneOptions{})
	require.NoError(t, err)
	assert.Equal(t, want, pruned)
	assert.Equal(t, want, reported)
	assert.ElementsMatch(t, []string{trashName(), config.ProjectName(), "unrelated"}, dirNames(t, f.parent))
	waitForEmptyTrash(t, f.parent)
}

func TestPrune_OneFailureDoesNotStopTheRest(t *testing.T) {
	f := newPruneHost(t)
	// Too long a name to fit the trash entry's suffix, so the move fails.
	stuck := f.goneWorktree(t, "a"+fmt.Sprintf("%0240d", 0))
	removed := f.goneWorktree(t, "b")
	want := []PrunedDir{{Dir: f.parent + "/" + removed, Reason: PruneWorktreeGone}}

	pruned, reported, err := f.prune(t, PruneOptions{})
	require.Error(t, err)
	assert.True(t, errors.IsCode(err, errors.ErrSync))
	assert.Contains(t, err.Error(), "Couldn't remove "+f.parent+"/"+stuck)
	assert.Equal(t, want, pruned)
	assert.Equal(t, want, reported, "a directory that's still there isn't reported")
	assert.DirExists(t, filepath.Join(f.parent, stuck))
	waitForEmptyTrash(t, f.parent)
}

// A background delete can be cut short by a reboot. The next pass finishes the
// job even when it finds nothing else to remove, and says so once an entry has
// been there for over a day.
func TestPrune_FinishesEarlierRemovals(t *testing.T) {
	f := newPruneHost(t)
	trash := filepath.Join(f.parent, trashName())
	fresh := fmt.Sprintf("app-%d.1", time.Now().Add(-time.Hour).Unix())
	makeTree(t, filepath.Join(trash, fresh))

	pruned, _, err := f.prune(t, PruneOptions{})
	require.NoError(t, err)
	assert.Empty(t, pruned)
	waitForEmptyTrash(t, f.parent)

	overdue := fmt.Sprintf("old app-%d.1", time.Now().Add(-25*time.Hour).Unix())
	makeTree(t, filepath.Join(trash, overdue))
	pruned, _, err = f.prune(t, PruneOptions{})
	assert.Empty(t, pruned)
	require.Error(t, err)
	assert.Contains(t, err.Error(), overdue)
	waitForEmptyTrash(t, f.parent)
}

func TestPrune_SkipsHostsItCannotJudge(t *testing.T) {
	project := config.ProjectName()
	inPlace := newPruneHost(t).conn
	inPlace.Host.Local = true
	tests := map[string]*host.Connection{
		"no connection":      nil,
		"local execution":    {IsLocal: true},
		"a local host":       inPlace,
		"a fixed host dir":   {Client: sshtesting.NewMockClient("h"), Host: config.Host{Dir: "/srv/fixed-name"}},
		"the root as parent": {Client: sshtesting.NewMockClient("h"), Host: config.Host{Dir: "/" + project}},
		"a bare name":        {Client: sshtesting.NewMockClient("h"), Host: config.Host{Dir: project}},
	}
	for name, conn := range tests {
		t.Run(name, func(t *testing.T) {
			if conn != nil && conn.Client != nil {
				if mock, ok := conn.Client.(*sshtesting.MockClient); ok {
					// Any command at all would come back as this error.
					mock.SetCommandResponse(`.*`, sshtesting.CommandResponse{Error: errors.New(errors.ErrSSH, "asked the host", "")})
				}
			}
			pruned, err := Prune(conn, t.TempDir(), PruneOptions{Requested: true, IdleAfter: time.Hour})
			require.NoError(t, err)
			assert.Nil(t, pruned)
		})
	}
}

func TestPrune_HostThatCannotBeListedIsAnError(t *testing.T) {
	f := newPruneHost(t)
	mock := sshtesting.NewMockClient("h")
	f.conn.Client = mock
	for name, response := range map[string]sshtesting.CommandResponse{
		"connection lost": {Error: errors.New(errors.ErrSSH, "connection lost", "")},
		"command failed":  {ExitCode: 1, Stderr: []byte("Permission denied")},
		"cut off":         {Stdout: []byte("\x00app\x00marked\x00{")},
		"no output":       {},
	} {
		t.Run(name, func(t *testing.T) {
			mock.SetCommandResponse(`.*`, response)
			pruned, _, err := f.prune(t, PruneOptions{})
			assert.True(t, errors.IsCode(err, errors.ErrSync), "got %v", err)
			assert.Empty(t, pruned)
		})
	}
}

// lostHostClient is a host that this run lost by the time it runs a program
// with refused in it.
type lostHostClient struct {
	*loginShellClient
	refused string
}

func (c lostHostClient) RecordJobs(sshutil.JobDir)  {}
func (c lostHostClient) LeftRunning() (bool, error) { return false, nil }
func (c lostHostClient) RecordedProgram(program string) (command string, done func(string) error) {
	if strings.Contains(program, util.ShellQuote(c.refused)) {
		return "true", func(string) error { return errors.New(errors.ErrLock, "lost the host", "") }
	}
	return program, func(string) error { return nil }
}

// Whichever step finds out that this run lost the host, the error says so.
func TestPrune_LostHostIsALockError(t *testing.T) {
	for name, script := range map[string]string{"listing": listScript, "removing": moveToTrashScript, "deleting": emptyTrashScript} {
		t.Run(name, func(t *testing.T) {
			f := newPruneHost(t)
			f.goneWorktree(t, "gone")
			f.conn.Client = lostHostClient{f.conn.Client.(*loginShellClient), script}
			// An earlier removal, so that there's something to delete in any case.
			require.NoError(t, os.MkdirAll(filepath.Join(filepath.Dir(f.conn.Host.Dir), trashName(), "old-1.1"), 0o755))
			_, _, err := f.prune(t, PruneOptions{})
			assert.True(t, errors.IsCode(err, errors.ErrLock), "%v", err)
		})
	}
}

// putRsyncOnPath puts an rsync first on PATH that succeeds and copies nothing.
func putRsyncOnPath(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "rsync"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// wholeHost is the RemovalGuard of a run that has the host to itself.
func wholeHost(_, script string, _ int) string { return script }

// The prune after a sync only warns when it fails, but not about a lost host.
func TestSync_LostHostWhilePruning(t *testing.T) {
	f := newPruneHost(t)
	putRsyncOnPath(t)
	f.conn.Client = lostHostClient{f.conn.Client.(*loginShellClient), listScript}
	err := SyncWithOptions(t.Context(), f.conn, f.localDir, config.SyncConfig{}, nil, &SyncOptions{GuardRemoval: wholeHost})
	assert.True(t, errors.IsCode(err, errors.ErrLock), "%v", err)
}

// Without the host's lock, another run may be using a directory that looks
// unneeded, so the sync leaves it (#374).
func TestSync_PrunesOnlyWithTheLock(t *testing.T) {
	for _, holdsLock := range []bool{false, true} {
		t.Run(fmt.Sprintf("holds lock: %t", holdsLock), func(t *testing.T) {
			f := newPruneHost(t)
			gone := f.goneWorktree(t, "gone")
			putRsyncOnPath(t)
			var pruned []PrunedDir
			opts := &SyncOptions{Pruned: func(p PrunedDir) { pruned = append(pruned, p) }}
			if holdsLock {
				opts.GuardRemoval = wholeHost
			}

			err := SyncWithOptions(t.Context(), f.conn, f.localDir, config.SyncConfig{}, nil, opts)

			require.NoError(t, err)
			if !holdsLock {
				assert.Empty(t, pruned)
				assert.DirExists(t, filepath.Join(f.parent, gone))
				return
			}
			assert.Equal(t, []PrunedDir{{Dir: f.parent + "/" + gone, Reason: PruneWorktreeGone}}, pruned)
			waitForEmptyTrash(t, f.parent)
		})
	}
}

// Another run can sync to a directory after it was listed and be done with it
// before its turn comes. Nobody uses it then, but it isn't garbage any more.
func TestPrune_KeepsADirectorySyncedMeanwhile(t *testing.T) {
	deleted := filepath.Join(t.TempDir(), "deleted")
	old := SourceMarker{SourcePath: deleted, MachineID: util.MachineID(), SyncedAt: time.Now().Add(-time.Hour)}
	old.Hostname, _ = os.Hostname()
	for name, before := range map[string]*SourceMarker{"it had a marker": &old, "it had none": nil} {
		t.Run(name, func(t *testing.T) {
			f := newPruneHost(t)
			first, second := f.goneWorktree(t, "a"), f.goneWorktree(t, "b")
			reused := filepath.Join(f.parent, second)
			if before != nil {
				writeMarkerFile(t, filepath.Join(f.parent, first), *before)
				writeMarkerFile(t, reused, *before)
			}
			syncNow := func(_, script string, _ int) string { // as soon as the first one goes
				fresh := old
				fresh.SyncedAt = time.Now()
				writeMarkerFile(t, reused, fresh)
				return script
			}

			pruned, _, err := f.prune(t, PruneOptions{Requested: true, GuardRemoval: syncNow})

			require.NoError(t, err)
			require.Len(t, pruned, 1)
			assert.Equal(t, f.parent+"/"+first, pruned[0].Dir)
			assert.FileExists(t, filepath.Join(reused, sourceMarkerFile))
		})
	}
}

// A marker that can't be read by the time the directory's turn comes may be a new
// one.
func TestPrune_KeepsADirectoryWhoseMarkerCannotBeRead(t *testing.T) {
	old := SourceMarker{SourcePath: filepath.Join(t.TempDir(), "deleted"), MachineID: util.MachineID(), SyncedAt: time.Now().Add(-time.Hour)}
	old.Hostname, _ = os.Hostname()
	for _, had := range []bool{true, false} {
		t.Run(fmt.Sprintf("it had one before: %v", had), func(t *testing.T) {
			f := newPruneHost(t)
			dir := filepath.Join(f.parent, f.goneWorktree(t, "a"))
			if had {
				writeMarkerFile(t, dir, old)
			}
			closeIt := func(_, script string, _ int) string {
				writeMarkerFile(t, dir, old)
				require.NoError(t, os.Chmod(filepath.Join(dir, sourceMarkerFile), 0))
				return script
			}
			pruned, _, err := f.prune(t, PruneOptions{Requested: true, GuardRemoval: closeIt})
			require.NoError(t, err)
			assert.Empty(t, pruned)
			assert.DirExists(t, dir)
		})
	}
}

// rr writes small markers. A huge one is somebody else's file, and the directory
// stays.
func TestPrune_HugeMarker(t *testing.T) {
	f := newPruneHost(t)
	dir := filepath.Join(f.parent, f.goneWorktree(t, "a"))
	require.NoError(t, os.WriteFile(filepath.Join(dir, sourceMarkerFile), []byte(`{"source_path": "`+strings.Repeat("x", 2<<20)+`"}`), 0o644))
	padded := filepath.Join(f.parent, f.goneWorktree(t, "b"))
	old := SourceMarker{SourcePath: filepath.Join(t.TempDir(), "deleted"), MachineID: util.MachineID(), SyncedAt: time.Now().Add(-time.Hour)}
	old.Hostname, _ = os.Hostname()
	data, err := json.Marshal(old)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(padded, sourceMarkerFile), append(data, strings.Repeat(" ", 2<<20)...), 0o644))

	pruned, _, err := f.prune(t, PruneOptions{Requested: true})
	require.NoError(t, err)
	require.Len(t, pruned, 1)
	assert.Equal(t, padded, pruned[0].Dir)
	assert.DirExists(t, dir)
}

// On a host that several runs share, a sync passes over the directories of the
// others: that's neither a removal nor a problem.
func TestSync_LeavesDirectoriesOfOtherRuns(t *testing.T) {
	tests := []struct {
		name  string
		guard string // runs before the script; %[1]s is the directory and %[2]d says it's in use
		left  bool   // whether the directory is still there
	}{
		{"another run uses it", `case %[1]s in (*@b) exit %[2]d;; esac`, true},
		{"another run just removed it", `case %[1]s in (*@b) rmdir %[1]s;; esac; : %[2]d`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newPruneHost(t)
			putRsyncOnPath(t)
			first, others, last := f.goneWorktree(t, "a"), f.goneWorktree(t, "b"), f.goneWorktree(t, "c")
			var pruned []PrunedDir
			var warnings []SyncWarning

			err := SyncWithOptions(t.Context(), f.conn, f.localDir, config.SyncConfig{}, nil, &SyncOptions{
				GuardRemoval: func(target, script string, inUse int) string {
					return fmt.Sprintf(tt.guard, target, inUse) + "\n" + script
				},
				Pruned: func(p PrunedDir) { pruned = append(pruned, p) },
				Warn:   func(w SyncWarning) { warnings = append(warnings, w) },
			})

			require.NoError(t, err)
			assert.Empty(t, warnings)
			assert.Equal(t, []PrunedDir{
				{Dir: f.parent + "/" + first, Reason: PruneWorktreeGone},
				{Dir: f.parent + "/" + last, Reason: PruneWorktreeGone},
			}, pruned)
			left := []string{trashName(), config.ProjectName()}
			if tt.left {
				left = append(left, others)
			}
			assert.ElementsMatch(t, left, dirNames(t, f.parent))
			waitForEmptyTrash(t, f.parent)
		})
	}
}

func TestSplitRemoteDir(t *testing.T) {
	for dir, want := range map[string][2]string{
		"~/rr/app":         {"~/rr", "app"},
		"~/rr/app//":       {"~/rr", "app"},
		"~/app":            {"~", "app"},
		"/app":             {"", "app"},
		"app":              {"", "app"},
		"~/../shared/app":  {"~/../shared", "app"},
		"/srv/my dir/app/": {"/srv/my dir", "app"},
	} {
		parent, name := splitRemoteDir(dir)
		assert.Equal(t, want, [2]string{parent, name}, dir)
	}
}

func TestListRemoteDirs(t *testing.T) {
	forEachLoginShell(t, func(t *testing.T, shell string) {
		conn := shellHostConn(t, shell, "plain")
		parent := filepath.Dir(conn.Host.Dir)
		marker := SourceMarker{SourcePath: "/code/it's a \"path\"", MachineID: "id", SyncedAt: testNow, AutoPrune: &allowed}
		oddName := "it's\nodd"
		for _, name := range []string{"with marker", oddName, "broken", "nul", ".hidden"} {
			require.NoError(t, os.Mkdir(filepath.Join(parent, name), 0o755))
		}
		writeMarkerFile(t, filepath.Join(parent, "with marker"), marker)
		writeMarkerFile(t, filepath.Join(parent, oddName), marker)
		writeMarkerFile(t, filepath.Join(parent, ".hidden"), marker)
		require.NoError(t, os.WriteFile(filepath.Join(parent, "broken", sourceMarkerFile), nil, 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(parent, "nul", sourceMarkerFile), []byte("\x00app\x00unmarked\x00"), 0o644))
		locked := filepath.Join(parent, "locked")
		require.NoError(t, os.Mkdir(locked, 0o700))
		writeMarkerFile(t, locked, marker)
		require.NoError(t, os.Chmod(locked, 0))
		t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
		require.NoError(t, os.WriteFile(filepath.Join(parent, "a file"), nil, 0o644))
		require.NoError(t, os.Symlink(filepath.Join(parent, "with marker"), filepath.Join(parent, "a link")))
		trashed := fmt.Sprintf("old app-%d.9", time.Now().Add(-2*time.Hour).Unix())
		require.NoError(t, os.MkdirAll(filepath.Join(parent, trashName(), trashed), 0o755))

		lockedDir := syncedDir{name: "locked", markerBroken: true}
		if os.Geteuid() == 0 { // root gets in anyway
			lockedDir = syncedDir{name: "locked", marker: &marker}
		}

		dirs, trash, err := listRemoteDirs(conn, parent)
		require.NoError(t, err)
		for i := range dirs {
			assert.Equal(t, dirs[i].marker != nil || dirs[i].name == "nul", dirs[i].markerText != "", dirs[i].name)
			dirs[i].markerText = ""
		}
		assert.ElementsMatch(t, []syncedDir{
			{name: "plain"},
			{name: "with marker", marker: &marker},
			{name: oddName, marker: &marker},
			{name: "broken", markerBroken: true},
			{name: "nul", markerBroken: true},
			lockedDir,
		}, dirs)
		require.Len(t, trash, 1)
		assert.Equal(t, trashName()+"/"+trashed, trash[0].path)
		assert.InDelta(t, 2*time.Hour, trash[0].age, float64(time.Minute))
	})

	t.Run("an empty parent", func(t *testing.T) {
		conn := shellHostConn(t, "sh", "app")
		dirs, trash, err := listRemoteDirs(conn, conn.Host.Dir)
		require.NoError(t, err)
		assert.Empty(t, dirs)
		assert.Empty(t, trash)
	})

	t.Run("a parent that doesn't exist yet", func(t *testing.T) {
		dirs, trash, err := listRemoteDirs(shellHostConn(t, "sh", "app"), "~/not/there")
		require.NoError(t, err)
		assert.Empty(t, dirs)
		assert.Empty(t, trash)
	})

	t.Run("a login shell that prints a banner", func(t *testing.T) {
		dirs, _, err := parseListing("Welcome!\n\x00app\x00unmarked\x00\x00")
		require.NoError(t, err)
		assert.Equal(t, []syncedDir{{name: "app"}}, dirs)
	})
}

func TestDiskTree(t *testing.T) {
	disk := diskTree{}

	t.Run("only a missing path is missing", func(t *testing.T) {
		dir := t.TempDir()
		file := filepath.Join(dir, "file")
		require.NoError(t, os.WriteFile(file, nil, 0o644))
		dangling := filepath.Join(dir, "dangling")
		require.NoError(t, os.Symlink(filepath.Join(dir, "nowhere"), dangling))

		for path, want := range map[string]bool{dir: true, dangling: true, filepath.Join(dir, "no"): false} {
			exists, err := disk.exists(path)
			require.NoError(t, err)
			assert.Equal(t, want, exists, path)
		}
		_, err := disk.exists(filepath.Join(file, "below-a-file"))
		assert.Error(t, err)
		_, err = disk.resolve(dangling)
		assert.Error(t, err)
	})

	t.Run("reads the project's choice", func(t *testing.T) {
		for content, want := range map[string]bool{
			"version: 1\n": true,
			"":             true,
			"version: 1\nsync:\n  prune_worktrees: true\n":  true,
			"version: 1\nsync:\n  prune_worktrees: false\n": false,
			"sync: [not, a, mapping]\n":                     false,
			"sync:\n\tprune_worktrees: true\n":              false,
		} {
			source := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(source, config.ConfigFileName), []byte(content), 0o644))
			assert.Equal(t, want, disk.allowsPrune(source), content)
		}
		assert.True(t, disk.allowsPrune(t.TempDir()), "no config file, so the default")
		unreadable := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(unreadable, config.ConfigFileName), 0o755))
		assert.False(t, disk.allowsPrune(unreadable))
	})
}
