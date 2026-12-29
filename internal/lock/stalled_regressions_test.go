package lock

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
			defer SetAnswerLimitForTesting(200 * time.Millisecond)()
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
