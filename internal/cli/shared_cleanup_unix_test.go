//go:build !windows

package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/lock"
	rrsync "github.com/rileyhilliard/rr/internal/sync"
)

// joinByHand puts a run that works in dir on h, which is shared at 4 slots, as
// slot, and returns its lock.
func joinByHand(t *testing.T, h prunableHost, dir string, slot int) *lock.Lock {
	t.Helper()
	dir, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	info, err := lock.NewLockInfo("test in " + dir)
	require.NoError(t, err)
	info.Dir = dir
	infoJSON, err := info.Marshal()
	require.NoError(t, err)

	lockDir := lock.LockDir(h.lockCfg)
	runDir := filepath.Join(lockDir, "runs", fmt.Sprintf("run%d", slot))
	require.NoError(t, os.MkdirAll(runDir, 0o755))
	for file, content := range map[string]string{
		filepath.Join(lockDir, "shared"):                    "4\n",
		filepath.Join(lockDir, "info.json"):                 "{}\n",
		filepath.Join(runDir, "info.json"):                  string(infoJSON) + "\n",
		filepath.Join(runDir, "dir"):                        dir + "\n",
		filepath.Join(runDir, fmt.Sprintf("slot.%d", slot)): "",
	} {
		require.NoError(t, os.WriteFile(file, []byte(content), 0o644))
	}
	return &lock.Lock{Dir: runDir, Info: info}
}

// While one run works in the directory of a worktree that's gone, another run's
// sync wants to clean that directory up.
func TestSyncToHost_KeepsTheDirectoriesOfOtherRuns(t *testing.T) {
	tests := []struct {
		name   string
		others func(t *testing.T, h prunableHost) // the runs beside the one that syncs
		pruned bool
	}{
		{"a run works there", func(t *testing.T, h prunableHost) { joinByHand(t, h, h.gone, 1) }, false},
		{"a run works in a directory inside it", func(t *testing.T, h prunableHost) {
			inside := filepath.Join(h.gone, "packages", "it's one")
			require.NoError(t, os.MkdirAll(inside, 0o755))
			joinByHand(t, h, inside, 1)
		}, false},
		{"a run there is being taken over", func(t *testing.T, h prunableHost) {
			other := joinByHand(t, h, h.gone, 1)
			require.NoError(t, os.WriteFile(filepath.Join(other.Dir, "retired"), nil, 0o644))
		}, false},
		{"the run there has finished", func(t *testing.T, h prunableHost) {
			require.NoError(t, os.RemoveAll(joinByHand(t, h, h.gone, 1).Dir))
		}, true},
		{"a run works somewhere else", func(t *testing.T, h prunableHost) { joinByHand(t, h, t.TempDir(), 1) }, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scriptRsync(t, "exit 0")
			h := newPrunableHost(t)
			tt.others(t, h)
			ctx := &WorkflowContext{
				Conn: h.conn, WorkDir: h.localDir, Lock: joinByHand(t, h, h.conn.Host.Dir, 0),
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
