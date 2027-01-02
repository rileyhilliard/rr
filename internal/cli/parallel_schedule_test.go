//go:build !windows

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/lock"
	"github.com/rileyhilliard/rr/internal/parallel"
)

// orderProject writes a parallel task whose subtasks append their name to
// order.log. It returns that log's lines in the order they ran.
func orderProject(t *testing.T, tasks string) (projectDir string, order func() []string) {
	t.Helper()
	withStructuredOutput(t)
	projectDir, lockCfg := writeMachineLockConfigs(t, "[dev]")
	yaml := "version: 1\nhosts: [dev]\nlock:\n  dir: " + lockCfg.Dir + "\n  timeout: 30s\ntasks:\n" + tasks
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, ".rr.yaml"), []byte(yaml), 0o644))
	t.Chdir(projectDir)
	log := filepath.Join(projectDir, "order.log")
	return projectDir, func() []string {
		data, err := os.ReadFile(log)
		require.NoError(t, err)
		require.NoError(t, os.Remove(log))
		return strings.Fields(string(data))
	}
}

const quickAndSlow = `  quick:
    run: echo quick >> order.log
  slow:
    run: echo slow >> order.log; sleep 0.3
  both:
    parallel: [quick, slow]
    forward_args: true
`

// The first run has no durations and goes by config order. Its durations put
// the slow subtask first in the next one.
func TestRunParallelTask_LongestSubtaskStartsFirstOnceKnown(t *testing.T) {
	_, order := orderProject(t, quickAndSlow)
	run := func(args ...string) {
		_, events := runCaptured(t, func() {
			code, err := RunParallelTask(ParallelTaskOptions{TaskName: "both", NoLogs: true, Args: args})
			assert.NoError(t, err)
			assert.Equal(t, 0, code)
		})
		require.NotEmpty(t, events)
	}
	run()
	assert.Equal(t, []string{"quick", "slow"}, order())
	run()
	assert.Equal(t, []string{"slow", "quick"}, order())
}

// A run with forwarded args is filtered, so its durations say nothing about
// the whole subtask, and the recorded ones say nothing about it.
func TestEstimateDurations_ForwardedArgsUseNoHistory(t *testing.T) {
	orderProject(t, quickAndSlow)
	project := config.ProjectBaseName()
	passed := func(took time.Duration) []parallel.TaskResult {
		return []parallel.TaskResult{{TaskName: "slow", Duration: took}}
	}
	estimateDurations(nil, nil)(passed(time.Minute))
	require.Equal(t, time.Minute, parallel.LoadHistory(project).Estimate("slow"))

	filtered := []parallel.TaskInfo{{Name: "slow"}}
	estimateDurations(filtered, []string{"-run", "One"})(passed(time.Second))
	assert.Zero(t, filtered[0].Estimate)
	assert.Equal(t, time.Minute, parallel.LoadHistory(project).Estimate("slow"))
}

// A dry run shows what the scheduler goes by, and where each time comes from.
func TestDryRun_ShowsHostEstimates(t *testing.T) {
	projectDir, _ := orderProject(t, `  quick:
    run: echo {args}
  slow:
    run: echo slow
  both:
    parallel: [quick, slow]
    forward_args: true
`)
	parallel.LoadHistory(filepath.Base(projectDir)).Record([]parallel.TaskResult{
		{TaskName: "slow", Host: "dev", Duration: 40 * time.Second},
		{TaskName: "quick", Host: "gone", Duration: 1500 * time.Millisecond},
	})
	dryRun := func(args ...string) string {
		out, _ := runCaptured(t, func() {
			_, err := RunParallelTask(ParallelTaskOptions{TaskName: "both", DryRun: true, Args: args})
			assert.NoError(t, err)
		})
		return out
	}

	out := dryRun()
	assert.Contains(t, out, "expected: dev 40s (1 run)\n")
	assert.Contains(t, out, "expected: dev 1.5s (no runs there, task average)\n")
	assert.NotContains(t, dryRun("One"), "expected:", "a filtered run has no estimates")
}

// Repeats time the same command over and over under made-up names, so they
// leave the history alone.
func TestRepeatedRuns_KeepNoHistory(t *testing.T) {
	_, order := orderProject(t, quickAndSlow)
	runCaptured(t, func() {
		_, err := runTaskRepeated("quick", nil, 2, "", "", nil, false, nil)
		assert.NoError(t, err)
		_, err = runRepeated("echo quick >> order.log", 2, "", "", nil, false, "", nil)
		assert.NoError(t, err)
	})
	assert.Len(t, order(), 4)
	_, err := os.Stat(filepath.Join(os.Getenv("HOME"), ".rr", "history"))
	assert.True(t, os.IsNotExist(err), "got %v", err)
}

func TestRunParallelTask_ResultCountsSubtasksPerHost(t *testing.T) {
	t.Run("a host", func(t *testing.T) {
		orderProject(t, quickAndSlow)
		_, events := runCaptured(t, func() { _, _ = RunParallelTask(ParallelTaskOptions{TaskName: "both", NoLogs: true}) })
		assert.Equal(t, map[string]interface{}{"dev": 2.0}, resultEvent(t, parseEvents(t, events)).Details["hosts"])
	})
	t.Run("nothing ran on the locked host", func(t *testing.T) {
		withStructuredOutput(t)
		projectDir, lockCfg := writeMachineLockConfigs(t, "[dev]")
		t.Chdir(projectDir)
		defer lock.SetRetryIntervalForTesting(20 * time.Millisecond)()
		holdMachineLock(t, lockCfg)
		_, events := runCaptured(t, func() { _, _ = RunParallelTask(ParallelTaskOptions{TaskName: "pair", NoLogs: true}) })
		assert.Equal(t, map[string]interface{}{}, resultEvent(t, parseEvents(t, events)).Details["hosts"])
	})
}

// A subtask's files are pulled before the next subtask on that host can
// overwrite them.
func TestRunParallelTask_PullsBeforeTheNextSubtask(t *testing.T) {
	skipWithoutRsync(t)
	projectDir, _ := orderProject(t, `  first:
    run: echo first > report.txt
    pull: [{src: report.txt, dest: got}]
  second:
    run: echo second > report.txt
    pull: [{src: report.txt, dest: got}]
  both:
    parallel: [first, second]
`)
	_, events := runCaptured(t, func() {
		code, err := RunParallelTask(ParallelTaskOptions{TaskName: "both", NoLogs: true})
		assert.NoError(t, err)
		assert.Equal(t, 0, code)
	})
	for dir, want := range map[string]string{"first_0": "first\n", "second_1": "second\n"} {
		got, err := os.ReadFile(filepath.Join(projectDir, "got", dir, "report.txt"))
		require.NoError(t, err, events)
		assert.Equal(t, want, string(got))
	}
}

// Ctrl+C or SIGTERM during a stalled pull stops rsync and frees the host, and
// the run exits 130, as a single run does. A subtask that never started makes it
// a failed run with a result.
func TestRunParallelTask_InterruptStopsThePull(t *testing.T) {
	tests := []struct {
		name       string
		subtasks   string
		wantResult bool
	}{
		{"every subtask passed", "[pulls]", false},
		{"one never started", "[pulls, later]", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _ = orderProject(t, `  pulls:
    run: echo hi > report.txt
    pull: [{src: report.txt, dest: got}]
  later:
    run: "true"
  both:
    parallel: `+tt.subtasks+"\n")
			rsync := scriptRsync(t, stalledRsync)
			signalSelfOnceWritten(t, rsync.pidFile, syscall.SIGTERM)

			var code int
			start := time.Now()
			_, stderr := runCaptured(t, func() {
				var err error
				code, err = RunParallelTask(ParallelTaskOptions{TaskName: "both", NoLogs: true})
				assert.NoError(t, err)
			})

			assert.Equal(t, 130, code, stderr)
			assert.Less(t, time.Since(start), 15*time.Second, "the pull was stopped, not waited out")
			assert.Equal(t, []string{"int"}, signalLines(t, rsync.signalFile))
			events := parseEvents(t, stderr)
			assert.Len(t, eventsWith(events, "pull", "failed"), 1)
			assert.Equal(t, tt.wantResult, hasResult(events))
		})
	}
}
