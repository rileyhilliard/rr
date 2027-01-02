package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
)

// excludeProject has two ssh hosts that can't be reached, so a run that tries
// one says so in a connect warning, and the local host dev after them. Each
// task that runs leaves its name in ran.log.
func excludeProject(t *testing.T) (run func(task string, args ...string) (stdout, events string, err error), ran func() string) {
	t.Helper()
	withStructuredOutput(t)
	projectDir := writeHostConfigs(t, `version: 1
defaults:
  probe_timeout: 1s
hosts:
  box:
    ssh: [rr-test-unreachable-box.invalid]
    dir: ~/rr
    tags: [linux]
  mini:
    ssh: [rr-test-unreachable-mini.invalid]
    dir: ~/rr
    tags: [mac]
  dev:
    local: true
    tags: [mac]
`, `version: 1
hosts: [box, mini, dev]
local_fallback: true
tasks:
  one:
    run: echo one >> ran.log
  two:
    run: echo two >> ran.log
  pinned:
    hosts: [box, mini]
    run: echo pinned >> ran.log
  split:
    run: 'echo split >> ran.log; : {shard} {args}'
    shards: 2
  split-pinned:
    hosts: [box, dev]
    run: 'echo split >> ran.log; : {shard}'
    shards: 2
  both:
    parallel: [one, two]
  mixed:
    parallel: [one, pinned]
`)
	run = func(name string, args ...string) (stdout, events string, err error) {
		cfg, loadErr := config.Load(filepath.Join(projectDir, ".rr.yaml"))
		require.NoError(t, loadErr)
		create := createTaskCommand
		if len(cfg.Tasks[name].Parallel) > 0 {
			create = createParallelTaskCommand
		}
		cmd := create(name, cfg.Tasks[name])
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		cmd.SetArgs(args)
		stdout, events = runCaptured(t, func() { err = cmd.Execute() })
		return stdout, events, err
	}
	ran = func() string {
		data, err := os.ReadFile(filepath.Join(projectDir, "ran.log"))
		if !os.IsNotExist(err) {
			require.NoError(t, err)
		}
		return string(data)
	}
	return run, ran
}

// Every kind of run goes to the host that's left without trying the others.
func TestExcludeHost_RunsOnWhatIsLeft(t *testing.T) {
	tests := []struct {
		name string
		task string
		args []string
		want string
	}{
		{"task", "one", nil, "one\n"},
		{"repeated task", "one", []string{"--repeat", "2"}, "one\none\n"},
		{"sharded task", "split", nil, "split\nsplit\n"},
		{"filtered sharded task", "split", []string{"a.test"}, "split\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run, ran := excludeProject(t)
			_, events, err := run(tt.task, append([]string{"--exclude-host", "box", "--exclude-host", "mini"}, tt.args...)...)
			require.NoError(t, err, events)
			assert.Equal(t, tt.want, ran())
			assert.Empty(t, eventsWith(parseEvents(t, events), "connect", "warn"))
		})
	}

	t.Run("parallel group", func(t *testing.T) {
		run, ran := excludeProject(t)
		_, events, err := run("both", "--exclude-host", "box,mini")
		require.NoError(t, err, events)
		assert.ElementsMatch(t, []string{"one", "two"}, strings.Fields(ran()))
		assert.Empty(t, eventsWith(parseEvents(t, events), "connect", "warn"))
	})

	t.Run("command", func(t *testing.T) {
		_, ran := excludeProject(t)
		var err error
		_, events := runCaptured(t, func() {
			_, err = Run(RunOptions{Command: "echo cmd >> ran.log", Exclude: []string{"box", "mini"}, Quiet: true})
		})
		require.NoError(t, err, events)
		assert.Equal(t, "cmd\n", ran())
		assert.Empty(t, eventsWith(parseEvents(t, events), "connect", "warn"))
	})

	t.Run("repeated command", func(t *testing.T) {
		_, ran := excludeProject(t)
		var err error
		_, events := runCaptured(t, func() {
			_, err = runRepeated("echo cmd >> ran.log", 2, "", "", []string{"box", "mini"}, false, "", nil)
		})
		require.NoError(t, err, events)
		assert.Equal(t, "cmd\ncmd\n", ran())
		assert.Empty(t, eventsWith(parseEvents(t, events), "connect", "warn"))
	})
}

// --host picks a host outside the project's list, so the list doesn't matter.
func TestExcludeHost_KeepsAnExplicitHost(t *testing.T) {
	run, ran := excludeProject(t)
	data, err := os.ReadFile(".rr.yaml")
	require.NoError(t, err)
	yaml := strings.Replace(string(data), "hosts: [box, mini, dev]\n", "host: box\n", 1)
	require.NoError(t, os.WriteFile(".rr.yaml", []byte(yaml), 0o644))

	_, events, err := run("split-pinned", "--shards", "1", "--host", "dev", "--exclude-host", "box")
	require.NoError(t, err, events)
	assert.Equal(t, "split\n", ran())
}

// Excluding the local host also turns off falling back to it.
func TestExcludeHost_NoFallbackToAnExcludedLocalHost(t *testing.T) {
	for _, task := range []string{"one", "both"} {
		t.Run(task, func(t *testing.T) {
			run, ran := excludeProject(t)
			_, _, err := run(task, "--exclude-host", "dev")
			require.Error(t, err)
			assert.Empty(t, ran())
		})
	}
}

func TestExcludeHost_Refused(t *testing.T) {
	tests := []struct {
		name string
		task string
		args []string
		code string
		says []string
	}{
		{"unknown name", "one", []string{"--exclude-host", "nope"}, errors.ErrHostNotFound, []string{"nope", "box, dev, mini"}},
		{"also named by --host", "one", []string{"--host", "box", "--exclude-host", "box"}, errors.ErrConfig, []string{"box"}},
		{"with --local", "one", []string{"--local", "--exclude-host", "box"}, errors.ErrConfig, []string{"--local"}},
		{"every host", "one", []string{"--exclude-host", "box,mini,dev"}, errors.ErrConfig, []string{"box, mini, dev"}},
		{"every host with the tag", "one", []string{"--tag", "linux", "--exclude-host", "box"}, errors.ErrConfig, []string{"no host"}},
		{"every host of a task", "pinned", []string{"--exclude-host", "box,mini"}, errors.ErrConfig, []string{"pinned", "box, mini"}},
		{"every host of a repeated task", "pinned", []string{"--repeat", "2", "--exclude-host", "box,mini"}, errors.ErrConfig, []string{"pinned", "box, mini"}},
		{"every host of a subtask", "mixed", []string{"--exclude-host", "box,mini"}, errors.ErrConfig, []string{"pinned", "box, mini"}},
		{"unknown name in a dry run", "both", []string{"--dry-run", "--exclude-host", "nope"}, errors.ErrHostNotFound, []string{"nope"}},
		{"every host of a task with the tag in a whole dry run", "split-pinned", []string{"--dry-run", "--shards", "1", "--tag", "mac", "--exclude-host", "dev"}, errors.ErrConfig, []string{"split-pinned", "box, dev"}},
		{"every host in a whole dry run", "split", []string{"--dry-run", "--shards", "1", "--exclude-host", "box,mini,dev"}, errors.ErrConfig, []string{"no host"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run, ran := excludeProject(t)
			_, events, err := run(tt.task, tt.args...)
			require.Error(t, err)
			assert.True(t, errors.IsCode(err, tt.code), "got %v", err)
			for _, s := range tt.says {
				assert.Contains(t, err.Error(), s)
			}
			assert.NotContains(t, events, `"phase":"connect"`, "no host is tried first")
			assert.Empty(t, ran())
		})
	}
}

// A dry run names what's excluded and lists the rest in the project's order.
func TestExcludeHost_DryRun(t *testing.T) {
	run, ran := excludeProject(t)

	out, _, err := run("both", "--dry-run", "--exclude-host", "mini")
	require.NoError(t, err)
	assert.Regexp(t, `(?s)Available hosts:\n  - box[^\n]*\n  - dev[^\n]*\nExcluded hosts: mini\n`, out)

	out, _, err = run("split", "--dry-run", "--shards", "1", "--exclude-host", "mini")
	require.NoError(t, err)
	assert.Contains(t, out, "Available hosts: box, dev\nExcluded hosts: mini\n")

	out, _, err = run("both", "--dry-run")
	require.NoError(t, err)
	assert.NotContains(t, out, "Excluded hosts")
	assert.Contains(t, out, "mini", "the next run has every host again")
	assert.Empty(t, ran())
}
