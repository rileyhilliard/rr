package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/parallel"
	"github.com/rileyhilliard/rr/internal/parallel/logs"
	rrsync "github.com/rileyhilliard/rr/internal/sync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// parsePhaseEvents decodes one PhaseEvent per stderr line.
func parsePhaseEvents(t *testing.T, out string) []PhaseEvent {
	t.Helper()
	var events []PhaseEvent
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var ev PhaseEvent
		require.NoError(t, json.Unmarshal([]byte(line), &ev), "bad event line: %s", line)
		events = append(events, ev)
	}
	return events
}

// pullSubtaskFiles pulls each task's files in task order, as the workers do
// after each task that ran.
func pullSubtaskFiles(tasks []parallel.TaskInfo, result *parallel.Result, hosts map[string]config.Host, localDir string, pull pullFunc) {
	puller := &subtaskPuller{hosts: hosts, localDir: localDir, pull: pull, notices: &parallelSyncNotices{}}
	for t := range tasks {
		for i := range result.TaskResults {
			if result.TaskResults[i].TaskIndex == tasks[t].Index {
				puller.pullFiles(context.Background(), tasks[t], result.TaskResults[i])
			}
		}
	}
	puller.notices.flush()
}

func TestBuildSubtaskInfos_CarriesPull(t *testing.T) {
	pull := []config.PullItem{{Src: "junit.xml"}, {Src: "coverage/", Dest: "reports"}}
	proj := &config.Config{Tasks: map[string]config.TaskConfig{
		"shard-1": {Run: "pytest", Pull: pull},
		"shard-2": {Run: "pytest"},
	}}
	parent := &config.TaskConfig{Parallel: []string{"shard-1", "shard-2"}}

	infos, err := buildSubtaskInfos(proj, parent, []string{"shard-1", "shard-2"}, nil, shardPolicy{})
	require.NoError(t, err)
	require.Len(t, infos, 2)
	assert.Equal(t, pull, infos[0].Pull)
	assert.Empty(t, infos[1].Pull)
}

func TestSubtaskPullItems(t *testing.T) {
	tests := []struct {
		name    string
		items   []config.PullItem
		subtask string
		want    []config.PullItem
	}{
		{
			name:    "no dest lands in ./<subtask>",
			items:   []config.PullItem{{Src: "junit.xml"}},
			subtask: "shard-1",
			want:    []config.PullItem{{Src: "junit.xml", Dest: "shard-1"}},
		},
		{
			name:    "dest gets the subtask appended",
			items:   []config.PullItem{{Src: "coverage/*.xml", Dest: "./reports/"}},
			subtask: "shard-2",
			want:    []config.PullItem{{Src: "coverage/*.xml", Dest: filepath.Join("reports", "shard-2")}},
		},
		{
			name:    "absolute dest",
			items:   []config.PullItem{{Src: "out.log", Dest: "/tmp/rr-out"}},
			subtask: "lint",
			want:    []config.PullItem{{Src: "out.log", Dest: filepath.FromSlash("/tmp/rr-out/lint")}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, subtaskPullItems(tt.items, tt.subtask))
		})
	}
}

func TestSubtaskPullItems_DestGoesUpFromWhereALinkLeads(t *testing.T) {
	here := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(here, "elsewhere", "web"), 0o755))
	require.NoError(t, os.Symlink("elsewhere/web", filepath.Join(here, "current")))
	t.Chdir(here)

	got := subtaskPullItems([]config.PullItem{{Src: "junit.xml", Dest: "current/../reports"}}, "shard-1_0")

	assert.Equal(t, []config.PullItem{{Src: "junit.xml", Dest: filepath.Join("elsewhere", "reports", "shard-1_0")}}, got)
}

// TestPullSubtaskFiles_Dirs checks each subtask pulls into the stem of its
// log file (<name>_<index>, sanitized like the log name). The index keeps a
// subtask listed twice, or a task named like another's stem (shard_2), from
// sharing a dir, and the sanitizing keeps a name with a slash one level deep.
func TestPullSubtaskFiles_Dirs(t *testing.T) {
	withStructuredOutput(t)
	hosts := map[string]config.Host{"box-a": {}, "box-b": {}}
	pullCfg := []config.PullItem{{Src: "junit.xml"}}
	tasks := []parallel.TaskInfo{
		{Name: "shard", Index: 0, Pull: pullCfg},
		{Name: "shard_2", Index: 1, Pull: pullCfg},
		{Name: "shard", Index: 2, Pull: pullCfg},
		{Name: "lint/go", Index: 3, Pull: pullCfg},
		{Name: "test:unit", Index: 4, Pull: pullCfg},
	}
	result := &parallel.Result{}
	for _, task := range tasks {
		result.TaskResults = append(result.TaskResults,
			parallel.TaskResult{TaskName: task.Name, TaskIndex: task.Index, Host: "box-a", Alias: "a-lan"})
	}

	var dests []string
	captureStderr(t, func() {
		pullSubtaskFiles(tasks, result, hosts, "", func(_ context.Context, _ *host.Connection, opts rrsync.PullOptions, _ io.Writer) error {
			for _, p := range opts.Patterns {
				dests = append(dests, p.Dest)
			}
			return nil
		})
	})

	assert.Equal(t, []string{"shard_0", "shard_2_1", "shard_2", "lint-go_3", "test-unit_4"}, dests)
	for i, task := range tasks {
		logStem := strings.TrimSuffix(filepath.Base(logs.TaskLogPath("run", task.Name, task.Index)), ".log")
		assert.Equal(t, logStem, dests[i], "pull dir matches the log file for %s", task.Name)
	}
}

// pullCall records one call to the injected pull function.
type pullCall struct {
	name, alias, dir string
	patterns         []config.PullItem
}

// TestPullSubtaskFiles covers the C2 contract: every subtask that ran on a
// remote host and has pull config gets pulled, pass or fail, one after
// another in subtask order, into <dest>/<subtask>_<index>/.
func TestPullSubtaskFiles(t *testing.T) {
	oldPretty := prettyMode
	defer func() { prettyMode = oldPretty }()
	prettyMode = false

	hosts := map[string]config.Host{
		"box-a": {Dir: "~/rr/proj"},
		"box-b": {Dir: "/srv/proj"},
	}
	tasks := []parallel.TaskInfo{
		{Name: "shard-1", Index: 0, Pull: []config.PullItem{{Src: "junit.xml"}}},
		{Name: "shard-2", Index: 1, Pull: []config.PullItem{{Src: "junit.xml", Dest: "reports"}}},
		{Name: "no-pull", Index: 2},
		{Name: "never-ran", Index: 3, Pull: []config.PullItem{{Src: "junit.xml"}}},
	}
	// Results arrive in completion order, not task order.
	result := &parallel.Result{TaskResults: []parallel.TaskResult{
		{TaskName: "no-pull", TaskIndex: 2, Host: "box-a", Alias: "a-lan"},
		{TaskName: "shard-2", TaskIndex: 1, Host: "box-b", Alias: "b-vpn", ExitCode: 1},
		{TaskName: "never-ran", TaskIndex: 3, Host: "none", ExitCode: 1},
		{TaskName: "shard-1", TaskIndex: 0, Host: "box-a", Alias: "a-lan"},
	}}

	var calls []pullCall
	pull := func(_ context.Context, conn *host.Connection, opts rrsync.PullOptions, _ io.Writer) error {
		calls = append(calls, pullCall{name: conn.Name, alias: conn.Alias, dir: conn.Host.Dir, patterns: opts.Patterns})
		if conn.Name == "box-b" {
			return fmt.Errorf("rsync: no such file junit.xml")
		}
		return nil
	}

	stderr := captureStderr(t, func() {
		pullSubtaskFiles(tasks, result, hosts, "", pull)
	})

	require.Len(t, calls, 2, "only remote subtasks with pull config are pulled")
	assert.Equal(t, pullCall{name: "box-a", alias: "a-lan", dir: "~/rr/proj",
		patterns: []config.PullItem{{Src: "junit.xml", Dest: "shard-1_0"}}}, calls[0])
	assert.Equal(t, pullCall{name: "box-b", alias: "b-vpn", dir: "/srv/proj",
		patterns: []config.PullItem{{Src: "junit.xml", Dest: filepath.Join("reports", "shard-2_1")}}}, calls[1],
		"a failed subtask is still pulled")

	events := parsePhaseEvents(t, stderr)
	require.Len(t, events, 4)
	for _, ev := range events {
		assert.Equal(t, "phase", ev.Type)
		assert.Equal(t, "pull", ev.Phase)
	}
	assert.Equal(t, "started", events[0].Status)
	assert.Equal(t, "box-a", events[0].Host)
	assert.Equal(t, "shard-1", events[0].Details["task"])
	assert.Equal(t, "complete", events[1].Status)
	assert.Equal(t, "shard-1", events[1].Details["task"])
	assert.Equal(t, "started", events[2].Status)
	assert.Equal(t, "failed", events[3].Status)
	assert.Equal(t, "box-b", events[3].Host)
	assert.Equal(t, "shard-2", events[3].Details["task"])
	assert.Contains(t, events[3].Error, "no such file")
}

// TestPullAndReport_SingleRunShape pins the single-run pull events, which
// share the renderer with parallel pulls: like the run's other phases, only
// complete names the host, and only a failure has details.
func TestPullAndReport_SingleRunShape(t *testing.T) {
	withStructuredOutput(t)
	conn := &host.Connection{Name: "box-a"}

	for _, fail := range []bool{false, true} {
		stderr := captureStderr(t, func() {
			pullAndReport(context.Background(), conn, rrsync.PullOptions{}, func(context.Context, *host.Connection, rrsync.PullOptions, io.Writer) error {
				if fail {
					return errors.WrapWithCode(fmt.Errorf("exit status 23"), errors.ErrSync, "Remote file or pattern not found", "Check that the file exists.")
				}
				return nil
			}, "")
		})

		events := parsePhaseEvents(t, stderr)
		require.Len(t, events, 2)
		for i := range events {
			events[i].TS = ""
		}
		assert.Equal(t, PhaseEvent{Type: "phase", Phase: "pull", Status: "started"}, events[0])
		if fail {
			assert.Equal(t, PhaseEvent{Type: "phase", Phase: "pull", Status: "failed", Error: "Remote file or pattern not found", Details: map[string]interface{}{
				"error": map[string]interface{}{
					"code":       ErrCodeRsyncFailed,
					"message":    "Remote file or pattern not found",
					"cause":      "exit status 23",
					"suggestion": "Check that the file exists.",
				},
			}}, events[1])
			continue
		}
		assert.Equal(t, "complete", events[1].Status)
		assert.Equal(t, "box-a", events[1].Host)
		assert.Nil(t, events[1].Details)
	}
}

// TestPullSubtaskFiles_LocalRunCopiesInPlace checks a subtask run locally
// (--local) is copied from the dir it ran in, not pulled over SSH.
func TestPullSubtaskFiles_LocalRunCopiesInPlace(t *testing.T) {
	skipWithoutRsync(t)
	projectDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, "x"), []byte("x"), 0o644))
	t.Chdir(t.TempDir())

	tasks := []parallel.TaskInfo{{Name: "a", Pull: []config.PullItem{{Src: "x"}}}}
	result := &parallel.Result{TaskResults: []parallel.TaskResult{{TaskName: "a", Host: "local"}}}
	called := false
	captureStderr(t, func() {
		pullSubtaskFiles(tasks, result, nil, projectDir, func(context.Context, *host.Connection, rrsync.PullOptions, io.Writer) error {
			called = true
			return nil
		})
	})
	assert.False(t, called)
	_, err := os.Stat(filepath.Join("a_0", "x"))
	assert.NoError(t, err)
}

// In pretty mode a pull happens right away, but its lines wait for the live
// display to close, failures included.
func TestSubtaskPuller_PrettyHoldsItsLines(t *testing.T) {
	withPrettyOutput(t)
	notices := &parallelSyncNotices{}
	pulled := 0
	puller := &subtaskPuller{hosts: map[string]config.Host{"box-a": {}}, notices: notices, pull: func(context.Context, *host.Connection, rrsync.PullOptions, io.Writer) error {
		pulled++
		return fmt.Errorf("no such file junit.xml")
	}}

	during := captureStdout(t, func() {
		puller.pullFiles(context.Background(), parallel.TaskInfo{Name: "unit", Pull: []config.PullItem{{Src: "junit.xml"}}},
			parallel.TaskResult{TaskName: "unit", Host: "box-a", Alias: "a-lan"})
	})
	assert.Equal(t, 1, pulled)
	assert.Empty(t, during)

	after := captureStdout(t, notices.flush)
	assert.Contains(t, after, "Pull failed for unit: no such file junit.xml")
	assert.Equal(t, 1, pulled, "reporting it doesn't pull again")
}

// TestParallelSyncNotices_Structured checks parallel syncs emit the same
// sync phase events as single runs, with the host set since sync runs once
// per host rather than per subtask.
func TestParallelSyncNotices_Structured(t *testing.T) {
	oldPretty := prettyMode
	defer func() { prettyMode = oldPretty }()
	prettyMode = false

	notices := &parallelSyncNotices{idleAfter: time.Hour}
	stderr := captureStderr(t, func() {
		opts := notices.optionsFor("box-a")
		assert.Equal(t, time.Hour, opts.PruneIdleAfter)
		opts.Invalidated("node_modules", "package-lock.json")
		opts.Warn(rrsync.SyncWarning{Message: "different source", Details: map[string]interface{}{"reason": "source_mismatch"}})
		opts.Pruned(rrsync.PrunedDir{Dir: "~/rr/proj@old", Reason: rrsync.PruneWorktreeGone})
	})

	events := parsePhaseEvents(t, stderr)
	require.Len(t, events, 3)
	want := []string{"invalidated", "warn", "pruned"}
	for i, ev := range events {
		assert.Equal(t, "sync", ev.Phase)
		assert.Equal(t, want[i], ev.Status)
		assert.Equal(t, "box-a", ev.Host)
	}
	assert.Equal(t, "node_modules", events[0].Details["dir"])
	assert.Equal(t, "source_mismatch", events[1].Details["reason"])
	assert.Equal(t, "~/rr/proj@old", events[2].Details["dir"])
}

// TestParallelSyncNotices_PrettyDeferred checks pretty-mode notices wait
// for flush, so they don't print over the live progress display.
func TestParallelSyncNotices_PrettyDeferred(t *testing.T) {
	oldPretty := prettyMode
	defer func() { prettyMode = oldPretty }()
	prettyMode = true

	notices := &parallelSyncNotices{idleAfter: time.Hour}
	during := captureStdout(t, func() {
		opts := notices.optionsFor("box-a")
		assert.Equal(t, time.Hour, opts.PruneIdleAfter)
		opts.Invalidated("node_modules", "package-lock.json")
		opts.Pruned(rrsync.PrunedDir{Dir: "~/rr/proj@old", Reason: rrsync.PruneWorktreeGone})
	})
	assert.Empty(t, during)

	after := captureStdout(t, notices.flush)
	assert.Contains(t, after, "Invalidating stale node_modules (package-lock.json changed)")
	assert.Contains(t, after, "Pruned stale worktree dir ~/rr/proj@old")

	assert.Empty(t, captureStdout(t, notices.flush), "flush prints each notice once")
}
