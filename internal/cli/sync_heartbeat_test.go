//go:build !windows

package cli

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
)

// A sync that takes longer than lock.stale keeps its lock.
func TestAcquireSyncLock_KeepsTheLockFresh(t *testing.T) {
	defer lock.SetHeartbeatIntervalForTesting(10 * time.Millisecond)()
	cfg := config.LockConfig{Enabled: true, Timeout: time.Second, Stale: time.Minute, Dir: filepath.Join(t.TempDir(), "locks")}
	lck, err := acquireSyncLock(t.Context(), host.NewLocalHostConnection("dev", config.Host{Local: true}), cfg, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, lck.Release()) }()

	info := filepath.Join(lck.Dir, "info.json")
	old := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(info, old, old))
	assert.Eventually(t, func() bool {
		st, err := os.Stat(info)
		return err == nil && time.Since(st.ModTime()) < cfg.Stale
	}, 5*time.Second, 10*time.Millisecond, "nothing refreshes the lock while rr sync holds it")
}
