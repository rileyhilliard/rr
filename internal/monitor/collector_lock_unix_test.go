//go:build !windows

package monitor

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/lock"
)

// The monitor shows a lock as held while its job runs on this machine, past
// the stale threshold, the same way lock.Acquire refuses to steal it.
func TestCollector_parseLockSection_LiveLocalJobIsNotStale(t *testing.T) {
	job := exec.Command("sleep", "300")
	job.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	require.NoError(t, job.Start())
	t.Cleanup(func() {
		_ = syscall.Kill(-job.Process.Pid, syscall.SIGKILL)
		_ = job.Wait()
	})

	c := NewCollector(map[string]config.Host{})
	c.SetLockConfig(config.LockConfig{Stale: 5 * time.Minute})

	info, err := lock.NewLockInfo("go test ./...")
	require.NoError(t, err)
	info.Started = time.Now().Add(-time.Hour)
	info.JobPGID = job.Process.Pid
	data, err := info.Marshal()
	require.NoError(t, err)

	const stoppedBeating = heartbeatPrefix + "1000 4600\n"
	got := c.parseLockSection(stoppedBeating + string(data))
	require.NotNil(t, got, "a running job keeps the lock")
	assert.True(t, got.IsLocked)

	info.JobPGID = 0
	data, err = info.Marshal()
	require.NoError(t, err)
	assert.Nil(t, c.parseLockSection(stoppedBeating+string(data)), "without a job, age alone makes it stale")
}

// After a Ctrl+C the lock stays while the command cleans up, and until another
// run wants the host. The monitor shows it for the first part only.
func TestCollector_LockOfAStoppedRun(t *testing.T) {
	command := exec.Command("sleep", "300")
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	require.NoError(t, command.Start())
	t.Cleanup(func() { _ = command.Process.Kill() })

	c := NewCollector(map[string]config.Host{"dev": {Local: true}})
	c.SetLockConfig(config.LockConfig{Dir: filepath.Join(t.TempDir(), "it's a dir"), Stale: time.Hour})
	require.NoError(t, os.MkdirAll(c.lockDir(), 0o755))
	info, err := lock.NewLockInfo("make test")
	require.NoError(t, err)
	info.Stopping = true
	data, err := info.Marshal()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(c.lockDir(), "info.json"), data, 0o644))
	record := fmt.Sprintf("%d %d\n", command.Process.Pid, time.Now().Unix())
	require.NoError(t, os.WriteFile(filepath.Join(c.lockDir(), "job.1"), []byte(record), 0o644))

	shown := func() *HostLockInfo {
		_, out, err := c.runLocal(t.Context(), func(_ Platform, lockDir string) string { return buildLockSection(lockDir) })
		require.NoError(t, err)
		return c.parseLockSection(out)
	}
	require.NotNil(t, shown(), "still cleaning up")
	require.NoError(t, command.Process.Kill())
	_ = command.Wait()
	assert.Nil(t, shown(), "done")
}
