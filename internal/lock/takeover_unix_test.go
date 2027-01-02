//go:build !windows

package lock

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/lock/script"
	sshtesting "github.com/rileyhilliard/rr/pkg/sshutil/testing"
)

const staleAge = time.Minute

// withJob puts a command that runs on record for the run.
func (s sharing) withJob(run member) (pid int) {
	s.t.Helper()
	pid = startJobGroup(s.t)
	s.write(filepath.Join(run.dir, "job.1"), fmt.Sprintf("%d %d\n", pid, time.Now().Unix()))
	return pid
}

func (s sharing) goStale(run member) {
	age(s.t, filepath.Join(run.dir, "info.json"), 2*staleAge)
}

func (s sharing) takeOver(run member, staleAfter time.Duration, jobs script.Jobs) (removed, stopped bool) {
	s.t.Helper()
	removed, stopped, err := s.asker(repoDir).takeOverShared(s.cfg, run.dir, run.holder, staleAfter, jobs)
	require.NoError(s.t, err)
	return removed, stopped
}

func TestTakeOverShared_StopsTheCommandOfAStaleRun(t *testing.T) {
	inEachShell(t, func(t *testing.T, shell string) {
		s := newSharing(t, shell)
		gone := s.join(repoDir, 2)
		command := s.withJob(gone)
		s.join(otherDir, 2)

		removed, stopped := s.takeOver(gone, staleAge, script.StopJobs)
		assert.False(t, removed || stopped, "it was alive a moment ago")
		assert.NoFileExists(t, filepath.Join(gone.dir, "retired"))
		assert.True(t, processAlive(command))

		s.goStale(gone)
		removed, stopped = s.takeOver(gone, staleAge, script.StopJobs)
		assert.True(t, removed)
		assert.True(t, stopped)
		assert.Eventually(t, func() bool { return !processAlive(command) }, 5*time.Second, 5*time.Millisecond)
		assert.Equal(t, map[string][]int{otherDir: {1}}, s.occupied())
		assert.Equal(t, []string{"rr.lock"}, lockEntries(t, s.cfg))
	})
}

// A command that can't be stopped, another user's for example, still uses the
// directory and what its slot stands for. The run has lost the host all the same.
func TestTakeOverShared_KeepsThePlaceOfACommandItCannotStop(t *testing.T) {
	pid := deadPid(t)
	running := filepath.Join(t.TempDir(), "running")
	require.NoError(t, os.WriteFile(running, nil, 0o644))
	fakeCommand(t, "ps", fmt.Sprintf(`case "$*" in (*-A*) [ ! -e %q ] || echo "1 %[2]d %[2]d 00:01 S";; (*) exec "$REAL" "$@";; esac`, running, pid))
	s := newSharing(t, "/bin/sh")
	gone := s.join(repoDir, 2)
	s.write(filepath.Join(gone.dir, "job.1"), fmt.Sprintf("%d %d\n", pid, time.Now().Unix()))
	s.join(otherDir, 2)
	s.goStale(gone)

	removed, stopped := s.takeOver(gone, staleAge, script.StopJobs)
	assert.False(t, removed || stopped)
	assert.Equal(t, map[string][]int{repoDir: {0}, otherDir: {1}}, s.occupied())
	_, result, err := s.try(thirdDir, 2)
	require.NoError(t, err)
	assert.Equal(t, joinFull, result)
	_, result, err = s.try(repoDir, 2)
	require.NoError(t, err)
	assert.Equal(t, joinSameDir, result)

	left, err := s.asker(repoDir).leaveShared(s.cfg, gone.dir, gone.holder)
	require.NoError(t, err)
	assert.False(t, left, "it came back, but the host isn't its own any more")

	// The next run tries again, whatever the run's last sign of life says now.
	now := time.Now()
	require.NoError(t, os.Chtimes(filepath.Join(gone.dir, "info.json"), now, now))
	require.NoError(t, os.Remove(running))
	removed, _ = s.takeOver(gone, staleAge, script.StopJobs)
	assert.True(t, removed)
	assert.Equal(t, map[string][]int{otherDir: {1}}, s.occupied())
}

// A run that ended keeps its place while its command finishes, and isn't marked.
func TestTakeOverShared_EndedRunWaitsForItsCommand(t *testing.T) {
	inEachShell(t, func(t *testing.T, shell string) {
		s := newSharing(t, shell)
		ended := s.join(repoDir, 2)
		command := s.withJob(ended)

		removed, _ := s.takeOver(ended, 0, script.CheckJobs)
		assert.False(t, removed)
		assert.NoFileExists(t, filepath.Join(ended.dir, "retired"))
		assert.NoFileExists(t, filepath.Join(ended.dir, "removing.1"))
		assert.True(t, processAlive(command))

		require.NoError(t, syscall.Kill(-command, syscall.SIGKILL))
		require.Eventually(t, func() bool { return !processAlive(command) }, 5*time.Second, 5*time.Millisecond)
		removed, stopped := s.takeOver(ended, 0, script.CheckJobs)
		assert.True(t, removed)
		assert.False(t, stopped)
		assert.Empty(t, lockEntries(t, s.cfg), "it was the last one")
	})
}

// A takeover that was cut short after its first step goes on from there. The run
// may have shown up again since.
func TestTakeOverShared_FinishesAnInterruptedOne(t *testing.T) {
	for name, mark := range map[string]string{"marked": "someone\n", "mark without content": ""} {
		t.Run(name, func(t *testing.T) {
			inEachShell(t, func(t *testing.T, shell string) {
				s := newSharing(t, shell)
				gone := s.join(repoDir, 2)
				command := s.withJob(gone)
				s.write(filepath.Join(gone.dir, "retired"), mark)
				s.write(filepath.Join(gone.dir, "removing.1"), "")
				age(t, filepath.Join(gone.dir, "removing.1"), 2*removalGuardTTL)
				s.write(filepath.Join(gone.dir, "info.json"), `{"command":"changed"}`)

				removed, stopped := s.takeOver(gone, staleAge, script.StopJobs)
				assert.True(t, removed)
				assert.True(t, stopped)
				assert.Eventually(t, func() bool { return !processAlive(command) }, 5*time.Second, 5*time.Millisecond)
				assert.Empty(t, lockEntries(t, s.cfg))
			})
		})
	}
}

// A run without an info.json can't say anything about itself. It goes stale by
// its own age.
func TestTakeOverShared_RunWithoutInfo(t *testing.T) {
	inEachShell(t, func(t *testing.T, shell string) {
		s := newSharing(t, shell)
		broken := s.join(repoDir, 2)
		broken.holder = nil
		removed, _ := s.takeOver(broken, staleAge, script.StopJobs)
		assert.False(t, removed, "its info.json can be read")

		require.NoError(t, os.Remove(filepath.Join(broken.dir, "info.json")))
		removed, _ = s.takeOver(broken, staleAge, script.StopJobs)
		assert.False(t, removed, "it was just made")
		age(t, broken.dir, 2*staleAge)
		removed, _ = s.takeOver(broken, staleAge, script.StopJobs)
		assert.True(t, removed)
		assert.Empty(t, lockEntries(t, s.cfg))
	})
}

// Between a takeover's steps another one can finish it, and a new run of the
// directory can join and go stale itself. That run's commands aren't stopped yet.
func TestTakeOverShared_LeavesTheNextRunAlone(t *testing.T) {
	tests := []struct {
		name      string
		emptyMark bool // an earlier takeover of the first run left a mark without content
		retired   bool // the next run is being taken over too
	}{
		{"next run is being taken over", false, true},
		{"next run is alive", false, false},
		{"next run is alive, and the first one's mark was empty", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newSharing(t, "/bin/sh")
			gone := s.join(repoDir, 2)
			s.goStale(gone)
			if tt.emptyMark {
				s.write(filepath.Join(gone.dir, "retired"), "")
			}

			a := s.asker(repoDir)
			commands := 0
			a.conn.Client.(*queueScriptClient).before = func(cmd string) {
				if commands++; commands != 3 {
					return
				}
				assert.Equal(t, "remove_run", sshtesting.LockCommand(cmd))
				s.takeOver(gone, staleAge, script.StopJobs)
				next := s.join(repoDir, 2)
				if tt.retired {
					s.write(filepath.Join(next.dir, "retired"), "someone else\n")
				}
			}
			removed, _, err := a.takeOverShared(s.cfg, gone.dir, gone.holder, staleAge, script.StopJobs)
			require.NoError(t, err)
			assert.False(t, removed)
			assert.Equal(t, map[string][]int{repoDir: {0}}, s.occupied())
		})
	}
}

// Two that deal with a run's commands at once could each undo what the other
// did, so one waits.
func TestTakeOverShared_OneAtATime(t *testing.T) {
	s := newSharing(t, "/bin/sh")
	gone := s.join(repoDir, 2)
	s.goStale(gone)
	guard := filepath.Join(gone.dir, "removing.1")
	s.write(guard, "")
	time.AfterFunc(500*time.Millisecond, func() { _ = os.Remove(guard) })
	started := time.Now()
	removed, _ := s.takeOver(gone, staleAge, script.StopJobs)
	assert.True(t, removed)
	assert.GreaterOrEqual(t, time.Since(started), 500*time.Millisecond)
}

func TestTakeOverShared_RunIsGone(t *testing.T) {
	s := newSharing(t, "/bin/sh")
	gone := s.join(repoDir, 2)
	require.NoError(t, os.RemoveAll(s.inLock()))
	for _, jobs := range []script.Jobs{script.IgnoreJobs, script.CheckJobs, script.StopJobs} {
		removed, stopped := s.takeOver(gone, 0, jobs)
		assert.False(t, removed || stopped)
	}
	assert.Empty(t, lockEntries(t, s.cfg))
}

func TestTakeOverShared_HostThatCannotWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the read-only dir")
	}
	s := newSharing(t, "/bin/sh")
	gone := s.join(repoDir, 2)
	require.NoError(t, os.Chmod(gone.dir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(gone.dir, 0o755) })
	removed, _, err := s.asker(repoDir).takeOverShared(s.cfg, gone.dir, gone.holder, 0, script.StopJobs)
	assert.False(t, removed)
	require.True(t, errors.IsCode(err, errors.ErrLockFailed), "got %v", err)
	assert.Contains(t, err.Error(), "Couldn't take over the run in "+gone.dir+" on dev")
}
