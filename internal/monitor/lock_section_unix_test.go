//go:build !windows

package monitor

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/lock"
)

// forEveryShell runs test with each login shell that this machine has and that
// the monitor supports on hosts.
func forEveryShell(t *testing.T, test func(t *testing.T, shell string)) {
	for _, name := range []string{"sh", "dash", "bash", "zsh", "fish"} {
		shell, err := exec.LookPath(name)
		if err != nil {
			t.Logf("no %s here", name)
			continue
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test(t, shell)
		})
	}
}

// readLockWith runs the lock section of c's lock directory in shell as the login
// shell and, except for fish, as the host's sh, and returns what it printed.
func readLockWith(t *testing.T, c *Collector, shell string) string {
	t.Helper()
	bin := t.TempDir()
	if filepath.Base(shell) != "fish" {
		require.NoError(t, os.Symlink(shell, filepath.Join(bin, "sh")))
	}
	cmd := exec.Command(shell, "-c", buildLockSection(c.lockDir()))
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "the section can't fail the batched command: %s", out)
	return string(out)
}

// lockCollector returns a collector for a lock directory of its own, whose name
// has to be quoted.
func lockCollector(t *testing.T) *Collector {
	t.Helper()
	c := NewCollector(map[string]config.Host{"dev": {Local: true}})
	c.SetLockConfig(config.LockConfig{Dir: filepath.Join(t.TempDir(), "it's a $dir"), Stale: sharedLockStale})
	require.NoError(t, os.MkdirAll(c.lockDir(), 0o755))
	return c
}

func writeLockFile(t *testing.T, content string, path ...string) string {
	t.Helper()
	file := filepath.Join(path...)
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
	require.NoError(t, os.WriteFile(file, []byte(content), 0o644))
	return file
}

// shareHost writes the files of a shared host apart from its runs.
func shareHost(t *testing.T, lockDir, capacity string) {
	t.Helper()
	writeLockFile(t, placeholderJSON+"\n", lockDir, "info.json")
	writeLockFile(t, capacity+"\n", lockDir, "shared")
	require.NoError(t, os.MkdirAll(filepath.Join(lockDir, "runs"), 0o755))
}

// writeRun writes a run of a shared host and returns its directory.
func writeRun(t *testing.T, lockDir, key, info string, slots ...int) string {
	t.Helper()
	dir := filepath.Join(lockDir, "runs", key)
	writeLockFile(t, info+"\n", dir, "info.json")
	writeLockFile(t, "/home/mara/rr/"+key+"\n", dir, "dir")
	for _, slot := range slots {
		writeLockFile(t, "", dir, "slot."+strconv.Itoa(slot))
	}
	return dir
}

// recordJob starts a command and puts it on record in dir, as one that runs over
// SSH is. It ends with the test.
func recordJob(t *testing.T, dir string) {
	t.Helper()
	job := exec.Command("sleep", "300")
	job.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	require.NoError(t, job.Start())
	t.Cleanup(func() {
		_ = job.Process.Kill()
		_ = job.Wait()
	})
	writeLockFile(t, fmt.Sprintf("%d %d\n", job.Process.Pid, time.Now().Unix()), dir, "job.1")
}

// The real section, read from the files of a shared host.
func TestLockSection_SharedHost(t *testing.T) {
	forEveryShell(t, func(t *testing.T, shell string) {
		c := lockCollector(t)
		dir := c.lockDir()
		shareHost(t, dir, "8")
		stopping := func(info *lock.LockInfo) { info.Stopping = true }
		script := "set -e\necho \"it's\" $HOME\n---\necho 100% \\done"
		oldest, middle := lockStart(2*time.Hour), lockStart(time.Hour)

		writeRun(t, dir, "a", runInfo(t, script, middle, nil), 2, 0)
		recordJob(t, writeRun(t, dir, "b", runInfo(t, "make clean", oldest, stopping), 1))
		writeRun(t, dir, "c", "cut off ---", 3)
		writeRun(t, dir, "ended", runInfo(t, "ended", oldest, stopping), 4)
		writeLockFile(t, "", writeRun(t, dir, "retired", runInfo(t, "retired", oldest, nil), 5), "retired")
		stale := time.Now().Add(-2 * sharedLockStale)
		staleRun := writeRun(t, dir, "stale", runInfo(t, "stale", oldest, nil), 6)
		require.NoError(t, os.Chtimes(filepath.Join(staleRun, "info.json"), stale, stale))

		before := strings.Repeat(OutputSeparator+"\n", linuxLockSection)
		_, got := c.parseOutput("dev", PlatformLinux, before+readLockWith(t, c, shell))

		assert.Equal(t, &HostLockInfo{
			IsLocked: true, Holder: "mara@laptop (pid 12)", Started: oldest, Command: "make clean",
			Slots: 8, SlotsUsed: 4,
			Runs: []LockRun{
				{Holder: "mara@laptop (pid 12)", Started: oldest, Command: "make clean", Slots: []int{1}},
				{Holder: "mara@laptop (pid 12)", Started: middle, Command: script, Slots: []int{0, 2}},
				{Holder: "unknown", Slots: []int{3}},
			},
		}, got)
	})
}

// The group's info.json, which every sharing run touches, is never taken for a
// run: not on a host without runs, and not while the lock is being closed.
func TestLockSection_NobodyHasTheHost(t *testing.T) {
	for _, tt := range []struct {
		name  string
		files func(t *testing.T, lockDir string)
	}{
		{"no lock", func(t *testing.T, lockDir string) { require.NoError(t, os.Remove(lockDir)) }},
		{"shared, without a run", func(t *testing.T, lockDir string) { shareHost(t, lockDir, "4") }},
		{"shared, without runs", func(t *testing.T, lockDir string) { writeLockFile(t, "4\n", lockDir, "shared") }},
		{"the group's info.json alone", func(t *testing.T, lockDir string) { writeLockFile(t, placeholderJSON, lockDir, "info.json") }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			forEveryShell(t, func(t *testing.T, shell string) {
				c := lockCollector(t)
				tt.files(t, c.lockDir())
				assert.Nil(t, c.parseLockSection(readLockWith(t, c, shell)))
			})
		})
	}
}

// What the monitor reads every second stays small, whatever is in the lock.
func TestLockSection_OutputIsBounded(t *testing.T) {
	huge := runInfo(t, strings.Repeat("x", 4*maxLockInfoBytes), lockStart(time.Minute), nil)
	c := lockCollector(t)
	writeLockFile(t, huge, c.lockDir(), "info.json")
	assert.Less(t, len(readLockWith(t, c, "/bin/sh")), maxLockInfoBytes+200, "one run has the host")

	shareHost(t, c.lockDir(), "4")
	writeRun(t, c.lockDir(), "a", huge, 1)
	out := readLockWith(t, c, "/bin/sh")
	assert.Less(t, len(out), maxLockInfoBytes+200, "shared")
	got := c.parseLockSection(out)
	require.NotNil(t, got, "the run still has its slot")
	assert.Equal(t, []LockRun{{Holder: "unknown", Slots: []int{1}}}, got.Runs)

	for i := range maxSharedRuns + 1 {
		writeRun(t, c.lockDir(), fmt.Sprintf("b%d", i), "{}", i)
	}
	assert.Equal(t, maxSharedRuns, strings.Count(readLockWith(t, c, "/bin/sh"), "\n"+runPrefix))
}
