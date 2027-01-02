//go:build !windows

package lock

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/lock/script"
)

// sharing is a host that runs its commands in one shell.
type sharing struct {
	t     *testing.T
	cfg   config.LockConfig
	shell string
}

func newSharing(t *testing.T, shell string) sharing {
	t.Helper()
	return sharing{t: t, cfg: mutexHost(t), shell: shell}
}

// asker asks the host for a run that works in dir.
func (s sharing) asker(dir string) *asker {
	conn, client := scriptedConn(dir)
	client.shell = s.shell
	return background(conn)
}

// startingWith has a's commands start with setup.
func startingWith(setup string, a *asker) *asker {
	a.conn.Client = prefixingClient{a.conn.Client.(*queueScriptClient), setup}
	return a
}

// prefixingClient puts setup in front of every command.
type prefixingClient struct {
	*queueScriptClient
	setup string
}

func (c prefixingClient) Exec(cmd string) (stdout, stderr []byte, exitCode int, err error) {
	return c.queueScriptClient.Exec(c.setup + cmd)
}

// member is a run that has joined.
type member struct {
	*share
	holder []byte // its info.json
}

func (s sharing) try(dir string, slots int) (*share, joinResult, error) {
	info, err := NewLockInfo("test in " + dir)
	if err != nil {
		return nil, 0, err
	}
	info.Dir = dir
	return s.asker(dir).joinShared(s.cfg, info, dir, slots, false, "")
}

// join joins for a run in dir, which has to work.
func (s sharing) join(dir string, slots int) member {
	s.t.Helper()
	got, result, err := s.try(dir, slots)
	require.NoError(s.t, err)
	require.Equal(s.t, joined, result)
	return member{got, s.read(filepath.Join(got.dir, "info.json"))}
}

func (s sharing) read(file string) []byte {
	s.t.Helper()
	content, err := os.ReadFile(file)
	require.NoError(s.t, err)
	return content
}

func (s sharing) write(file, content string) {
	s.t.Helper()
	require.NoError(s.t, os.MkdirAll(filepath.Dir(file), 0o755))
	require.NoError(s.t, os.WriteFile(file, []byte(content), 0o644))
}

// inLock is a path in the lock directory.
func (s sharing) inLock(parts ...string) string {
	return filepath.Join(append([]string{LockDir(s.cfg)}, parts...)...)
}

// state is what the host says now.
func (s sharing) state() *hostState {
	s.t.Helper()
	state, err := s.asker(repoDir).readHostState(s.cfg, repoDir, nil, true)
	require.NoError(s.t, err)
	return state
}

// occupied maps the directory of every run on the host to its slots.
func (s sharing) occupied() map[string][]int {
	s.t.Helper()
	runs := map[string][]int{}
	for _, run := range s.state().runs {
		runs[run.dir] = run.slots
	}
	return runs
}

// age makes a file or directory look untouched for that long.
func age(t *testing.T, path string, by time.Duration) {
	t.Helper()
	then := time.Now().Add(-by)
	require.NoError(t, os.Chtimes(path, then, then))
}

// Whether a run in /srv/rr/repo gets a slot of a host with 2, by what it finds.
func TestJoinShared_WhoGetsIn(t *testing.T) {
	full := map[string][]int{"/srv/rr/a": {0}, "/srv/rr/b": {1}}
	tests := []struct {
		name   string
		setup  func(s sharing)
		result joinResult
		runs   map[string][]int // afterwards
	}{
		{"free host", func(sharing) {}, joined, map[string][]int{repoDir: {0}}},
		{"a free slot", func(s sharing) { s.join(otherDir, 2) }, joined, map[string][]int{otherDir: {0}, repoDir: {1}}},
		{"its directory is in use in another case", func(s sharing) { s.join("/srv/rr/Repo", 2) }, joinSameDir, map[string][]int{"/srv/rr/Repo": {0}}},
		{"one inside its directory is, in another case", func(s sharing) { s.join("/srv/rr/Repo/Sub", 2) }, joinSameDir, map[string][]int{"/srv/rr/Repo/Sub": {0}}},
		{"no free slot", func(s sharing) { s.join("/srv/rr/a", 2); s.join("/srv/rr/b", 2) }, joinFull, full},
		{"a slot given back in the middle", func(s sharing) {
			first := s.join("/srv/rr/a", 2)
			s.join("/srv/rr/b", 2)
			_, err := s.asker(repoDir).leaveShared(s.cfg, first.dir, first.holder)
			require.NoError(s.t, err)
		}, joined, map[string][]int{"/srv/rr/b": {1}, repoDir: {0}}},
		{"shared at another value", func(s sharing) { s.join(otherDir, 3) }, joinHeld, map[string][]int{otherDir: {0}}},
		{"same directory", func(s sharing) { s.join(repoDir, 2) }, joinSameDir, map[string][]int{repoDir: {0}}},
		{"directory around it", func(s sharing) { s.join("/srv/rr", 2) }, joinSameDir, map[string][]int{"/srv/rr": {0}}},
		{"directory inside it", func(s sharing) { s.join(repoDir+"/a/b", 2) }, joinSameDir, map[string][]int{repoDir + "/a/b": {0}}},
		{"the root directory", func(s sharing) { s.join("/", 2) }, joinSameDir, map[string][]int{"/": {0}}},
		{"longer name", func(s sharing) { s.join(repoDir+"-fix", 2) }, joined, map[string][]int{repoDir + "-fix": {0}, repoDir: {1}}},
		{"shorter name", func(s sharing) { s.join("/srv/rr/re", 2) }, joined, map[string][]int{"/srv/rr/re": {0}, repoDir: {1}}},
		{"run being taken over in its directory", func(s sharing) {
			s.write(filepath.Join(s.join(repoDir, 2).dir, "retired"), "x\n")
		}, joinSameDir, map[string][]int{repoDir: {0}}},
		{"run being taken over in the last slot", func(s sharing) {
			s.join("/srv/rr/a", 2)
			s.write(filepath.Join(s.join("/srv/rr/b", 2).dir, "retired"), "x\n")
		}, joinFull, full},
		{"run whose directory can't be read", func(s sharing) {
			run := s.join(otherDir, 2)
			require.NoError(s.t, os.Remove(filepath.Join(run.dir, "dir")))
			require.NoError(s.t, os.Remove(filepath.Join(run.dir, "folded")))
		}, joinSameDir, map[string][]int{"": {0}}},
		{"run whose info can't be read", func(s sharing) {
			require.NoError(s.t, os.Remove(filepath.Join(s.join(otherDir, 2).dir, "info.json")))
		}, joined, map[string][]int{otherDir: {0}, repoDir: {1}}},
		{"run of its directory coming back", func(s sharing) {
			writeTicket(s.t, s.cfg, "1000000000-1-aaaaaaaa-r"+dirHash(repoDir), "")
		}, joinSameDir, map[string][]int{}},
		{"run of another directory coming back", func(s sharing) {
			writeTicket(s.t, s.cfg, "1000000000-1-aaaaaaaa-r"+dirHash(otherDir), "")
		}, joined, map[string][]int{repoDir: {0}}},
		{"run of its directory that stopped coming back", func(s sharing) {
			ticket := "1000000000-1-aaaaaaaa-r" + dirHash(repoDir)
			writeTicket(s.t, s.cfg, ticket, "")
			age(s.t, filepath.Join(on(s.cfg).QueueDir(), ticket), time.Minute)
		}, joined, map[string][]int{repoDir: {0}}},
		{"run in place in its directory", func(s sharing) { s.join(repoDir+"/.", 2) }, joinSameDir, map[string][]int{repoDir + "/.": {0}}},
		{"run in place inside its directory", func(s sharing) { s.join(repoDir+"/sub/.", 2) }, joinSameDir, map[string][]int{repoDir + "/sub/.": {0}}},
		{"run in place around its directory", func(s sharing) { s.join("/srv/rr/.", 2) }, joined, map[string][]int{"/srv/rr/.": {0}, repoDir: {1}}},
		{"run in place in the root directory", func(s sharing) { s.join("/.", 2) }, joined, map[string][]int{"/.": {0}, repoDir: {1}}},
		{"older rr removing the lock", func(s sharing) {
			s.join(otherDir, 2)
			s.write(s.inLock("removing.1"), "")
		}, joinBusy, map[string][]int{otherDir: {0}}},
		{"older rr that died removing the lock", func(s sharing) {
			s.join(otherDir, 2)
			s.write(s.inLock("removing.1"), "")
			age(s.t, s.inLock("removing.1"), 2*removalGuardTTL)
		}, joined, map[string][]int{otherDir: {0}, repoDir: {1}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inEachShell(t, func(t *testing.T, shell string) {
				s := newSharing(t, shell)
				tt.setup(s)
				before := lockEntries(t, s.cfg)

				_, result, err := s.try(repoDir, 2)
				require.NoError(t, err)
				assert.Equal(t, tt.result, result)
				assert.Equal(t, tt.runs, s.occupied())
				if result == joined {
					before = []string{"rr.lock"}
				}
				assert.ElementsMatch(t, before, lockEntries(t, s.cfg), "nothing else is left behind")
			})
		})
	}
}

// The case of its own directory doesn't matter either.
func TestJoinShared_IgnoresTheCaseOfItsDirectory(t *testing.T) {
	inEachShell(t, func(t *testing.T, shell string) {
		s := newSharing(t, shell)
		s.join(repoDir, 2)

		_, result, err := s.try("/srv/rr/Repo/Sub", 2)

		require.NoError(t, err)
		assert.Equal(t, joinSameDir, result)
	})
}

// One run has the whole host, or an older rr is between its mkdir and its claim.
func TestJoinShared_LeavesAWholeLockAlone(t *testing.T) {
	inEachShell(t, func(t *testing.T, shell string) {
		for _, info := range []string{`{"user":"sam"}`, ""} {
			s := newSharing(t, shell)
			require.NoError(t, os.MkdirAll(s.inLock(), 0o755))
			if info != "" {
				s.write(s.inLock("info.json"), info)
			}
			_, result, err := s.try(repoDir, 2)
			require.NoError(t, err)
			assert.Equal(t, joinHeld, result)
			left, err := os.ReadDir(s.inLock())
			require.NoError(t, err)
			if info == "" {
				assert.Empty(t, left)
			} else {
				require.Len(t, left, 1)
				assert.Equal(t, info, string(s.read(s.inLock("info.json"))))
			}
		}
	})
}

// A run that gave the host up with Yield gets past its own ticket.
func TestJoinShared_ResumingRunComesBack(t *testing.T) {
	s := newSharing(t, "/bin/sh")
	writeTicket(t, s.cfg, "1000000000-1-aaaaaaaa-r"+dirHash(repoDir), "")
	_, result, err := s.asker(repoDir).joinShared(s.cfg, &LockInfo{Dir: repoDir}, repoDir, 2, true, "")
	require.NoError(t, err)
	assert.Equal(t, joined, result)
}

// Whatever a removal that was cut short left of a shared lock, the next run gets
// in, and the lock is whole again.
func TestJoinShared_RepairsAHalfRemovedLock(t *testing.T) {
	remove := func(names ...string) func(s sharing) {
		return func(s sharing) {
			for _, name := range names {
				require.NoError(s.t, os.RemoveAll(s.inLock(name)))
			}
		}
	}
	noRuns := func(s sharing) { require.NoError(s.t, os.RemoveAll(s.inLock("runs", dirKey(otherDir)))) }
	onlyUs, both := map[string][]int{repoDir: {0}}, map[string][]int{otherDir: {0}, repoDir: {1}}
	tests := []struct {
		name string
		harm func(s sharing)
		runs map[string][]int
	}{
		{"only shared is left", remove("info.json", "runs"), onlyUs},
		{"runs is missing", remove("runs"), onlyUs},
		{"runs is empty", noRuns, onlyUs},
		{"runs is empty and the capacity unreadable", func(s sharing) { noRuns(s); s.write(s.inLock("shared"), "") }, onlyUs},
		{"runs is empty at another capacity", func(s sharing) { noRuns(s); s.write(s.inLock("shared"), "7\n") }, onlyUs},
		{"info.json is missing", remove("info.json"), both},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inEachShell(t, func(t *testing.T, shell string) {
				s := newSharing(t, shell)
				s.join(otherDir, 2)
				tt.harm(s)
				s.join(repoDir, 2)
				assert.Equal(t, tt.runs, s.occupied())
				assert.Equal(t, "2\n", string(s.read(s.inLock("shared"))))
				assert.Contains(t, string(s.read(s.inLock("info.json"))), groupCommand)
				assert.Equal(t, []string{"rr.lock"}, lockEntries(t, s.cfg))
			})
		})
	}
}

// What's on the host is read by other versions, so it's spelled out here.
func TestJoinShared_WhatItWrites(t *testing.T) {
	inEachShell(t, func(t *testing.T, shell string) {
		s := newSharing(t, shell)
		dir := "/srv/my app/it's \"$HOME\" `x` \\n"
		info := &LockInfo{User: "sam", Hostname: "box", MachineToken: "abc", PID: 42, Command: `echo 'a\tb'`, Dir: "~/app"}
		got, result, err := s.asker(dir).joinShared(s.cfg, info, dir, 4, false, "echo secret > key.1")
		require.NoError(t, err)
		require.Equal(t, joined, result)

		assert.Equal(t, &share{dir: s.inLock("runs", dirKey(dir)), slots: []int{0}}, got)
		assert.Equal(t, dir+"\n", string(s.read(filepath.Join(got.dir, "dir"))))
		assert.Equal(t, "secret\n", string(s.read(filepath.Join(got.dir, "key.1"))))
		assert.Empty(t, s.read(filepath.Join(got.dir, "slot.0")))
		own, err := ParseLockInfo(s.read(filepath.Join(got.dir, "info.json")))
		require.NoError(t, err)
		assert.WithinDuration(t, time.Now(), own.Started, time.Minute)
		assert.Equal(t, `echo 'a\tb'`, own.Command)

		assert.Equal(t, "4\n", string(s.read(s.inLock("shared"))))
		started, err := own.Started.MarshalText()
		require.NoError(t, err)
		assert.JSONEq(t, fmt.Sprintf(`{"user":"sam","hostname":"box","started":%q,"pid":0,
			"command":"shared by several rr runs","machine_token":"abc","shared":4}`, started), string(s.read(s.inLock("info.json"))))
	})
}

// An rr that only knows whole locks waits while someone touches the lock's
// info.json, which joining does, and takes the host when nobody does.
func TestJoinShared_OlderVersionsWait(t *testing.T) {
	s := newSharing(t, "/bin/sh")
	s.join(otherDir, 2)
	info, err := ParseLockInfo(s.read(s.inLock("info.json")))
	require.NoError(t, err)
	require.True(t, info.SameMachine())
	assert.False(t, info.IsDeadLocalHolder())
	assert.False(t, info.Ended())
	assert.False(t, info.HasLiveLocalJob())

	makeStale(t, s.cfg)
	s.join(repoDir, 2)
	require.False(t, olderTries(t, s.cfg))
	assert.Len(t, s.occupied(), 2)

	makeStale(t, s.cfg)
	require.True(t, olderTries(t, s.cfg))
	assert.Equal(t, "older", holderCommand(connIn(thirdDir), s.cfg))
}

// What happened to the lock while a run that wants to share it was on its way.
func TestJoinShared_LosesTheHostToAnOlderVersion(t *testing.T) {
	// The stand-in for mv makes the older rr's lock right before the rename.
	fakeCommand(t, "mv", `for target; do :; done
if [ "$target" = "$LOCK" ]; then mkdir "$LOCK"; [ -z "$CLAIM" ] || echo "$CLAIM" > "$LOCK/info.json"; fi
exec "$REAL" "$@"`)
	for _, claim := range []string{"older rr", ""} {
		t.Run("claimed="+claim, func(t *testing.T) {
			inEachShell(t, func(t *testing.T, shell string) {
				s := newSharing(t, shell)
				a := startingWith(fmt.Sprintf("export LOCK=%q CLAIM=%q\n", s.inLock(), claim), s.asker(repoDir))
				_, result, err := a.joinShared(s.cfg, &LockInfo{Dir: repoDir}, repoDir, 2, false, "")
				require.NoError(t, err)
				assert.Equal(t, joinHeld, result)
				left, err := os.ReadDir(s.inLock())
				require.NoError(t, err)
				if claim == "" {
					assert.Empty(t, left)
				} else {
					assert.Equal(t, claim+"\n", string(s.read(s.inLock("info.json"))))
					assert.Len(t, left, 1)
				}
				assert.Equal(t, []string{"rr.lock"}, lockEntries(t, s.cfg))
			})
		})
	}
}

// Two runs that start at the same moment both get in, with a slot each.
func TestJoinShared_AtTheSameMoment(t *testing.T) {
	inEachShell(t, func(t *testing.T, shell string) {
		for range 5 {
			s := newSharing(t, shell)
			var wg sync.WaitGroup
			for _, dir := range []string{repoDir, otherDir} {
				wg.Go(func() {
					_, result, err := s.try(dir, 2)
					assert.NoError(t, err)
					assert.Equal(t, joined, result)
				})
			}
			wg.Wait()
			runs := s.occupied()
			assert.ElementsMatch(t, [][]int{{0}, {1}}, [][]int{runs[repoDir], runs[otherDir]})
		}
	})
}

// A run that joins while the last one leaves finds the host shared or free, and
// gets in either way.
func TestJoinShared_WhileTheLastRunLeaves(t *testing.T) {
	inEachShell(t, func(t *testing.T, shell string) {
		for range 5 {
			s := newSharing(t, shell)
			last := s.join(otherDir, 2)
			var wg sync.WaitGroup
			wg.Go(func() {
				left, err := s.asker(otherDir).leaveShared(s.cfg, last.dir, last.holder)
				assert.NoError(t, err)
				assert.True(t, left)
			})
			wg.Go(func() {
				_, result, err := s.try(repoDir, 2)
				assert.NoError(t, err)
				assert.Equal(t, joined, result)
			})
			wg.Wait()
			assert.Contains(t, s.occupied(), repoDir)
			assert.Len(t, s.occupied(), 1)
		}
	})
}

// An older rr takes the host with mkdir, whatever the mutex says. One of the two
// gets the host, never both.
func TestJoinShared_AgainstAnOlderVersionsMkdir(t *testing.T) {
	inEachShell(t, func(t *testing.T, shell string) {
		s := newSharing(t, shell)
		for range 20 {
			older := []byte(`{"user":"older"}`)
			var olderHasIt, weHaveIt bool
			var ours *share
			var wg sync.WaitGroup
			wg.Go(func() {
				var err error
				olderHasIt, err = s.asker(otherDir).claimLock(s.cfg, older, "", "")
				assert.NoError(t, err)
			})
			wg.Go(func() {
				got, result, err := s.try(repoDir, 2)
				assert.NoError(t, err)
				ours, weHaveIt = got, result == joined
			})
			wg.Wait()
			require.NotEqual(t, olderHasIt, weHaveIt, "older rr: %t, sharing run: %t", olderHasIt, weHaveIt)
			if weHaveIt {
				left, err := s.asker(repoDir).leaveShared(s.cfg, ours.dir, s.read(filepath.Join(ours.dir, "info.json")))
				require.NoError(t, err)
				require.True(t, left)
			} else {
				removed, _, err := s.asker(otherDir).removeLockHeldBy(s.cfg, older, 0, script.IgnoreJobs)
				require.NoError(t, err)
				require.True(t, removed)
			}
			require.Empty(t, lockEntries(t, s.cfg))
		}
	})
}

// A host that can't write the lock says so. Nobody has it, so there's nothing to
// wait for.
func TestJoinShared_HostThatCannotWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the read-only dir")
	}
	inEachShell(t, func(t *testing.T, shell string) {
		s := newSharing(t, shell)
		require.NoError(t, os.Chmod(s.cfg.Dir, 0o555))
		t.Cleanup(func() { _ = os.Chmod(s.cfg.Dir, 0o755) })
		_, _, err := s.try(repoDir, 2)
		require.True(t, errors.IsCode(err, errors.ErrLockFailed), "got %v", err)
		assert.Contains(t, err.Error(), "Couldn't share the lock in "+s.inLock()+" on dev")
		assert.Contains(t, err.Error(), "writable")
	})
}

// The lock of another login user can't be joined, so the host is taken.
func TestJoinShared_AnotherUsersLock(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write everywhere")
	}
	s := newSharing(t, "/bin/sh")
	s.join(otherDir, 2)
	require.NoError(t, os.Chmod(s.inLock(), 0o555))
	t.Cleanup(func() { _ = os.Chmod(s.inLock(), 0o755) })
	_, result, err := s.try(repoDir, 2)
	require.NoError(t, err)
	assert.Equal(t, joinHeld, result)
}

// What killed commands left next to the lock goes away in time. What a command
// that's only paused needs stays, and so does everything else.
func TestJoinShared_DeletesWhatKilledCommandsLeft(t *testing.T) {
	gone := deadPid(t)
	inEachShell(t, func(t *testing.T, shell string) {
		s := newSharing(t, shell)
		killed, paused := fmt.Sprintf(".%d", gone), fmt.Sprintf(".%d", os.Getpid())
		old := []string{
			"rr.scratch.A" + killed, "rr.mutex.new.A" + killed, "rr.mutex.new.A" + killed + ".link", "rr.scratch.TICKET",
			"rr.scratch.B" + paused, "rr.mutex.new.B" + paused, "notes",
		}
		for _, name := range append(old, "rr.scratch.C"+killed) {
			s.write(filepath.Join(s.cfg.Dir, name, "run", "info.json"), "")
		}
		for _, name := range old {
			age(t, filepath.Join(s.cfg.Dir, name), time.Hour)
		}
		s.join(repoDir, 2)
		assert.ElementsMatch(t, []string{
			"notes", "rr.lock", "rr.mutex.new.B" + paused, "rr.scratch.B" + paused, "rr.scratch.C" + killed,
		}, lockEntries(t, s.cfg))
	})
}

// What a run that wants to leave can find.
func TestLeaveShared(t *testing.T) {
	tests := []struct {
		name  string
		since func(s sharing, own member) // what happened since it joined next to /srv/rr/other
		left  bool
		runs  map[string][]int
	}{
		{"its share", func(sharing, member) {}, true, map[string][]int{otherDir: {0}}},
		{"its share with more slots", func(s sharing, own member) { s.write(filepath.Join(own.dir, "slot.2"), "") }, true, map[string][]int{otherDir: {0}}},
		{"another run of its directory", func(s sharing, own member) { s.write(filepath.Join(own.dir, "info.json"), "{}") }, false, map[string][]int{otherDir: {0}, repoDir: {1}}},
		{"a run that takes it over", func(s sharing, own member) { s.write(filepath.Join(own.dir, "retired"), "x") }, false, map[string][]int{otherDir: {0}, repoDir: {1}}},
		{"only the others", func(s sharing, own member) { require.NoError(s.t, os.RemoveAll(own.dir)) }, false, map[string][]int{otherDir: {0}}},
		{"no lock", func(s sharing, _ member) { require.NoError(s.t, os.RemoveAll(s.inLock())) }, false, map[string][]int{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inEachShell(t, func(t *testing.T, shell string) {
				s := newSharing(t, shell)
				s.join(otherDir, 3)
				own := s.join(repoDir, 3)
				tt.since(s, own)
				left, err := s.asker(repoDir).leaveShared(s.cfg, own.dir, own.holder)
				require.NoError(t, err)
				assert.Equal(t, tt.left, left)
				assert.Equal(t, tt.runs, s.occupied())
			})
		})
	}
}

func TestLeaveShared_LastRunFreesTheHost(t *testing.T) {
	inEachShell(t, func(t *testing.T, shell string) {
		s := newSharing(t, shell)
		first, second := s.join(otherDir, 2), s.join(repoDir, 2)
		for _, run := range []member{first, second} {
			assert.Equal(t, []string{"rr.lock"}, lockEntries(t, s.cfg))
			left, err := s.asker(repoDir).leaveShared(s.cfg, run.dir, run.holder)
			require.NoError(t, err)
			assert.True(t, left)
		}
		assert.Empty(t, lockEntries(t, s.cfg))
	})
}

// The last run finds out that it has to close the host, and by the time it gets
// to that an older rr has removed the lock and taken the host.
func TestLeaveShared_LeavesALockAloneThatAnOlderVersionJustTook(t *testing.T) {
	fakeCommand(t, "ls", `"$REAL" "$@"; code=$?
if [ "$1" = "$LOCK/runs" ] && mkdir "$LOCK.once" 2>/dev/null; then
	rm -rf "$LOCK"; mkdir "$LOCK"; echo older > "$LOCK/info.json"
fi
exit $code`)
	inEachShell(t, func(t *testing.T, shell string) {
		s := newSharing(t, shell)
		own := s.join(repoDir, 2)
		a := startingWith(fmt.Sprintf("export LOCK=%q\n", s.inLock()), s.asker(repoDir))
		left, err := a.leaveShared(s.cfg, own.dir, own.holder)
		require.NoError(t, err)
		assert.False(t, left)
		assert.Equal(t, "older\n", string(s.read(s.inLock("info.json"))))
		assert.NoFileExists(t, s.inLock("removing.1"))
	})
}

func TestAddAndDropSlot(t *testing.T) {
	inEachShell(t, func(t *testing.T, shell string) {
		s := newSharing(t, shell)
		own := s.join(repoDir, 3)
		s.join(otherDir, 3)
		a := s.asker(repoDir)

		slot, ok, err := a.addSlot(s.cfg, own.dir, own.holder)
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, 2, slot)
		_, ok, err = a.addSlot(s.cfg, own.dir, own.holder)
		require.NoError(t, err)
		assert.False(t, ok, "there are only 3")
		assert.Equal(t, map[string][]int{repoDir: {0, 2}, otherDir: {1}}, s.occupied())

		require.NoError(t, a.dropSlot(s.cfg, own.dir, own.holder, 0))
		require.NoError(t, a.dropSlot(s.cfg, own.dir, own.holder, 0), "it's given back already")
		assert.Equal(t, map[string][]int{repoDir: {2}, otherDir: {1}}, s.occupied())
		err = a.dropSlot(s.cfg, own.dir, own.holder, 2)
		require.True(t, errors.IsCode(err, errors.ErrLockFailed), "got %v", err)
		assert.Contains(t, err.Error(), "only slot")
		assert.Equal(t, map[string][]int{repoDir: {2}, otherDir: {1}}, s.occupied())
	})
}

// A host can run a command long after rr gave up on it. By then another run of
// the directory can be there, or someone is taking this one over.
func TestAddAndDropSlot_AfterTheRunLostTheHost(t *testing.T) {
	tests := map[string]func(s sharing, own member){
		"another run is there": func(s sharing, own member) { s.write(filepath.Join(own.dir, "info.json"), "{}") },
		"being taken over":     func(s sharing, own member) { s.write(filepath.Join(own.dir, "retired"), "x") },
	}
	for name, since := range tests {
		t.Run(name, func(t *testing.T) {
			s := newSharing(t, "/bin/sh")
			own := s.join(repoDir, 3)
			s.write(filepath.Join(own.dir, "slot.1"), "")
			since(s, own)

			_, ok, err := s.asker(repoDir).addSlot(s.cfg, own.dir, own.holder)
			require.NoError(t, err)
			assert.False(t, ok)
			err = s.asker(repoDir).dropSlot(s.cfg, own.dir, own.holder, 1)
			assert.True(t, errors.IsCode(err, errors.ErrLock), "got %v", err)
			assert.Equal(t, map[string][]int{repoDir: {0, 1}}, s.occupied())
		})
	}
}

func TestCloseEmptyShared(t *testing.T) {
	inEachShell(t, func(t *testing.T, shell string) {
		s := newSharing(t, shell)
		own := s.join(repoDir, 2)
		closed, err := s.asker(repoDir).closeEmptyShared(s.cfg)
		require.NoError(t, err)
		assert.False(t, closed, "there's a run")

		require.NoError(t, os.RemoveAll(own.dir))
		closed, err = s.asker(repoDir).closeEmptyShared(s.cfg)
		require.NoError(t, err)
		assert.True(t, closed)
		assert.Empty(t, lockEntries(t, s.cfg))

		require.NoError(t, os.MkdirAll(s.inLock(), 0o755))
		closed, err = s.asker(repoDir).closeEmptyShared(s.cfg)
		require.NoError(t, err)
		assert.False(t, closed, "an older rr is claiming it")
		assert.DirExists(t, s.inLock())
	})
}

// A release that can't get the mutex hasn't released, and says what to look for.
func TestLeaveShared_MutexStaysTaken(t *testing.T) {
	waitForMutex(t, 0)
	s := newSharing(t, "/bin/sh")
	own := s.join(repoDir, 2)
	guard := writeGuard(t, s.cfg, 1, fmt.Sprint(os.Getpid()), 0)
	left, err := s.asker(repoDir).leaveShared(s.cfg, own.dir, own.holder)
	assert.False(t, left)
	require.True(t, errors.IsCode(err, errors.ErrLockFailed), "got %v", err)
	names := fmt.Sprintf("process %d there has been changing the lock for too long (%s names it)", os.Getpid(), guard)
	assert.Contains(t, err.Error(), names)
	_, result, err := s.try(otherDir, 2)
	assert.Equal(t, joinBusy, result)
	assert.ErrorContains(t, err, names)
	assert.Equal(t, map[string][]int{repoDir: {0}}, s.occupied())
	assert.Equal(t, []string{"rr.lock", "rr.mutex.1"}, lockEntries(t, s.cfg))
}

// The advice has to fit what the command waited for.
func TestSharedError_SaysWhatWasInTheWay(t *testing.T) {
	t.Run("another removal", func(t *testing.T) {
		s := newSharing(t, "/bin/sh")
		own := s.join(repoDir, 2)
		guard := s.inLock("removing.1")
		s.write(guard, "")
		_, err := s.asker(repoDir).leaveShared(s.cfg, own.dir, own.holder)
		require.True(t, errors.IsCode(err, errors.ErrLockFailed), "got %v", err)
		assert.Contains(t, err.Error(), guard)
		assert.Contains(t, err.Error(), "Try again in a minute")
		assert.NotContains(t, err.Error(), "rr.mutex")
	})
	t.Run("runs that can't be listed", func(t *testing.T) {
		s := newSharing(t, "/bin/sh")
		own := s.join(repoDir, 2)
		fakeCommand(t, "find", "exit 1")
		_, _, err := s.asker(repoDir).addSlot(s.cfg, own.dir, own.holder)
		require.True(t, errors.IsCode(err, errors.ErrLockFailed), "got %v", err)
		assert.Contains(t, err.Error(), "cannot tell which slots in "+s.inLock("runs")+" are taken")
		assert.NotContains(t, err.Error(), "rr.mutex")
	})
}

// A login shell's startup file can turn on noclobber, which keeps > from writing
// over a file.
func TestSharing_LoginShellWithNoclobber(t *testing.T) {
	inEachShell(t, func(t *testing.T, shell string) {
		s := newSharing(t, shell)
		asker := func() *asker { return startingWith("set -C\n", s.asker(repoDir)) }
		own := JoinQueue(t.Context(), asker().conn, s.cfg, "make test")
		require.NotEmpty(t, own.name)
		own.content = `{"command":"changed"}`
		state, err := asker().readHostState(s.cfg, repoDir, own, false)
		require.NoError(t, err)
		require.Len(t, state.tickets, 1)
		assert.Equal(t, "changed", state.tickets[0].run.Command)

		info := &LockInfo{User: "sam", Dir: repoDir}
		got, result, err := asker().joinShared(s.cfg, info, repoDir, 2, false, "")
		require.NoError(t, err)
		require.Equal(t, joined, result)
		s.write(filepath.Join(got.dir, "retired"), "")
		holder := s.read(filepath.Join(got.dir, "info.json"))
		removed, _, err := asker().takeOverShared(s.cfg, got.dir, holder, 0, script.StopJobs)
		require.NoError(t, err)
		assert.True(t, removed)
		assert.Empty(t, lockEntries(t, s.cfg))
	})
}
