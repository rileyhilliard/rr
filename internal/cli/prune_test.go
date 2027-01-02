package cli

import (
	"bytes"
	"encoding/json"
	stderrors "errors"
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
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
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
		{
			"busy", hostPruneOutcome{Host: "mini", Status: "busy", Reason: "'test' held by me@laptop (pid 1)"}, false,
			"mini: busy, not pruned: 'test' held by me@laptop (pid 1)\n",
		},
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

// prunableHost is a host, run by this machine's shell in a temp dir, with a
// directory for a worktree that's gone.
type prunableHost struct {
	conn     *host.Connection
	lockCfg  config.LockConfig
	localDir string
	gone     string // the directory to prune
}

func newPrunableHost(t *testing.T) prunableHost {
	t.Helper()
	localDir := t.TempDir()
	out, err := exec.Command("git", "-C", localDir, "init", "-q").CombinedOutput()
	require.NoError(t, err, string(out))
	parent := t.TempDir()
	h := prunableHost{
		conn: &host.Connection{
			Name:   "mini",
			Client: host.NewLocalClient(),
			Host:   config.Host{Dir: filepath.Join(parent, config.ProjectName())},
		},
		lockCfg:  config.LockConfig{Enabled: true, Stale: time.Minute, Dir: filepath.Join(t.TempDir(), "locks")},
		localDir: localDir,
		gone:     filepath.Join(parent, config.ProjectBaseName()+"@gone"),
	}
	require.NoError(t, os.MkdirAll(h.conn.Host.Dir, 0o755))
	require.NoError(t, os.Mkdir(h.gone, 0o755))
	waitForTrash(t, parent)
	return h
}

// waitForTrash lets the deletes of pruned directories in parent, which run in
// the background, finish before the temp dir goes.
func waitForTrash(t *testing.T, parent string) {
	t.Helper()
	t.Cleanup(func() {
		trash := filepath.Join(parent, fmt.Sprintf(".rr-trash-%d", os.Getuid()))
		assert.Eventually(t, func() bool {
			entries, err := os.ReadDir(trash)
			return len(entries) == 0 && (err == nil || os.IsNotExist(err))
		}, 10*time.Second, 20*time.Millisecond)
	})
}

func (h prunableHost) prune(opts rrsync.PruneOptions) hostPruneOutcome {
	return pruneConnectedHost(h.conn, h.localDir, h.lockCfg, opts)
}

// Only the host's lock says that a run is using its directory: the marker
// says when one last started.
func TestPruneHost_TakesTheHostLock(t *testing.T) {
	removed := func(h prunableHost) []rrsync.PrunedDir {
		return []rrsync.PrunedDir{{Dir: h.gone, Reason: rrsync.PruneWorktreeGone}}
	}
	holdLock := func(t *testing.T, h prunableHost) {
		t.Helper()
		held, err := lock.TryAcquire(h.conn, h.lockCfg, "test")
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, held.Release()) })
	}

	t.Run("holds it while pruning and gives it back", func(t *testing.T) {
		h := newPrunableHost(t)
		var holder *lock.LockInfo
		outcome := h.prune(rrsync.PruneOptions{Pruned: func(rrsync.PrunedDir) { holder = lock.GetLockInfo(h.conn, h.lockCfg) }})
		assert.Equal(t, hostPruneOutcome{Host: "mini", Status: "pruned", Removed: removed(h)}, outcome)
		require.NotNil(t, holder, "not locked during the prune")
		assert.Equal(t, "prune", holder.Command)
		assert.False(t, lock.IsLocked(h.conn, h.lockCfg))
	})

	t.Run("leaves a busy host alone", func(t *testing.T) {
		h := newPrunableHost(t)
		holdLock(t, h)
		outcome := h.prune(rrsync.PruneOptions{})
		assert.Equal(t, "busy", outcome.Status)
		assert.Contains(t, outcome.Reason, "'test' held by ")
		assert.Empty(t, outcome.Removed)
		assert.Empty(t, outcome.Error)
		assert.DirExists(t, h.gone)
		assert.True(t, lock.IsLocked(h.conn, h.lockCfg), "the other run still has its lock")
	})

	t.Run("needs all of a shared host", func(t *testing.T) {
		h := newPrunableHost(t)
		slots := 2
		h.conn.Host.Slots = &slots
		elsewhere := &host.Connection{Name: "mini", Client: h.conn.Client, Host: config.Host{Dir: filepath.Join(t.TempDir(), "other"), Slots: &slots}}
		held, err := lock.TryAcquire(elsewhere, h.lockCfg, "test")
		require.NoError(t, err)
		assert.Equal(t, "busy", h.prune(rrsync.PruneOptions{}).Status)
		assert.DirExists(t, h.gone)
		require.NoError(t, held.Release())

		joined := stderrors.New("nobody tried")
		outcome := h.prune(rrsync.PruneOptions{Pruned: func(rrsync.PrunedDir) {
			_, joined = lock.TryAcquire(elsewhere, h.lockCfg, "test")
		}})
		assert.Equal(t, "pruned", outcome.Status)
		assert.ErrorIs(t, joined, lock.ErrLocked, "nobody joins it meanwhile")
	})

	t.Run("a dry run doesn't need it", func(t *testing.T) {
		h := newPrunableHost(t)
		holdLock(t, h)
		outcome := h.prune(rrsync.PruneOptions{DryRun: true})
		assert.Equal(t, hostPruneOutcome{Host: "mini", Status: "pruned", Removed: removed(h)}, outcome)
		assert.DirExists(t, h.gone)
	})

	t.Run("no lock when locking is off", func(t *testing.T) {
		h := newPrunableHost(t)
		holdLock(t, h)
		off := h.lockCfg
		off.Enabled = false
		outcome := pruneConnectedHost(h.conn, h.localDir, off, rrsync.PruneOptions{})
		assert.Equal(t, hostPruneOutcome{Host: "mini", Status: "pruned", Removed: removed(h)}, outcome)
	})

	t.Run("a lock that can't be taken is a failure", func(t *testing.T) {
		h := newPrunableHost(t)
		require.NoError(t, os.WriteFile(h.lockCfg.Dir, nil, 0o644))
		outcome := h.prune(rrsync.PruneOptions{})
		assert.Equal(t, "failed", outcome.Status)
		assert.Contains(t, outcome.Error, "lock directory")
		assert.DirExists(t, h.gone)
	})
}

func TestPruneCommand_ErrorForUnprunedHosts(t *testing.T) {
	assert.NoError(t, unprunedHostsError(nil, nil))

	err := unprunedHostsError([]string{"a", "b"}, nil)
	assert.True(t, errors.IsCode(err, errors.ErrLock), "got %v", err)
	assert.ErrorContains(t, err, "another run is using it: a, b")
	assert.ErrorContains(t, err, "Run rr prune again later.")

	err = unprunedHostsError([]string{"a"}, []string{"c"})
	assert.True(t, errors.IsCode(err, errors.ErrSync), "got %v", err)
	assert.ErrorContains(t, err, "Could not be pruned: c. Not pruned because another run is using it: a")
}

// What's on stdout has to agree with the exit code, and still say what happened on
// every host (#391).
func TestPruneJSON_ReportsUnprunedHosts(t *testing.T) {
	const (
		pruned = `{"host":"mini","status":"pruned","removed":[{"dir":"~/rr/app@older","reason":"worktree_gone"}]}`
		busy   = `{"host":"busy","status":"busy","reason":"'test' held by me@laptop (pid 1)"}`
		failed = `{"host":"broken","status":"failed","error":"stuck"}`
	)
	tests := []struct {
		name    string
		hosts   string
		want    string
		wantErr string
	}{
		{name: "all pruned", hosts: "[" + pruned + "]",
			want: `"busy":0,"failed":0`},
		{name: "busy host", hosts: "[" + pruned + "," + busy + "]",
			want: `"busy":1,"failed":0`,
			wantErr: `{"code":"LOCK_HELD","message":"Not pruned because another run is using it: busy",
				"suggestion":"Run rr prune again later."}`},
		{name: "failed host", hosts: "[" + pruned + "," + failed + "]",
			want: `"busy":0,"failed":1`,
			wantErr: `{"code":"RSYNC_FAILED","message":"Could not be pruned: broken",
				"suggestion":"The error for each host says why. Fix those and run rr prune again."}`},
		{name: "busy and failed hosts", hosts: "[" + busy + "," + failed + "]",
			want: `"busy":1,"failed":1`,
			wantErr: `{"code":"RSYNC_FAILED","message":"Could not be pruned: broken. Not pruned because another run is using it: busy",
				"suggestion":"The error for each host says why. Fix those and run rr prune again."}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var outcomes []hostPruneOutcome
			require.NoError(t, json.Unmarshal([]byte(tt.hosts), &outcomes))
			data := `"data":{"dry_run":false,"hosts":` + tt.hosts + "," + tt.want + "}"

			var stdout bytes.Buffer
			err := writePruneJSON(&stdout, outcomes, false)
			if tt.wantErr == "" {
				require.NoError(t, err)
				assert.JSONEq(t, `{"success":true,`+data+"}", stdout.String())
				return
			}
			code, ok := errors.GetExitCode(err)
			require.True(t, ok, "the error is in the document, so it must not be written again: %v", err)
			assert.Equal(t, 1, code)
			assert.JSONEq(t, `{"success":false,`+data+`,"error":`+tt.wantErr+"}", stdout.String())
		})
	}
}

func TestPruneCommand_FailsWhenAHostDoesNotAnswer(t *testing.T) {
	writeGlobalConfig(t, "version: 1\nhosts:\n  a:\n    ssh: [rr-test-unreachable-a.invalid]\n    dir: ~/rr/${PROJECT}\n")
	inProject(t, "version: 1\nhosts: [a]\n")
	dir, err := os.Getwd()
	require.NoError(t, err)

	rr := startRR(t, dir, "prune", "--dry-run")
	var exit *exec.ExitError
	require.ErrorAs(t, rr.wait(t, 30*time.Second), &exit)
	assert.Equal(t, 1, exit.ExitCode())
	stdout := rr.cmd.Stdout.(*lockedBuffer).String()
	assert.Contains(t, stdout, `"success": false`)
	assert.Contains(t, stdout, `"status": "failed"`)
	assert.Contains(t, stdout, `"code": "RSYNC_FAILED"`)
	assert.Empty(t, rr.stderr.String())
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
