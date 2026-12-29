//go:build !windows

package lock

import (
	stderrors "errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// leaveLock writes the lock of a run on another machine that ended while the
// command with this pid was on record, and gave its last sign of life age ago.
func leaveLock(t *testing.T, cfg config.LockConfig, pid int, age time.Duration) {
	t.Helper()
	require.NoError(t, os.MkdirAll(LockDir(cfg), 0o755))
	info := &LockInfo{User: "someone", Hostname: "other-box.invalid", MachineToken: "other", PID: 4242,
		Command: "make test", Started: time.Now().Add(-time.Hour), Stopping: true}
	data, err := info.Marshal()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(LockDir(cfg), "info.json"), data, 0o644))
	record := fmt.Sprintf("%d %d\n", pid, time.Now().Unix())
	require.NoError(t, os.WriteFile(filepath.Join(LockDir(cfg), "job.1"), []byte(record), 0o644))
	setAge(t, cfg, age)
}

func setAge(t *testing.T, cfg config.LockConfig, age time.Duration) {
	t.Helper()
	then := time.Now().Add(-age)
	require.NoError(t, os.Chtimes(filepath.Join(LockDir(cfg), "info.json"), then, then))
}

// A command that a stopped run left on the host keeps it until it's done, or
// until it had long enough, however long lock.stale is, and also with it off.
func TestEndedRun_KeepsTheHostWhileItsCommandRuns(t *testing.T) {
	for _, stale := range []time.Duration{0, 10 * time.Minute} {
		for _, finishes := range []bool{true, false} {
			t.Run(fmt.Sprintf("stale=%s finishes=%t", stale, finishes), func(t *testing.T) {
				cfg, conn := freeLocalLock(t, time.Second)
				cfg.Stale = stale
				command := startJobGroup(t)
				leaveLock(t, cfg, command, leftoverLimit-30*time.Second)
				var warnings []string
				take := func() (*Lock, error) {
					return TryAcquire(conn, cfg, "next", WithWarnFunc(func(msg string) { warnings = append(warnings, msg) }))
				}

				_, err := take()
				require.ErrorIs(t, err, ErrLocked)
				assert.True(t, IsHeld(conn, cfg))
				assert.Contains(t, GetLockInfo(conn, cfg).Describe(), "stopped but still shutting down")
				assert.True(t, processAlive(command))

				if finishes {
					require.NoError(t, syscall.Kill(-command, syscall.SIGKILL))
					require.Eventually(t, func() bool { return !processAlive(command) }, 5*time.Second, 5*time.Millisecond)
					assert.False(t, IsHeld(conn, cfg))
				} else {
					setAge(t, cfg, leftoverLimit+5*time.Second)
				}
				next, err := take()
				require.NoError(t, err)
				if finishes {
					assert.Empty(t, warnings)
				} else {
					assert.Equal(t, []string{"Warning: stopped 'make test' on dev, which ran on for over 1m30s after its run ended (someone@other-box.invalid (pid 4242))"}, warnings)
					assert.Eventually(t, func() bool { return !processAlive(command) }, 5*time.Second, 5*time.Millisecond)
				}
				require.NoError(t, next.Release())
				assert.NoDirExists(t, LockDir(cfg))
			})
		}
	}
}

// When a command can't be stopped, another user's for example, nobody else gets
// the host, and rr unlock can still find the lock, stale as it is.
func TestStaleLock_StaysWhenItsCommandCannotBeStopped(t *testing.T) {
	cfg, conn := freeLocalLock(t, time.Second)
	gone := deadPid(t)
	fakeCommand(t, "ps", fmt.Sprintf(`case "$*" in (*-A*) echo "1 %[1]d %[1]d 00:01 S";; (*) exec "$REAL" "$@";; esac`, gone))
	leaveLock(t, cfg, gone, time.Hour)

	_, err := TryAcquire(conn, cfg, "next")
	require.ErrorIs(t, err, ErrLocked)
	assert.False(t, IsLocked(conn, cfg), "it's stale")
	holder, found, err := Find(conn, cfg)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Contains(t, holder, "'make test' held by someone@other-box.invalid")

	require.NoError(t, ForceRelease(conn, LockDir(cfg)))
	_, found, err = Find(conn, cfg)
	require.NoError(t, err)
	assert.False(t, found)
}

// recordingClient is a client of a host with jobs on record.
type recordingClient struct {
	*host.LocalClient
	leftRunning func() (bool, error)
}

func (recordingClient) RecordJobs(sshutil.JobDir) {}

func (recordingClient) RecordedProgram(program string) (string, func(string) error) {
	return program, func(string) error { return nil }
}

func (c recordingClient) LeftRunning() (bool, error) { return c.leftRunning() }

// Not knowing whether a canceled command still runs is no reason to give the
// host away.
func TestRelease_KeepsTheLockWhenItCannotAsk(t *testing.T) {
	cfg, conn := freeLocalLock(t, time.Second)
	refusal := stderrors.New("open failed")
	conn.Client = recordingClient{host.NewLocalClient(), func() (bool, error) { return false, refusal }}
	held, err := TryAcquire(conn, cfg, "make test")
	require.NoError(t, err)

	err = held.Release()
	assert.ErrorIs(t, err, refusal)
	assert.True(t, errors.IsCode(err, errors.ErrSSH))
	assert.DirExists(t, LockDir(cfg))

	refusal = nil
	require.NoError(t, held.Release())
	assert.NoDirExists(t, LockDir(cfg))
}

// A host that doesn't answer hasn't said that there's no lock.
func TestFind_CannotLook(t *testing.T) {
	cfg, conn := freeLocalLock(t, time.Second)
	refusal := stderrors.New("open failed")
	_, _, err := Find(scripted(conn, func(*host.LocalClient, string) ([]byte, []byte, int, error) {
		return nil, nil, -1, refusal
	}), cfg)
	assert.ErrorIs(t, err, refusal)
	assert.True(t, errors.IsCode(err, errors.ErrSSH))
}

// sshd turns a heartbeat away while all of a connection's sessions are in use.
// The next one that gets through still counts.
func TestHeartbeat_GoesOnAfterFailures(t *testing.T) {
	defer SetHeartbeatIntervalForTesting(5 * time.Millisecond)()
	cfg, conn := freeLocalLock(t, time.Second)
	refusals := 0
	refuse := false
	held, err := TryAcquire(scripted(conn, func(local *host.LocalClient, cmd string) ([]byte, []byte, int, error) {
		if refuse && refusals < 5 {
			refusals++
			return nil, nil, -1, stderrors.New("open failed")
		}
		return local.Exec(cmd)
	}), cfg, "make test")
	require.NoError(t, err)
	t.Cleanup(func() { _ = held.Release() })
	makeStale(t, cfg)
	refuse = true

	held.StartHeartbeat()
	assert.Eventually(t, func() bool { return IsLocked(connIn(repoDir), cfg) }, 10*time.Second, 10*time.Millisecond)
}
