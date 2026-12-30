package lock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	rrerrors "github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// stallingClient runs commands on this machine, except that those stall picks
// don't start until the host recovers. After Close every command fails.
type stallingClient struct {
	*host.LocalClient
	recovered chan struct{}
	recover   func()
	late      sync.WaitGroup // commands that stalled and haven't finished

	mu     sync.Mutex
	stall  func(cmd string) bool
	asked  []string
	closed atomic.Bool
}

// stalling puts a stallingClient in the way of conn's commands. The host
// recovers when the test ends, if it hasn't before.
func stalling(t *testing.T, conn *host.Connection) *stallingClient {
	t.Helper()
	c := &stallingClient{LocalClient: host.NewLocalClient(), recovered: make(chan struct{})}
	c.recover = sync.OnceFunc(func() {
		c.stallWhen(nil) // no late.Add once cleanup is in late.Wait
		close(c.recovered)
	})
	t.Cleanup(func() {
		c.recover()
		c.late.Wait()
	})
	conn.Client = c
	return c
}

// stallWhen makes the host stall on the commands that pick returns true for.
func (c *stallingClient) stallWhen(pick func(cmd string) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stall = pick
}

func (c *stallingClient) Exec(cmd string) (stdout, stderr []byte, exitCode int, err error) {
	if c.closed.Load() {
		return nil, nil, -1, errors.New("use of closed network connection")
	}
	c.mu.Lock()
	c.asked = append(c.asked, cmd)
	stalls := c.stall != nil && c.stall(cmd)
	if stalls {
		c.late.Add(1)
	}
	c.mu.Unlock()
	if stalls {
		defer c.late.Done()
		<-c.recovered
	}
	return c.LocalClient.Exec(cmd)
}

func (c *stallingClient) Close() error {
	c.closed.Store(true)
	return nil
}

func (c *stallingClient) commands() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.asked)
}

func everyCommand(string) bool { return true }

// nthCommand picks the nth command from now, counting from 1, and calls then
// when it comes. Every one after it stalls too, as on a host that hangs.
func nthCommand(n int, then func()) func(string) bool {
	count := 0
	return func(string) bool {
		count++
		if count == n && then != nil {
			then()
		}
		return count >= n
	}
}

// soon fails the test when fn takes longer than any limit in these tests allows.
func soon(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s is still waiting for the host", what)
	}
}

// commandsToTakeALock is how many commands acquire runs to take a free lock.
func commandsToTakeALock(t *testing.T, acquire acquireFunc) int {
	t.Helper()
	cfg, conn := freeLocalLock(t, time.Second)
	client := stalling(t, conn)
	lck, err := acquire(conn, cfg, "make test")
	require.NoError(t, err)
	n := client.commands()
	require.NoError(t, lck.Release())
	return n
}

// Whichever command a host hangs on, taking its lock ends after one limit.
func TestStalled_TakingTheLockEnds(t *testing.T) {
	for name, acquire := range bothAcquires {
		for n := 1; n <= commandsToTakeALock(t, acquire); n++ {
			t.Run(fmt.Sprintf("%s/command %d", name, n), func(t *testing.T) {
				defer SetAnswerLimitForTesting(100 * time.Millisecond)()
				cfg, conn := freeLocalLock(t, time.Minute)
				client := stalling(t, conn)
				client.stallWhen(nthCommand(n, nil))

				var lck *Lock
				var err error
				soon(t, name, func() { lck, err = acquire(conn, cfg, "make test") })

				assert.Nil(t, lck)
				require.ErrorIs(t, err, sshutil.ErrNoAnswer)
				assert.True(t, rrerrors.IsCode(err, rrerrors.ErrSSH), "got %v", err)
				assert.Contains(t, err.Error(), "'"+conn.Name+"' didn't answer within 100ms")
				assert.Equal(t, n, client.commands(), "nothing is asked of a host that was given up")
			})
		}
	}
}

// Ctrl+C while a host hangs is the user stopping the run, not a broken host.
func TestStalled_TakingTheLockStopsOnCancel(t *testing.T) {
	for name, acquire := range bothAcquires {
		for n := 1; n <= commandsToTakeALock(t, acquire); n++ {
			t.Run(fmt.Sprintf("%s/command %d", name, n), func(t *testing.T) {
				defer SetAnswerLimitForTesting(time.Hour)()
				defer host.SetStopGraceForTesting(20 * time.Millisecond)()
				cfg, conn := freeLocalLock(t, time.Minute)
				client := stalling(t, conn)
				ctx, cancel := context.WithCancel(t.Context())
				client.stallWhen(nthCommand(n, cancel))

				var err error
				soon(t, name, func() { _, err = acquire(conn, cfg, "make test", WithContext(ctx)) })

				require.ErrorIs(t, err, context.Canceled)
				assert.True(t, rrerrors.IsCode(err, rrerrors.ErrInterrupted), "got %v", err)
				assert.Contains(t, err.Error(), "Stopped while waiting for '"+conn.Name+"' to answer")
			})
		}
	}
}

// A host can run the command that takes the lock after rr gave up on it. The
// lock then says whose it is, so it goes stale like any other. A lock directory
// without a holder would block the host until someone runs rr unlock.
func TestStalled_LateLockNamesItsHolder(t *testing.T) {
	for name, acquire := range bothAcquires {
		t.Run(name, func(t *testing.T) {
			defer SetAnswerLimitForTesting(100 * time.Millisecond)()
			cfg, conn := freeLocalLock(t, time.Minute)
			client := stalling(t, conn)
			client.stallWhen(func(cmd string) bool { return makesLockDir(cfg, cmd) })
			soon(t, name, func() {
				_, err := acquire(conn, cfg, "make test")
				require.ErrorIs(t, err, sshutil.ErrNoAnswer)
			})
			require.NoDirExists(t, LockDir(cfg))

			client.recover()
			client.late.Wait()

			require.DirExists(t, LockDir(cfg), "the late command ran")
			other := host.NewLocalHostConnection("dev", config.Host{Local: true})
			assert.Equal(t, "make test", holderCommand(other, cfg))
		})
	}
}

// When the command that takes the lock fails without an exit code, rr can't tell
// whether the directory it would clean up is its own.
func TestFailedLockCommandLeavesTheHoldersLock(t *testing.T) {
	for name, acquire := range bothAcquires {
		t.Run(name, func(t *testing.T) {
			cfg, conn := freeLocalLock(t, time.Minute)
			other := host.NewLocalHostConnection("dev", config.Host{Local: true})
			scripted(conn, func(local *host.LocalClient, cmd string) ([]byte, []byte, int, error) {
				if !makesLockDir(cfg, cmd) {
					return local.Exec(cmd)
				}
				_, err := TryAcquire(other, cfg, "other run") // it gets there first
				require.NoError(t, err)
				return nil, nil, -1, errors.New("session refused")
			})

			_, err := acquire(conn, cfg, "make test")

			require.ErrorContains(t, err, "session refused")
			assert.Equal(t, "other run", holderCommand(other, cfg))
		})
	}
}

// The slow notice is for a host that keeps rr waiting, not for a lock that does.
func TestSlowNotice(t *testing.T) {
	const limit = 2 * time.Second // so the notice comes after 500ms
	tests := []struct {
		name  string
		delay time.Duration // before every command
		held  bool
		want  int32
	}{
		{name: "fast host", want: 0},
		{name: "slow host", delay: 700 * time.Millisecond, want: 1},
		{name: "fast host with a held lock", held: true, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer SetAnswerLimitForTesting(limit)()
			defer SetRetryIntervalForTesting(20 * time.Millisecond)()
			cfg, conn := freeLocalLock(t, time.Second)
			if tt.held {
				holder, err := TryAcquire(conn, cfg, "other")
				require.NoError(t, err)
				defer func() { _ = holder.Release() }()
			}
			scripted(conn, func(local *host.LocalClient, cmd string) ([]byte, []byte, int, error) {
				time.Sleep(tt.delay)
				return local.Exec(cmd)
			})
			var notices atomic.Int32

			lck, err := Acquire(conn, cfg, "make test", WithSlowFunc(func() { notices.Add(1) }))

			if tt.held {
				require.True(t, rrerrors.IsCode(err, rrerrors.ErrLock), "got %v", err)
			} else {
				require.NoError(t, err)
				defer func() { _ = lck.Release() }()
			}
			assert.Equal(t, tt.want, notices.Load())
		})
	}
}

func TestStalled_ReleaseEnds(t *testing.T) {
	for _, heartbeatStuck := range []bool{false, true} {
		t.Run(fmt.Sprintf("heartbeat stuck: %t", heartbeatStuck), func(t *testing.T) {
			defer SetAnswerLimitForTesting(200 * time.Millisecond)()
			defer SetHeartbeatIntervalForTesting(10 * time.Millisecond)()
			cfg, conn := freeLocalLock(t, time.Second)
			client := stalling(t, conn)
			lck, err := TryAcquire(conn, cfg, "make test")
			require.NoError(t, err)
			before := client.commands()
			client.stallWhen(everyCommand)
			if heartbeatStuck {
				lck.StartHeartbeat()
				require.Eventually(t, func() bool { return client.commands() > before }, 5*time.Second, time.Millisecond)
			}

			soon(t, "Release", func() { err = lck.Release() })

			require.ErrorIs(t, err, sshutil.ErrNoAnswer)
			soon(t, "a second Release", func() { assert.ErrorIs(t, lck.Release(), sshutil.ErrNoAnswer) })
			assert.DirExists(t, LockDir(cfg), "the lock is still ours on the host")
		})
	}
}

// The heartbeat runs beside the user's command, on the same connection. A
// machine that's too busy to answer it in time must not lose that command.
func TestStalled_HeartbeatLeavesTheRunAlone(t *testing.T) {
	const limit = 100 * time.Millisecond
	defer SetAnswerLimitForTesting(limit)()
	defer SetHeartbeatIntervalForTesting(10 * time.Millisecond)()
	cfg, conn := freeLocalLock(t, time.Second)
	client := stalling(t, conn)
	lck, err := TryAcquire(conn, cfg, "one")
	require.NoError(t, err)
	stuck := make(chan struct{})
	client.stallWhen(func(string) bool { // only the first command from here on
		select {
		case <-stuck:
			return false
		default:
			close(stuck)
			return true
		}
	})
	lck.StartHeartbeat()
	<-stuck

	soon(t, "UpdateCommand", func() { require.NoError(t, lck.UpdateCommand("two")) })
	assert.Equal(t, "two", holderCommand(conn, cfg))
	time.Sleep(3 * limit) // the beat's limit passes, which nothing shows
	assert.False(t, client.closed.Load(), "the connection is still open")

	client.recover()
	client.stallWhen(nil)
	infoFile := filepath.Join(LockDir(cfg), "info.json")
	old := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(infoFile, old, old))
	require.Eventually(t, func() bool {
		info, err := os.Stat(infoFile)
		return err == nil && info.ModTime().After(old.Add(time.Minute))
	}, 5*time.Second, 10*time.Millisecond, "the heartbeat goes on once the host answers")
	require.NoError(t, lck.Release())
}

func TestStalled_UpdateCommandEnds(t *testing.T) {
	defer SetAnswerLimitForTesting(100 * time.Millisecond)()
	cfg, conn := freeLocalLock(t, time.Second)
	client := stalling(t, conn)
	lck, err := TryAcquire(conn, cfg, "one")
	require.NoError(t, err)
	client.stallWhen(everyCommand)

	soon(t, "UpdateCommand", func() { err = lck.UpdateCommand("two") })

	require.ErrorIs(t, err, sshutil.ErrNoAnswer)
	assert.True(t, rrerrors.IsCode(err, rrerrors.ErrSSH), "got %v", err)
}

func TestStalled_JoiningTheQueueEnds(t *testing.T) {
	t.Run("at the limit", func(t *testing.T) {
		defer SetAnswerLimitForTesting(100 * time.Millisecond)()
		cfg, conn := freeLocalLock(t, time.Second)
		stalling(t, conn).stallWhen(everyCommand)

		var ticket *Ticket
		soon(t, "JoinQueue", func() { ticket = JoinQueue(t.Context(), conn, cfg, "make test", nil) })

		assert.Empty(t, ticket.name, "it has no place in line")
		soon(t, "Leave", func() { ticket.Leave(t.Context()) })
	})

	t.Run("when the context ends", func(t *testing.T) {
		defer SetAnswerLimitForTesting(time.Hour)()
		defer host.SetStopGraceForTesting(20 * time.Millisecond)()
		cfg, conn := freeLocalLock(t, time.Second)
		ctx, cancel := context.WithCancel(t.Context())
		stalling(t, conn).stallWhen(nthCommand(1, cancel))

		soon(t, "JoinQueue", func() { JoinQueue(ctx, conn, cfg, "make test", nil) })
	})
}
