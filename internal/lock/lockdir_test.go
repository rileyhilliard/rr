package lock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	rrerrors "github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/util"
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

// scriptedClient runs commands on this machine through run, which can change
// a command or the lock directory around it.
type scriptedClient struct {
	*host.LocalClient
	run func(local *host.LocalClient, cmd string) (stdout, stderr []byte, exitCode int, err error)
}

func (c scriptedClient) Exec(cmd string) (stdout, stderr []byte, exitCode int, err error) {
	return c.run(c.LocalClient, cmd)
}

// scripted returns conn with run in the way of its commands.
func scripted(conn *host.Connection, run func(local *host.LocalClient, cmd string) ([]byte, []byte, int, error)) *host.Connection {
	conn.Client = scriptedClient{host.NewLocalClient(), run}
	return conn
}

// makesLockDir reports whether cmd is the one that makes the lock directory.
func makesLockDir(cfg config.LockConfig, cmd string) bool {
	return strings.HasPrefix(cmd, fmt.Sprintf("mkdir %q", LockDir(cfg)))
}

// A full disk can let mkdir through and still refuse the info file. That's
// the disk's failure, not a lock some other run claimed, and the lock
// directory doesn't stay behind to block the next run. A file size limit of
// 0 makes the write itself fail, in whichever shell the host logs in with.
func TestLockInfoCannotBeWritten(t *testing.T) {
	for _, shell := range []string{"sh", "bash", "dash", "zsh"} {
		if _, err := exec.LookPath(shell); err != nil {
			continue
		}
		for name, acquire := range bothAcquires {
			t.Run(shell+"/"+name, func(t *testing.T) {
				cfg, conn := freeLocalLock(t, 50*time.Millisecond)
				scripted(conn, func(local *host.LocalClient, cmd string) ([]byte, []byte, int, error) {
					return local.Exec(shell + " -c " + util.ShellQuote("trap '' XFSZ; ulimit -f 0; "+cmd))
				})

				lck, err := acquire(conn, cfg, "make test")

				require.Error(t, err)
				assert.Nil(t, lck)
				assert.True(t, rrerrors.IsCode(err, rrerrors.ErrLockFailed), "got %v", err)
				assert.Contains(t, err.Error(), "Couldn't write the lock info file")
				assert.Contains(t, err.Error(), "printf", "the host's own message")
				assert.NoDirExists(t, LockDir(cfg))
			})
		}
	}
}

// A full disk while a run names its next task leaves the lock as it was, so the
// run still knows it as its own and can release it.
func TestLockInfoCannotBeUpdated(t *testing.T) {
	cfg, conn := freeLocalLock(t, time.Second)
	lck, err := TryAcquire(conn, cfg, "one")
	require.NoError(t, err)
	scripted(conn, func(local *host.LocalClient, cmd string) ([]byte, []byte, int, error) {
		return local.Exec("trap '' XFSZ; ulimit -f 0; " + cmd)
	})

	err = lck.UpdateCommand("two")

	assert.True(t, rrerrors.IsCode(err, rrerrors.ErrLockFailed), "got %v", err)
	assert.Contains(t, err.Error(), "Couldn't update the lock info file")
	assert.Equal(t, "one", holderCommand(conn, cfg))
	files, err := os.ReadDir(LockDir(cfg))
	require.NoError(t, err)
	assert.Len(t, files, 1, "no half-written file stays")
	require.NoError(t, lck.Release())
	assert.NoDirExists(t, LockDir(cfg))
}

// The info file a run writes is exactly its lock info, whatever quoting the
// command needs.
func TestLockInfoKeepsTheCommandAsIs(t *testing.T) {
	cfg, conn := freeLocalLock(t, time.Second)
	command := `echo 'it'"'"'s 100%s' "$HOME" \n > "a b"`

	lck, err := TryAcquire(conn, cfg, command)
	require.NoError(t, err)
	t.Cleanup(func() { _ = lck.Release() })

	info := GetLockInfo(conn, cfg)
	require.NotNil(t, info)
	assert.Equal(t, command, info.Command)

	require.NoError(t, lck.UpdateCommand(command+" again"))
	assert.Equal(t, command+" again", holderCommand(conn, cfg))
}

// Other runs can take and release a busy host's lock between any two of
// this run's commands, which a slow link makes likely. A lock that was held
// each time this run tried is a held lock.
func TestLockReleasedBetweenCommandsIsHeld(t *testing.T) {
	cfg, conn := freeLocalLock(t, time.Second)
	scripted(conn, func(local *host.LocalClient, cmd string) ([]byte, []byte, int, error) {
		if makesLockDir(cfg, cmd) {
			require.NoError(t, os.Mkdir(LockDir(cfg), 0o755))
			defer func() { require.NoError(t, os.Remove(LockDir(cfg))) }()
		}
		return local.Exec(cmd)
	})

	_, err := TryAcquire(conn, cfg, "make test")
	assert.ErrorIs(t, err, ErrLocked)
}

// Ctrl+C during any of the tries at the lock directory is the user stopping
// the run, not a lock failure.
func TestLockDirRetryStopsOnCancel(t *testing.T) {
	for _, cancelAt := range []int{1, mkdirAttempts} {
		for name, acquire := range bothAcquires {
			t.Run(fmt.Sprintf("%s/try %d", name, cancelAt), func(t *testing.T) {
				cfg, conn := freeLocalLock(t, time.Minute)
				require.NoError(t, os.MkdirAll(cfg.Dir, 0o755))
				require.NoError(t, os.WriteFile(LockDir(cfg), nil, 0o644))
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				tries := 0
				scripted(conn, func(local *host.LocalClient, cmd string) ([]byte, []byte, int, error) {
					if makesLockDir(cfg, cmd) {
						tries++
						if tries == cancelAt {
							cancel()
						}
					}
					return local.Exec(cmd)
				})

				_, err := acquire(conn, cfg, "make test", WithContext(ctx))

				assert.True(t, rrerrors.IsCode(err, rrerrors.ErrInterrupted), "got %v", err)
				assert.ErrorIs(t, err, context.Canceled)
				assert.Equal(t, cancelAt, tries, "no more tries after the cancel")
			})
		}
	}
}

// A lock command that never reached the host says nothing about the lock:
// the connection failed, and that's the code.
func TestLockCommandThatCannotRunIsAnSSHError(t *testing.T) {
	dropped := errors.New("connection reset by peer")
	steps := map[string]func(cfg config.LockConfig, cmd string) bool{
		"making lock.dir":   func(_ config.LockConfig, cmd string) bool { return strings.HasPrefix(cmd, "mkdir -p ") },
		"making the lock":   makesLockDir,
		"writing info.json": func(_ config.LockConfig, cmd string) bool { return strings.Contains(cmd, "set -C") },
	}
	for step, matches := range steps {
		for name, acquire := range bothAcquires {
			t.Run(step+"/"+name, func(t *testing.T) {
				cfg, conn := freeLocalLock(t, time.Second)
				scripted(conn, func(local *host.LocalClient, cmd string) ([]byte, []byte, int, error) {
					if matches(cfg, cmd) {
						return nil, nil, -1, dropped
					}
					return local.Exec(cmd)
				})

				_, err := acquire(conn, cfg, "make test")
				assert.True(t, rrerrors.IsCode(err, rrerrors.ErrSSH), "got %v", err)
				assert.ErrorIs(t, err, dropped)
			})
		}
	}

	t.Run("removing the lock", func(t *testing.T) {
		cfg, conn := freeLocalLock(t, time.Second)
		scripted(conn, func(*host.LocalClient, string) ([]byte, []byte, int, error) { return nil, nil, -1, dropped })
		err := ForceRelease(conn, LockDir(cfg))
		assert.True(t, rrerrors.IsCode(err, rrerrors.ErrSSH), "got %v", err)
	})
}
