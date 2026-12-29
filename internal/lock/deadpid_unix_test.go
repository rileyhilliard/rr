//go:build !windows

// Dead-pid liveness tests are Unix-only: the Windows processAlive stub
// deliberately reports every pid as alive (mtime staleness still applies
// there), so dead-holder semantics can't be exercised on Windows.

package lock

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deadPid spawns a short-lived child and reaps it, returning a pid that is
// guaranteed dead.
func deadPid(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	require.NoError(t, cmd.Start())
	pid := cmd.Process.Pid
	require.NoError(t, cmd.Wait())
	return pid
}

func TestProcessAlive_DeadPID(t *testing.T) {
	// Spawn a short-lived child and wait for it; its pid is then dead.
	pid := deadPid(t)

	assert.False(t, processAlive(pid))
}

func TestIsDeadLocalHolder(t *testing.T) {
	// Own (alive) process: not a dead holder
	info, err := NewLockInfo("rr test")
	require.NoError(t, err)
	assert.False(t, info.IsDeadLocalHolder())

	// Dead local process
	pid := deadPid(t)

	dead, err := NewLockInfo("rr test-backend")
	require.NoError(t, err)
	dead.PID = pid
	assert.True(t, dead.IsDeadLocalHolder())

	// Same dead pid but from another machine: never steal
	dead.MachineToken = "00000000000000000000000000000000"
	dead.Hostname = "other-machine"
	assert.False(t, dead.IsDeadLocalHolder())

	// Invalid pid: not stealable
	invalid := &LockInfo{PID: 0}
	assert.False(t, invalid.IsDeadLocalHolder())
}

func TestAcquire_DeadLocalHolderStolen(t *testing.T) {
	conn, mock := newMockConnection("testhost")

	// Simulate a lock held by a dead process on THIS machine
	pid := deadPid(t)

	mock.GetFS().Mkdir("/tmp/rr.lock")
	info, err := NewLockInfo("rr test-backend")
	require.NoError(t, err)
	info.PID = pid // recent (not stale), but the process is gone
	infoJSON, _ := info.Marshal()
	mock.GetFS().WriteFile("/tmp/rr.lock/info.json", infoJSON)

	cfg := config.LockConfig{
		Enabled: true,
		Timeout: 2 * time.Second,
		Stale:   10 * time.Minute, // NOT stale - only the dead-holder path can steal
		Dir:     "/tmp",
	}

	var warnings []string
	l, err := Acquire(conn, cfg, "", WithWarnFunc(func(msg string) {
		warnings = append(warnings, msg)
	}))
	require.NoError(t, err)
	require.NotNil(t, l)
	require.NotEmpty(t, warnings)
	assert.Contains(t, warnings[0], "dead local process")
}

func TestAcquire_DeadRemoteHolderNotStolen(t *testing.T) {
	conn, mock := newMockConnection("testhost")

	pid := deadPid(t)

	mock.GetFS().Mkdir("/tmp/rr.lock")
	// Holder from another machine: same dead pid but never stealable early
	info := &LockInfo{
		User:         "other",
		Hostname:     "otherhost",
		Started:      time.Now(),
		PID:          pid,
		MachineToken: "00000000000000000000000000000000",
	}
	infoJSON, _ := info.Marshal()
	mock.GetFS().WriteFile("/tmp/rr.lock/info.json", infoJSON)

	cfg := config.LockConfig{
		Enabled: true,
		Timeout: 100 * time.Millisecond,
		Stale:   10 * time.Minute,
		Dir:     "/tmp",
	}

	_, err := Acquire(conn, cfg, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Lock timeout")
}

func TestTryAcquire_DeadLocalHolderStolen(t *testing.T) {
	conn, mock := newMockConnection("testhost")

	pid := deadPid(t)

	mock.GetFS().Mkdir("/tmp/rr.lock")
	info, err := NewLockInfo("rr test-backend")
	require.NoError(t, err)
	info.PID = pid
	infoJSON, _ := info.Marshal()
	mock.GetFS().WriteFile("/tmp/rr.lock/info.json", infoJSON)

	cfg := config.LockConfig{
		Enabled: true,
		Timeout: 5 * time.Second,
		Stale:   10 * time.Minute,
		Dir:     "/tmp",
	}

	l, err := TryAcquire(conn, cfg, "")
	require.NoError(t, err)
	require.NotNil(t, l)
}

// The steal notice goes to the caller's warn func once and nowhere else: the
// lock package doesn't print, so structured output stays machine-readable.
func TestDeadLocalHolderSteal_OnlyReportsThroughWarnFunc(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	for _, tt := range []struct {
		name    string
		acquire func(*host.Connection, config.LockConfig, ...AcquireOption) (*Lock, error)
	}{
		{"Acquire", func(c *host.Connection, cfg config.LockConfig, o ...AcquireOption) (*Lock, error) {
			return Acquire(c, cfg, "", o...)
		}},
		{"TryAcquire", func(c *host.Connection, cfg config.LockConfig, o ...AcquireOption) (*Lock, error) {
			return TryAcquire(c, cfg, "", o...)
		}},
	} {
		for _, withWarn := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/warnFunc=%v", tt.name, withWarn), func(t *testing.T) {
				logged.Reset()
				conn, mock := newMockConnection("testhost")
				mock.GetFS().Mkdir("/tmp/rr.lock")
				info, err := NewLockInfo("rr old-run")
				require.NoError(t, err)
				info.PID = deadPid(t)
				infoJSON, _ := info.Marshal()
				mock.GetFS().WriteFile("/tmp/rr.lock/info.json", infoJSON)
				cfg := config.LockConfig{Enabled: true, Timeout: 2 * time.Second, Stale: 10 * time.Minute, Dir: "/tmp"}

				var warnings []string
				var opts []AcquireOption
				if withWarn {
					opts = append(opts, WithWarnFunc(func(msg string) { warnings = append(warnings, msg) }))
				}
				stderr := captureStderr(t, func() {
					_, err = tt.acquire(conn, cfg, opts...)
				})

				require.NoError(t, err)
				assert.Empty(t, stderr)
				assert.Empty(t, logged.String())
				if withWarn {
					require.Len(t, warnings, 1)
					assert.Contains(t, warnings[0], "dead local process")
				}
			})
		}
	}
}

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	orig := os.Stderr
	os.Stderr = w
	fn()
	os.Stderr = orig
	require.NoError(t, w.Close())
	out, _ := io.ReadAll(r)
	return string(out)
}

// A waiting run that was killed can't leave the queue. On its own machine the
// others see that it's gone, and don't wait for its ticket to expire.
func TestQueue_KilledWaiterLosesItsPlace(t *testing.T) {
	sleeper := exec.Command("sleep", "60")
	require.NoError(t, sleeper.Start())
	t.Cleanup(func() { _ = sleeper.Process.Kill(); _ = sleeper.Wait() })
	here, elsewhere := machineHash(), dirHash("another machine")

	tests := []struct {
		name    string
		pid     int
		machine string
		gone    bool
	}{
		{"killed", deadPid(t), here, true},
		{"still waiting", sleeper.Process.Pid, here, false},
		{"on another machine", deadPid(t), elsewhere, false},
		{"from an rr that didn't say where", deadPid(t), "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, conn := freeLocalLock(t, time.Second)
			name := fmt.Sprintf("1000000000-%d-0a1b2c3d%s-w%s", tt.pid, tt.machine, dirHash(otherDir))
			writeTicket(t, cfg, name, "")

			waiting, err := ListQueue(conn, cfg)
			require.NoError(t, err)
			next, err := TryAcquire(conn, cfg, "next")
			if tt.gone {
				assert.Empty(t, waiting)
				require.NoError(t, err)
				require.NoError(t, next.Release())
				assert.Empty(t, queued(t, cfg))
				return
			}
			assert.Len(t, waiting, 1)
			require.ErrorIs(t, err, ErrLocked)
			assert.Equal(t, []string{name}, queued(t, cfg))
		})
	}
}
