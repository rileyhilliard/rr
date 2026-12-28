package cli

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/errors"
	rrsync "github.com/rileyhilliard/rr/internal/sync"
)

var (
	prunedAt      = time.Date(2026, 12, 1, 12, 0, 0, 0, time.Local)
	prunedGone    = rrsync.PrunedDir{Dir: "~/rr/app@old", Reason: rrsync.PruneWorktreeGone, Source: "/code/old", SyncedAt: prunedAt}
	prunedNoMark  = rrsync.PrunedDir{Dir: "~/rr/app@older", Reason: rrsync.PruneWorktreeGone}
	prunedSource  = rrsync.PrunedDir{Dir: "~/rr/lib", Reason: rrsync.PruneSourceGone, Source: "/code/lib", SyncedAt: prunedAt}
	prunedForIdle = rrsync.PrunedDir{Dir: "~/rr/site", Reason: rrsync.PruneIdle, Source: "/code/site", SyncedAt: prunedAt}
)

func TestPrintPruneOutcome(t *testing.T) {
	list := "    ~/rr/app@old (git worktree /code/old is gone, last synced 2026-12-01)\n" +
		"    ~/rr/app@older (its git worktree is gone)\n" +
		"    ~/rr/lib (/code/lib no longer exists, last synced 2026-12-01)\n" +
		"    ~/rr/site (not synced from /code/site since 2026-12-01)\n"
	all := []rrsync.PrunedDir{prunedGone, prunedNoMark, prunedSource, prunedForIdle}
	tests := []struct {
		name    string
		outcome hostPruneOutcome
		dryRun  bool
		want    string
	}{
		{"removed", hostPruneOutcome{Host: "mini", Status: "pruned", Removed: all}, false, "mini: removed 4 synced dir(s)\n" + list},
		{"dry run", hostPruneOutcome{Host: "mini", Status: "pruned", Removed: all}, true, "mini: would remove 4 synced dir(s)\n" + list},
		{"nothing to do", hostPruneOutcome{Host: "mini", Status: "clean"}, false, "mini: nothing to remove\n"},
		{
			"some failed", hostPruneOutcome{Host: "mini", Status: "failed", Error: "stuck", Removed: []rrsync.PrunedDir{prunedNoMark}}, false,
			"mini: stuck\n  removed the rest:\n    ~/rr/app@older (its git worktree is gone)\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := captureStdout(t, func() { printPruneOutcome(tt.outcome, tt.dryRun) })
			_, afterSymbol, _ := strings.Cut(out, " ")
			assert.Equal(t, tt.want, afterSymbol)
		})
	}
}

func TestPruneOutcomeJSON(t *testing.T) {
	outcome := hostPruneOutcome{Host: "mini", Status: "pruned", Removed: []rrsync.PrunedDir{
		{Dir: "~/rr/lib", Reason: rrsync.PruneSourceGone, Source: "/code/lib", SyncedAt: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)},
		prunedNoMark,
	}}
	data, err := json.Marshal(outcome)
	require.NoError(t, err)
	assert.JSONEq(t, `{"host":"mini","status":"pruned","removed":[
		{"dir":"~/rr/lib","reason":"source_gone","source":"/code/lib","synced_at":"2026-12-01T12:00:00Z"},
		{"dir":"~/rr/app@older","reason":"worktree_gone"}]}`, string(data))
}

func TestPruneCommand_RejectsNegativeIdleDays(t *testing.T) {
	writeGlobalConfig(t, "version: 1\ndefaults:\n  prune_idle_days: -1\nhosts:\n  a:\n    ssh: [rr-test-unreachable-a.invalid]\n    dir: ~/rr/${PROJECT}\n")
	inProject(t, "version: 1\nhosts: [a]\n")

	err := pruneCommand(PruneOptions{DryRun: true})
	assert.True(t, errors.IsCode(err, errors.ErrConfig), "got %v", err)
	assert.ErrorContains(t, err, "defaults.prune_idle_days is -1")
}

func TestSyncOptions_Pruned(t *testing.T) {
	t.Run("structured emits a pruned event", func(t *testing.T) {
		withStructuredOutput(t)
		opts := structuredSyncOptions("mini", 48*time.Hour)
		assert.Equal(t, 48*time.Hour, opts.PruneIdleAfter)

		_, stderr := runCaptured(t, func() {
			opts.Pruned(prunedForIdle)
			opts.Pruned(prunedNoMark)
		})
		events := parseEvents(t, stderr)
		require.Len(t, events, 2)
		assert.Equal(t, []string{"sync", "pruned", "mini"}, []string{events[0].Phase, events[0].Status, events[0].Host})
		assert.Equal(t, map[string]interface{}{"dir": "~/rr/site", "reason": "idle", "source": "/code/site"}, events[0].Details)
		assert.Equal(t, map[string]interface{}{"dir": "~/rr/app@older", "reason": "worktree_gone"}, events[1].Details)
	})

	t.Run("pretty prints one line each with the reason", func(t *testing.T) {
		withPrettyOutput(t)
		opts := syncOptions(48 * time.Hour)
		assert.Equal(t, 48*time.Hour, opts.PruneIdleAfter)

		stdout, _ := runCaptured(t, func() {
			opts.Pruned(prunedGone)
			opts.Pruned(prunedSource)
			opts.Pruned(prunedForIdle)
		})
		assert.Equal(t, "Pruned stale worktree dir ~/rr/app@old\n"+
			"Pruned ~/rr/lib (/code/lib no longer exists, last synced 2026-12-01)\n"+
			"Pruned ~/rr/site (not synced from /code/site since 2026-12-01)\n", stdout)
	})
}
