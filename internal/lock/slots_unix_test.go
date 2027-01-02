//go:build !windows

package lock

// A run's slots while it's at work: more of them, fewer, and who needs them.

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/pkg/sshutil"
	sshtesting "github.com/rileyhilliard/rr/pkg/sshutil/testing"
)

func TestSlots_AddAndDrop(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	l, other := hold(t, cfg, slotsIn(repoDir, 4)), hold(t, cfg, slotsIn(otherDir, 4))
	add := func() (int, bool) {
		t.Helper()
		slot, ok, err := l.AddSlot(t.Context())
		require.NoError(t, err)
		return slot, ok
	}
	for _, want := range []int{2, 3} {
		slot, ok := add()
		assert.True(t, ok)
		assert.Equal(t, want, slot)
	}
	_, ok := add()
	assert.False(t, ok, "all are taken")
	assert.Equal(t, map[string][]int{repoDir: {0, 2, 3}, otherDir: {1}}, onHost(t, cfg))

	// It can give back any of them, its first too.
	require.NoError(t, l.DropSlot(t.Context(), 0))
	first, count := l.Slot()
	assert.Equal(t, []int{2, 4}, []int{first, count})
	require.NoError(t, l.DropSlot(t.Context(), 3))
	assert.Equal(t, map[string][]int{repoDir: {2}, otherDir: {1}}, onHost(t, cfg))

	err := l.DropSlot(t.Context(), 2)
	assert.True(t, errors.IsCode(err, errors.ErrLockFailed), "the last one goes with Release, got %v", err)
	first, _ = l.Slot()
	assert.Equal(t, 2, first)

	add()
	require.NoError(t, l.Release())
	assert.Equal(t, map[string][]int{otherDir: {1}}, onHost(t, cfg), "it takes all of them along")
	assert.False(t, other.Lost())
}

// Runs in line come first. Those of the run's own directory can't use the slot.
func TestSlots_NoMoreWhileOthersWait(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	l := hold(t, cfg, slotsIn(repoDir, 4))
	lineUp(t, cfg, nil, slotsIn(repoDir, 4))
	_, ok, err := l.AddSlot(t.Context())
	require.NoError(t, err)
	assert.True(t, ok)

	waiter := lineUp(t, cfg, nil, slotsIn(otherDir, 4))
	_, ok, err = l.AddSlot(t.Context())
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Equal(t, map[string][]int{repoDir: {0, 1}}, onHost(t, cfg))

	takeTurn(t, cfg, slotsIn(otherDir, 4), waiter)
	_, ok, err = l.AddSlot(t.Context())
	require.NoError(t, err)
	assert.True(t, ok)
}

func TestSlots_Demand(t *testing.T) {
	tests := []struct {
		name  string
		slots int      // what the run's host has
		full  bool     // another run has the other slot
		waits []string // directories of the runs in line, each for a slot
		whole bool     // the first of them needs the whole host
		want  Demand
	}{
		{name: "nobody waits", slots: 2, full: true, want: DemandNone},
		{name: "a slot is free", slots: 2, waits: []string{thirdDir}, want: DemandNone},
		{name: "none is free", slots: 2, full: true, waits: []string{thirdDir}, want: DemandSlot},
		{name: "more wait than are free", slots: 2, waits: []string{thirdDir, fourthDir}, want: DemandSlot},
		{name: "a run for the whole host", slots: 2, waits: []string{thirdDir}, whole: true, want: DemandHost},
		{name: "its own directory", slots: 2, full: true, waits: []string{repoDir}, want: DemandNone},
		{name: "it has the whole host", slots: 1, waits: []string{thirdDir}, want: DemandHost},
		{name: "it has the whole host, its own directory waits", slots: 1, waits: []string{repoDir}, want: DemandNone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, _ := freeLocalLock(t, time.Second)
			l := hold(t, cfg, slotsIn(repoDir, tt.slots))
			if tt.full {
				hold(t, cfg, slotsIn(otherDir, tt.slots))
			}
			var last *Ticket
			for i, dir := range tt.waits {
				last = lineUp(t, cfg, last, slotsIn(dir, tt.slots), WithExclusive(tt.whole && i == 0))
			}
			before := onHost(t, cfg)
			demand, err := l.Demand(t.Context())
			require.NoError(t, err)
			assert.Equal(t, tt.want, demand)
			assert.Equal(t, before, onHost(t, cfg), "it only asks")
		})
	}
}

// Callers don't have to know whether the host is shared, or locked at all.
func TestSlots_WithoutAShare(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	released := hold(t, cfg, slotsIn(otherDir, 2))
	require.NoError(t, released.Release())
	whole := hold(t, cfg, slotsIn(repoDir, 2), WithExclusive(true))
	for name, l := range map[string]*Lock{"no lock": nil, "without a connection": {}, "whole host": whole, "released": released} {
		t.Run(name, func(t *testing.T) {
			_, ok, err := l.AddSlot(t.Context())
			assert.NoError(t, err)
			assert.False(t, ok)
			assert.NoError(t, l.DropSlot(t.Context(), 0))
			demand, err := l.Demand(t.Context())
			assert.NoError(t, err)
			assert.Equal(t, DemandNone, demand)
			if l != released {
				slot, slots := l.Slot()
				assert.Equal(t, []int{0, 1}, []int{slot, slots})
				assert.False(t, l.Shared())
			}
		})
	}
	assert.False(t, whole.Lost())
}

// Another run has this one's place. Nothing it does may change that one's slots.
func TestSlots_AfterTheHostWasLost(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	lost := hold(t, cfg, slotsIn(repoDir, 4))
	changeInfo(t, lost, func(info *LockInfo) { info.PID, info.MachineToken = 4242, "other" })
	age(t, filepath.Join(lost.Dir, "info.json"), 2*cfg.Stale)
	next := hold(t, cfg, slotsIn(repoDir, 4))
	_, ok, err := next.AddSlot(t.Context())
	require.NoError(t, err)
	require.True(t, ok)

	_, ok, err = lost.AddSlot(t.Context())
	assert.False(t, ok)
	assert.True(t, errors.IsCode(err, errors.ErrLock), "got %v", err)
	assert.True(t, errors.IsCode(lost.DropSlot(t.Context(), 0), errors.ErrLock))
	demand, err := lost.Demand(t.Context())
	require.NoError(t, err)
	assert.Equal(t, DemandHost, demand)
	assert.Equal(t, map[string][]int{repoDir: {0, 1}}, onHost(t, cfg))
}

// The host can't change its files. The run keeps what it had.
func TestSlots_HostRefuses(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	conn, client := scriptedConn(repoDir)
	conn.Host.Slots = slotsIn(repoDir, 4).Host.Slots
	l := hold(t, cfg, conn)
	_, ok, err := l.AddSlot(t.Context())
	require.NoError(t, err)
	require.True(t, ok)

	client.refuse = func(cmd string) bool { return !readsState(cmd) }
	_, ok, err = l.AddSlot(t.Context())
	assert.False(t, ok)
	assert.True(t, errors.IsCode(err, errors.ErrLockFailed), "got %v", err)
	assert.Error(t, l.DropSlot(t.Context(), 1))
	client.refuse = nil
	assert.Equal(t, map[string][]int{repoDir: {0, 1}}, onHost(t, cfg))
}

// The run's commands use the same connection. A host that's slow to answer about
// its slots mustn't end them.
func TestSlots_SlowHostKeepsTheConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer SetAnswerLimitForTesting(100 * time.Millisecond)()
		cfg, _ := freeLocalLock(t, time.Minute)
		conn := slotsIn(repoDir, 4)
		client := stalling(t, conn)
		l, err := TryAcquire(conn, cfg, "run")
		require.NoError(t, err)
		_, _, err = l.AddSlot(t.Context())
		require.NoError(t, err)

		client.stallWhen(everyCommand)
		_, ok, err := l.AddSlot(t.Context())
		assert.False(t, ok)
		assert.ErrorIs(t, err, sshutil.ErrNoAnswer)
		assert.ErrorIs(t, l.DropSlot(t.Context(), 1), sshutil.ErrNoAnswer)
		_, err = l.Demand(t.Context())
		assert.ErrorIs(t, err, sshutil.ErrNoAnswer)
		assert.ErrorIs(t, l.UpdateCommand("next"), sshutil.ErrNoAnswer)
		assert.ErrorIs(t, l.SetJobPGID(4242), sshutil.ErrNoAnswer)
		assert.False(t, l.Lost())
		assert.False(t, client.closed.Load())

		client.recover()
		client.late.Wait()
		require.NoError(t, l.Release())
		assert.NoDirExists(t, LockDir(cfg), "whatever it did late is gone too")
	})
}

// silentClient is a client whose connection is there, but doesn't answer when
// it's asked whether it is.
type silentClient struct {
	*host.LocalClient
	closed chan struct{}
}

func (c *silentClient) SendRequest(string, bool, []byte) (bool, []byte, error) {
	<-c.closed
	return false, nil, errors.New(errors.ErrSSH, "closed", "")
}

func (c *silentClient) Close() error {
	close(c.closed)
	return nil
}

// Lost first asks whether the connection still works, and that mustn't end the
// run's commands either.
func TestSlots_LostKeepsASilentConnection(t *testing.T) {
	for name, tt := range map[string]struct {
		slots  int
		closed bool
	}{"shared": {4, false}, "whole host": {1, true}} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg, _ := freeLocalLock(t, time.Minute)
				conn := slotsIn(repoDir, tt.slots)
				client := &silentClient{host.NewLocalClient(), make(chan struct{})}
				conn.Client = client
				l, err := TryAcquire(conn, cfg, "run")
				require.NoError(t, err)

				assert.False(t, l.Lost())
				select {
				case <-client.closed:
					assert.True(t, tt.closed)
				default:
					assert.False(t, tt.closed)
					close(client.closed)
				}
				require.NoError(t, l.Release())
			})
		})
	}
}

// Each of a run's lanes takes and gives back slots on its own, beside the
// heartbeat and another run that does the same.
func TestSlots_ManyAtOnce(t *testing.T) {
	defer SetHeartbeatIntervalForTesting(10 * time.Millisecond)()
	cfg, _ := freeLocalLock(t, time.Second)
	const slots = 4
	var inUse [slots]atomic.Int32
	var added atomic.Int32
	runs := []*Lock{hold(t, cfg, slotsIn(repoDir, slots)), hold(t, cfg, slotsIn(otherDir, slots))}
	var all sync.WaitGroup
	for _, l := range runs {
		l.StartHeartbeat()
		first, _ := l.Slot()
		inUse[first].Add(1)
		for range 3 {
			all.Go(func() {
				for range 4 {
					slot, ok, err := l.AddSlot(t.Context())
					if !assert.NoError(t, err) {
						return
					}
					if _, err := l.Demand(t.Context()); !assert.NoError(t, err) {
						return
					}
					if !ok {
						continue
					}
					added.Add(1)
					assert.Equal(t, int32(1), inUse[slot].Add(1), "slot %d", slot)
					inUse[slot].Add(-1)
					assert.NoError(t, l.DropSlot(t.Context(), slot))
				}
			})
		}
	}
	all.Wait()
	assert.Positive(t, added.Load())
	assert.Equal(t, map[string][]int{repoDir: {0}, otherDir: {1}}, onHost(t, cfg))
	for _, l := range runs {
		assert.False(t, l.Lost())
		require.NoError(t, l.Release())
	}
	_, err := os.Stat(LockDir(cfg))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

// The host can kill the command that gives back a slot right after it did. Another
// run can have the slot then, so this one mustn't go on using it.
func TestSlots_HostKillsTheCommand(t *testing.T) {
	gives := func(cmd string) bool { return sshtesting.LockCommand(cmd) == "drop_slot" }
	takes := func(cmd string) bool { return sshtesting.LockCommand(cmd) == "add_slot" }
	setup := func(t *testing.T) (config.LockConfig, *Lock, *queueScriptClient) {
		cfg, _ := freeLocalLock(t, time.Second)
		conn, client := scriptedConn(repoDir)
		conn.Host.Slots = slotsIn(repoDir, 3).Host.Slots
		l := hold(t, cfg, conn)
		_, ok, err := l.AddSlot(t.Context())
		require.NoError(t, err)
		require.True(t, ok)
		return cfg, l, client
	}
	lowest := func(l *Lock) int { slot, _ := l.Slot(); return slot }

	t.Run("once it has given the slot back", func(t *testing.T) {
		cfg, l, client := setup(t)
		kills := 0
		client.killed = func(cmd string) bool { kills++; return gives(cmd) && kills < 3 }
		require.NoError(t, l.DropSlot(t.Context(), 0))
		assert.Equal(t, 1, lowest(l))
		hold(t, cfg, slotsIn(otherDir, 3))
		assert.Equal(t, map[string][]int{repoDir: {1}, otherDir: {0}}, onHost(t, cfg))
	})
	t.Run("every time", func(t *testing.T) {
		_, l, client := setup(t)
		client.killed = gives
		err := l.DropSlot(t.Context(), 0)
		assert.True(t, errors.IsCode(err, errors.ErrSSH), "the caller keeps the slot after an ErrLockFailed error: %v", err)
		assert.Equal(t, 1, lowest(l))
	})
	t.Run("once it has, and the next try finds others changing the lock", func(t *testing.T) {
		_, l, client := setup(t)
		tries := 0
		client.killed = func(cmd string) bool { return gives(cmd) && tries == 1 }
		client.before = func(cmd string) {
			if gives(cmd) {
				tries++
			}
		}
		client.refuse = func(cmd string) bool { return gives(cmd) && tries == 2 }
		err := l.DropSlot(t.Context(), 0)
		assert.True(t, errors.IsCode(err, errors.ErrSSH), "got %v", err)
		assert.Equal(t, 1, lowest(l))
	})
	t.Run("rm itself, once it's done", func(t *testing.T) {
		_, l, client := setup(t)
		l.conn.Client = prefixingClient{client, "rm() { command rm \"$@\"; case \"$*\" in (*/slot.0) return 137;; esac; }\n"}
		require.NoError(t, l.DropSlot(t.Context(), 0))
		assert.Equal(t, 1, lowest(l))
	})
	t.Run("taking another one", func(t *testing.T) {
		_, l, client := setup(t)
		client.killed = takes
		_, ok, err := l.AddSlot(t.Context())
		assert.False(t, ok)
		assert.True(t, errors.IsCode(err, errors.ErrSSH), "the host may have given one each time: %v", err)
	})
}
