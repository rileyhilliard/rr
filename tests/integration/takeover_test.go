package integration

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
	"github.com/rileyhilliard/rr/internal/sync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// takeOver has another run take cfg's lock over from one that has been silent
// for long, and returns that run's lock.
func takeOver(t *testing.T, conn *host.Connection, cfg config.LockConfig) *lock.Lock {
	t.Helper()
	_, stderr, exitCode, err := conn.Client.Exec(fmt.Sprintf("touch -t 202001010000 %q", lock.LockDir(cfg)+"/info.json"))
	require.NoError(t, err)
	require.Zero(t, exitCode, string(stderr))
	next, err := lock.TryAcquire(conn, cfg, "next")
	require.NoError(t, err)
	t.Cleanup(func() { _ = next.Release() })
	return next
}

// remoteRsyncs lists the host's rsync processes that work on dir.
func remoteRsyncs(t *testing.T, conn *host.Connection, dir string) string {
	t.Helper()
	stdout, _, _, err := conn.Client.Exec(fmt.Sprintf(`ps -A -o args | grep -F "rsync --server" | grep -F -- %s | grep -v grep`, filepath.Base(dir)))
	require.NoError(t, err)
	return strings.TrimSpace(string(stdout))
}

// rsync has a connection of its own to the host, but it's a part of the run all
// the same: when another run takes the host over, a sync on its way is stopped,
// and no new sync or pull starts.
func TestTakeover_StopsAndRefusesRsync(t *testing.T) {
	owner, other := GetSSHConnection(t), GetSSHConnection(t)
	RequireRemoteRsync(t, owner)
	defer CleanupRemoteDir(t, owner, owner.Host.Dir)
	cfg := config.LockConfig{Enabled: true, Dir: "/tmp/rr-takeover-test", Timeout: 5 * time.Second, Stale: time.Hour}
	defer CleanupRemoteDir(t, owner, cfg.Dir)
	held, err := lock.TryAcquire(owner, cfg, "owner")
	require.NoError(t, err)
	t.Cleanup(func() { _ = held.Release() })

	localDir := TempSyncDirWithFiles(t, map[string]string{"small.txt": "small"})
	require.NoError(t, sync.Sync(t.Context(), owner, localDir, config.SyncConfig{}, nil), "with the lock it works as ever")
	require.Equal(t, "small", ReadRemoteFile(t, owner, owner.Host.Dir+"/small.txt"))
	pull := sync.PullOptions{Patterns: []config.PullItem{{Src: "small.txt"}}, DefaultDest: t.TempDir()}
	require.NoError(t, sync.Pull(t.Context(), owner, pull, nil))
	assert.FileExists(t, filepath.Join(pull.DefaultDest, "small.txt"))

	// Slow enough to be on its way still when the other run comes.
	require.NoError(t, os.WriteFile(filepath.Join(localDir, "big.bin"), make([]byte, 20<<20), 0o644))
	slow := make(chan error, 1)
	go func() {
		slow <- sync.Sync(t.Context(), owner, localDir, config.SyncConfig{Flags: []string{"--bwlimit=200", "--no-compress"}}, nil)
	}()
	require.Eventually(t, func() bool { return remoteRsyncs(t, other, owner.Host.Dir) != "" }, 15*time.Second, 50*time.Millisecond)
	takeOver(t, other, cfg)
	assert.Empty(t, remoteRsyncs(t, other, owner.Host.Dir))
	select {
	case err := <-slow:
		require.Error(t, err)
		assert.True(t, errors.IsCode(held.OrLost(err), errors.ErrLock))
	case <-time.After(20 * time.Second):
		t.Fatal("the sync goes on")
	}

	require.NoError(t, os.WriteFile(filepath.Join(localDir, "late.txt"), []byte("late"), 0o644))
	err = sync.Sync(t.Context(), owner, localDir, config.SyncConfig{Exclude: []string{"big.bin"}}, nil)
	assert.True(t, errors.IsCode(err, errors.ErrLock), "%v", err)
	assert.False(t, RemoteFileExists(t, other, owner.Host.Dir+"/late.txt"))
	pull.DefaultDest = t.TempDir()
	err = sync.Pull(t.Context(), owner, pull, nil)
	assert.True(t, errors.IsCode(err, errors.ErrLock), "%v", err)
	assert.NoFileExists(t, filepath.Join(pull.DefaultDest, "small.txt"))
	assert.True(t, held.Lost())
}

// A run that lost its host leaves the project's directory there as it is, up to
// the last file: the run that has the host now may be using it.
func TestTakeover_RefusedSyncChangesNothing(t *testing.T) {
	owner, other := GetSSHConnection(t), GetSSHConnection(t)
	RequireRemoteRsync(t, owner)
	defer CleanupRemoteDir(t, owner, owner.Host.Dir)
	cfg := config.LockConfig{Enabled: true, Dir: "/tmp/rr-takeover-test", Timeout: 5 * time.Second, Stale: time.Hour}
	defer CleanupRemoteDir(t, owner, cfg.Dir)
	held, err := lock.TryAcquire(owner, cfg, "owner")
	require.NoError(t, err)
	t.Cleanup(func() { _ = held.Release() })

	localDir := TempSyncDirWithFiles(t, map[string]string{"small.txt": "small", "bun.lock": "1"})
	syncCfg := config.SyncConfig{
		Preserve:      []string{"node_modules/"},
		Invalidations: []config.LockfileInvalidation{{Lockfile: "bun.lock", Dirs: []string{"node_modules/"}}},
	}
	require.NoError(t, sync.Sync(t.Context(), owner, localDir, syncCfg, nil))
	installed := owner.Host.Dir + "/node_modules/installed"
	CreateRemoteFile(t, owner, installed, "yes")
	later := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(filepath.Join(localDir, "bun.lock"), later, later))
	marker, err := sync.MarkerStamp(owner)
	require.NoError(t, err)
	require.NotEmpty(t, marker)

	takeOver(t, other, cfg)
	err = sync.Sync(t.Context(), owner, localDir, syncCfg, nil)
	assert.True(t, errors.IsCode(err, errors.ErrLock), "%v", err)
	assert.True(t, RemoteFileExists(t, other, installed))
	err = sync.Sync(t.Context(), owner, localDir, config.SyncConfig{Preserve: syncCfg.Preserve}, nil)
	assert.True(t, errors.IsCode(err, errors.ErrLock), "%v", err)
	after, err := sync.MarkerStamp(owner)
	require.NoError(t, err)
	assert.Equal(t, marker, after)
}

// The command a project has the host run for rsync can be anything a shell
// takes. It's a part of the run like the default one.
func TestTakeover_CustomRsyncPath(t *testing.T) {
	owner, other := GetSSHConnection(t), GetSSHConnection(t)
	RequireRemoteRsync(t, owner)
	defer CleanupRemoteDir(t, owner, owner.Host.Dir)
	cfg := config.LockConfig{Enabled: true, Dir: "/tmp/rr-takeover-test", Timeout: 5 * time.Second, Stale: time.Hour}
	defer CleanupRemoteDir(t, owner, cfg.Dir)
	held, err := lock.TryAcquire(owner, cfg, "owner")
	require.NoError(t, err)
	t.Cleanup(func() { _ = held.Release() })

	localDir := TempSyncDirWithFiles(t, map[string]string{"it's here.txt": "small"})
	used := owner.Host.Dir + "-used"
	defer CleanupRemoteDir(t, owner, used)
	flags := []string{fmt.Sprintf(`--rsync-path=cd /tmp && echo "it's $PWD" >> %s && rsync`, used)}
	require.NoError(t, sync.Sync(t.Context(), owner, localDir, config.SyncConfig{Flags: flags}, nil))
	assert.Equal(t, "small", ReadRemoteFile(t, owner, owner.Host.Dir+"/it's here.txt"))
	assert.Equal(t, "it's /tmp", strings.TrimSpace(ReadRemoteFile(t, owner, used)))

	takeOver(t, other, cfg)
	require.NoError(t, os.WriteFile(filepath.Join(localDir, "late.txt"), []byte("late"), 0o644))
	err = sync.Sync(t.Context(), owner, localDir, config.SyncConfig{Flags: flags}, nil)
	assert.True(t, errors.IsCode(err, errors.ErrLock), "%v", err)
	assert.False(t, RemoteFileExists(t, other, owner.Host.Dir+"/late.txt"))
}
