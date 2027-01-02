package sync

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMarkerRemotePath(t *testing.T) {
	conn := &host.Connection{Host: config.Host{Dir: "~/rr/myapp/"}}
	assert.Equal(t, "~/rr/myapp/.rr-source", markerRemotePath(conn))
}

func TestBuildArgs_ProtectsSourceMarker(t *testing.T) {
	conn := &host.Connection{
		Name:  "test-host",
		Alias: "test-alias",
		Host:  config.Host{Dir: "~/rr/myapp"},
	}
	args, err := BuildArgs(conn, t.TempDir(), config.SyncConfig{})
	require.NoError(t, err)
	assert.Contains(t, args, "--filter=P /.rr-source")
}

// The project's own excludes replace the defaults, which leave out .git.
func TestBuildArgs_NeverSendsTheCloneID(t *testing.T) {
	conn := &host.Connection{Name: "test-host", Alias: "test-alias", Host: config.Host{Dir: "~/rr/myapp"}}
	args, err := BuildArgs(conn, t.TempDir(), config.SyncConfig{Exclude: []string{"node_modules"}})
	require.NoError(t, err)
	assert.Contains(t, args, "--exclude=rr-clone-id")
}

func TestWriteSourceMarker(t *testing.T) {
	conn := shellHostConn(t, "sh", "myapp")
	localDir := t.TempDir()

	writeSourceMarker(conn, localDir, true, destination{})

	data, err := os.ReadFile(filepath.Join(conn.Host.Dir, sourceMarkerFile))
	require.NoError(t, err)

	var marker SourceMarker
	require.NoError(t, json.Unmarshal(data, &marker))
	assert.Equal(t, filepath.Clean(localDir), marker.SourcePath)
	hostname, _ := os.Hostname()
	assert.Equal(t, hostname, marker.Hostname)
	assert.Equal(t, util.MachineID(), marker.MachineID)
	assert.False(t, marker.SyncedAt.IsZero())
}

// Cleanup takes a marker that hasn't changed for a directory that nobody synced to.
func TestWriteSourceMarker_LeavesNoOldOne(t *testing.T) {
	const old = `{"source_path":"/old"}`
	tests := []struct {
		name  string
		setup func(t *testing.T, conn *host.Connection)
		want  string // what the marker has then
	}{
		{"the file is read-only", func(t *testing.T, conn *host.Connection) {
			require.NoError(t, os.Chmod(filepath.Join(conn.Host.Dir, sourceMarkerFile), 0o444))
		}, `"/new"`},
		{"the directory is read-only", func(t *testing.T, conn *host.Connection) {
			require.NoError(t, os.Chmod(conn.Host.Dir, 0o555))
			t.Cleanup(func() { _ = os.Chmod(conn.Host.Dir, 0o755) })
		}, `"/new"`},
		{"the file and the directory are read-only", func(t *testing.T, conn *host.Connection) {
			require.NoError(t, os.Chmod(filepath.Join(conn.Host.Dir, sourceMarkerFile), 0o444))
			require.NoError(t, os.Chmod(conn.Host.Dir, 0o555))
			t.Cleanup(func() { _ = os.Chmod(conn.Host.Dir, 0o755) })
		}, `"/new"`},
		{"the disk is full", func(_ *testing.T, conn *host.Connection) {
			conn.Client = fullDiskClient{conn.Client.(*loginShellClient)}
		}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := shellHostConn(t, "sh", "myapp")
			file := filepath.Join(conn.Host.Dir, sourceMarkerFile)
			require.NoError(t, os.WriteFile(file, []byte(old), 0o644))
			tt.setup(t, conn)

			require.NoError(t, writeSourceMarker(conn, "/new", true, destination{}))

			data, err := os.ReadFile(file)
			require.NoError(t, err)
			assert.Contains(t, string(data), tt.want)
			assert.NotContains(t, string(data), "/old")
			entries, err := os.ReadDir(conn.Host.Dir)
			require.NoError(t, err)
			assert.Len(t, entries, 1, "nothing else is left behind")
		})
	}
}

// A marker of another user can be one that nobody here may write. What it says is
// about an earlier sync then, so files that go with it can't be told from others.
func TestSync_StopsWhenItCannotBeRecorded(t *testing.T) {
	requireRsync(t)
	conn := shellHostConn(t, "sh", "myapp")
	source := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(source, "file"), nil, 0o644))
	marker := filepath.Join(conn.Host.Dir, sourceMarkerFile)
	const old = `{"source_path":"/old"}`
	require.NoError(t, os.WriteFile(marker, []byte(old), 0o644))
	conn.Client = readOnlyMarkerClient{conn.Client.(*loginShellClient)}

	err := SyncWithOptions(t.Context(), conn, source, config.SyncConfig{}, nil, nil)

	require.Error(t, err)
	assert.True(t, errors.IsCode(err, errors.ErrSync))
	assert.Contains(t, err.Error(), marker)
	assert.Contains(t, err.Error(), "Operation not permitted")
	assert.NoFileExists(t, filepath.Join(conn.Host.Dir, "file"), "nothing was synced")
}

// A new marker would end up inside a directory, and a link leads to what isn't rr's.
func TestSync_StopsWhenTheMarkersPlaceIsTaken(t *testing.T) {
	requireRsync(t)
	tests := []struct {
		name string
		take func(t *testing.T, marker, other string)
	}{
		{"by a directory", func(t *testing.T, marker, _ string) { require.NoError(t, os.Mkdir(marker, 0o555)) }},
		{"by a link to a file", func(t *testing.T, marker, other string) {
			require.NoError(t, os.Symlink(filepath.Join(other, "file"), marker))
		}},
		{"by a link to a directory", func(t *testing.T, marker, other string) { require.NoError(t, os.Symlink(other, marker)) }},
		{"by a link to nothing", func(t *testing.T, marker, other string) {
			require.NoError(t, os.Symlink(filepath.Join(other, "gone"), marker))
		}},
	}
	for _, tt := range tests {
		for _, dirMode := range []os.FileMode{0o755, 0o555} {
			t.Run(fmt.Sprintf("%s in a directory with mode %o", tt.name, dirMode), func(t *testing.T) {
				conn := shellHostConn(t, "sh", "myapp")
				source, other := t.TempDir(), t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(source, "file"), nil, 0o644))
				require.NoError(t, os.WriteFile(filepath.Join(source, "package-lock.json"), nil, 0o644))
				installed := filepath.Join(conn.Host.Dir, "node_modules")
				require.NoError(t, os.Mkdir(installed, 0o755))
				require.NoError(t, os.Chtimes(installed, time.Time{}, time.Now().Add(-time.Hour))) // a sync removes it
				require.NoError(t, os.WriteFile(filepath.Join(other, "file"), []byte("not rr's"), 0o444))
				marker := filepath.Join(conn.Host.Dir, sourceMarkerFile)
				tt.take(t, marker, other)
				before, err := os.Lstat(marker)
				require.NoError(t, err)
				require.NoError(t, os.Chmod(conn.Host.Dir, dirMode))
				t.Cleanup(func() { _ = os.Chmod(conn.Host.Dir, 0o755) })

				stale := config.LockfileInvalidation{Lockfile: "package-lock.json", Dirs: []string{"node_modules"}}
				err = SyncWithOptions(t.Context(), conn, source, config.SyncConfig{Invalidations: []config.LockfileInvalidation{stale}}, nil, nil)

				require.Error(t, err)
				assert.True(t, errors.IsCode(err, errors.ErrSync))
				assert.Contains(t, err.Error(), marker)
				assert.Contains(t, err.Error(), "it isn't a regular file")
				assert.NoFileExists(t, filepath.Join(conn.Host.Dir, "file"), "nothing was synced")
				assert.DirExists(t, installed, "nothing was deleted")
				after, err := os.Lstat(marker)
				require.NoError(t, err)
				assert.Equal(t, before.Mode(), after.Mode(), "left as it was")
				if before.IsDir() {
					assertOnlyFiles(t, marker)
				}
				assertOnlyFiles(t, other, "file")
				content, err := os.ReadFile(filepath.Join(other, "file"))
				require.NoError(t, err)
				assert.Equal(t, "not rr's", string(content))
				info, err := os.Stat(filepath.Join(other, "file"))
				require.NoError(t, err)
				assert.Equal(t, os.FileMode(0o444), info.Mode().Perm())
			})
		}
	}
}

// assertOnlyFiles checks that dir has files with these names and nothing else.
func assertOnlyFiles(t *testing.T, dir string, names ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var got []string
	for _, entry := range entries {
		got = append(got, entry.Name())
	}
	assert.Equal(t, names, got)
}

// readOnlyMarkerClient is a host where the marker belongs to someone else.
type readOnlyMarkerClient struct{ *loginShellClient }

func (c readOnlyMarkerClient) Exec(cmd string) (stdout, stderr []byte, exitCode int, err error) {
	if strings.Contains(cmd, `"$marker.new.$$"`) {
		return nil, []byte("sh: .rr-source: Operation not permitted\n"), 1, nil
	}
	return c.loginShellClient.Exec(cmd)
}

// Another project's prune pass goes by these. "Off" has to be written out: left
// unset, it would read as an older rr's marker.
func TestWriteSourceMarker_RecordsWhatPruningNeeds(t *testing.T) {
	for _, allowed := range []bool{true, false} {
		conn := shellHostConn(t, "sh", "myapp")
		writeSourceMarker(conn, t.TempDir(), allowed, destination{})

		data, err := os.ReadFile(filepath.Join(conn.Host.Dir, sourceMarkerFile))
		require.NoError(t, err)
		var fields map[string]any
		require.NoError(t, json.Unmarshal(data, &fields))
		assert.Equal(t, allowed, fields["auto_prune"])
		assert.Equal(t, "myapp", fields["remote_dir"])
	}
}

// The marker names only the last tree that synced. Once another one has, that
// stays on record, or cleanup would go by whoever happened to be last.
func TestSourceMarker_RemembersThatADirectoryIsShared(t *testing.T) {
	requireRsync(t)
	conn := shellHostConn(t, "sh", "myapp")
	mine, theirs := t.TempDir(), t.TempDir()
	syncFrom := func(localDir string) SourceMarker {
		t.Helper()
		// rsync stops at once, after the marker is written.
		require.Error(t, SyncWithOptions(t.Context(), conn, localDir, badRsyncFlagCfg(), nil, nil))
		return readMarkerFile(t, conn.Host.Dir)
	}

	assert.False(t, syncFrom(mine).Shared, "the first sync")
	assert.False(t, syncFrom(mine).Shared, "the same tree again")
	assert.True(t, syncFrom(theirs).Shared, "another tree")
	assert.True(t, syncFrom(theirs).Shared, "the other tree again")

	require.NoError(t, os.WriteFile(filepath.Join(conn.Host.Dir, sourceMarkerFile), []byte("not json"), 0o600))
	assert.True(t, syncFrom(mine).Shared, "whoever wrote a broken marker may still need the directory")
}

func TestMarkUsed(t *testing.T) {
	conn := shellHostConn(t, "sh", "myapp")
	MarkUsed(conn)
	assert.NoFileExists(t, filepath.Join(conn.Host.Dir, sourceMarkerFile), "a run without a sync doesn't make the directory ours")

	old := SourceMarker{SourcePath: "/code/app", RemoteDir: "myapp", SyncedAt: time.Now().Add(-20 * 24 * time.Hour).UTC()}
	writeMarkerFile(t, conn.Host.Dir, old)
	MarkUsed(conn)
	got := readMarkerFile(t, conn.Host.Dir)
	assert.WithinDuration(t, time.Now(), got.UsedAt, time.Minute)
	got.UsedAt = time.Time{}
	assert.Equal(t, old, got, "the rest of the marker stays")

	first, err := MarkerStamp(conn)
	require.NoError(t, err)
	MarkUsed(conn)
	second, err := MarkerStamp(conn)
	require.NoError(t, err)
	assert.Equal(t, first, second, "a marker from the last hour is recent enough")
}

func readMarkerFile(t *testing.T, dir string) SourceMarker {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, sourceMarkerFile))
	require.NoError(t, err)
	var marker SourceMarker
	require.NoError(t, json.Unmarshal(data, &marker))
	return marker
}

func TestMarkerStamp(t *testing.T) {
	t.Run("changes with every sync and only then", func(t *testing.T) {
		conn := shellHostConn(t, "sh", "myapp")
		stamp := func() string {
			t.Helper()
			text, err := MarkerStamp(conn)
			require.NoError(t, err)
			return text
		}
		assert.Empty(t, stamp(), "nothing synced yet")

		localDir := t.TempDir()
		writeSourceMarker(conn, localDir, true, destination{})
		first := stamp()
		assert.Contains(t, first, localDir)
		assert.Equal(t, first, stamp())

		writeSourceMarker(conn, localDir, true, destination{})
		assert.NotEqual(t, first, stamp())
	})

	t.Run("a marker that can't be read is an error, not a missing one", func(t *testing.T) {
		conn := shellHostConn(t, "sh", "myapp")
		require.NoError(t, os.Mkdir(filepath.Join(conn.Host.Dir, sourceMarkerFile), 0o755))
		stamp, err := MarkerStamp(conn)
		assert.Empty(t, stamp)
		assert.True(t, errors.IsCode(err, errors.ErrSync), "got %v", err)
	})

	t.Run("a connection that runs in place has none", func(t *testing.T) {
		stamp, err := MarkerStamp(&host.Connection{IsLocal: true})
		require.NoError(t, err)
		assert.Empty(t, stamp)
	})
}

func TestProvablySyncedBy(t *testing.T) {
	mac := machine{Hostname: "laptop", ID: "id-1", OS: "darwin"}
	linux := machine{Hostname: "laptop", ID: "id-1", OS: "linux"}
	tests := []struct {
		name   string
		marker SourceMarker
		self   machine
		want   bool
	}{
		{"same ID and hostname", SourceMarker{Hostname: "laptop", MachineID: "id-1"}, linux, true},
		{"macOS under another hostname", SourceMarker{Hostname: "laptop.lan", MachineID: "id-1"}, mac, true},
		{"a container that shares the ID", SourceMarker{Hostname: "3f2a", MachineID: "id-1"}, linux, false},
		{"another machine with the same hostname", SourceMarker{Hostname: "laptop", MachineID: "id-2"}, mac, false},
		{"a marker without an ID", SourceMarker{Hostname: "laptop"}, linux, false},
		{"neither side has an ID", SourceMarker{Hostname: "laptop"}, machine{Hostname: "laptop", OS: "linux"}, false},
		{"no hostname on either side", SourceMarker{MachineID: "id-1"}, machine{ID: "id-1", OS: "linux"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.marker.provablySyncedBy(tt.self))
		})
	}
}

func TestWriteSourceMarker_NilSafe(t *testing.T) {
	assert.NotPanics(t, func() {
		writeSourceMarker(nil, "/tmp/x", true, destination{})
		writeSourceMarker(&host.Connection{}, "/tmp/x", true, destination{})
	})
}

func TestCheckSourceMarker(t *testing.T) {
	collect := func() (*SyncOptions, *[]SyncWarning) {
		var warnings []SyncWarning
		opts := &SyncOptions{Warn: func(w SyncWarning) { warnings = append(warnings, w) }}
		return opts, &warnings
	}

	t.Run("no marker means no warning", func(t *testing.T) {
		opts, warnings := collect()
		checkSourceMarker(shellHostConn(t, "sh", "myapp"), t.TempDir(), opts)
		assert.Empty(t, *warnings)
	})

	t.Run("same source and hostname means no warning", func(t *testing.T) {
		conn := shellHostConn(t, "sh", "myapp")
		localDir := t.TempDir()

		writeSourceMarker(conn, localDir, true, destination{})

		opts, warnings := collect()
		checkSourceMarker(conn, localDir, opts)
		assert.Empty(t, *warnings)
	})

	t.Run("same source from this machine under a new hostname means no warning", func(t *testing.T) {
		isolateGit(t)
		conn := shellHostConn(t, "sh", "myapp")
		localDir := newClone(t)

		// Matches by machine ID, or by clone ID on a host without one.
		prev := buildSourceMarker(localDir, localMachine(localDir))
		prev.Hostname = "MacBookAir-5625.lan"
		data, err := json.Marshal(prev)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(conn.Host.Dir, sourceMarkerFile), data, 0o600))

		opts, warnings := collect()
		checkSourceMarker(conn, localDir, opts)
		assert.Empty(t, *warnings)
	})

	t.Run("different source path warns with details", func(t *testing.T) {
		conn := shellHostConn(t, "sh", "myapp")
		hostname, _ := os.Hostname()

		prev := SourceMarker{
			SourcePath: "/Users/other/projects/myapp-worktree",
			Hostname:   hostname,
			Branch:     "feature-x",
			Worktree:   "myapp-worktree",
		}
		data, err := json.Marshal(prev)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(conn.Host.Dir, sourceMarkerFile), data, 0o600))

		opts, warnings := collect()
		checkSourceMarker(conn, t.TempDir(), opts)

		require.Len(t, *warnings, 1)
		w := (*warnings)[0]
		assert.Equal(t, "source_mismatch", w.Code)
		assert.Contains(t, w.Message, "myapp-worktree")
		assert.Contains(t, w.Message, "feature-x")
		assert.Equal(t, "/Users/other/projects/myapp-worktree", w.Details["previous_source"])
		assert.Equal(t, "feature-x", w.Details["previous_branch"])
	})

	t.Run("different hostname warns", func(t *testing.T) {
		conn := shellHostConn(t, "sh", "myapp")
		localDir := t.TempDir()

		prev := SourceMarker{
			SourcePath: filepath.Clean(localDir),
			Hostname:   "someone-elses-laptop",
		}
		data, err := json.Marshal(prev)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(conn.Host.Dir, sourceMarkerFile), data, 0o600))

		opts, warnings := collect()
		checkSourceMarker(conn, localDir, opts)

		require.Len(t, *warnings, 1)
		assert.Equal(t, "source_mismatch", (*warnings)[0].Code)
	})

	t.Run("unparseable marker is ignored", func(t *testing.T) {
		conn := shellHostConn(t, "sh", "myapp")
		require.NoError(t, os.WriteFile(filepath.Join(conn.Host.Dir, sourceMarkerFile), []byte("not json"), 0o600))

		opts, warnings := collect()
		checkSourceMarker(conn, t.TempDir(), opts)
		assert.Empty(t, *warnings)
	})

	t.Run("nil options are safe", func(t *testing.T) {
		assert.NotPanics(t, func() {
			checkSourceMarker(shellHostConn(t, "sh", "myapp"), "/tmp/x", nil)
			checkSourceMarker(nil, "/tmp/x", &SyncOptions{Warn: func(SyncWarning) {}})
		})
	})
}

// Another project's cleanup removes directories nobody synced to for a while,
// and it may not share this project's lock. So the marker has to be fresh
// before rsync starts, not only once it's done.
func TestSync_MarkerIsFreshBeforeRsyncStarts(t *testing.T) {
	requireRsync(t)
	conn := shellHostConn(t, "sh", "myapp")
	markerFile := filepath.Join(conn.Host.Dir, sourceMarkerFile)
	projectDir := t.TempDir()
	t.Chdir(projectDir)
	projectDir, err := os.Getwd()
	require.NoError(t, err)
	old, err := json.Marshal(SourceMarker{SourcePath: projectDir, SyncedAt: time.Now().Add(-20 * 24 * time.Hour)})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(markerFile, old, 0o644))

	require.Error(t, SyncWithOptions(t.Context(), conn, ".", badRsyncFlagCfg(), nil, &SyncOptions{DryRun: true}))
	data, err := os.ReadFile(markerFile)
	require.NoError(t, err)
	assert.Equal(t, old, data, "a dry run isn't a sync")

	// rsync stops at once, so what's there now was written before it.
	require.Error(t, SyncWithOptions(t.Context(), conn, ".", badRsyncFlagCfg(), nil, nil))

	data, err = os.ReadFile(markerFile)
	require.NoError(t, err)
	var marker SourceMarker
	require.NoError(t, json.Unmarshal(data, &marker))
	assert.WithinDuration(t, time.Now(), marker.SyncedAt, time.Minute)
	assert.Equal(t, projectDir, marker.SourcePath, "a relative directory is recorded in full")
}

// stubSSH makes rsync's ssh run the remote command on this machine.
func stubSSH(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	script := `#!/bin/sh
while [ "$1" != test-host ]; do shift; done
shift
exec sh -c "$*"
`
	require.NoError(t, os.WriteFile(filepath.Join(bin, "ssh"), []byte(script), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// forEachServerRsync runs fn with the rsync flags for each rsync a host may
// have: the one installed here, and macOS's own where there is one.
func forEachServerRsync(t *testing.T, fn func(t *testing.T, flags []string)) {
	t.Helper()
	t.Run("rsync", func(t *testing.T) { fn(t, nil) })
	const system = "/usr/bin/rsync"
	if out, err := exec.Command(system, "--version").Output(); err == nil && strings.Contains(string(out), "openrsync") {
		t.Run("openrsync", func(t *testing.T) { fn(t, []string{"--rsync-path=" + system}) })
	}
}

// treeWith is a checkout whose file f has the given content, and the same time
// as in every other one.
func treeWith(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	writeAtFixedTime(t, filepath.Join(dir, "f"), content)
	return dir
}

func writeAtFixedTime(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(path, at, at))
}

// Checkouts that share a directory on the host can have files that differ and
// still have the same size and time, which rsync's quick check takes for equal.
func TestSync_SeesEveryChangeBetweenTrees(t *testing.T) {
	requireRsync31(t)
	stubSSH(t)
	forEachServerRsync(t, func(t *testing.T, flags []string) {
		connect := func(t *testing.T) *host.Connection {
			conn := shellHostConn(t, "sh", "myapp")
			conn.Alias = "test-host"
			return conn
		}
		sync := func(t *testing.T, conn *host.Connection, tree string, opts *SyncOptions, extra ...string) (output string) {
			t.Helper()
			var progress bytes.Buffer
			cfg := config.SyncConfig{Flags: slices.Concat(flags, extra)}
			require.NoError(t, SyncWithOptions(t.Context(), conn, tree, cfg, &progress, opts))
			return progress.String()
		}
		onHost := func(t *testing.T, conn *host.Connection) string {
			t.Helper()
			data, err := os.ReadFile(filepath.Join(conn.Host.Dir, "f"))
			require.NoError(t, err)
			return string(data)
		}

		t.Run("when they take turns", func(t *testing.T) {
			conn, mine, theirs := connect(t), treeWith(t, "mine"), treeWith(t, "them")
			sync(t, conn, mine, nil)
			sync(t, conn, theirs, nil)
			assert.Equal(t, "them", onHost(t, conn))
			sync(t, conn, mine, nil)
			assert.Equal(t, "mine", onHost(t, conn))
		})

		t.Run("after a sync that was cut short", func(t *testing.T) {
			conn, mine, theirs := connect(t), treeWith(t, "mine"), treeWith(t, "them")
			sync(t, conn, mine, nil)
			require.Error(t, SyncWithOptions(t.Context(), conn, theirs, badRsyncFlagCfg(), nil, nil))
			require.Equal(t, "mine", onHost(t, conn))
			sync(t, conn, theirs, nil)
			assert.Equal(t, "them", onHost(t, conn))
		})

		for name, marker := range map[string]string{"can't be read": "{", "is empty, as on a full disk": ""} {
			t.Run("when the marker "+name, func(t *testing.T) {
				conn, mine, theirs := connect(t), treeWith(t, "mine"), treeWith(t, "them")
				sync(t, conn, mine, nil)
				require.NoError(t, os.WriteFile(filepath.Join(conn.Host.Dir, sourceMarkerFile), []byte(marker), 0o600))
				sync(t, conn, theirs, nil)
				assert.Equal(t, "them", onHost(t, conn))
			})
		}

		// An rr before 0.33 didn't compare checksums, so its marker proves nothing.
		t.Run("once after an older rr synced", func(t *testing.T) {
			conn, mine := connect(t), treeWith(t, "mine")
			file := filepath.Join(conn.Host.Dir, "f")
			writeAtFixedTime(t, file, "them")
			var older map[string]any
			data, err := json.Marshal(buildSourceMarker(mine, localMachine(mine)))
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(data, &older))
			require.NotContains(t, older, "mixed")
			require.NoError(t, os.WriteFile(filepath.Join(conn.Host.Dir, sourceMarkerFile), data, 0o600))

			MarkUsed(conn) // rr exec doesn't replace any files
			sync(t, conn, mine, nil)
			assert.Equal(t, "mine", onHost(t, conn))

			writeAtFixedTime(t, file, "odd!")
			sync(t, conn, mine, nil)
			assert.Equal(t, "odd!", onHost(t, conn), "the second sync goes by size and time again")
		})

		t.Run("in a dry run, which leaves that to the next sync too", func(t *testing.T) {
			conn, mine, theirs := connect(t), treeWith(t, "mine"), treeWith(t, "them")
			sync(t, conn, mine, nil)
			assert.Regexp(t, `(?m)^f$`, sync(t, conn, theirs, &SyncOptions{DryRun: true}, "-v"))
			sync(t, conn, theirs, nil)
			assert.Equal(t, "them", onHost(t, conn))
		})

		// Reading every file on both sides is too slow to do each time.
		t.Run("and goes by size and time while one tree syncs", func(t *testing.T) {
			conn, mine, theirs := connect(t), treeWith(t, "mine"), treeWith(t, "them")
			sync(t, conn, mine, nil)
			sync(t, conn, theirs, nil)
			writeAtFixedTime(t, filepath.Join(conn.Host.Dir, "f"), "odd!")
			sync(t, conn, theirs, nil)
			assert.Equal(t, "odd!", onHost(t, conn))
		})
	})
}
