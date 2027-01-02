package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/parallel"
)

// shardedProject writes a project whose `suite` task appends each command it
// runs to ran.log, split into 3 shards, and returns a func that runs one of
// its tasks the way the command line does.
func shardedProject(t *testing.T, hosts, extra string) (run func(task string, args ...string) (events string, err error), ran func() []string) {
	t.Helper()
	withStructuredOutput(t)
	projectDir, lockCfg := writeMachineLockConfigs(t, "[dev]")
	yaml := `version: 1
hosts: ` + hosts + `
lock:
  dir: ` + lockCfg.Dir + `
  timeout: 30s
tasks:
  suite:
    run: echo suite {args:-all} >> ran.log
    shards: 3
    env: {FROM: task}
` + extra
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, ".rr.yaml"), []byte(yaml), 0o644))
	t.Chdir(projectDir)

	run = func(name string, args ...string) (string, error) {
		cfg, err := config.Load(filepath.Join(projectDir, ".rr.yaml"))
		require.NoError(t, err)
		cmd := createTaskCommand(name, cfg.Tasks[name])
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		cmd.SetArgs(args)
		var runErr error
		_, events := runCaptured(t, func() { runErr = cmd.Execute() })
		return events, runErr
	}
	ran = func() []string {
		data, err := os.ReadFile(filepath.Join(projectDir, "ran.log"))
		if os.IsNotExist(err) {
			return nil
		}
		require.NoError(t, err)
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		sort.Strings(lines)
		return lines
	}
	return run, ran
}

func TestShardedTask_WhatRuns(t *testing.T) {
	all := []string{"suite all --shard=1/3", "suite all --shard=2/3", "suite all --shard=3/3"}
	tests := []struct {
		name string
		task string
		args []string
		want []string
	}{
		{"the whole suite fans out", "suite", nil, all},
		{"a filtered run is one command", "suite", []string{"a.test"}, []string{"suite a.test"}},
		{"--shards splits a filtered run", "suite", []string{"--shards", "2", "a.test"}, []string{"suite a.test --shard=1/2", "suite a.test --shard=2/2"}},
		{"--shards 1 runs it whole", "suite", []string{"--shards", "1"}, []string{"suite all"}},
		{"--local runs it whole", "suite", []string{"--local"}, []string{"suite all"}},
		{"--repeat repeats the whole suite", "suite", []string{"--repeat", "2"}, []string{"suite all", "suite all"}},
		{"--dry-run runs nothing", "suite", []string{"--dry-run"}, nil},
		{"--dry-run of a filtered run runs nothing", "suite", []string{"--dry-run", "a.test"}, nil},
		{"--repeat repeats a filtered run", "suite", []string{"--repeat", "2", "a.test"}, []string{"suite a.test", "suite a.test"}},
		{"setup runs once before the shards", "installs", nil, []string{"installed from task", "installs", "installs"}},
		{"setup runs before a filtered run", "installs", []string{"a"}, []string{"installed from task", "installs a"}},
		{"setup runs before a local run", "installs", []string{"--local"}, []string{"installed from task", "installs"}},
		{"setup runs once before the repeats", "installs", []string{"--repeat", "3"}, []string{"installed from task", "installs", "installs", "installs"}},
		{"setup runs before a gate's whole subtask", "installs-gate", []string{"--local"}, []string{"installed from task", "installs"}},
		{"setup runs once in a gate", "installs-gate", nil, []string{"installed from task", "installs", "installs"}},
		{"a gate runs its shards", "gate", nil, append([]string{"lint"}, all...)},
		{"a gate run locally keeps its suite whole", "gate", []string{"--local"}, []string{"lint", "suite all"}},
		{"a gate forwarding a filter keeps it whole", "gate", []string{"a.test"}, []string{"lint a.test", "suite a.test"}},
		{"a dependency runs whole", "after", nil, []string{"after", "own 1 of 1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run, ran := shardedProject(t, "[dev]", `  lint:
    run: echo lint {args} >> ran.log
  gate:
    parallel: [suite, lint]
    forward_args: true
  own:
    run: echo own {shard} of {shards} >> ran.log
    shards: 2
  after:
    depends: [own]
    run: echo after >> ran.log
  installs:
    setup: echo installed from $FROM >> ran.log
    run: 'echo installs {args} >> ran.log; : {shard}'
    shards: 2
    env: {FROM: task}
  installs-gate:
    parallel: [installs]
`)
			events, err := run(tt.task, tt.args...)
			require.NoError(t, err, events)
			assert.Equal(t, tt.want, ran())
		})
	}
}

// The command rr reports for a whole run is the one it ran.
func TestShardedTask_ReportsTheWholeCommand(t *testing.T) {
	run, ran := shardedProject(t, "[dev]", `  own:
    run: echo own {shard} of {shards} >> ran.log
    shards: 2
`)
	events, err := run("own", "--shards", "1")
	require.NoError(t, err, events)
	started := eventsWith(parseEvents(t, events), "exec", "started")
	require.Len(t, started, 1)
	assert.Equal(t, "echo own 1 of 1 >> ran.log", started[0].Details["command"])

	_, err = run("own", "--repeat", "2")
	require.NoError(t, err)
	assert.Equal(t, []string{"own 1 of 1", "own 1 of 1", "own 1 of 1"}, ran())
}

// Shards are named flaky-2-of-3, which isn't a task that can be run again.
func TestShardedTask_FailedShardsGiveNoRetryAdvice(t *testing.T) {
	shardedProject(t, "[dev]", `  flaky:
    run: test {shard} != 2
    shards: 3
`)
	withPrettyOutput(t)
	var err error
	out, _ := runCaptured(t, func() { _, err = RunParallelTask(ParallelTaskOptions{TaskName: "flaky", Shards: 3}) })
	require.NoError(t, err)
	assert.Contains(t, out, "flaky-2-of-3")
	assert.NotContains(t, out, "Retry Failed Tasks")
}

func TestShardedTask_ResultCountsShards(t *testing.T) {
	run, _ := shardedProject(t, "[dev]", `  flaky:
    run: test {shard} != 2
    shards: 3
`)
	events, err := run("flaky")
	code, isExit := errors.GetExitCode(err)
	require.True(t, isExit, "got %v", err)
	assert.Equal(t, 1, code)

	result := resultEvent(t, parseEvents(t, events))
	assert.EqualValues(t, 3, result.Details["total"])
	assert.EqualValues(t, 1, result.Details["failed"])
	failures := result.Details["failures"].([]interface{})
	require.Len(t, failures, 1)
	assert.Equal(t, "flaky-2-of-3", failures[0].(map[string]interface{})["task"])
}

func TestShardedTask_RejectsFlagsTheRunCannotHonor(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"negative shards", []string{"--shards", "-2"}, "1 or more"},
		{"fan-out flag on a filtered run", []string{"--stream", "a.test"}, "add --shards N"},
		{"fan-out flag with --local", []string{"--fail-fast", "--local"}, "Drop --fail-fast"},
		{"tail on a fan-out", []string{"--tail", "5"}, "add --shards 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run, ran := shardedProject(t, "[dev]", "")
			_, err := run("suite", tt.args...)
			require.Error(t, err)
			assert.True(t, errors.IsCode(err, errors.ErrConfig), "got %v", err)
			assert.Contains(t, err.Error(), tt.want)
			assert.Nil(t, ran(), "nothing runs")
		})
	}
}

// Every host is down: a plain run falls back to this machine when
// local_fallback allows it and explains the connection failure when it
// doesn't, so a sharded one has to as well.
func TestShardedTask_NoHostReachable(t *testing.T) {
	t.Run("falls back to one local run", func(t *testing.T) {
		run, ran := shardedProject(t, "[box]", "local_fallback: true\n")
		events, err := run("suite")
		require.NoError(t, err, events)
		assert.Equal(t, []string{"suite all"}, ran())
		assert.NotNil(t, resultEvent(t, parseEvents(t, events)).Details["fallback"])
	})
	t.Run("fails with the connection error", func(t *testing.T) {
		run, ran := shardedProject(t, "[box]", "local_fallback: false\n")
		_, err := run("suite")
		require.Error(t, err)
		assert.True(t, errors.IsCode(err, errors.ErrSSH), "got %v", err)
		assert.Nil(t, ran())
	})
}

// A host that answered has had its chance: the suite must not run a second
// time as one command, whatever kept the shards from running there.
func TestNoHostReached(t *testing.T) {
	failed := []parallel.TaskResult{{TaskName: "unit-1-of-1", Host: parallel.NoHost, ExitCode: 1}}
	assert.True(t, noHostReached(&parallel.Result{TaskResults: failed}))
	assert.False(t, noHostReached(&parallel.Result{TaskResults: failed, HostReached: true}))
	assert.False(t, noHostReached(&parallel.Result{}))
}

// With no hosts anywhere, rr runs on this machine: one command, not shards
// taking turns, and --dry-run still runs nothing.
func TestShardedTask_LocalMode(t *testing.T) {
	run, ran := shardedProject(t, "[]", "local_fallback: true\n")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	filtered := shardedRun{name: "suite", task: &config.TaskConfig{Run: "vitest run", Shards: 3}, args: []string{"alpha"}}
	out := captureStdout(t, func() { require.NoError(t, filtered.printWholeRun()) })
	assert.Contains(t, out, "Runs once, on one host:\n")

	_, err := run("suite", "--dry-run")
	require.NoError(t, err)
	assert.Nil(t, ran())

	events, err := run("suite")
	require.NoError(t, err, events)
	assert.Equal(t, []string{"suite all"}, ran())
	assert.Equal(t, "local", resultEvent(t, parseEvents(t, events)).Host)
}

func TestFanOutShards_RejectsTTY(t *testing.T) {
	r := shardedRun{name: "suite", task: &config.TaskConfig{Run: "x", Shards: 3}}
	_, err := r.fanOutShards(func(flag string) bool { return flag == "tty" })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--tty works on a single run")
}

func TestShardedTask_HostMissingATool(t *testing.T) {
	run, ran := shardedProject(t, "[dev]", `  needy:
    run: echo needy {args} >> ran.log
    shards: 2
    require: [rr-no-such-tool]
`)
	events, err := run("needy")
	require.Error(t, err)
	assert.Nil(t, ran())
	failures := resultEvent(t, parseEvents(t, events)).Details["failures"].([]interface{})
	require.Len(t, failures, 2)
	for _, f := range failures {
		jsonErr := f.(map[string]interface{})["error"].(map[string]interface{})
		assert.Equal(t, "DEPENDENCY_MISSING", jsonErr["code"], events)
	}
}

func TestShardInfos_CarryTheTaskSettings(t *testing.T) {
	task := &config.TaskConfig{
		Run: "vitest run", Shards: 2, Timeout: "5m", Hosts: []string{"a"},
		Env: map[string]string{"CI": "1"}, Pull: []config.PullItem{{Src: "junit.xml"}},
	}
	infos, err := shardInfos("unit", task, 2, nil, 3)
	require.NoError(t, err)
	require.Len(t, infos, 2)
	for i, info := range infos {
		assert.Equal(t, 3+i, info.Index, "indexes stay unique within the whole run")
		assert.Equal(t, task.Env, info.Env)
		assert.Equal(t, task.Hosts, info.AllowedHosts)
		assert.Equal(t, task.Pull, info.Pull)
		assert.Equal(t, "5m0s", info.Timeout.String())
	}
}

func TestShardedTask_ListedAndExplained(t *testing.T) {
	task := config.TaskConfig{Run: "vitest run {args}", Shards: 4}
	out := captureStdout(t, func() {
		require.NoError(t, outputTasksText(&config.Config{Tasks: map[string]config.TaskConfig{"unit": task}}))
	})
	assert.Contains(t, out, "shards: 4")

	help := createTaskCommand("unit", task).Long
	assert.Contains(t, help, "vitest run  --shard=1/4")
	assert.Contains(t, help, "rr unit <path or filter>")
	task.ShardWithArgs = true
	cmd := createTaskCommand("unit", task)
	assert.Contains(t, cmd.Long, "With arguments it still runs as 4 shards")
	assert.Contains(t, cmd.Flags().Lookup("shards").Usage, "configured split: 4")
}

// A task's setup that fails is the reason in the result, whether the task ran
// as one command or as shards.
func TestShardedTask_FailedSetupIsReported(t *testing.T) {
	run, ran := shardedProject(t, "[dev]", `  broken:
    setup: echo no registry; exit 3
    run: echo broken {shard} {args} >> ran.log
    shards: 2
`)
	events, err := run("broken", "a.test")
	code, isExit := errors.GetExitCode(err)
	require.True(t, isExit, "got %v", err)
	assert.Equal(t, 3, code)
	reason := resultEvent(t, parseEvents(t, events)).Details["error"].(map[string]interface{})
	assert.Equal(t, "COMMAND_FAILED", reason["code"])
	assert.Contains(t, reason["message"], "setup of task 'broken' failed with exit code 3")

	events, err = run("broken")
	require.Error(t, err)
	failures := resultEvent(t, parseEvents(t, events)).Details["failures"].([]interface{})
	require.Len(t, failures, 2)
	for _, f := range failures {
		assert.Contains(t, f.(map[string]interface{})["error"].(map[string]interface{})["message"], "no registry")
	}
	assert.Nil(t, ran(), "the task's command never runs")
}

func TestShardedTask_DryRunShowsWhatWouldRun(t *testing.T) {
	shardedProject(t, "[dev]", "")
	task := config.TaskConfig{Run: "vitest run {args}", Setup: "npm ci", Shards: 2, Hosts: []string{"fast"}}
	tests := []struct {
		name string
		run  shardedRun
		want string
	}{
		{"filtered", shardedRun{args: []string{"a.test"}}, "Runs once, on one host, because arguments usually select a few tests. Add --shards 2 to split it, or set shard_with_args: true on the task.\n  $ npm ci\n  $ vitest run 'a.test'\n"},
		{"explicitly whole", shardedRun{args: []string{"a.test"}, flags: fanOutFlags{shards: 1}}, "Runs once, on one host:\n  $ npm ci\n  $ vitest run 'a.test'\n"},
		{"local", shardedRun{local: true}, "Runs whole on this machine:\n  $ npm ci\n  $ vitest run \n"},
		{"repeated", shardedRun{repeat: 3}, "Runs 3 times, over the available hosts:\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.run.name, tt.run.task = "unit", &task
			out := captureStdout(t, func() { require.NoError(t, tt.run.printWholeRun()) })
			assert.Contains(t, out, tt.want)
		})
	}

	infos, err := shardInfos("unit", &task, 2, nil, 0)
	require.NoError(t, err)
	out := captureStdout(t, func() {
		renderDryRunPlan("unit", []string{"unit"}, []config.Subtask{{Name: "unit"}}, infos, []string{"fast", "slow"}, nil, nil, "", nil)
	})
	assert.Equal(t, 1, strings.Count(out, "$ npm ci"), out)
	assert.Contains(t, out, "1. unit-1-of-2 (only on: fast)")
}

// The test counts of the shards add up in the result.
func TestShardedTask_ResultAddsUpTests(t *testing.T) {
	run, _ := shardedProject(t, "[dev]", `  jest:
    run: 'echo "Tests:       1 failed, {shard} passed, 4 total" # jest'
    shards: 2
`)
	events, err := run("jest")
	require.NoError(t, err, events)
	assert.Equal(t, map[string]interface{}{"passed": 3.0, "failed": 2.0, "skipped": 3.0, "errors": 0.0},
		resultEvent(t, parseEvents(t, events)).Details["summary"])
}

// node prints a file without a selected test like a passing test. A name with a
// space could be either, so the project's files decide, in both kinds of run.
func TestShardedTask_FilteredNodeRunKnowsTheProjectsFiles(t *testing.T) {
	run, _ := shardedProject(t, "[dev]", `  unit:
    run: 'cat node.log # node --test {args}'
    shards: 2
`)
	log := "✔ user login.test.js (41.1ms)\nℹ tests 1\nℹ suites 0\nℹ pass 1\nℹ fail 0\nℹ cancelled 0\nℹ skipped 0\nℹ todo 0\nℹ duration_ms 48.1\n"
	require.NoError(t, os.WriteFile("node.log", []byte(log), 0o644))
	require.NoError(t, os.WriteFile("user login.test.js", nil, 0o644))

	for name, args := range map[string][]string{
		"one run": {"--", "--test-name-pattern=typo"},
		"shards":  {"--shards", "2", "--", "--test-name-pattern=typo"},
	} {
		events, err := run("unit", args...)
		require.NoError(t, err, events)
		assert.Equal(t, true, resultEvent(t, parseEvents(t, events)).Details["no_tests"], name)
	}
}

// Asking to split a task that has no shards says how to give it some, not only
// how to pass the flag on.
func TestUnknownShardsFlag(t *testing.T) {
	plain := config.TaskConfig{Run: "npx vitest run"}
	group := config.TaskConfig{Parallel: []string{"unit", "lint"}}
	forwards := config.TaskConfig{Parallel: []string{"unit"}, ForwardArgs: true}
	tests := []struct {
		name string
		task config.TaskConfig
		args []string
		want string
	}{
		{"a plain task", plain, []string{"--shards", "4"}, "Set 'shards: N'"},
		{"another flag of sharded tasks", plain, []string{"--dry-run"}, "rr unit -- --dry-run"},
		{"a parallel task", group, []string{"--shards", "4"}, "on each subtask"},
		{"a parallel task that forwards args", forwards, []string{"--shards=4"}, "on each subtask"},
		{"a flag of the task's command", plain, []string{"--coverage"}, "rr parses flags before the task sees them"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := createTaskCommand("unit", tt.task)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			cmd.SetArgs(tt.args)
			err := cmd.Execute()
			require.Error(t, err)
			assert.True(t, errors.IsCode(err, errors.ErrConfig), "got %v", err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestShardCount(t *testing.T) {
	args := []string{"alpha"}
	tests := []struct {
		name     string
		enabled  bool
		args     []string
		override int
		local    bool
		repeat   int
		want     int
	}{
		{"suite", false, nil, 0, false, 0, 4},
		{"suite with option", true, nil, 0, false, 0, 4},
		{"filter", false, args, 0, false, 0, 0},
		{"split with args", true, args, 0, false, 0, 4},
		{"force split", false, args, 3, false, 0, 3},
		{"override count", true, args, 3, false, 0, 3},
		{"force whole", true, args, 1, false, 0, 0},
		{"local", true, args, 0, true, 0, 0},
		{"local target overrides split", true, args, 3, true, 0, 0},
		{"repeat", true, args, 0, false, 2, 0},
		{"repeat overrides split", true, args, 3, false, 2, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			task := &config.TaskConfig{Shards: 4, ShardWithArgs: tt.enabled}
			r := shardedRun{task: task, args: tt.args, local: tt.local, repeat: tt.repeat, flags: fanOutFlags{shards: tt.override}}
			got, err := r.fanOutShards(func(string) bool { return false })
			require.NoError(t, err)
			assert.Equal(t, tt.want, got, "direct task")
			policy := shardPolicy{override: tt.override, whole: tt.local || tt.repeat > 1}
			assert.Equal(t, tt.want, policy.shardsFor(task, tt.args), "subtask")
		})
	}
}

func TestShardWithArgsDryRun(t *testing.T) {
	dir, _ := writeMachineLockConfigs(t, "[dev]")
	t.Chdir(dir)
	withPrettyOutput(t)
	require.NoError(t, os.WriteFile(".rr.yaml", []byte(`version: 1
hosts: [dev]
tasks:
  suite:
    run: vitest run {args}
    shards: 4
    shard_with_args: true
  gate:
    parallel: [suite]
    forward_args: true
`), 0o644))
	cfg, err := config.Load(".rr.yaml")
	require.NoError(t, err)
	for _, tt := range []struct{ name, task, arg, quoted string }{
		{"plain", "suite", "alpha", "'alpha'"},
		{"quoted", "suite", "alpha's test", `'alpha'\''s test'`},
		{"forwarded", "gate", "alpha", "'alpha'"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cmd := createTaskCommand(tt.task, cfg.Tasks[tt.task])
			cmd.SetArgs([]string{"--dry-run", "--", tt.arg})
			out := captureStdout(t, func() { require.NoError(t, cmd.Execute()) })
			require.Equal(t, 4, strings.Count(out, "vitest run"), out)
			for i := 1; i <= 4; i++ {
				assert.Contains(t, out, fmt.Sprintf("vitest run %s --shard=%d/4", tt.quoted, i))
			}
			assert.Equal(t, 4, strings.Count(out, tt.quoted), out)
		})
	}
}

func TestFilteredShardMessages(t *testing.T) {
	run, _ := shardedProject(t, "[dev]", `  unit:
    run: ./pytest
    shards: 2
    shard_with_args: true
  other:
    run: ./pytest
  api:
    run: ./pytest
  group:
    parallel: [unit, other, api]
    forward_args: true
`)
	const script = `#!/bin/sh
case "$*" in
  *--shard=2/2*match*) echo '1 passed in 0.03s' ;;
  *) echo 'no tests ran in 0.03s' ;;
esac
`
	require.NoError(t, os.WriteFile("pytest", []byte(script), 0o700))
	for _, tt := range []struct {
		task, filter string
		empty        []interface{}
	}{
		{"unit", "match", nil},
		{"unit", "typo", []interface{}{"unit-1-of-2", "unit-2-of-2"}},
		{"group", "match", []interface{}{"other", "api"}},
	} {
		t.Run(tt.task+" "+tt.filter, func(t *testing.T) {
			stderr, err := run(tt.task, "--", "-k", tt.filter)
			require.NoError(t, err, stderr)
			event := resultEvent(t, parseEvents(t, stderr))
			assert.Equal(t, 0, *event.ExitCode)
			if len(tt.empty) == 0 {
				assert.NotContains(t, event.Details, "no_tests")
				assert.NotContains(t, event.Details, "no_tests_tasks")
				assert.NotContains(t, event.Details, "message")
				return
			}
			assert.Equal(t, true, event.Details["no_tests"])
			assert.ElementsMatch(t, tt.empty, event.Details["no_tests_tasks"])
			for _, task := range tt.empty {
				assert.Contains(t, event.Details["message"], task)
			}
		})
	}
}

// rr tasks tells an agent whether arguments keep a sharded task whole.
func TestTasksList_ShardWithArgs(t *testing.T) {
	cfg := &config.Config{Tasks: map[string]config.TaskConfig{
		"split": {Run: "vitest run", Shards: 4, ShardWithArgs: true},
		"suite": {Run: "vitest run", Shards: 2},
	}}

	out := captureStdout(t, func() { require.NoError(t, outputTasksJSON(cfg)) })
	var list struct{ Data TasksOutput }
	require.NoError(t, json.Unmarshal([]byte(out), &list))
	require.Len(t, list.Data.Tasks, 2)
	assert.True(t, list.Data.Tasks[0].ShardWithArgs)
	assert.False(t, list.Data.Tasks[1].ShardWithArgs)

	out = captureStdout(t, func() { require.NoError(t, outputTasksText(cfg)) })
	assert.Contains(t, out, "shards: 4 over the hosts, also with args")
	assert.Contains(t, out, "shards: 2 over the hosts, or one run with args")
}

// start_s counts from the start of rr, so what rr does before the first host
// is asked is in it. Here that's a slow git, which names the project.
func TestTiming_StartsWithTheInvocation(t *testing.T) {
	const prepared = 0.4
	for name, run := range map[string]func() (int, error){
		"parallel task":    func() (int, error) { return RunParallelTask(ParallelTaskOptions{TaskName: "pair"}) },
		"repeated command": func() (int, error) { return runRepeated("true", 2, "", "", nil, false, "", nil) },
		"repeated task":    func() (int, error) { return runTaskRepeated("one", nil, 2, "", "", nil, false, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			shardedProject(t, "[dev]", `  one:
    run: "true"
  pair:
    parallel: [one]
`)
			global := filepath.Join(os.Getenv("HOME"), ".rr", "config.yaml")
			require.NoError(t, os.WriteFile(global, []byte("version: 1\nhosts:\n  dev:\n    local: true\n    env: {NAME: \"${PROJECT}\"}\n  far:\n    ssh: [far.invalid]\n    dir: ~/rr/${PROJECT}\n"), 0o600))
			bin := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), fmt.Appendf(nil, "#!/bin/sh\nsleep %v\nexit 1\n", prepared), 0o700))
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

			var code int
			var err error
			_, stderr := runCaptured(t, func() { code, err = run() })
			require.NoError(t, err, stderr)
			require.Zero(t, code, stderr)
			timing := resultEvent(t, parseEvents(t, stderr)).Details["timing"].(map[string]any)
			first := timing["tasks"].([]any)[0].(map[string]any)
			assert.GreaterOrEqual(t, first["start_s"], prepared)
		})
	}
}
