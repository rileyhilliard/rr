package lock

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	rrerrors "github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// isLockStale runs the staleness tests with their mock as the host.
func isLockStale(client sshutil.SSHClient, file string, stale time.Duration) bool {
	return background(&host.Connection{Client: client}).isLockStale(file, stale)
}

// readLockHolder reads from the holder test's mock host.
func readLockHolder(client sshutil.SSHClient, file string) string {
	return background(&host.Connection{Client: client}).readLockHolder(file)
}

// removeLockHeldBy runs the removal tests without a caller deadline.
func removeLockHeldBy(conn *host.Connection, dir string, holder []byte, stale time.Duration, jobs jobsMode) (bool, bool, error) {
	return background(conn).removeLockHeldBy(dir, holder, stale, jobs)
}

// The update must finish before the heartbeat gets an answer or times out.
// A short heartbeat limit would hide an update waiting for the same mutex.
func TestStalled_HeartbeatDoesNotBlockUpdates(t *testing.T) {
	defer SetAnswerLimitForTesting(time.Minute)()
	defer SetHeartbeatIntervalForTesting(10 * time.Millisecond)()
	cfg, conn := freeLocalLock(t, time.Second)
	client := stalling(t, conn)
	held, err := TryAcquire(conn, cfg, "one")
	require.NoError(t, err)
	defer held.StopHeartbeat()
	started := make(chan struct{})
	client.stallWhen(nthCommand(1, func() { close(started) }))
	held.StartHeartbeat()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the heartbeat didn't start")
	}
	client.stallWhen(nil)

	updated := make(chan error, 1)
	go func() { updated <- held.UpdateCommand("two") }()
	select {
	case err := <-updated:
		require.NoError(t, err)
		assert.Equal(t, "two", holderCommand(conn, cfg))
	case <-time.After(5 * time.Second):
		t.Error("UpdateCommand waited for the stalled heartbeat")
		client.recover()
		select {
		case <-updated:
		case <-time.After(5 * time.Second):
			t.Fatal("UpdateCommand is still blocked after recovery")
		}
	}
	require.NoError(t, held.Release())
}

// A canceled run shouldn't ask the host even to create the parent directory.
func TestStalled_CanceledBeforeAcquiring(t *testing.T) {
	for name, acquire := range bothAcquires {
		t.Run(name, func(t *testing.T) {
			cfg, conn := freeLocalLock(t, time.Minute)
			client := stalling(t, conn)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			held, err := acquire(conn, cfg, "test", WithContext(ctx))

			assert.Nil(t, held)
			require.ErrorIs(t, err, context.Canceled)
			assert.True(t, rrerrors.IsCode(err, rrerrors.ErrInterrupted))
			assert.Zero(t, client.commands())
		})
	}
}

// The command that takes the lock can fail after it took it: the reply gets
// lost, or something on the host kills it. This run's own lock shouldn't be
// left to go stale.
func TestFailedLockCommandRemovesItsOwnLock(t *testing.T) {
	for name, failure := range map[string]struct {
		code int
		err  error
	}{
		"no exit code": {-1, errors.New("lost the reply")},
		"killed":       {137, nil},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, conn := freeLocalLock(t, time.Minute)
			scripted(conn, func(local *host.LocalClient, cmd string) ([]byte, []byte, int, error) {
				out, stderr, code, err := local.Exec(cmd)
				if makesLockDir(cfg, cmd) && err == nil && code == 0 {
					return nil, nil, failure.code, failure.err
				}
				return out, stderr, code, err
			})

			held, err := TryAcquire(conn, cfg, "test")

			assert.Nil(t, held)
			require.Error(t, err)
			if failure.err != nil {
				require.ErrorIs(t, err, failure.err)
			}
			assert.NoDirExists(t, LockDir(cfg))
		})
	}
}

// A yield can stall before the run even gets to wait for the lock again.
func TestStalled_YieldStopsOnCancel(t *testing.T) {
	for name, matches := range map[string]func(string) bool{
		"reading the queue":  func(cmd string) bool { return strings.HasPrefix(cmd, "q=") },
		"releasing the lock": removesLock,
	} {
		t.Run(name, func(t *testing.T) {
			defer SetAnswerLimitForTesting(time.Hour)()
			defer host.SetStopGraceForTesting(20 * time.Millisecond)()
			cfg, conn := freeLocalLock(t, time.Minute)
			client := stalling(t, conn)
			held := holdLock(t, conn, cfg)
			otherTicket(t, cfg, 0)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			client.stallWhen(func(cmd string) bool {
				if !matches(cmd) {
					return false
				}
				cancel()
				return true
			})
			// Disarm the stall under the client's mutex before cleanup waits
			// for the command it registered after cancel returned.
			defer client.stallWhen(nil)

			var err error
			soon(t, "Yield", func() { _, err = held.Yield(ctx, cfg) })

			require.ErrorIs(t, err, context.Canceled)
			assert.True(t, rrerrors.IsCode(err, rrerrors.ErrInterrupted))
			assert.Contains(t, err.Error(), "Stopped while waiting to get dev back")
		})
	}
}

// A host can run an update after rr gave up on it. By then the lock can be
// another run's, which must keep its name on it.
func TestStalled_LateUpdateLeavesTheNextHolderAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer SetAnswerLimitForTesting(100 * time.Millisecond)()
		cfg, conn := freeLocalLock(t, time.Second)
		client := stalling(t, conn)
		held, err := TryAcquire(conn, cfg, "one")
		require.NoError(t, err)
		client.stallWhen(func(cmd string) bool { return strings.Contains(cmd, ".new") })
		soon(t, "UpdateCommand", func() { err = held.UpdateCommand("two") })
		require.ErrorIs(t, err, sshutil.ErrNoAnswer)
		other := host.NewLocalHostConnection("dev", config.Host{Local: true})
		require.NoError(t, ForceRelease(other, LockDir(cfg)))
		next := holdLock(t, other, cfg)

		client.recover()
		client.late.Wait()

		assert.Equal(t, next.Info.Command, holderCommand(other, cfg))
	})
}

// Beats can't pile up on a host that doesn't answer them, however long that is.
func TestStalled_OneHeartbeatAtATime(t *testing.T) {
	cfg, conn := freeLocalLock(t, time.Second)
	held, err := TryAcquire(conn, cfg, "one")
	require.NoError(t, err)

	synctest.Test(t, func(t *testing.T) {
		client := stalling(t, conn)
		client.stallWhen(everyCommand)
		held.StartHeartbeat()
		defer held.StopHeartbeat()

		time.Sleep(heartbeatInterval)
		synctest.Wait()
		require.Equal(t, 1, client.commands())

		// The first command is still stuck after its deadline and two more ticks.
		time.Sleep(answerLimit + 2*heartbeatInterval)
		synctest.Wait()
		assert.Equal(t, 1, client.commands())
	})
}

// A beat's answer can come after the heartbeat stopped. It then says nothing
// about this run's lock, and the beat doesn't go on to touch the file.
func TestStalled_LateHeartbeatChangesNothing(t *testing.T) {
	for name, stop := range map[string]func(*testing.T, *Lock){
		"after StopHeartbeat": func(_ *testing.T, l *Lock) { l.StopHeartbeat() },
		"after Release":       func(t *testing.T, l *Lock) { require.NoError(t, l.Release()) },
	} {
		t.Run(name, func(t *testing.T) {
			defer SetHeartbeatIntervalForTesting(time.Hour)() // the test does the beat
			cfg, conn := freeLocalLock(t, time.Second)
			client := stalling(t, conn)
			var warnings atomic.Int32
			held, err := TryAcquire(conn, cfg, "one", WithWarnFunc(func(string) { warnings.Add(1) }))
			require.NoError(t, err)
			held.StartHeartbeat()
			beat := held.heartbeatStop
			asked := make(chan struct{})
			client.stallWhen(nthCommand(1, func() { close(asked) }))
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = held.touchInfo(beat, time.Minute)
			}()
			<-asked
			client.stallWhen(nil)

			stop(t, held)
			other := host.NewLocalHostConnection("dev", config.Host{Local: true})
			_ = ForceRelease(other, LockDir(cfg))
			holdLock(t, other, cfg)
			before := client.commands()
			client.recover()
			soon(t, "the late beat", func() { <-done })

			assert.Zero(t, warnings.Load(), "it doesn't warn about a lost lock")
			assert.False(t, held.lost)
			assert.Equal(t, before, client.commands(), "it asks the host nothing more")
		})
	}
}
