package lock

import (
	"context"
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

// freeLocalLock returns the config of a local host's free lock and a
// connection to take it with.
func freeLocalLock(t *testing.T, timeout time.Duration) (config.LockConfig, *host.Connection) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("local client uses a POSIX shell")
	}
	cfg := config.LockConfig{
		Enabled: true,
		Timeout: timeout,
		Stale:   10 * time.Minute,
		Dir:     filepath.Join(t.TempDir(), "locks"),
	}
	return cfg, host.NewLocalHostConnection("dev", config.Host{Local: true})
}

// otherTicket puts another run's ticket, last refreshed age ago, ahead of
// any ticket a test takes, and returns its path.
func otherTicket(t *testing.T, cfg config.LockConfig, age time.Duration) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(queueDir(cfg), 0o755))
	path := filepath.Join(queueDir(cfg), "1000000000-1-other")
	require.NoError(t, os.WriteFile(path, nil, 0o644))
	refreshed := time.Now().Add(-age)
	require.NoError(t, os.Chtimes(path, refreshed, refreshed))
	return path
}

func queued(t *testing.T, cfg config.LockConfig) []string {
	t.Helper()
	entries, err := os.ReadDir(queueDir(cfg))
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// When the lock frees, the run that joined first gets it, whichever run
// tries first, and the next one gets it after that.
func TestTryAcquire_TicketsGoInOrder(t *testing.T) {
	cfg, conn := freeLocalLock(t, time.Second)
	first := JoinQueue(conn, cfg)
	require.NotEmpty(t, first.name)
	second := JoinQueue(conn, cfg)
	for second.name < first.name { // same second, sorted the other way
		second.Leave()
		second = JoinQueue(conn, cfg)
	}

	_, err := TryAcquire(conn, cfg, "second", WithTicket(second))
	require.ErrorIs(t, err, ErrLocked, "the first run is ahead")

	held, err := TryAcquire(conn, cfg, "first", WithTicket(first))
	require.NoError(t, err)
	first.Leave()
	_, err = TryAcquire(conn, cfg, "second", WithTicket(second))
	require.ErrorIs(t, err, ErrLocked, "the first run holds it")

	require.NoError(t, held.Release())
	held, err = TryAcquire(conn, cfg, "second", WithTicket(second))
	require.NoError(t, err)
	require.NoError(t, held.Release())
}

// A run that just arrived doesn't take a free lock from under a waiting one.
func TestTryAcquire_NewRunYieldsToQueue(t *testing.T) {
	cfg, conn := freeLocalLock(t, time.Second)
	otherTicket(t, cfg, 0)

	_, err := TryAcquire(conn, cfg, "new run")
	require.ErrorIs(t, err, ErrLocked)
	assert.False(t, IsLocked(conn, cfg))
}

// A ticket nobody refreshes belongs to a run that was killed. It's dropped
// instead of blocking everyone behind it, also when the host's clock was set
// back since and the ticket looks new.
func TestTryAcquire_DeadTicketIsDropped(t *testing.T) {
	for name, age := range map[string]time.Duration{
		"expired":         ticketTTL + 10*time.Second,
		"from the future": -time.Hour,
	} {
		t.Run(name, func(t *testing.T) {
			cfg, conn := freeLocalLock(t, time.Second)
			otherTicket(t, cfg, age)

			held, err := TryAcquire(conn, cfg, "new run")
			require.NoError(t, err)
			require.NoError(t, held.Release())
			assert.Empty(t, queued(t, cfg))
		})
	}
}

// Acquire waits its turn even while the lock is free, and takes it once the
// run ahead leaves. Its own ticket is gone afterwards.
func TestAcquire_WaitsForRunAhead(t *testing.T) {
	cfg, conn := freeLocalLock(t, 10*time.Second)
	defer SetRetryIntervalForTesting(20 * time.Millisecond)()
	ahead := otherTicket(t, cfg, 0)

	held, err := Acquire(conn, cfg, "make test", WithWaitFunc(func(*LockInfo) {
		assert.False(t, IsLocked(conn, cfg), "the lock is free; the queue is the wait")
		assert.Len(t, queued(t, cfg), 2)
		require.NoError(t, os.Remove(ahead))
	}))
	require.NoError(t, err)
	require.NoError(t, held.Release())
	assert.Empty(t, queued(t, cfg))
}

// A wait that ends without the lock gives up its place, so the runs behind
// it don't wait for its ticket to expire.
func TestAcquire_LeavesQueueWhenItGivesUp(t *testing.T) {
	defer SetRetryIntervalForTesting(20 * time.Millisecond)()

	t.Run("timeout", func(t *testing.T) {
		cfg, conn := heldLocalLock(t, 200*time.Millisecond)
		_, err := Acquire(conn, cfg, "make test")
		require.True(t, rrerrors.IsCode(err, rrerrors.ErrLock), "got %v", err)
		assert.Empty(t, queued(t, cfg))
	})

	t.Run("cancelled", func(t *testing.T) {
		cfg, conn := heldLocalLock(t, 10*time.Second)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		_, err := Acquire(conn, cfg, "make test", WithContext(ctx), WithWaitFunc(func(*LockInfo) {
			assert.Len(t, queued(t, cfg), 1)
			cancel()
		}))
		require.True(t, rrerrors.IsCode(err, rrerrors.ErrInterrupted), "got %v", err)
		assert.Empty(t, queued(t, cfg))
	})
}

// Where the queue dir can't be made, a waiting run still gets the lock when
// it frees; it just has no place in line.
func TestAcquire_WorksWithoutAQueue(t *testing.T) {
	cfg, conn := freeLocalLock(t, 10*time.Second)
	defer SetRetryIntervalForTesting(20 * time.Millisecond)()
	other, err := TryAcquire(conn, cfg, "other run")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(queueDir(cfg), nil, 0o644), "a file where the dir goes")

	held, err := Acquire(conn, cfg, "make test", WithWaitFunc(func(*LockInfo) {
		require.NoError(t, other.Release())
	}))
	require.NoError(t, err)
	require.NoError(t, held.Release())
}

// A run whose ticket expired while its machine slept gets its old place back
// on the next poll, ahead of runs that joined later.
func TestMustWait_RestoresExpiredTicket(t *testing.T) {
	cfg, conn := freeLocalLock(t, time.Second)
	ticket := JoinQueue(conn, cfg)
	require.NoError(t, os.Remove(filepath.Join(queueDir(cfg), ticket.name)))

	assert.False(t, mustWait(conn, cfg, ticket))
	assert.Equal(t, []string{ticket.name}, queued(t, cfg))
}
