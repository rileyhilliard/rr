package lock

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	rrerrors "github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
)

type acquireFunc func(*host.Connection, config.LockConfig, string, ...AcquireOption) (*Lock, error)

// bothAcquires are the two ways to take a lock, which must agree on what
// counts as held.
var bothAcquires = map[string]acquireFunc{"Acquire": Acquire, "TryAcquire": TryAcquire}

// fakeCommand puts a stand-in for name first on PATH. In its sh body, $REAL
// is the real command.
func fakeCommand(t *testing.T, name, body string) {
	t.Helper()
	realPath, err := exec.LookPath(name)
	require.NoError(t, err)
	bin := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\nREAL=%q\n%s\n", realPath, body)
	require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// A lock directory that can't be created is nobody's lock. The run fails
// with the host's own message instead of waiting for a holder, even when
// lock.timeout is shorter than the retries, and never joins the queue.
func TestLockDirCannotBeCreated(t *testing.T) {
	tests := []struct {
		name       string
		breakDir   func(t *testing.T, cfg config.LockConfig)
		wantStderr string
	}{
		{
			name: "directory not writable",
			breakDir: func(t *testing.T, cfg config.LockConfig) {
				if os.Geteuid() == 0 {
					t.Skip("root ignores the read-only dir")
				}
				require.NoError(t, os.Chmod(cfg.Dir, 0o555))
				t.Cleanup(func() { _ = os.Chmod(cfg.Dir, 0o755) })
			},
			wantStderr: "Permission denied",
		},
		{
			name: "file in the way",
			breakDir: func(t *testing.T, cfg config.LockConfig) {
				require.NoError(t, os.WriteFile(LockDir(cfg), nil, 0o644))
			},
			wantStderr: "File exists",
		},
	}
	for _, tt := range tests {
		for name, acquire := range bothAcquires {
			t.Run(tt.name+"/"+name, func(t *testing.T) {
				t.Setenv("LC_ALL", "C")
				cfg, conn := freeLocalLock(t, 50*time.Millisecond)
				require.NoError(t, os.MkdirAll(cfg.Dir, 0o755))
				tt.breakDir(t, cfg)

				waited := false
				_, err := acquire(conn, cfg, "make test", WithWaitFunc(func(*LockInfo) { waited = true }))

				require.Error(t, err)
				assert.NotErrorIs(t, err, ErrLocked)
				var rrErr *rrerrors.Error
				require.ErrorAs(t, err, &rrErr)
				assert.Equal(t, rrerrors.ErrLockFailed, rrErr.Code)
				assert.Contains(t, rrErr.Message, "Couldn't create the lock directory "+LockDir(cfg)+" on dev")
				assert.Contains(t, rrErr.Message, tt.wantStderr, "the host's own message")
				assert.Contains(t, rrErr.Suggestion, "writable")
				assert.Contains(t, rrErr.Suggestion, "space")
				assert.False(t, waited, "there's no holder to wait for")
				assert.NoDirExists(t, queueDir(cfg))
			})
		}
	}
}

// A holder can release between a run's failed mkdir and its look at the
// directory. The run then takes the free lock instead of failing.
func TestLockReleasedDuringAcquire(t *testing.T) {
	for _, misses := range []int{1, 2} {
		for name, acquire := range bothAcquires {
			t.Run(fmt.Sprintf("%s/%d misses", name, misses), func(t *testing.T) {
				cfg, conn := freeLocalLock(t, 10*time.Second)
				// Each miss leaves a mark; plain mkdir works once there are enough.
				marks := t.TempDir()
				fakeCommand(t, "mkdir", fmt.Sprintf(`if [ "$1" = -p ]; then exec "$REAL" "$@"; fi
for n in $(seq %d); do
  if "$REAL" %q/$n 2>/dev/null; then echo "mkdir: $1: File exists" >&2; exit 1; fi
done
exec "$REAL" "$@"`, misses, marks))

				held, err := acquire(conn, cfg, "make test", WithWaitFunc(func(*LockInfo) {
					t.Error("waited for a lock nobody holds")
				}))
				require.NoError(t, err)
				require.NoError(t, held.Release())
				entries, err := os.ReadDir(marks)
				require.NoError(t, err)
				assert.Len(t, entries, misses, "mkdir failed as often as the test meant it to")
			})
		}
	}
}

// Waiting behind another run while the lock directory doesn't exist is still
// a wait, however many rounds it takes.
func TestAcquire_QueuedRoundsAreNotFailures(t *testing.T) {
	cfg, conn := freeLocalLock(t, 500*time.Millisecond)
	defer SetRetryIntervalForTesting(10 * time.Millisecond)()
	otherTicket(t, cfg, 0)

	_, err := Acquire(conn, cfg, "make test")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Lock timeout")
}

// On a full disk mkdir can still succeed while the info file can't be
// written. That's the disk's failure, not a lock some other run claimed, and
// the empty lock directory doesn't stay behind to block the next run.
func TestLockInfoCannotBeWritten(t *testing.T) {
	for name, acquire := range bothAcquires {
		t.Run(name, func(t *testing.T) {
			cfg, conn := freeLocalLock(t, 50*time.Millisecond)
			fakeCommand(t, "cat", `if [ $# -gt 0 ]; then exec "$REAL" "$@"; fi
echo "cat: write error: No space left on device" >&2
exit 1`)

			_, err := acquire(conn, cfg, "make test")

			require.Error(t, err)
			assert.NotErrorIs(t, err, ErrLocked)
			assert.True(t, rrerrors.IsCode(err, rrerrors.ErrLockFailed), "got %v", err)
			assert.Contains(t, err.Error(), "No space left on device")
			assert.NoDirExists(t, LockDir(cfg))
		})
	}
}
