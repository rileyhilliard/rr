package cli

import (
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
		{"fan-out flag on a filtered run", []string{"--dry-run", "a.test"}, "add --shards N"},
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
}
