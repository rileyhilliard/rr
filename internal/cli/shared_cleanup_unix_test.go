//go:build !windows

package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
	rrsync "github.com/rileyhilliard/rr/internal/sync"
)

// joinIn puts a run that works in dir on h, which has 4 slots, and returns its
// lock.
func joinIn(t *testing.T, h prunableHost, dir string) *lock.Lock {
	t.Helper()
	slots := 4
	conn := &host.Connection{Name: h.conn.Name, Client: h.conn.Client, Host: config.Host{Dir: dir, Slots: &slots}}
	held, err := lock.TryAcquire(conn, h.lockCfg, "test in "+dir)
	require.NoError(t, err)
	require.True(t, held.Shared())
	return held
}

// While one run works in the directory of a worktree that's gone, another run's
// sync wants to clean that directory up.
func TestSyncToHost_KeepsTheDirectoriesOfOtherRuns(t *testing.T) {
	tests := []struct {
		name   string
		others func(t *testing.T, h prunableHost) // the runs beside the one that syncs
		pruned bool
	}{
		{"a run works there", func(t *testing.T, h prunableHost) { joinIn(t, h, h.gone) }, false},
		{"a run works in a directory inside it", func(t *testing.T, h prunableHost) {
			inside := filepath.Join(h.gone, "packages", "it's one")
			require.NoError(t, os.MkdirAll(inside, 0o755))
			joinIn(t, h, inside)
		}, false},
		{"a run there is being taken over", func(t *testing.T, h prunableHost) {
			other := joinIn(t, h, h.gone)
			require.NoError(t, os.WriteFile(filepath.Join(other.Dir, "retired"), nil, 0o644))
		}, false},
		{"the run there has finished", func(t *testing.T, h prunableHost) {
			require.NoError(t, joinIn(t, h, h.gone).Release())
		}, true},
		{"a run works somewhere else", func(t *testing.T, h prunableHost) { joinIn(t, h, t.TempDir()) }, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scriptRsync(t, "exit 0")
			h := newPrunableHost(t)
			ours := joinIn(t, h, h.conn.Host.Dir) // first, since a run that joins finishes takeovers
			tt.others(t, h)
			ctx := &WorkflowContext{
				Conn: h.conn, WorkDir: h.localDir, Lock: ours,
				Resolved: &config.ResolvedConfig{Project: &config.Config{}},
			}
			var pruned []rrsync.PrunedDir
			var warnings []rrsync.SyncWarning

			require.NoError(t, syncToHost(ctx, nil, &rrsync.SyncOptions{
				Pruned: func(p rrsync.PrunedDir) { pruned = append(pruned, p) },
				Warn:   func(w rrsync.SyncWarning) { warnings = append(warnings, w) },
			}))

			assert.Empty(t, warnings)
			if tt.pruned {
				assert.Equal(t, []rrsync.PrunedDir{{Dir: h.gone, Reason: rrsync.PruneWorktreeGone}}, pruned)
				assert.NoDirExists(t, h.gone)
				return
			}
			assert.Empty(t, pruned)
			assert.DirExists(t, h.gone)
		})
	}
}
