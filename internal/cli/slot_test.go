//go:build !windows

package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/lock"
)

// slotProject writes a project on the local host dev whose tasks append the
// slot they see to ran.log, and moves the test there. Every env: in it claims
// another slot. hostExtra goes into the host's config. lockBase is its lock.dir.
func slotProject(t *testing.T, hostExtra string) (ranLog, lockBase string) {
	t.Helper()
	withStructuredOutput(t)
	t.Setenv("RR_SLOT", "7") // as when rr runs inside an rr command
	lockBase = filepath.Join(t.TempDir(), "locks")
	writeGlobalConfig(t, `version: 1
hosts:
  dev:
    local: true
    env: {RR_SLOT: "9", RR_SLOTS: "9"}
`+hostExtra)
	dir, err := filepath.EvalSymlinks(inProject(t, `version: 1
hosts: [dev]
lock:
  dir: `+lockBase+`
defaults:
  env: {RR_SLOT: "9"}
tasks:
  one:
    setup: echo setup $RR_SLOT of $RR_SLOTS >> ran.log
    run: echo run $RR_SLOT of $RR_SLOTS >> ran.log
    env: {RR_SLOTS: "9"}
  steps:
    steps:
      - run: echo first $RR_SLOT of $RR_SLOTS >> ran.log
      - run: echo second $RR_SLOT of $RR_SLOTS >> ran.log
  chain:
    depends: [one, {parallel: [steps]}]
    run: echo chain $RR_SLOT of $RR_SLOTS >> ran.log
  bench:
    run: echo run $RR_SLOT of $RR_SLOTS >> ran.log
    exclusive: true
`))
	require.NoError(t, err)
	return filepath.Join(dir, "ran.log"), lockBase
}

func TestSlot_EveryCommandOfARunSeesIt(t *testing.T) {
	const adHoc = `echo run $RR_SLOT of $RR_SLOTS >> ran.log`
	tests := []struct {
		name string
		run  func() (int, error)
		want string
	}{
		{"rr run", func() (int, error) { return Run(RunOptions{Command: adHoc}) }, "run 0 of 1"},
		{"rr exec", func() (int, error) { return Run(RunOptions{Command: adHoc, SkipSync: true, LogName: "exec"}) }, "run 0 of 1"},
		{"rr run without a lock", func() (int, error) { return Run(RunOptions{Command: adHoc, SkipLock: true}) }, "run 0 of 1"},
		{"a task and its setup", func() (int, error) { return RunTask(TaskOptions{TaskName: "one"}) }, "setup 0 of 1\nrun 0 of 1"},
		{"steps", func() (int, error) { return RunTask(TaskOptions{TaskName: "steps"}) }, "first 0 of 1\nsecond 0 of 1"},
		{"dependencies", func() (int, error) { return RunTask(TaskOptions{TaskName: "chain"}) },
			"setup 0 of 1\nrun 0 of 1\nfirst 0 of 1\nsecond 0 of 1\nchain 0 of 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ranLog, _ := slotProject(t, "")
			var code int
			var err error
			_, events := runCaptured(t, func() { code, err = tt.run() })
			require.NoError(t, err, events)
			require.Zero(t, code, events)
			assert.Equal(t, tt.want, readTrimmed(t, ranLog))
			assert.NotContains(t, events, "export RR_SLOT", "the command is reported as the user wrote it")
		})
	}
}

func TestSlot_SecondRunOnTheHost(t *testing.T) {
	ranLog, lockBase := slotProject(t, "    slots: 2\n")
	shareHost(t, lockBase, 2, slotHolder{pid: 41, dir: "/srv/rr/a", since: time.Minute, slots: []int{0}})

	var code int
	var err error
	_, events := runCaptured(t, func() { code, err = RunTask(TaskOptions{TaskName: "chain"}) })

	require.NoError(t, err, events)
	require.Zero(t, code, events)
	assert.Equal(t, "setup 1 of 2\nrun 1 of 2\nfirst 1 of 2\nsecond 1 of 2\nchain 1 of 2", readTrimmed(t, ranLog))
}

// A run that asks for the whole host gets it, from the command line on: it's the
// only one there, so it has slot 0 of 1.
func TestSlot_ExclusiveCommands(t *testing.T) {
	const adHoc = `echo run $RR_SLOT of $RR_SLOTS >> ran.log`
	tests := []struct {
		line string // the command line, without what rr run and rr exec run
		want string
	}{
		{"run", "run 0 of 2"},
		{"run --exclusive", "run 0 of 1"},
		{"exec", "run 0 of 2"},
		{"exec --exclusive", "run 0 of 1"},
		{"bench", "run 0 of 1"},
		{"bench --exclusive=false", "run 0 of 2"},
	}
	for _, tt := range tests {
		t.Run(tt.line, func(t *testing.T) {
			ranLog, _ := slotProject(t, "    slots: 2\n")
			t.Cleanup(func() { runExclusiveFlag, execExclusiveFlag = nil, nil })
			name, flags, _ := strings.Cut(tt.line, " ")
			args := strings.Fields(flags)
			var cmd *cobra.Command
			switch name {
			case "run":
				cmd, args = runCmd, append(args, adHoc)
			case "exec":
				cmd, args = execCmd, append(args, adHoc)
			default:
				cfg, err := config.Load(filepath.Join(filepath.Dir(ranLog), ".rr.yaml"))
				require.NoError(t, err)
				cmd = createTaskCommand(name, cfg.Tasks[name])
			}
			require.NoError(t, cmd.ParseFlags(args))

			var err error
			_, events := runCaptured(t, func() { err = cmd.RunE(cmd, cmd.Flags().Args()) })

			require.NoError(t, err, events)
			assert.Equal(t, tt.want, readTrimmed(t, ranLog))
		})
	}
}

// Repeated runs share a host like any subtasks, unless they ask for all of it.
func TestSlot_RepeatedRuns(t *testing.T) {
	const adHoc = `echo run $RR_SLOT of $RR_SLOTS >> ran.log`
	whole := true
	tests := []struct {
		name string
		run  func() (int, error)
		want string // how many slots each of them has
	}{
		{"rr run", func() (int, error) { return runRepeated(adHoc, 2, "", "", nil, false, "", nil) }, "of 2"},
		{"rr run --exclusive", func() (int, error) { return runRepeated(adHoc, 2, "", "", nil, false, "", &whole) }, "of 1"},
		{"an exclusive task", func() (int, error) { return runTaskRepeated("bench", nil, 2, "", "", nil, false, nil) }, "of 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ranLog, _ := slotProject(t, "    slots: 2\n")
			var code int
			var err error
			_, events := runCaptured(t, func() { code, err = tt.run() })
			require.NoError(t, err, events)
			require.Zero(t, code, events)
			assert.Equal(t, 2, strings.Count(readTrimmed(t, ranLog), tt.want), readTrimmed(t, ranLog))
		})
	}
}

// A sync cleans up directories of worktrees that are gone. On a shared host,
// another run can still be using one.
func TestSlot_SyncKeepsTheDirectoryOfAnotherRun(t *testing.T) {
	tests := []struct {
		name string
		run  func() error
	}{
		{"rr sync", func() error { return Sync(SyncOptions{}) }},
		{"a single run", func() error { _, err := Run(RunOptions{Command: "true"}); return err }},
		{"a parallel run", func() error { _, err := runRepeated("true", 2, "", "", nil, false, "", nil); return err }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withStructuredOutput(t)
			scriptRsync(t, "exit 0")
			scratch, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			synced, lockBase := filepath.Join(scratch, "synced"), filepath.Join(scratch, "locks")
			writeGlobalConfig(t, "version: 1\nhosts:\n  box:\n    ssh: [box]\n    slots: 2\n    dir: "+synced+"/${PROJECT}\n")
			writeTestSSHConfig(t, "box", (&pullTestHost{}).serve(t))
			projectDir := inProject(t, "version: 1\nhosts: [box]\nlock:\n  dir: "+lockBase+"\n")
			out, err := exec.Command("git", "-C", projectDir, "init", "-q").CombinedOutput()
			require.NoError(t, err, string(out))
			inUse := filepath.Join(synced, filepath.Base(projectDir)+"@in-use")
			unused := filepath.Join(synced, filepath.Base(projectDir)+"@unused")
			require.NoError(t, os.MkdirAll(inUse, 0o755))
			require.NoError(t, os.Mkdir(unused, 0o755))
			waitForTrash(t, synced)
			shareHost(t, lockBase, 2, slotHolder{pid: 41, dir: inUse, since: time.Minute, slots: []int{0}})

			_, events := runCaptured(t, func() { err = tt.run() })

			require.NoError(t, err, events)
			assert.DirExists(t, inUse, events)
			assert.NoDirExists(t, unused, events)
		})
	}
}

// Checkouts that share a directory take turns, and the waiting one says which
// setting makes them share it.
func TestSlot_WaitForARunInTheSameDirectory(t *testing.T) {
	tests := []struct {
		name string
		run  func() error
	}{
		{"a single run", func() error { _, err := Run(RunOptions{Command: "true"}); return err }},
		{"a parallel run", func() error { _, err := runRepeated("true", 2, "", "", nil, false, "", nil); return err }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withStructuredOutput(t)
			defer lock.SetRetryIntervalForTesting(20 * time.Millisecond)()
			scratch, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			writeGlobalConfig(t, "version: 1\nhosts:\n  box:\n    ssh: [box]\n    slots: 2\n    dir: "+scratch+"/app\n")
			writeTestSSHConfig(t, "box", (&pullTestHost{}).serve(t))
			lockBase := filepath.Join(scratch, "locks")
			inProject(t, "version: 1\nhosts: [box]\nlock:\n  timeout: 300ms\n  dir: "+lockBase+"\n")
			shareHost(t, lockBase, 2, slotHolder{pid: 41, dir: filepath.Join(scratch, "app"), since: time.Minute, slots: []int{0}})

			_, events := runCaptured(t, func() { err = tt.run() })

			if err == nil { // a parallel run only says so in its result
				assert.Equal(t, "failed", resultEvent(t, parseEvents(t, events)).Status)
			}
			waiting := eventsWith(parseEvents(t, events), "lock", "waiting")
			require.Len(t, waiting, 1, events)
			assert.Equal(t, "same_dir", waiting[0].Details["reason"])
			assert.Contains(t, waiting[0].Details["message"], "because the host's dir has no ${PROJECT}")
		})
	}
}

// With no local host there's no lock to have a slot of.
func TestSlot_BareLocalRun(t *testing.T) {
	for _, tty := range []bool{false, true} {
		projectDir, _ := writeRoutingConfigs(t, false, "hosts: [box]")
		t.Chdir(projectDir)
		t.Setenv("RR_SLOT", "7")
		out := filepath.Join(projectDir, "ran.log")

		var code int
		var err error
		_, events := runCaptured(t, func() {
			code, err = Run(RunOptions{Command: "echo $RR_SLOT of $RR_SLOTS >> ran.log", Local: true, TTY: tty})
		})
		require.NoError(t, err, events)
		require.Zero(t, code, events)
		assert.Equal(t, "0 of 1", readTrimmed(t, out), "--tty: %v", tty)
	}
}

// The slot is in the output only where it says something, so scripts that read
// today's output see no change.
func TestSlot_Reported(t *testing.T) {
	tests := []struct {
		name      string
		hostExtra string
		want      map[string]interface{}
	}{
		{name: "one slot", want: map[string]interface{}{}},
		{name: "several slots", hostExtra: "    slots: 4\n", want: map[string]interface{}{"slot": 0.0, "slots": 4.0}},
	}
	slotKeys := func(details map[string]interface{}) map[string]interface{} {
		found := map[string]interface{}{}
		for _, key := range []string{"slot", "slots"} {
			if value, ok := details[key]; ok {
				found[key] = value
			}
		}
		return found
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			slotProject(t, tt.hostExtra)
			var err error
			_, stderr := runCaptured(t, func() { _, err = RunTask(TaskOptions{TaskName: "one", Host: "dev"}) })
			require.NoError(t, err, stderr)

			events := parseEvents(t, stderr)
			locked := eventsWith(events, "lock", "complete")
			require.Len(t, locked, 1, stderr)
			assert.Equal(t, "dev", locked[0].Host)
			assert.Equal(t, tt.want, slotKeys(locked[0].Details))
			assert.Equal(t, tt.want, slotKeys(resultEvent(t, events).Details))
		})
	}
}

// A task run whole pulls the files its command wrote with {shard} in the name.
func TestRunTask_PullOfAWholeShardedTask(t *testing.T) {
	skipWithoutRsync(t)
	projectDir, lockCfg := writeMachineLockConfigs(t, "[dev]")
	t.Chdir(projectDir)
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, ".rr.yaml"), []byte(`version: 1
hosts: [dev]
lock:
  dir: `+lockCfg.Dir+`
tasks:
  suite:
    run: echo {shard} of {shards} > report-{shard}.txt
    shards: 3
    pull:
      - src: report-{shard}.txt
        dest: out/of-{shards}
`), 0o644))

	var code int
	var err error
	_, events := runCaptured(t, func() { code, err = RunTask(TaskOptions{TaskName: "suite"}) })
	require.NoError(t, err, events)
	require.Zero(t, code, events)
	assert.Equal(t, "1 of 1", readTrimmed(t, filepath.Join(projectDir, "out", "of-1", "report-1.txt")))
}
