//go:build !windows

package lock

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/errors"
)

// commandsOf lists the released runs as "command [slots]".
func commandsOf(released []Holding) []string {
	var commands []string
	for _, h := range released {
		command := "unknown"
		if h.Info != nil {
			command = h.Info.Command
		}
		commands = append(commands, fmt.Sprintf("%s %v", command, h.SlotNumbers()))
	}
	return commands
}

func TestReleaseRuns_Everything(t *testing.T) {
	tests := []struct {
		name  string
		setup func(s sharing)
		want  []string
	}{
		{"no lock", func(sharing) {}, nil},
		{"a run with the whole host", func(s sharing) { s.wholeLock(nil) }, []string{"whole [0]"}},
		{"a stale one", func(s sharing) { s.goSilent(s.wholeLock(nil)) }, []string{"whole [0]"}},
		{"a lock that doesn't say whose it is", func(s sharing) { require.NoError(s.t, os.MkdirAll(s.inLock(), 0o755)) }, []string{"unknown [0]"}},
		{"a shared lock without runs", func(s sharing) { s.write(s.inLock("shared"), "4\n") }, []string{"unknown [0]"}},
		{"runs that share it, whatever state they're in", func(s sharing) {
			s.joinSince("/srv/rr/a", time.Minute)
			s.goSilent(s.joinSince("/srv/rr/b", time.Hour))
			s.write(filepath.Join(s.joinSince("/srv/rr/c", time.Second).dir, "retired"), "x\n")
			s.write(filepath.Join(s.join("/srv/rr/d", 4).dir, "info.json"), "{half")
		}, []string{"test in /srv/rr/b [1]", "test in /srv/rr/a [0]", "test in /srv/rr/c [2]", "unknown [3]"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inEachShell(t, func(t *testing.T, shell string) {
				s := newSharing(t, shell)
				tt.setup(s)
				released, err := ReleaseRuns(s.asker(repoDir).conn, s.cfg, nil)
				require.NoError(t, err)
				assert.Equal(t, tt.want, commandsOf(released))
				assert.Empty(t, lockEntries(t, s.cfg))
			})
		})
	}
}

func TestReleaseRuns_OneSlot(t *testing.T) {
	const a, b = "/srv/rr/a", "/srv/rr/b"
	both := func(s sharing) {
		s.write(filepath.Join(s.join(a, 4).dir, "slot.3"), "")
		s.join(b, 4)
	}
	tests := []struct {
		name  string
		setup func(s sharing)
		slot  int
		want  []string
		inUse []int // of the error, when no run has the slot
		left  map[string][]int
	}{
		{"no lock", func(sharing) {}, 0, nil, nil, map[string][]int{}},
		{"one of a run's slots", both, 3, []string{"test in /srv/rr/a [0 3]"}, nil, map[string][]int{b: {1}}},
		{"another run's", both, 1, []string{"test in /srv/rr/b [1]"}, nil, map[string][]int{a: {0, 3}}},
		{"a free one", both, 2, nil, []int{0, 1, 3}, map[string][]int{a: {0, 3}, b: {1}}},
		{"the only run's", func(s sharing) { s.join(a, 4) }, 0, []string{"test in /srv/rr/a [0]"}, nil, map[string][]int{}},
		{"a run's that is being taken over", func(s sharing) {
			both(s)
			s.write(s.inLock("runs", dirKey(b), "retired"), "x\n")
		}, 1, []string{"test in /srv/rr/b [1]"}, nil, map[string][]int{a: {0, 3}}},
		{"a run's that can't be read", func(s sharing) {
			both(s)
			require.NoError(s.t, os.Remove(s.inLock("runs", dirKey(b), "info.json")))
		}, 1, []string{"unknown [1]"}, nil, map[string][]int{a: {0, 3}}},
		{"a shared lock without runs", func(s sharing) { s.write(s.inLock("shared"), "4\n") }, 0, nil, []int{}, map[string][]int{}},
		{"slot 0 of a run with the whole host", func(s sharing) { s.wholeLock(nil) }, 0, []string{"whole [0]"}, nil, map[string][]int{}},
		{"slot 1 of a run with the whole host", func(s sharing) { s.wholeLock(nil) }, 1, nil, []int{0}, map[string][]int{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inEachShell(t, func(t *testing.T, shell string) {
				s := newSharing(t, shell)
				tt.setup(s)
				before := lockEntries(t, s.cfg)

				released, err := ReleaseRuns(s.asker(repoDir).conn, s.cfg, &tt.slot)
				if tt.inUse == nil {
					require.NoError(t, err)
				} else {
					assert.Equal(t, &SlotNotHeldError{Slot: tt.slot, InUse: tt.inUse}, err)
				}
				assert.Equal(t, tt.want, commandsOf(released))
				assert.Equal(t, tt.left, s.occupied())
				if len(released) > 0 && len(tt.left) == 0 {
					before = nil
				}
				assert.ElementsMatch(t, before, lockEntries(t, s.cfg))
			})
		})
	}
}

// A run writes its current command into its info.json. That mustn't save it.
func TestReleaseRuns_RunChangesMeanwhile(t *testing.T) {
	s := newSharing(t, "/bin/sh")
	run := s.join(otherDir, 4)
	conn, client := scriptedConn(repoDir)
	commands, changes := 0, 1
	client.before = func(string) {
		commands++
		if commands%2 == 0 && changes > 0 { // after each look
			changes--
			run = s.say(run, func(info *LockInfo) { info.Command = fmt.Sprintf("command %d", commands) })
		}
	}
	slot := 0
	released, err := ReleaseRuns(conn, s.cfg, &slot)
	require.NoError(t, err)
	assert.Equal(t, []string{"command 2 [0]"}, commandsOf(released))

	run = s.join(otherDir, 4)
	changes = 100
	_, err = ReleaseRuns(conn, s.cfg, &slot)
	assert.True(t, errors.IsCode(err, errors.ErrLockFailed), "got %v", err)
	assert.Len(t, s.occupied(), 1)
}

// The run gives the slot back after the look, and another one takes it. That one is
// released then, and the first keeps what it has left.
func TestReleaseRuns_SlotChangesHandsMeanwhile(t *testing.T) {
	s := newSharing(t, "/bin/sh")
	first, second := s.join(otherDir, 4), s.join("/srv/rr/b", 4)
	s.write(filepath.Join(first.dir, "slot.2"), "")
	conn, client := scriptedConn(repoDir)
	looks := 0
	client.after = func(cmd string) {
		if looks++; looks == 1 {
			assert.NoError(t, os.Rename(filepath.Join(first.dir, "slot.2"), filepath.Join(second.dir, "slot.2")))
		}
	}
	slot := 2
	released, err := ReleaseRuns(conn, s.cfg, &slot)
	require.NoError(t, err)
	assert.Equal(t, []string{"test in /srv/rr/b [1 2]"}, commandsOf(released))
	assert.Equal(t, map[string][]int{otherDir: {0}}, s.occupied())
}

// Runs that share the host came after the one that had all of it.
func TestReleaseRuns_OneSlotOfAHostThatIsSharedByNow(t *testing.T) {
	s := newSharing(t, "/bin/sh")
	s.wholeLock(nil)
	conn, client := scriptedConn(repoDir)
	commands := 0
	client.before = func(string) {
		if commands++; commands == 2 {
			require.NoError(t, os.RemoveAll(s.inLock()))
			s.join(otherDir, 4)
			s.join(thirdDir, 4)
		}
	}
	slot := 0
	released, err := ReleaseRuns(conn, s.cfg, &slot)
	require.NoError(t, err)
	assert.Equal(t, []string{"test in /srv/rr/other [0]"}, commandsOf(released))
	assert.Equal(t, map[string][]int{thirdDir: {1}}, s.occupied())
}

// A run is about to enter the shared lock when someone unlocks the host.
func TestReleaseRuns_WhileARunJoins(t *testing.T) {
	signals := t.TempDir()
	entering, goOn := filepath.Join(signals, "entering"), filepath.Join(signals, "go on")
	fakeCommand(t, "mv", fmt.Sprintf(`for target; do :; done
case "$target" in (*/rr.lock/runs/*)
	touch %q; tries=0
	while [ ! -e %q ] && [ "$tries" -lt 1000 ]; do sleep 0.01; tries=$((tries + 1)); done;;
esac
exec "$REAL" "$@"`, entering, goOn))

	type attempt struct {
		result joinResult
		err    error
	}
	// startJoin returns once the run is about to enter.
	startJoin := func(t *testing.T, s sharing) <-chan attempt {
		t.Helper()
		require.NoError(t, os.RemoveAll(entering))
		require.NoError(t, os.RemoveAll(goOn))
		done := make(chan attempt, 1)
		go func() {
			_, result, err := s.try(repoDir, 4)
			done <- attempt{result, err}
		}()
		require.Eventually(t, func() bool { _, err := os.Stat(entering); return err == nil }, 10*time.Second, 5*time.Millisecond)
		return done
	}

	t.Run("everything", func(t *testing.T) {
		s := newSharing(t, "/bin/sh")
		s.join(otherDir, 4)
		joining := startJoin(t, s)
		released, err := ReleaseRuns(connIn(thirdDir), s.cfg, nil)
		require.NoError(t, err)
		assert.Len(t, released, 1)
		require.NoError(t, os.WriteFile(goOn, nil, 0o644))
		assert.Equal(t, attempt{joinBusy, nil}, <-joining, "it has to start over")
		assert.Empty(t, lockEntries(t, s.cfg))
	})
	t.Run("one slot", func(t *testing.T) {
		s := newSharing(t, "/bin/sh")
		s.join(otherDir, 4)
		joining := startJoin(t, s)
		released := make(chan []Holding, 1)
		go func() {
			slot := 0
			runs, err := ReleaseRuns(connIn(thirdDir), s.cfg, &slot)
			assert.NoError(t, err)
			released <- runs
		}()
		require.NoError(t, os.WriteFile(goOn, nil, 0o644))
		assert.Equal(t, attempt{joined, nil}, <-joining)
		assert.Equal(t, []string{"test in /srv/rr/other [0]"}, commandsOf(<-released))
		assert.Equal(t, map[string][]int{repoDir: {1}}, s.occupied())
	})
}

// A lock that the host can't delete stays, and the error has the host's reason.
func TestReleaseRuns_CannotDelete(t *testing.T) {
	fakeCommand(t, "rm", `case "$*" in (*rr.scratch.*) echo "rm: not allowed" >&2; exit 1;; esac; exec "$REAL" "$@"`)
	s := newSharing(t, "/bin/sh")
	s.wholeLock(nil)
	_, err := ReleaseRuns(connIn(repoDir), s.cfg, nil)
	assert.True(t, errors.IsCode(err, errors.ErrLockFailed), "got %v", err)
	assert.ErrorContains(t, err, "rm: not allowed")
	assert.Equal(t, []string{"rr.lock"}, lockEntries(t, s.cfg))
	assert.Equal(t, "whole", holderCommand(connIn(repoDir), s.cfg))
}

func TestReleaseRuns_ConnectionLost(t *testing.T) {
	s := newSharing(t, "/bin/sh")
	conn, client := scriptedConn(repoDir)
	client.lost = true
	slot := 0
	for _, which := range []*int{nil, &slot} {
		_, err := ReleaseRuns(conn, s.cfg, which)
		assert.True(t, errors.IsCode(err, errors.ErrSSH), "got %v", err)
	}
}
