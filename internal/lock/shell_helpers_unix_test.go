//go:build !windows

package lock

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/lock/script/shelltest"
)

func inEachShell(t *testing.T, test func(t *testing.T, shell string)) {
	t.Helper()
	shelltest.InEach(t, test)
}

// waitForMutex sets how long commands wait for the mutex in this test.
func waitForMutex(t *testing.T, limit time.Duration) {
	t.Helper()
	old := mutexWait
	mutexWait = limit
	t.Cleanup(func() { mutexWait = old })
}

// mutexHost is a free lock whose lock.dir exists.
func mutexHost(t *testing.T) config.LockConfig {
	t.Helper()
	cfg, _ := freeLocalLock(t, time.Second)
	require.NoError(t, os.MkdirAll(cfg.Dir, 0o755))
	return cfg
}

// writeGuard makes guard n, which names pid and is age old.
func writeGuard(t *testing.T, cfg config.LockConfig, n int, pid string, age time.Duration) string {
	t.Helper()
	guard := filepath.Join(cfg.Dir, fmt.Sprintf("rr.mutex.%d", n))
	require.NoError(t, os.WriteFile(guard, []byte(pid+"\n"), 0o644))
	made := time.Now().Add(-age)
	require.NoError(t, os.Chtimes(guard, made, made))
	return guard
}
