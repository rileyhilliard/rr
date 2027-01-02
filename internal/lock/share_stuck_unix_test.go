//go:build !windows

package lock

// What a run does when something keeps it from changing a shared lock: a process
// with the host's mutex, a disk that's full, or another run that was faster.

import (
	stderrors "errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	sshtesting "github.com/rileyhilliard/rr/pkg/sshutil/testing"
)

// killed puts a run on the host whose rr was killed, and returns its lock.
func killed(t *testing.T, cfg config.LockConfig, dir string, slots int, opts ...AcquireOption) *Lock {
	t.Helper()
	l := hold(t, cfg, slotsIn(dir, slots), opts...)
	changeInfo(t, l, func(info *LockInfo) { info.PID = deadPid(t) })
	return l
}

// A process that has the mutex and doesn't go on, or any other whose pid is in the
// guard, is what the wait is about. It isn't a run, and no rr unlock ends it.
func TestShareStuck_MutexStaysTaken(t *testing.T) {
	defer SetRetryIntervalForTesting(20 * time.Millisecond)()
	waitForMutex(t, 0)
	tests := []struct {
		name  string
		there func(*testing.T, config.LockConfig)
		whole bool
	}{
		{"on a free host", func(*testing.T, config.LockConfig) {}, false},
		{"beside another run", func(t *testing.T, cfg config.LockConfig) { hold(t, cfg, slotsIn(otherDir, 3)) }, false},
		{"behind a killed run, for the whole host", func(t *testing.T, cfg config.LockConfig) { killed(t, cfg, otherDir, 3) }, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, _ := freeLocalLock(t, 50*time.Millisecond)
			require.NoError(t, os.MkdirAll(cfg.Dir, 0o755))
			tt.there(t, cfg)
			guard := writeGuard(t, cfg, 1, fmt.Sprintf("%d X.1", os.Getpid()), 0)

			var waits []Wait
			_, err := Acquire(slotsIn(repoDir, 3), cfg, "late", WithExclusive(tt.whole), WithWaitFunc(func(wait Wait) { waits = append(waits, wait) }))

			require.Len(t, waits, 1)
			assert.Equal(t, WaitLockBusy, waits[0].Reason)
			names := fmt.Sprintf("has been changing for too long (%s names it)", guard)
			assert.Equal(t, fmt.Sprintf("the lock on dev, which process %d there %s", os.Getpid(), names), waits[0].Describe("dev"))
			require.True(t, errors.IsCode(err, errors.ErrLock), "got %v", err)
			assert.ErrorContains(t, err, fmt.Sprintf("Lock timeout after 50ms: process %d on dev has been changing the lock for too long (%s names it)", os.Getpid(), guard))
			assert.ErrorContains(t, err, "delete "+guard)
			assert.ErrorContains(t, err, "'rr unlock' doesn't help")
			assert.NotContains(t, err.Error(), unknownHolder)

			require.NoError(t, os.Remove(guard))
			hold(t, cfg, slotsIn(repoDir, 3), WithExclusive(tt.whole))
		})
	}
}

// A host that can't write can't clear away a killed run either. Waiting for that
// run would go on forever, so the error comes at once, as for a run that wants a
// slot there.
func TestShareStuck_HostThatCannotClearAKilledRun(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write everywhere")
	}
	t.Setenv("LC_ALL", "C")
	readOnly := func(t *testing.T, dir string) {
		t.Helper()
		require.NoError(t, os.Chmod(dir, 0o555))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	}
	tests := []struct {
		name   string
		breaks func(t *testing.T, cfg config.LockConfig, gone *Lock)
		fails  bool
	}{
		{"next to the lock", func(t *testing.T, cfg config.LockConfig, _ *Lock) { readOnly(t, cfg.Dir) }, true},
		{"in the run's directory", func(t *testing.T, _ config.LockConfig, gone *Lock) { readOnly(t, gone.Dir) }, true},
		{"another login user's lock", func(t *testing.T, cfg config.LockConfig, _ *Lock) { readOnly(t, LockDir(cfg)) }, false},
		{"another login user's lock without runs", func(t *testing.T, cfg config.LockConfig, gone *Lock) {
			require.NoError(t, os.RemoveAll(gone.Dir))
			readOnly(t, LockDir(cfg))
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, _ := freeLocalLock(t, time.Second)
			tt.breaks(t, cfg, killed(t, cfg, otherDir, 3))
			if !tt.fails {
				assert.Equal(t, WaitExclusive, refused(t, cfg, slotsIn(repoDir, 3), WithExclusive(true)).Reason)
				return
			}
			_, err := TryAcquire(slotsIn(repoDir, 3), cfg, "make bench", WithExclusive(true))
			require.True(t, errors.IsCode(err, errors.ErrLockFailed), "got %v", err)
			assert.ErrorContains(t, err, "Couldn't take over the run in "+filepath.Join(LockDir(cfg), "runs"))
			assert.ErrorContains(t, err, "Permission denied")
			assert.ErrorContains(t, err, "its disk has space")
		})
	}

	t.Run("a host without slots keeps waiting", func(t *testing.T) {
		cfg, _ := freeLocalLock(t, time.Second)
		killed(t, cfg, otherDir, 1)
		readOnly(t, cfg.Dir)
		assert.Equal(t, WaitHeld, refused(t, cfg, slotsIn(repoDir, 1)).Reason)
	})
}

// A host that's short of memory can kill any command. That says nothing about the
// lock, so a run that waits for a killed one's place tries again.
func TestShareStuck_HostKillsTheCommandThatClears(t *testing.T) {
	defer SetRetryIntervalForTesting(20 * time.Millisecond)()
	cfg, _ := freeLocalLock(t, 10*time.Second)
	gone := killed(t, cfg, otherDir, 2)
	conn, client := scriptedConn(repoDir)
	conn.Host.Slots = slotsIn(repoDir, 2).Host.Slots
	kills := 0
	client.kill = func(cmd string) bool {
		if kills == 2 || readsState(cmd) || !strings.Contains(cmd, gone.Dir) {
			return false
		}
		kills++
		return true
	}
	l, err := Acquire(conn, cfg, "make bench", WithExclusive(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Release() })
	assert.Equal(t, 2, kills)
	assert.NoDirExists(t, gone.Dir)
}

// joinsOrLeaves reports whether cmd is a join, or the cleanup after one that failed.
func joinsOrLeaves(cmd string) bool {
	return slices.Contains([]string{"join", "remove_run"}, sshtesting.LockCommand(cmd))
}

// The same goes for a run that wants a slot, whichever of its commands is killed.
// A join may have put it on the host by then, and it mustn't wait for itself.
func TestShareStuck_HostKillsACommandOfARunThatJoins(t *testing.T) {
	defer SetRetryIntervalForTesting(20 * time.Millisecond)()
	tests := []struct {
		name  string
		kills int
		picks func(cmd string) bool
	}{
		{"the one that reads the lock", 1, readsState},
		{"the join", 1, joinsOrLeaves},
		{"the join and the cleanup after it", 2, joinsOrLeaves},
		{"the join and two cleanups", 3, joinsOrLeaves},
	}
	for _, tt := range tests {
		for _, tries := range []string{"waiting", "trying host after host"} {
			t.Run(tt.name+", "+tries, func(t *testing.T) {
				cfg, _ := freeLocalLock(t, 10*time.Second)
				hold(t, cfg, slotsIn(otherDir, 2))
				conn, client := scriptedConn(repoDir)
				conn.Host.Slots = slotsIn(repoDir, 2).Host.Slots
				kills := 0
				client.killed = func(cmd string) bool {
					if kills == tt.kills || !tt.picks(cmd) {
						return false
					}
					kills++
					return true
				}
				acquire := func() (*Lock, error) { return Acquire(conn, cfg, "make test") }
				if tries != "waiting" {
					acquire = func() (l *Lock, err error) {
						for range tt.kills + 1 {
							if l, err = TryAcquire(conn, cfg, "make test"); !stderrors.Is(err, ErrLocked) {
								break
							}
						}
						return l, err
					}
				}
				l, err := acquire()
				require.NoError(t, err)
				t.Cleanup(func() { _ = l.Release() })
				assert.Equal(t, tt.kills, kills)
				assert.Equal(t, map[string][]int{otherDir: {0}, repoDir: {1}}, onHost(t, cfg))
			})
		}
	}
}

// A host that kills every command isn't held by anyone, and the run says so.
func TestShareStuck_HostKillsEveryJoin(t *testing.T) {
	defer SetRetryIntervalForTesting(20 * time.Millisecond)()
	cfg, _ := freeLocalLock(t, 50*time.Millisecond)
	conn, client := scriptedConn(repoDir)
	conn.Host.Slots = slotsIn(repoDir, 2).Host.Slots
	client.kill = joinsOrLeaves
	var waits []Wait
	_, err := Acquire(conn, cfg, "make test", WithWaitFunc(func(wait Wait) { waits = append(waits, wait) }))

	require.Len(t, waits, 1)
	assert.Equal(t, WaitLockBusy, waits[0].Reason)
	assert.Equal(t, "the lock on dev, which couldn't be changed: the host killed the command (exit 137)", waits[0].Describe("dev"))
	require.True(t, errors.IsCode(err, errors.ErrLock), "got %v", err)
	assert.ErrorContains(t, err, "Lock timeout after 50ms: the lock on dev couldn't be changed: the host killed the command (exit 137)")
	assert.ErrorContains(t, err, "out of memory")
	assert.NotContains(t, err.Error(), unknownHolder)
}

// Two runs wait for the place of a killed one. While the second looks, the first
// clears it away and takes a slot. The second doesn't wait for its next turn then.
func TestShareStuck_AnotherRunClearsTheKilledOneFirst(t *testing.T) {
	tests := []struct {
		name  string
		there func(*testing.T, config.LockConfig)
	}{
		{"it had the whole host", func(t *testing.T, cfg config.LockConfig) { killed(t, cfg, repoDir, 2, WithExclusive(true)) }},
		{"two had all the slots", func(t *testing.T, cfg config.LockConfig) {
			first, second := hold(t, cfg, slotsIn(repoDir, 2)), hold(t, cfg, slotsIn(otherDir, 2))
			for _, l := range []*Lock{first, second} {
				changeInfo(t, l, func(info *LockInfo) { info.PID = deadPid(t) })
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, _ := freeLocalLock(t, time.Second)
			tt.there(t, cfg)
			conn, client := scriptedConn(fourthDir)
			conn.Host.Slots = slotsIn(fourthDir, 2).Host.Slots
			looked := false
			client.after = func(cmd string) {
				if readsState(cmd) && !looked {
					looked = true
					hold(t, cfg, slotsIn(thirdDir, 2))
				}
			}
			hold(t, cfg, conn)
			assert.Equal(t, map[string][]int{thirdDir: {0}, fourthDir: {1}}, onHost(t, cfg))
		})
	}
}

// The host can kill only the mv that puts the run in place, when that's done. The
// run has its slot then, and would wait for itself if it took that for a failure.
func TestShareStuck_HostKillsTheRename(t *testing.T) {
	const killedMv = `mv() {
	command mv "$@" || return
	for to; do :; done
	case "$to" in (*/rr.lock|*/rr.lock/runs/*) return 137;; esac
}
`
	for name, others := range map[string][]string{"opening the host": nil, "joining another run": {otherDir}} {
		t.Run(name, func(t *testing.T) {
			inEachShell(t, func(t *testing.T, shell string) {
				s := newSharing(t, shell)
				want := map[string][]int{repoDir: {len(others)}}
				for i, dir := range others {
					s.join(dir, 2)
					want[dir] = []int{i}
				}
				info, err := NewLockInfo("make test")
				require.NoError(t, err)
				info.Dir = repoDir
				_, result, err := startingWith(killedMv, s.asker(repoDir)).joinShared(s.cfg, info, repoDir, 2, false, "")
				require.NoError(t, err)
				assert.Equal(t, joined, result)
				assert.Equal(t, want, s.occupied())
			})
		})
	}
}
