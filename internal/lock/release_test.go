package lock

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	rrerrors "github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
)

// A run releases its lock early, as soon as the command finishes, and again
// when its workflow closes. If another run takes the lock in between, the
// second release and any late info write must leave that run's lock alone.
func TestRelease_LateCallsDontTouchTheNextHoldersLock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("local client uses a POSIX shell")
	}
	cfg := config.LockConfig{
		Enabled: true,
		Timeout: time.Second,
		Stale:   10 * time.Minute,
		Dir:     filepath.Join(t.TempDir(), "locks"),
	}
	conn := host.NewLocalHostConnection("dev", config.Host{Local: true})

	first, err := TryAcquire(conn, cfg, "first run")
	require.NoError(t, err)
	require.NoError(t, first.Release())

	next, err := TryAcquire(conn, cfg, "next run")
	require.NoError(t, err)
	t.Cleanup(func() { _ = next.Release() })

	assert.NoError(t, first.Release(), "a second release is a no-op")
	assert.NoError(t, first.UpdateCommand("late update"))
	assert.NoError(t, first.SetJobPGID(12345))

	require.True(t, IsLocked(conn, cfg), "the next run's lock is still there")
	info := GetLockInfo(conn, cfg)
	require.NotNil(t, info)
	assert.Equal(t, "next run", info.Command)
	assert.Zero(t, info.JobPGID)
}

// A release whose removal fails leaves the lock held by this run, so a
// later release (the workflow's close) retries instead of returning nil and
// leaving the lock for others to wait out until it's stale.
func TestRelease_FailedRemovalIsRetried(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("local client uses a POSIX shell")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores the read-only dir")
	}
	base := filepath.Join(t.TempDir(), "locks")
	cfg := config.LockConfig{Enabled: true, Timeout: time.Second, Stale: 10 * time.Minute, Dir: base}
	conn := host.NewLocalHostConnection("dev", config.Host{Local: true})

	l, err := TryAcquire(conn, cfg, "run")
	require.NoError(t, err)

	// rm -rf can't unlink entries from a read-only parent.
	require.NoError(t, os.Chmod(base, 0o555))
	t.Cleanup(func() { _ = os.Chmod(base, 0o755) })
	require.Error(t, l.Release())
	require.True(t, IsLocked(conn, cfg))
	require.NotNil(t, GetLockInfo(conn, cfg), "it still says whose it is, so it can go stale if this run dies")

	require.NoError(t, os.Chmod(base, 0o755))
	require.NoError(t, l.Release(), "the retry removes it")
	assert.False(t, IsLocked(conn, cfg))
}

// stealStale makes the lock look abandoned, as it does after its holder's
// machine slept past lock.stale, and takes it for another run.
func stealStale(t *testing.T, conn *host.Connection, cfg config.LockConfig, command string) *Lock {
	t.Helper()
	makeStale(t, cfg)
	thief, err := TryAcquire(conn, cfg, command)
	require.NoError(t, err)
	t.Cleanup(func() { _ = thief.Release() })
	return thief
}

// makeStale dates the holder's last heartbeat to before cfg.Stale.
func makeStale(t *testing.T, cfg config.LockConfig) {
	t.Helper()
	old := time.Now().Add(-2 * cfg.Stale)
	require.NoError(t, os.Chtimes(filepath.Join(LockDir(cfg), "info.json"), old, old))
}

// A run whose lock was stolen while its machine slept doesn't release the new
// holder's lock when it wakes up, so a third run doesn't get in next to it.
func TestRelease_LeavesAStolenLockAlone(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	sleeper := holdLock(t, connIn(repoDir), cfg)
	sleeper.StartHeartbeat()
	stealStale(t, connIn(otherDir), cfg, "thief")
	third := JoinQueue(t.Context(), connIn(thirdDir), cfg, "third", nil)

	require.NoError(t, sleeper.Release())
	assert.False(t, sleeper.heartbeatRunning(), "it no longer keeps the thief's lock fresh")
	assert.Equal(t, "thief", holderCommand(connIn(repoDir), cfg))
	_, err := TryAcquire(connIn(thirdDir), cfg, "third", WithTicket(third))
	require.ErrorIs(t, err, ErrLocked)
	require.NoError(t, sleeper.Release(), "later calls are no-ops")
}

// Between a thief's mkdir and its info.json, and when info.json can't be
// parsed, nothing says whose lock it is. It's left alone.
func TestRelease_LeavesALockWithoutAnOwnerAlone(t *testing.T) {
	infoFile := func(cfg config.LockConfig) string { return filepath.Join(LockDir(cfg), "info.json") }
	for name, breakInfo := range map[string]func(cfg config.LockConfig) error{
		"no info.json":    func(cfg config.LockConfig) error { return os.Remove(infoFile(cfg)) },
		"empty info.json": func(cfg config.LockConfig) error { return os.Truncate(infoFile(cfg), 0) },
	} {
		t.Run(name, func(t *testing.T) {
			cfg, _ := freeLocalLock(t, time.Second)
			held := holdLock(t, connIn(repoDir), cfg)
			require.NoError(t, breakInfo(cfg))

			require.NoError(t, held.Release())
			assert.DirExists(t, LockDir(cfg))
			require.NoError(t, os.RemoveAll(LockDir(cfg)))
		})
	}
}

// Not being able to ask who holds the lock isn't an answer: the release fails,
// and a later one tries again.
func TestRelease_FailsWhenTheHolderCannotBeRead(t *testing.T) {
	conn, mock := newMockConnection("testhost")
	cfg := config.LockConfig{Enabled: true, Timeout: time.Second, Stale: time.Minute, Dir: "/tmp"}
	held, err := TryAcquire(conn, cfg, "run")
	require.NoError(t, err)
	require.NoError(t, mock.Close())
	for range 2 {
		require.True(t, rrerrors.IsCode(held.Release(), rrerrors.ErrSSH))
	}
}

// Recording a job or a command after a steal would put this run's name on the
// new holder's lock, and its next release would remove it.
func TestLockUpdates_DontOverwriteAStolenLock(t *testing.T) {
	for name, update := range map[string]func(l *Lock) error{
		"UpdateCommand": func(l *Lock) error { return l.UpdateCommand("next shard") },
		"SetJobPGID":    func(l *Lock) error { return l.SetJobPGID(4242) },
	} {
		t.Run(name, func(t *testing.T) {
			cfg, _ := freeLocalLock(t, time.Second)
			sleeper := holdLock(t, connIn(repoDir), cfg)
			stealStale(t, connIn(otherDir), cfg, "thief")

			err := update(sleeper)
			require.True(t, rrerrors.IsCode(err, rrerrors.ErrLock), "got %v", err)
			info := GetLockInfo(connIn(repoDir), cfg)
			require.NotNil(t, info)
			assert.Equal(t, "thief", info.Command)
			assert.Zero(t, info.JobPGID)
			require.NoError(t, sleeper.Release())
			assert.Equal(t, "thief", holderCommand(connIn(repoDir), cfg))
		})
	}
}

// What a run records in its own lock never makes it look like another run's.
func TestRelease_RemovesItsOwnLockAfterUpdates(t *testing.T) {
	defer func(d time.Duration) { heartbeatInterval = d }(heartbeatInterval)
	heartbeatInterval = 5 * time.Millisecond
	cfg, _ := freeLocalLock(t, time.Second)
	conn := connIn(repoDir)
	held := holdLock(t, conn, cfg)
	makeStale(t, cfg)
	held.StartHeartbeat()
	require.Eventually(t, func() bool { return IsLocked(conn, cfg) }, 5*time.Second, 5*time.Millisecond,
		"the heartbeat makes the lock fresh again")
	require.NoError(t, held.UpdateCommand("shard 2"))
	require.NoError(t, held.SetJobPGID(4242))

	require.NoError(t, held.Release())
	assert.NoDirExists(t, LockDir(cfg))
}

// A heartbeat that finds no info.json leaves it that way. The file it would
// create in a thief's new lock dir would keep the thief from claiming it.
func TestHeartbeat_DoesNotCreateInfo(t *testing.T) {
	defer func(d time.Duration) { heartbeatInterval = d }(heartbeatInterval)
	heartbeatInterval = 5 * time.Millisecond
	cfg, _ := freeLocalLock(t, time.Second)
	conn, client := scriptedConn(repoDir)
	held := holdLock(t, conn, cfg)
	require.NoError(t, os.Remove(filepath.Join(LockDir(cfg), "info.json")))
	beats := make(chan struct{}, 1000)
	client.after = func(string) { beats <- struct{}{} }

	held.StartHeartbeat()
	for range 2 {
		select {
		case <-beats:
		case <-time.After(10 * time.Second):
			t.Fatal("no heartbeat")
		}
	}
	held.StopHeartbeat()
	assert.NoFileExists(t, filepath.Join(LockDir(cfg), "info.json"))
}
