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
	"github.com/rileyhilliard/rr/internal/host"
)

// connWith is a connection for a run in dir on a host that this machine has
// configured with that many slots.
func (s sharing) connWith(dir string, slots int) *host.Connection {
	conn := s.asker(dir).conn
	conn.Host.Slots = &slots
	return conn
}

// say changes what a run's info.json says.
func (s sharing) say(run member, change func(*LockInfo)) member {
	s.t.Helper()
	info, err := ParseLockInfo(run.holder)
	require.NoError(s.t, err)
	change(info)
	run.holder = s.writeInfo(filepath.Join(run.dir, "info.json"), info)
	return run
}

func (s sharing) writeInfo(file string, info *LockInfo) []byte {
	s.t.Helper()
	content, err := info.Marshal()
	require.NoError(s.t, err)
	s.write(file, string(content))
	return content
}

// joinSince joins for a run that has had its slot for that long.
func (s sharing) joinSince(dir string, ago time.Duration) member {
	s.t.Helper()
	return s.say(s.join(dir, 4), func(info *LockInfo) { info.Started = time.Now().Add(-ago) })
}

// wholeLock gives the whole host to a run on another machine.
func (s sharing) wholeLock(change func(*LockInfo)) member {
	s.t.Helper()
	info := &LockInfo{User: "sam", Hostname: "desk.invalid", MachineToken: "other", PID: 41, Command: "whole", Started: time.Now()}
	if change != nil {
		change(info)
	}
	return member{&share{dir: s.inLock()}, s.writeInfo(s.inLock("info.json"), info)}
}

// stopping marks a run that has ended while its command was still going.
func stopping(info *LockInfo) { info.Stopping = true }

// goSilent makes a run look like it gave its last sign of life an hour ago.
func (s sharing) goSilent(run member) { age(s.t, filepath.Join(run.dir, "info.json"), time.Hour) }

// Who has the host, and how many slots a new run in /srv/rr/repo that shares a
// host at 4 could take.
func TestReadUsage_WhoHasTheHost(t *testing.T) {
	type usage struct {
		held    bool
		slots   int
		holders []string
		free    int
	}
	const a, b, c = "/srv/rr/a", "/srv/rr/b", "/srv/rr/c"
	nobody := usage{free: 4}
	tests := []struct {
		name  string
		setup func(s sharing)
		want  usage
	}{
		{"nobody", func(sharing) {}, nobody},
		{"one run with the whole host", func(s sharing) { s.wholeLock(nil) }, usage{true, 1, []string{"whole []"}, 0}},
		{"a whole lock that doesn't say whose it is", func(s sharing) { require.NoError(s.t, os.MkdirAll(s.inLock(), 0o755)) },
			usage{held: true, slots: 1}},
		{"a stale whole lock", func(s sharing) { s.goSilent(s.wholeLock(nil)) }, nobody},
		{"a whole lock whose run has ended", func(s sharing) { s.wholeLock(stopping) }, nobody},
		{"a whole lock whose run has ended, but not its command", func(s sharing) { s.withJob(s.wholeLock(stopping)) },
			usage{true, 1, []string{"whole []"}, 0}},
		{"one that shares it", func(s sharing) { s.join(a, 4) }, usage{true, 4, []string{"test in /srv/rr/a [0]"}, 3}},
		{"several, the longest-running first", func(s sharing) {
			s.joinSince(a, time.Minute)
			s.write(filepath.Join(s.joinSince(b, time.Hour).dir, "slot.3"), "")
			s.say(s.join(c, 4), func(info *LockInfo) { info.Started = time.Time{} })
		}, usage{true, 4, []string{"test in /srv/rr/b [1 3]", "test in /srv/rr/a [0]", "test in /srv/rr/c [2]"}, 0}},
		{"one that can't be read", func(s sharing) {
			s.write(filepath.Join(s.join(a, 4).dir, "info.json"), "{half")
			s.join(b, 4)
		}, usage{true, 4, []string{"test in /srv/rr/b [1]", "unknown [0]"}, 2}},
		{"a stale one", func(s sharing) { s.goSilent(s.join(a, 4)); s.join(b, 4) }, usage{true, 4, []string{"test in /srv/rr/b [1]"}, 3}},
		{"only stale ones", func(s sharing) { s.goSilent(s.join(a, 4)) }, nobody},
		{"one being taken over", func(s sharing) { s.write(filepath.Join(s.join(a, 4).dir, "retired"), "x\n"); s.join(b, 4) },
			usage{true, 4, []string{"test in /srv/rr/b [1]"}, 3}},
		{"two that ended, one of them with its command still going", func(s sharing) {
			s.say(s.join(a, 4), stopping)
			s.withJob(s.say(s.joinSince(b, time.Minute), stopping))
			s.join(c, 4)
		}, usage{true, 4, []string{"test in /srv/rr/b [1]", "test in /srv/rr/c [2]"}, 2}},
		{"a shared lock without runs", func(s sharing) { s.write(s.inLock("shared"), "4\n") }, nobody},
		{"a shared lock that an older rr is deleting", func(s sharing) {
			s.join(a, 4)
			require.NoError(s.t, os.RemoveAll(s.inLock("runs")))
			require.NoError(s.t, os.Remove(s.inLock("shared")))
		}, nobody},
		{"one at another number of slots", func(s sharing) { s.join(a, 6) }, usage{true, 6, []string{"test in /srv/rr/a [0]"}, 0}},
		{"one in the same directory", func(s sharing) { s.join(repoDir, 4) }, usage{true, 4, []string{"test in /srv/rr/repo [0]"}, 0}},
		{"one that shares it, with an exclusive run in line", func(s sharing) { s.join(a, 4); s.queue(1, b, QueuedRun{RealDir: b}) },
			usage{true, 4, []string{"test in /srv/rr/a [0]"}, 0}},
		{"one that shares it, with another in line", func(s sharing) { s.join(a, 4); s.queue(1, b, QueuedRun{RealDir: b, Slots: 4}) },
			usage{true, 4, []string{"test in /srv/rr/a [0]"}, 2}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inEachShell(t, func(t *testing.T, shell string) {
				s := newSharing(t, shell)
				tt.setup(s)
				conn := s.connWith(repoDir, 4)

				read, err := ReadUsage(conn, s.cfg)
				require.NoError(t, err)
				got := usage{held: read.Held, slots: read.Slots, free: read.FreeSlots(conn)}
				for _, h := range read.Holders {
					command := "unknown"
					if h.Info != nil {
						command = h.Info.Command
					}
					got.holders = append(got.holders, fmt.Sprintf("%s %v", command, h.Slots))
				}
				assert.Equal(t, tt.want, got)
			})
		})
	}
}

// queue puts a run in dir in line, with number for its place.
func (s sharing) queue(number int, dir string, run QueuedRun) {
	s.t.Helper()
	ticket := queuedAt(number, "w", dir, run)
	content := fmt.Sprintf(`{"pid":%d,"command":%q,"slots":%d,"real_dir":%q}`, number, run.Command, run.Slots, run.RealDir)
	writeTicket(s.t, s.cfg, ticket.name, content)
}

// A run in line may need the host empty although it would share it.
func TestReadUsage_WhoNeedsAnEmptyHost(t *testing.T) {
	waits := map[string]QueuedRun{
		"older rr":    {},
		"exclusive":   {RealDir: "/srv/rr/b"},
		"same slots":  {RealDir: "/srv/rr/c", Slots: 4},
		"other slots": {RealDir: "/srv/rr/d", Slots: 2},
	}
	inLine := []string{"other slots", "exclusive", "same slots", "older rr"}
	tests := map[string]struct {
		setup func(s sharing)
		want  map[string]bool
	}{
		"shared": {func(s sharing) { s.join("/srv/rr/a", 4) }, map[string]bool{"older rr": true, "exclusive": true, "same slots": false, "other slots": true}},
		"whole":  {func(s sharing) { s.wholeLock(nil) }, map[string]bool{"older rr": true, "exclusive": true, "same slots": false, "other slots": false}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s := newSharing(t, "/bin/sh")
			tt.setup(s)
			for i, who := range inLine {
				run := waits[who]
				run.Command = who
				s.queue(i+1, "/srv/rr/x", run)
			}
			read, err := ReadUsage(s.connWith(repoDir, 4), s.cfg)
			require.NoError(t, err)
			var order []string
			got := map[string]bool{}
			for i := range read.Waiting {
				order = append(order, read.Waiting[i].Command)
				got[read.Waiting[i].Command] = read.NeedsEmptyHost(&read.Waiting[i])
			}
			assert.Equal(t, inLine, order)
			assert.Equal(t, tt.want, got)
		})
	}
}

// Without a file time to go by, a run is as old as it says.
func TestReadUsage_HostWithoutFileTimes(t *testing.T) {
	fakeCommand(t, "stat", "exit 1")
	s := newSharing(t, "/bin/sh")
	for started, held := range map[time.Duration]bool{time.Minute: true, time.Hour: false} {
		s.wholeLock(func(info *LockInfo) { info.Started = time.Now().Add(-started) })
		read, err := ReadUsage(connIn(repoDir), s.cfg)
		require.NoError(t, err)
		assert.Equal(t, held, read.Held, "started %s ago", started)
	}
}

func TestReadUsage_CannotRead(t *testing.T) {
	t.Run("lock", func(t *testing.T) {
		s := newSharing(t, "/bin/sh")
		s.write(s.inLock(), "a file in the way")
		read, err := ReadUsage(connIn(repoDir), s.cfg)
		assert.Nil(t, read)
		assert.True(t, errors.IsCode(err, errors.ErrLockFailed), "got %v", err)
	})
	t.Run("only the queue", func(t *testing.T) {
		inEachShell(t, func(t *testing.T, shell string) {
			s := newSharing(t, shell)
			s.join(otherDir, 4)
			s.write(on(s.cfg).QueueDir(), "")
			read, err := ReadUsage(s.connWith(repoDir, 4), s.cfg)
			assert.True(t, errors.IsCode(err, errors.ErrLockFailed), "got %v", err)
			assert.ErrorContains(t, err, on(s.cfg).QueueDir())
			require.NotNil(t, read)
			assert.Len(t, read.Holders, 1)
			assert.Empty(t, read.Waiting)
		})
	})
	t.Run("connection lost", func(t *testing.T) {
		s := newSharing(t, "/bin/sh")
		for lostAt := 1; lostAt <= 2; lostAt++ {
			conn, client := scriptedConn(repoDir)
			commands := 0
			client.before = func(string) { commands++; client.lost = commands == lostAt }
			read, err := ReadUsage(conn, s.cfg)
			assert.Nil(t, read)
			assert.True(t, errors.IsCode(err, errors.ErrSSH), "got %v", err)
			assert.Equal(t, lostAt, commands)
		}
	})
	t.Run("no connection", func(t *testing.T) {
		_, err := ReadUsage(nil, newSharing(t, "/bin/sh").cfg)
		assert.True(t, errors.IsCode(err, errors.ErrLockFailed), "got %v", err)
	})
}

// A command that may still be running keeps the host.
func TestReadUsage_CannotAskAboutCommands(t *testing.T) {
	s := newSharing(t, "/bin/sh")
	s.wholeLock(stopping)
	conn, client := scriptedConn(repoDir)
	commands := 0
	client.before = func(string) { commands++; client.lost = commands == 2 }
	read, err := ReadUsage(conn, s.cfg)
	require.NoError(t, err)
	assert.True(t, read.Held)
}
