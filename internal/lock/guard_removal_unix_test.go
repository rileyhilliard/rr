//go:build !windows

package lock

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/lock/script"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dirInUse is the exit code these tests have GuardRemoval use.
const dirInUse = 90

// moveAway is a script that moves directory $2 in $1 out of the way.
const moveAway = `mv "$1/$2" "$1/$2.moved"`

// cleaning is a run on a shared host that removes directories there.
type cleaning struct {
	sharing
	root string // where the runs' directories are, as the host resolves it
	self member // works in root/self
}

func newCleaning(t *testing.T, shell string) cleaning {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	c := cleaning{sharing: newSharing(t, shell), root: root}
	c.self = c.runIn("self")
	return c
}

// runIn joins for a run that works in root/name.
func (c cleaning) runIn(name string) member {
	c.t.Helper()
	dir := filepath.Join(c.root, name)
	require.NoError(c.t, os.MkdirAll(dir, 0o755))
	return c.join(dir, 4)
}

// guarded is script, guarded for the cleaning run, for directory name in root.
func (c cleaning) guarded(name, script string) *exec.Cmd {
	c.t.Helper()
	info, err := ParseLockInfo(c.self.holder)
	require.NoError(c.t, err)
	held := &Lock{Dir: c.self.dir, Info: info, cfg: c.cfg, capacity: 4}
	return exec.CommandContext(c.t.Context(), c.shell, "-c", held.GuardRemoval(`"$1/$2"`, script, dirInUse), "rr", c.root, name)
}

// holdMutex starts a command of the cleaning run that holds the mutex until it gets a
// signal, and returns once it has it.
func (c cleaning) holdMutex() *exec.Cmd {
	c.t.Helper()
	got := filepath.Join(c.t.TempDir(), "got")
	holder := c.guarded("unused", fmt.Sprintf("echo > %q; while :; do sleep 0.05; done", got))
	holder.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	require.NoError(c.t, holder.Start())
	c.t.Cleanup(func() {
		_ = syscall.Kill(-holder.Process.Pid, syscall.SIGKILL)
		_ = holder.Wait()
	})
	require.Eventually(c.t, func() bool { _, err := os.Stat(got); return err == nil }, 10*time.Second, 5*time.Millisecond, "the holder never got the mutex")
	return holder
}

// waitForWaiter returns once a command waits for the host's mutex.
func (c cleaning) waitForWaiter() {
	c.t.Helper()
	require.Eventually(c.t, func() bool {
		waiting, err := filepath.Glob(filepath.Join(c.cfg.Dir, "rr.mutex.new.*"))
		return err == nil && len(waiting) > 0
	}, 10*time.Second, 5*time.Millisecond, "nobody waits for the mutex")
}

func markRetired(c cleaning, run member) { c.write(filepath.Join(run.dir, "retired"), "x\n") }

// Whether root/<target> may go, by who works where.
func TestGuardRemoval_KeepsDirectoriesInUse(t *testing.T) {
	const odd = `it's "$HOME" * $(x)`
	tests := []struct {
		name   string
		target string
		setup  func(c cleaning)
		moved  bool
	}{
		{"nobody works there", "app@gone", func(c cleaning) { c.runIn("other") }, true},
		{"another run does", "app@gone", func(c cleaning) { c.runIn("app@gone") }, false},
		{"another run does, as its config spells it", "app@gone", func(c cleaning) { c.runIn("App@Gone") }, false},
		{"another run works inside it", "app@gone", func(c cleaning) { c.runIn("app@gone/sub/dir") }, false},
		{"another run works around it", "group/app@gone", func(c cleaning) { c.runIn("group") }, false},
		{"another run's directory has a longer name", "app@gone", func(c cleaning) { c.runIn("app@gone-2") }, true},
		{"another run's directory has a shorter name", "app@gone", func(c cleaning) { c.runIn("app") }, true},
		{"the second of three others does", "app@gone", func(c cleaning) { c.runIn("a"); c.runIn("app@gone"); c.runIn("z") }, false},
		{"an odd name nobody uses", odd, func(c cleaning) { c.runIn("other") }, true},
		{"an odd name in use", odd, func(c cleaning) { c.runIn(odd) }, false},
		{"a link to a directory in use", "link", func(c cleaning) {
			c.runIn("app")
			require.NoError(c.t, os.Remove(filepath.Join(c.root, "link")))
			require.NoError(c.t, os.Symlink("app", filepath.Join(c.root, "link")))
		}, false},
		{"its run has finished", "app@gone", func(c cleaning) {
			done := c.runIn("app@gone")
			left, err := c.asker(repoDir).leaveShared(c.cfg, done.dir, done.holder)
			require.NoError(c.t, err)
			require.True(c.t, left)
		}, true},
		{"its run is being taken over", "app@gone", func(c cleaning) { markRetired(c, c.runIn("app@gone")) }, false},
		{"a run that doesn't say where it works", "app@gone", func(c cleaning) {
			require.NoError(c.t, os.Remove(filepath.Join(c.runIn("other").dir, "dir")))
		}, false},

		{"this run's own directory", "self", func(cleaning) {}, false},
		{"this run's own directory in another case", "SELF", func(cleaning) {}, false},
		{"this run works inside it", "group", func(c cleaning) {
			c.write(filepath.Join(c.self.dir, "dir"), filepath.Join(c.root, "group", "self")+"\n")
		}, false},
		{"inside this run's own directory", "self/sub", func(cleaning) {}, true},
		{"this run is being taken over", "app@gone", func(c cleaning) { markRetired(c, c.self) }, false},
		{"this run was removed", "app@gone", func(c cleaning) { require.NoError(c.t, os.RemoveAll(c.self.dir)) }, false},
		{"this run's directory has a new run", "app@gone", func(c cleaning) {
			c.write(filepath.Join(c.self.dir, "info.json"), strings.Replace(string(c.self.holder), `"pid":`, `"pid":1`, 1))
		}, false},
		{"everything was unlocked", "app@gone", func(c cleaning) { require.NoError(c.t, os.RemoveAll(LockDir(c.cfg))) }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inEachShell(t, func(t *testing.T, shell string) {
				c := newCleaning(t, shell)
				target := filepath.Join(c.root, tt.target)
				require.NoError(t, os.MkdirAll(target, 0o755))
				tt.setup(c)
				before := lockEntries(t, c.cfg)

				guarded := c.guarded(tt.target, moveAway)
				out, _ := guarded.CombinedOutput()

				if tt.moved {
					assert.Equal(t, 0, guarded.ProcessState.ExitCode(), "%s", out)
					assert.NoDirExists(t, target)
					assert.DirExists(t, target+".moved")
				} else {
					assert.Equal(t, dirInUse, guarded.ProcessState.ExitCode(), "%s", out)
					_, err := os.Lstat(target)
					assert.NoError(t, err, "%s", out)
				}
				assert.Equal(t, before, lockEntries(t, c.cfg), "nothing is left behind")
			})
		})
	}
}

// A run that joined while this one waited for the mutex counts.
func TestGuardRemoval_LooksOnceItHasTheMutex(t *testing.T) {
	c := newCleaning(t, "sh")
	c.runIn("app@gone")
	joined := c.inLock("runs", dirKey(filepath.Join(c.root, "app@gone")))
	notYet := filepath.Join(t.TempDir(), "run")
	require.NoError(t, os.Rename(joined, notYet))
	holder := c.holdMutex()

	guarded := c.guarded("app@gone", moveAway)
	require.NoError(t, guarded.Start())
	c.waitForWaiter()
	require.NoError(t, os.Rename(notYet, joined))
	require.NoError(t, holder.Process.Signal(os.Interrupt))

	_ = guarded.Wait()
	assert.Equal(t, dirInUse, guarded.ProcessState.ExitCode())
	assert.DirExists(t, filepath.Join(c.root, "app@gone"))
}

// A run that wants the directory gets in only after it's out of the way, so it
// starts with an empty one instead of losing its files.
func TestGuardRemoval_NobodyJoinsMeanwhile(t *testing.T) {
	c := newCleaning(t, "sh")
	target := filepath.Join(c.root, "app@gone")
	require.NoError(t, os.MkdirAll(target, 0o755))
	signals := t.TempDir()
	began, goOn, seen := filepath.Join(signals, "began"), filepath.Join(signals, "go"), filepath.Join(signals, "seen")

	guarded := c.guarded("app@gone", fmt.Sprintf(`true > %q; while [ ! -e %q ]; do sleep 0.02; done; %s; ls %q > %q`,
		began, goOn, moveAway, c.inLock("runs"), seen))
	require.NoError(t, guarded.Start())
	require.Eventually(t, func() bool { _, err := os.Stat(began); return err == nil }, 10*time.Second, 5*time.Millisecond)

	type attempt struct {
		result joinResult
		err    error
	}
	joining := make(chan attempt, 1)
	go func() {
		_, result, err := c.try(target, 4)
		joining <- attempt{result, err}
	}()
	c.waitForWaiter()
	require.NoError(t, os.WriteFile(goOn, nil, 0o644))

	require.NoError(t, guarded.Wait())
	assert.NoDirExists(t, target)
	assert.Equal(t, filepath.Base(c.self.dir)+"\n", string(c.read(seen)), "the other run got in while the directory was being moved")
	assert.Equal(t, attempt{result: joined}, <-joining)
}

func TestGuardRemoval_ExitCodes(t *testing.T) {
	t.Run("the script's own", func(t *testing.T) {
		guarded := newCleaning(t, "sh").guarded("app@gone", "cd /; echo no space >&2; exit 7")
		out, _ := guarded.CombinedOutput()
		assert.Equal(t, 7, guarded.ProcessState.ExitCode())
		assert.Equal(t, "no space\n", string(out))
	})
	t.Run("can't be told in time", func(t *testing.T) {
		c := newCleaning(t, "sh")
		waitForMutex(t, time.Second)
		c.holdMutex()
		guarded := c.guarded("app@gone", "echo ran")
		out, _ := guarded.CombinedOutput()
		assert.Equal(t, dirInUse, guarded.ProcessState.ExitCode())
		assert.Empty(t, string(out))
	})
	t.Run("lock.dir can't be written", func(t *testing.T) {
		c := newCleaning(t, "sh")
		guarded := c.guarded("app@gone", "echo ran")
		require.NoError(t, os.RemoveAll(c.cfg.Dir)) // root could write in a read-only one
		out, _ := guarded.CombinedOutput()
		assert.Equal(t, script.ExitFailed, guarded.ProcessState.ExitCode())
		assert.Contains(t, string(out), "cannot write in "+c.cfg.Dir)
		assert.NotContains(t, string(out), "ran\n")
	})
}

// A run that has the host to itself, or no lock, has nobody to look out for.
func TestGuardRemoval_LeavesTheScriptOfAWholeHostAlone(t *testing.T) {
	cfg, conn := freeLocalLock(t, time.Second)
	held, err := Acquire(conn, cfg, "test")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, held.Release()) })

	assert.Equal(t, moveAway, held.GuardRemoval(`"$1/$2"`, moveAway, dirInUse))
	assert.Equal(t, moveAway, (*Lock)(nil).GuardRemoval(`"$1/$2"`, moveAway, dirInUse))
}

// GuardRemoval compares the host's info.json with what the run knows about
// itself. They have to agree after everything a run changes in it, or cleaning up
// would silently stop on shared hosts.
func TestGuardRemoval_KnowsARunThatChangedItsInfo(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	for _, name := range []string{"self", "other", "gone"} {
		require.NoError(t, os.Mkdir(filepath.Join(root, name), 0o755))
	}
	held := hold(t, cfg, slotsIn(filepath.Join(root, "self"), 2))
	hold(t, cfg, slotsIn(filepath.Join(root, "other"), 2))
	require.NoError(t, held.UpdateCommand(`echo 'a\tb' "$HOME" <x>`))
	require.NoError(t, held.SetJobPGID(4242))

	for name, want := range map[string]int{"gone": 0, "other": dirInUse} {
		cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", held.GuardRemoval(`"$1/$2"`, moveAway, dirInUse), "rr", root, name)
		output, _ := cmd.CombinedOutput()
		assert.Equal(t, want, cmd.ProcessState.ExitCode(), "%s: %s", name, output)
	}
	assert.NoDirExists(t, filepath.Join(root, "gone"))
	assert.DirExists(t, filepath.Join(root, "other"))
}
