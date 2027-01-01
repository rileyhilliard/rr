package cli

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
)

// The wait across several hosts takes its turn too: a free host with another
// run ahead in its queue isn't taken until that run leaves, and the ticket
// is gone afterwards, whether the wait got a host or gave up. A run of the
// same directory that's coming back to the host goes first wherever its
// ticket sorts.
func TestFindAvailableHost_WaitsItsTurn(t *testing.T) {
	dir := t.TempDir()
	resumesHere := fmt.Sprintf("9999999999-1-aaaaaaaa-r%x", sha256.Sum256([]byte(dir)))[:len("9999999999-1-aaaaaaaa-r")+8]
	tests := []struct {
		name       string
		ahead      string
		aheadLeave bool
	}{
		{"run ahead leaves", "1000000000-1-other", true},
		{"run ahead stays", "1000000000-1-other", false},
		{"run resuming in its directory leaves", resumesHere, true},
		{"run resuming in its directory stays", resumesHere, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			hosts := map[string]config.Host{
				"dev":    {Local: true, Dir: dir},
				"remote": {SSH: []string{"nonexistent-host-rr-test.invalid"}, Dir: "~"},
			}
			ctx, lockCfg := localHostWorkflow(t, hosts, []string{"dev", "remote"}, config.LocalFallbackNever)
			ctx.Resolved.Project.Lock.WaitTimeout = 3 * time.Second

			queue := filepath.Join(lockCfg.Dir, "rr.queue")
			require.NoError(t, os.MkdirAll(queue, 0o755))
			ahead := filepath.Join(queue, tt.ahead)
			require.NoError(t, os.WriteFile(ahead, nil, 0o644))
			if tt.aheadLeave {
				onPhaseEvent(t, "connect", "waiting", func() { _ = os.Remove(ahead) })
			}

			result, err := findAvailableHost(ctx, WorkflowOptions{Command: "rr test"})
			if tt.aheadLeave {
				require.NoError(t, err)
				require.NotNil(t, result.lock)
				require.NoError(t, result.lock.Release())
			} else {
				require.Error(t, err)
				assert.True(t, errors.IsCode(err, errors.ErrLock), "got %v", err)
				require.NoError(t, os.Remove(ahead))
			}

			left, err := os.ReadDir(queue)
			require.NoError(t, err)
			assert.Empty(t, left)
		})
	}
}

// Getting one host gives up the place in every other host's queue, so their
// next runs don't wait for this run's tickets to expire.
func TestFindAvailableHost_LeavesTheOtherQueues(t *testing.T) {
	hosts := map[string]config.Host{
		"one": {Local: true, Dir: t.TempDir()},
		"two": {Local: true, Dir: t.TempDir()},
	}
	ctx, lockCfg := localHostWorkflow(t, hosts, []string{"one", "two"}, config.LocalFallbackNever)
	ctx.Resolved.Project.Lock.WaitTimeout = 10 * time.Second

	// Local hosts share one machine's lock and queue, so each has a ticket here.
	other, err := lock.TryAcquire(host.NewLocalHostConnection("one", hosts["one"]), lockCfg, "other run")
	require.NoError(t, err)
	queue := filepath.Join(lockCfg.Dir, "rr.queue")
	var usage *lock.Usage
	var usageErr error
	onPhaseEvent(t, "connect", "waiting", func() {
		usage, usageErr = lock.ReadUsage(host.NewLocalHostConnection("one", hosts["one"]), lockCfg)
		_ = other.Release()
	})

	result, err := findAvailableHost(ctx, WorkflowOptions{Command: "rr test"})
	require.NoError(t, err)
	require.NotNil(t, result.lock)
	require.NoError(t, usageErr)
	waiting := usage.Waiting
	require.Len(t, waiting, 2, "it queued for both hosts")
	assert.Equal(t, []string{"rr test", "rr test"}, []string{waiting[0].Command, waiting[1].Command})
	assert.ElementsMatch(t, []string{hosts["one"].Dir, hosts["two"].Dir}, []string{waiting[0].Dir, waiting[1].Dir})
	left, err := os.ReadDir(queue)
	require.NoError(t, err)
	assert.Empty(t, left)
	require.NoError(t, result.lock.Release())
}
