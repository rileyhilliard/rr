package lock

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock/script"
	"github.com/rileyhilliard/rr/internal/util"
	sshtesting "github.com/rileyhilliard/rr/pkg/sshutil/testing"
)

// removesLock reports whether cmd is the one that removes a held lock.
func removesLock(cmd string) bool {
	return sshtesting.LockCommand(cmd) == "remove_whole"
}

// beforeRemoval runs hook once, right before conn's first removal command.
func beforeRemoval(conn *host.Connection, hook func()) *host.Connection {
	var once sync.Once
	return scripted(conn, func(local *host.LocalClient, cmd string) ([]byte, []byte, int, error) {
		if removesLock(cmd) {
			once.Do(hook)
		}
		return local.Exec(cmd)
	})
}

// lockEntries lists what's in lock.dir, without the queue.
func lockEntries(t *testing.T, cfg config.LockConfig) []string {
	t.Helper()
	entries, err := os.ReadDir(cfg.Dir)
	require.NoError(t, err)
	var names []string
	for _, entry := range entries {
		if entry.Name() != "rr.queue" {
			names = append(names, entry.Name())
		}
	}
	return names
}

// A run that judged a lock abandoned acts on that a round trip later. By then
// the lock can be someone's again.
func TestStaleLock_LeftAloneWhenItCameBackToLife(t *testing.T) {
	tests := []struct {
		name  string
		since func(t *testing.T, cfg config.LockConfig) // what happens after the judgement
		want  string                                    // whose lock it is in the end
	}{
		{"another run took it over", func(t *testing.T, cfg config.LockConfig) {
			_, err := TryAcquire(connIn(otherDir), cfg, "other")
			require.NoError(t, err)
		}, "other"},
		{"its holder sent a heartbeat", func(t *testing.T, cfg config.LockConfig) {
			now := time.Now()
			require.NoError(t, os.Chtimes(filepath.Join(LockDir(cfg), "info.json"), now, now))
		}, "make test"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, _ := freeLocalLock(t, time.Second)
			held, err := TryAcquire(connIn(repoDir), cfg, "make test")
			require.NoError(t, err)
			t.Cleanup(func() { _ = held.Release() })
			makeStale(t, cfg)

			slow := beforeRemoval(connIn(thirdDir), func() { tt.since(t, cfg) })
			_, err = TryAcquire(slow, cfg, "slow")
			require.ErrorIs(t, err, ErrLocked)
			assert.Equal(t, tt.want, holderCommand(connIn(repoDir), cfg))
			assert.Equal(t, []string{"rr.lock"}, lockEntries(t, cfg))
			assert.NoFileExists(t, filepath.Join(LockDir(cfg), "removing.1"))
		})
	}
}

// Another user's info file can be unreadable. Its age still tells whether the
// lock is abandoned.
func TestStaleLock_WithUnreadableInfo(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read everything")
	}
	for _, stale := range []bool{true, false} {
		t.Run(fmt.Sprintf("stale=%t", stale), func(t *testing.T) {
			cfg, conn := freeLocalLock(t, time.Second)
			_, err := TryAcquire(conn, cfg, "first")
			require.NoError(t, err)
			if stale {
				makeStale(t, cfg)
			}
			require.NoError(t, os.Chmod(filepath.Join(LockDir(cfg), "info.json"), 0))

			var warning string
			second, err := TryAcquire(conn, cfg, "second", WithWarnFunc(func(msg string) { warning = msg }))
			if !stale {
				require.ErrorIs(t, err, ErrLocked)
				return
			}
			require.NoError(t, err)
			assert.Contains(t, warning, "holder: unknown")
			require.NoError(t, second.Release())
		})
	}
}

// Another run can take the lock over between a release's look at the holder
// and its removal.
func TestRelease_LeavesALockAloneThatWasJustTakenOver(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	sleeper := beforeRemoval(connIn(repoDir), func() { stealStale(t, connIn(otherDir), cfg, "thief") })
	held, err := TryAcquire(sleeper, cfg, "sleeper")
	require.NoError(t, err)

	require.NoError(t, held.Release())
	assert.Equal(t, "thief", holderCommand(connIn(repoDir), cfg))
}

// Runs that find the same abandoned lock at the same moment: one gets it.
func TestStaleLock_GoesToOneOfManyRuns(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	for round := range 10 {
		_, err := TryAcquire(connIn(repoDir), cfg, "dead run")
		require.NoError(t, err)
		makeStale(t, cfg)

		var wg sync.WaitGroup
		got := make(chan *Lock, 8)
		start := make(chan struct{})
		for i := range cap(got) {
			wg.Go(func() {
				<-start
				if l, err := TryAcquire(connIn(otherDir), cfg, fmt.Sprintf("run %d", i)); err == nil {
					got <- l
				}
			})
		}
		close(start)
		wg.Wait()
		close(got)

		var holders []string
		for l := range got {
			holders = append(holders, l.Info.Command)
			require.NoError(t, l.Release())
		}
		require.Len(t, holders, 1, "round %d", round)
		assert.Empty(t, lockEntries(t, cfg))
	}
}

// The host's clock and this machine's can be minutes apart. Only the host's
// says how old a lock is.
func TestStaleLock_GoesByTheHostsClock(t *testing.T) {
	tests := []struct {
		name  string
		clock time.Duration // the host's clock, compared to this machine's
		age   time.Duration // since the last heartbeat
		stale bool
	}{
		{"host behind, live lock", -10 * time.Minute, 5 * time.Second, false},
		{"host ahead, live lock", 10 * time.Minute, 5 * time.Second, false},
		{"host behind, abandoned lock", -10 * time.Minute, 5 * time.Minute, true},
		{"host ahead, abandoned lock", 10 * time.Minute, 5 * time.Minute, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hostNow := time.Now().Add(tt.clock)
			fakeCommand(t, "date", fmt.Sprintf(`if [ "$1" = +%%s ]; then echo %d; else exec "$REAL" "$@"; fi`, hostNow.Unix()))
			cfg, conn := freeLocalLock(t, time.Second)
			cfg.Stale = 90 * time.Second
			_, err := TryAcquire(conn, cfg, "first")
			require.NoError(t, err)
			touched := hostNow.Add(-tt.age)
			require.NoError(t, os.Chtimes(filepath.Join(LockDir(cfg), "info.json"), touched, touched))

			assert.Equal(t, !tt.stale, IsLocked(conn, cfg))
			second, err := TryAcquire(conn, cfg, "second")
			if tt.stale {
				require.NoError(t, err)
				assert.Equal(t, "second", second.Info.Command)
				return
			}
			require.ErrorIs(t, err, ErrLocked)
		})
	}
}

// The removal in every shell a host can log in with, against what it can find.
func TestRemoveLockHeldBy(t *testing.T) {
	const holder = `{"user":"it's \"me\"","command":"echo $HOME \\ 'x'"}`
	old := func(t *testing.T, path string, age time.Duration) {
		t.Helper()
		at := time.Now().Add(-age)
		require.NoError(t, os.Chtimes(path, at, at))
	}
	tests := []struct {
		name       string
		staleAfter time.Duration
		setup      func(t *testing.T, dir string)
		removed    bool
	}{
		{name: "own lock", setup: func(*testing.T, string) {}, removed: true},
		{name: "own lock, host clock set back", setup: func(t *testing.T, dir string) {
			old(t, filepath.Join(dir, "info.json"), -time.Hour)
		}, removed: true},
		{name: "stale lock", staleAfter: time.Minute, setup: func(t *testing.T, dir string) {
			old(t, filepath.Join(dir, "info.json"), time.Hour)
		}, removed: true},
		{name: "fresh lock", staleAfter: time.Minute, setup: func(*testing.T, string) {}},
		{name: "another holder", setup: func(t *testing.T, dir string) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "info.json"), []byte("{}\n"), 0o644))
		}},
		{name: "no info file", setup: func(t *testing.T, dir string) {
			require.NoError(t, os.Remove(filepath.Join(dir, "info.json")))
		}},
		{name: "removal that died half-way", setup: func(t *testing.T, dir string) {
			guard := filepath.Join(dir, "removing.1")
			require.NoError(t, os.WriteFile(guard, nil, 0o644))
			old(t, guard, 2*removalGuardTTL)
		}, removed: true},
		{name: "removal that's about to give up", setup: func(t *testing.T, dir string) {
			guard := filepath.Join(dir, "removing.1")
			require.NoError(t, os.WriteFile(guard, nil, 0o644))
			time.AfterFunc(500*time.Millisecond, func() { _ = os.Remove(guard) })
		}, removed: true},
	}
	for _, shell := range []string{"sh", "dash", "bash", "zsh"} {
		if _, err := exec.LookPath(shell); err != nil {
			t.Logf("no %s here", shell)
			continue
		}
		for _, tt := range tests {
			t.Run(shell+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				cfg, conn := freeLocalLock(t, time.Second)
				scripted(conn, func(local *host.LocalClient, cmd string) ([]byte, []byte, int, error) {
					return local.Exec(shell + " -c " + util.ShellQuote(cmd))
				})
				dir := LockDir(cfg)
				require.NoError(t, os.MkdirAll(dir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "info.json"), []byte(holder+"\n"), 0o644))
				tt.setup(t, dir)

				removed, _, err := removeLockHeldBy(conn, cfg, []byte(holder+"\n"), tt.staleAfter, script.IgnoreJobs)
				require.NoError(t, err)
				assert.Equal(t, tt.removed, removed)
				if tt.removed {
					assert.Empty(t, lockEntries(t, cfg))
					return
				}
				assert.DirExists(t, dir)
				assert.NoFileExists(t, filepath.Join(dir, "removing.1"))
			})
		}
	}
}

// Only one run at a time may remove a lock, even when an earlier removal died
// and left its guard. A release that can't get its turn hasn't released.
func TestRelease_WaitsForAnotherRemoval(t *testing.T) {
	cfg, conn := freeLocalLock(t, time.Second)
	held, err := TryAcquire(conn, cfg, "mine")
	require.NoError(t, err)
	leftBehind, live := filepath.Join(LockDir(cfg), "removing.1"), filepath.Join(LockDir(cfg), "removing.2")
	require.NoError(t, os.WriteFile(leftBehind, nil, 0o644))
	longAgo := time.Now().Add(-2 * removalGuardTTL)
	require.NoError(t, os.Chtimes(leftBehind, longAgo, longAgo))
	require.NoError(t, os.WriteFile(live, nil, 0o644))

	err = held.Release()
	require.True(t, errors.IsCode(err, errors.ErrLockFailed), "got %v", err)
	assert.Contains(t, err.Error(), "another run is removing it")
	assert.Equal(t, "mine", holderCommand(conn, cfg))
	assert.FileExists(t, live)

	require.NoError(t, os.Remove(live))
	require.NoError(t, held.Release())
	assert.Empty(t, lockEntries(t, cfg))
}

// A run that lost its lock must not keep the next holder's fresh: if that one
// dies, its lock would never go stale.
func TestHeartbeat_LeavesAnotherRunsLockAlone(t *testing.T) {
	defer SetHeartbeatIntervalForTesting(10 * time.Millisecond)()
	cfg, conn := freeLocalLock(t, time.Second)
	held, err := TryAcquire(conn, cfg, "sleeper")
	require.NoError(t, err)
	info := filepath.Join(LockDir(cfg), "info.json")
	own, err := os.ReadFile(info)
	require.NoError(t, err)
	age := func() time.Duration {
		st, err := os.Stat(info)
		require.NoError(t, err)
		return time.Since(st.ModTime())
	}

	stealStale(t, connIn(otherDir), cfg, "thief")
	makeStale(t, cfg)
	held.StartHeartbeat()
	defer held.StopHeartbeat()
	require.Never(t, func() bool { return age() < time.Minute }, 300*time.Millisecond, 10*time.Millisecond, "refreshed the thief's lock")

	// It's still going, for a lock that is its own.
	require.NoError(t, os.WriteFile(info, own, 0o644))
	makeStale(t, cfg)
	require.Eventually(t, func() bool { return age() < time.Minute }, 5*time.Second, 10*time.Millisecond)
}
