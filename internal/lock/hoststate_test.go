//go:build !windows

package lock

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/errors"
)

func TestReadHostState_FreeHost(t *testing.T) {
	inEachShell(t, func(t *testing.T, shell string) {
		s := newSharing(t, shell)
		assert.Equal(t, &hostState{dir: repoDir}, s.state())
		require.NoError(t, os.Remove(s.cfg.Dir))
		assert.Equal(t, &hostState{dir: repoDir}, s.state(), "nobody has used it yet")
	})
}

func TestReadHostState_WholeLock(t *testing.T) {
	inEachShell(t, func(t *testing.T, shell string) {
		s := newSharing(t, shell)
		require.NoError(t, os.MkdirAll(s.inLock(), 0o755))
		assert.Equal(t, &hostState{kind: lockWhole, heartbeat: -time.Second, dir: repoDir}, s.state(), "its run is claiming it")

		const info = "{\"command\":\"printf 'a\\\\n\u00fc'\"}\nfree\nshared 4\n"
		s.write(s.inLock("info.json"), info)
		age(t, s.inLock("info.json"), time.Hour)
		state := s.state()
		assert.InDelta(t, time.Hour.Seconds(), state.heartbeat.Seconds(), 30)
		state.heartbeat = 0
		assert.Equal(t, &hostState{kind: lockWhole, holder: []byte(info), dir: repoDir}, state)

		age(t, s.inLock("info.json"), -time.Hour)
		assert.Zero(t, s.state().heartbeat, "the clock was set back")
	})
}

func TestReadHostState_SharedLock(t *testing.T) {
	inEachShell(t, func(t *testing.T, shell string) {
		s := newSharing(t, shell)
		const oddDir = "/srv/it's a\nrun 1 r s0 d i x\\n"
		odd := s.join(oddDir, 12)
		other := s.join(otherDir, 12)
		s.write(filepath.Join(other.dir, "slot.11"), "")
		s.write(filepath.Join(other.dir, "slot.9"), "")
		s.write(filepath.Join(other.dir, "retired"), "x\n")
		age(t, filepath.Join(other.dir, "info.json"), time.Hour)

		state := s.state()
		assert.Equal(t, lockShared, state.kind)
		assert.Equal(t, 12, state.capacity)
		assert.Nil(t, state.holder)
		require.Len(t, state.runs, 2)
		runs := map[string]sharedRun{}
		for _, run := range state.runs {
			require.NotNil(t, run.info)
			assert.Equal(t, "test in "+run.dir, run.info.Command)
			runs[run.dir] = run
		}
		assert.Less(t, runs[oddDir].heartbeat, 30*time.Second)
		assert.InDelta(t, time.Hour.Seconds(), runs[otherDir].heartbeat.Seconds(), 30)
		for dir, want := range map[string]sharedRun{
			oddDir:   {key: dirKey(oddDir), raw: odd.holder, dir: oddDir, slots: []int{0}},
			otherDir: {key: dirKey(otherDir), raw: other.holder, dir: otherDir, slots: []int{1, 9, 11}, retired: true},
		} {
			want.info, want.heartbeat = runs[dir].info, runs[dir].heartbeat
			assert.Equal(t, want, runs[dir])
		}
	})
}

// A run whose info can't be read still has its slots and its directory.
func TestReadHostState_UnreadableRun(t *testing.T) {
	inEachShell(t, func(t *testing.T, shell string) {
		s := newSharing(t, shell)
		run := s.join(otherDir, 2)
		info := filepath.Join(run.dir, "info.json")
		require.NoError(t, os.Remove(info))
		age(t, run.dir, time.Hour)
		state := s.state()
		require.Len(t, state.runs, 1)
		assert.InDelta(t, time.Hour.Seconds(), state.runs[0].heartbeat.Seconds(), 30, "goes by the age of the run")
		state.runs[0].heartbeat = 0
		assert.Equal(t, []sharedRun{{key: dirKey(otherDir), dir: otherDir, slots: []int{0}}}, state.runs)

		s.write(info, "{half")
		state = s.state()
		require.Len(t, state.runs, 1)
		assert.Equal(t, "{half", string(state.runs[0].raw))
		assert.Nil(t, state.runs[0].info)
	})
}

// A run that leaves while it's being read isn't there. Neither is the lock when
// that was the last one.
func TestReadHostState_RunLeavesMeanwhile(t *testing.T) {
	fakeCommand(t, "head", `if [ -n "$LEAVES" ] && [ "$3" = "$RUN/info.json" ]; then rm -rf "$LEAVES"; fi; exec "$REAL" "$@"`)
	inEachShell(t, func(t *testing.T, shell string) {
		for _, last := range []bool{false, true} {
			s := newSharing(t, shell)
			run := s.join(repoDir, 2)
			leaves := run.dir
			if last {
				leaves = s.inLock()
			} else {
				s.join(otherDir, 2)
			}
			a := startingWith(fmt.Sprintf("export LEAVES=%q RUN=%q\n", leaves, run.dir), s.asker(repoDir))
			state, err := a.readHostState(s.cfg, repoDir, nil, true)
			require.NoError(t, err)
			if last {
				assert.Equal(t, &hostState{dir: repoDir}, state)
				continue
			}
			require.Len(t, state.runs, 1)
			assert.Equal(t, otherDir, state.runs[0].dir)
		}
	})
}

func TestReadHostState_Queue(t *testing.T) {
	inEachShell(t, func(t *testing.T, shell string) {
		s := newSharing(t, shell)
		const (
			older   = "1000000000-1-aaaaaaaa"
			expired = "1000000000-2-aaaaaaaa"
			newer   = "1000000002-3-aaaaaaaa-r12345678"
		)
		killed := fmt.Sprintf("1000000001-%d-aaaaaaaa%s-w12345678", deadPid(t), machineHash())
		writeTicket(t, s.cfg, newer, `{"command":"a\nticket i x","slots":4,"real_dir":"/srv/rr/x","elsewhere":true,"pid":3,"since":"2027-01-01T00:00:00Z"}`+"\n")
		writeTicket(t, s.cfg, older, "")
		writeTicket(t, s.cfg, killed, "{}")
		writeTicket(t, s.cfg, expired, "{}")
		writeTicket(t, s.cfg, "notes\n1000000000-9-aaaaaaaa", "not a ticket")
		age(t, filepath.Join(on(s.cfg).QueueDir(), expired), time.Minute)
		all := queued(t, s.cfg)

		want := []ticketState{
			{ticketPlace{name: older, epoch: 1000000000, pid: 1}, QueuedRun{PID: 1, Since: time.Unix(1000000000, 0)}},
			{ticketPlace{name: newer, epoch: 1000000002, pid: 3, resuming: true, dirHash: "12345678"}, QueuedRun{
				Command: "a\nticket i x", Slots: 4, RealDir: "/srv/rr/x", Elsewhere: true, PID: 3, Resuming: true,
				Since: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
			}},
		}
		assert.Equal(t, want, s.state().tickets)
		assert.Equal(t, all, queued(t, s.cfg), "it only read")

		state, err := s.asker(repoDir).readHostState(s.cfg, repoDir, nil, false)
		require.NoError(t, err)
		assert.Equal(t, want, state.tickets)
		left := strings.Join(queued(t, s.cfg), " ")
		assert.NotContains(t, left, expired)
		assert.NotContains(t, left, killed)
		assert.Contains(t, left, older)
		assert.Contains(t, left, newer)
	})
}

// A run's ticket says what the run wants now, and comes back if someone took it
// for a dead one's.
func TestReadHostState_RefreshesItsOwnTicket(t *testing.T) {
	tests := map[string]func(t *testing.T, file string){
		"older content": func(t *testing.T, file string) { require.NoError(t, os.WriteFile(file, []byte("{}\n"), 0o644)) },
		"same content":  func(*testing.T, string) {},
		"no content":    func(t *testing.T, file string) { require.NoError(t, os.Truncate(file, 0)) },
		"no ticket":     func(t *testing.T, file string) { require.NoError(t, os.RemoveAll(filepath.Dir(file))) },
	}
	for name, since := range tests {
		t.Run(name, func(t *testing.T) {
			inEachShell(t, func(t *testing.T, shell string) {
				s := newSharing(t, shell)
				a := s.asker(repoDir)
				own := JoinQueue(t.Context(), a.conn, s.cfg, `printf '%s\n' "it's"`)
				file := filepath.Join(on(s.cfg).QueueDir(), own.name)
				want := own.content + "\n"
				since(t, file)
				if name != "no ticket" {
					age(t, file, 2*ticketTTL)
				}

				state, err := a.readHostState(s.cfg, repoDir, own, false)
				require.NoError(t, err)
				require.Len(t, state.tickets, 1)
				assert.Equal(t, own.name, state.tickets[0].name)
				assert.Equal(t, `printf '%s\n' "it's"`, state.tickets[0].run.Command)
				assert.Equal(t, want, string(s.read(file)))
				assert.Empty(t, lockEntries(t, s.cfg))
			})
		})
	}
}

func TestReadHostState_CannotRead(t *testing.T) {
	s := newSharing(t, "/bin/sh")
	s.write(s.inLock(), "a file in the way")
	_, err := s.asker(repoDir).readHostState(s.cfg, repoDir, nil, true)
	require.True(t, errors.IsCode(err, errors.ErrLockFailed), "got %v", err)
	assert.Contains(t, err.Error(), s.inLock()+" is not a directory")

	a := s.asker(repoDir)
	a.conn.Client.(*queueScriptClient).lost = true
	_, err = a.readHostState(s.cfg, repoDir, nil, true)
	assert.True(t, errors.IsCode(err, errors.ErrSSH), "got %v", err)
}
