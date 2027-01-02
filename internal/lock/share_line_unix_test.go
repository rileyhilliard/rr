//go:build !windows

package lock

// The line for a shared host: whose turn it is, runs that let others in between
// their tasks, and how a wait ends without the host.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock/script"
)

const fourthDir = "/srv/rr/fourth"

// lineUp puts a run behind the one with ticket ahead, which can be nil. Tickets
// of the same second would otherwise be in any order.
func lineUp(t *testing.T, cfg config.LockConfig, ahead *Ticket, conn *host.Connection, opts ...AcquireOption) *Ticket {
	t.Helper()
	a := &asker{conn: conn, ctx: t.Context()}
	b := newBid(conn, &LockInfo{Command: "run in " + conn.Host.Dir, Dir: runDir(conn)}, newAcquireOptions(opts))
	_, err := a.look(cfg, b)
	require.NoError(t, err)
	place, _ := parseTicketName(ahead.place())
	ticket := a.joinQueue(cfg, b.queuedRun(false), place.epoch)
	require.NotEmpty(t, ticket.name)
	return ticket
}

// takeTurn takes the host for the run with ticket, which gives up its place.
func takeTurn(t *testing.T, cfg config.LockConfig, conn *host.Connection, ticket *Ticket, opts ...AcquireOption) *Lock {
	t.Helper()
	l := hold(t, cfg, conn, append(opts, WithTicket(ticket))...)
	ticket.Leave(t.Context())
	return l
}

// olderTicket is the ticket of a waiting run of rr 0.32, which has no slots. It
// returns the file.
func olderTicket(t *testing.T, cfg config.LockConfig, dir string) string {
	t.Helper()
	name := "1000000001-7-aaaaaaaa-w" + dirHash(dir)
	writeTicket(t, cfg, name, fmt.Sprintf(`{"user":"sam","hostname":"box","command":"older","dir":%q,"pid":7,"since":"2026-12-01T10:00:00Z"}`, dir))
	return filepath.Join(on(cfg).QueueDir(), name)
}

// olderTries does what an rr 0.32 does to get a host: it ends a lock whose
// info.json nobody touches, whatever else is in there, and then tries mkdir.
func olderTries(t *testing.T, cfg config.LockConfig) bool {
	t.Helper()
	a := background(connIn(thirdDir))
	file := filepath.Join(LockDir(cfg), "info.json")
	info, err := os.Stat(file)
	if err == nil && time.Since(info.ModTime()) > cfg.Stale {
		holder, err := os.ReadFile(file)
		require.NoError(t, err)
		_, _, err = a.removeLockHeldBy(cfg, holder, cfg.Stale, script.StopJobs)
		require.NoError(t, err)
	}
	taken, err := a.takeFreeLock(cfg, &LockInfo{Command: "older"}, false)
	require.NoError(t, err)
	return taken
}

func TestShareLine_SlotsGoInOrder(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	one, two := hold(t, cfg, slotsIn(repoDir, 2)), hold(t, cfg, slotsIn(otherDir, 2))
	third, fourth := slotsIn(thirdDir, 2), slotsIn(fourthDir, 2)
	first := lineUp(t, cfg, nil, third)
	second := lineUp(t, cfg, first, fourth)
	assert.Equal(t, WaitFull, refused(t, cfg, third, WithTicket(first)).Reason)

	require.NoError(t, two.Release())
	assert.Equal(t, WaitInLine, refused(t, cfg, fourth, WithTicket(second)).Reason)
	assert.Equal(t, WaitInLine, refused(t, cfg, slotsIn(otherDir, 2)).Reason, "without a ticket it's behind everyone")
	slot, _ := takeTurn(t, cfg, third, first).Slot()
	assert.Equal(t, 1, slot, "the one that came free")

	assert.Equal(t, WaitFull, refused(t, cfg, fourth, WithTicket(second)).Reason)
	require.NoError(t, one.Release())
	takeTurn(t, cfg, fourth, second)
	assert.Equal(t, map[string][]int{thirdDir: {1}, fourthDir: {0}}, onHost(t, cfg))
}

// A run waits for its directory although a slot is free. Nobody else has to wait
// for it meanwhile.
func TestShareLine_OthersPassARunWhoseDirectoryIsInUse(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	holder := hold(t, cfg, slotsIn(repoDir, 2))
	same, other := slotsIn(repoDir+"/sub", 2), slotsIn(otherDir, 2)
	first := lineUp(t, cfg, nil, same)
	second := lineUp(t, cfg, first, other)

	assert.Equal(t, WaitSameDir, refused(t, cfg, same, WithTicket(first)).Reason)
	passed := takeTurn(t, cfg, other, second)
	require.NoError(t, holder.Release())
	takeTurn(t, cfg, same, first)
	assert.False(t, passed.Lost())
}

// A run that needs the whole host gets it once the runs there are done. Those
// that came later can't keep it waiting forever.
func TestShareLine_RunForTheWholeHostGetsItsTurn(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	one, two := hold(t, cfg, slotsIn(repoDir, 4)), hold(t, cfg, slotsIn(otherDir, 4))
	benchmark, later := slotsIn(thirdDir, 4), slotsIn(fourthDir, 4)
	first := lineUp(t, cfg, nil, benchmark, WithExclusive(true))
	second := lineUp(t, cfg, first, later)

	for _, l := range []*Lock{one, two} {
		assert.Equal(t, WaitExclusive, refused(t, cfg, benchmark, WithExclusive(true), WithTicket(first)).Reason)
		wait := refused(t, cfg, later, WithTicket(second))
		assert.Equal(t, WaitInLine, wait.Reason)
		assert.Regexp(t, `because 'run in `+thirdDir+`' by \S+ \(pid \d+, this machine\) is ahead in line and needs the host to itself, and the host is in use: '`, wait.Describe("dev"))
		require.NoError(t, l.Release())
	}
	assert.Equal(t, WaitInLine, refused(t, cfg, later, WithTicket(second)).Reason)
	held := takeTurn(t, cfg, benchmark, first, WithExclusive(true))
	assert.Equal(t, WaitHeld, refused(t, cfg, later, WithTicket(second)).Reason)
	require.NoError(t, held.Release())
	takeTurn(t, cfg, later, second)
}

// It works the other way round too: a run for the whole host doesn't pass those
// that came before it for a slot.
func TestShareLine_RunForTheWholeHostWaitsItsTurn(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	sharing, benchmark := slotsIn(otherDir, 4), slotsIn(thirdDir, 4)
	first := lineUp(t, cfg, nil, sharing)
	second := lineUp(t, cfg, first, benchmark, WithExclusive(true))

	assert.Equal(t, WaitInLine, refused(t, cfg, benchmark, WithExclusive(true), WithTicket(second)).Reason)
	l := takeTurn(t, cfg, sharing, first)
	assert.Equal(t, WaitExclusive, refused(t, cfg, benchmark, WithExclusive(true), WithTicket(second)).Reason)
	require.NoError(t, l.Release())
	takeTurn(t, cfg, benchmark, second, WithExclusive(true))
}

// An older rr can only use an empty host, and it doesn't know anyone could share
// it. New runs let it have its turn.
func TestShareLine_OlderVersions(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	one, two := hold(t, cfg, slotsIn(repoDir, 4)), hold(t, cfg, slotsIn(otherDir, 4))
	ticket := olderTicket(t, cfg, thirdDir)
	assert.Equal(t, WaitInLine, refused(t, cfg, slotsIn(fourthDir, 4)).Reason)

	require.NoError(t, one.Release())
	assert.False(t, olderTries(t, cfg), "somebody is still there")
	require.NoError(t, two.Release())
	assert.Equal(t, WaitInLine, refused(t, cfg, slotsIn(fourthDir, 4)).Reason)
	require.True(t, olderTries(t, cfg), "the host is free when the last one leaves")
	require.NoError(t, os.Remove(ticket))

	wait := refused(t, cfg, slotsIn(fourthDir, 4))
	assert.Equal(t, WaitHeld, wait.Reason)
	assert.Equal(t, "older", wait.Holder().Command)
}

// An older rr takes a shared lock for one run's. As long as one of the runs is
// alive it has to look alive.
func TestShareLine_OlderVersionSeesALivingRun(t *testing.T) {
	defer SetHeartbeatIntervalForTesting(20 * time.Millisecond)()
	cfg, _ := freeLocalLock(t, time.Second)
	gone, alive := hold(t, cfg, slotsIn(repoDir, 4)), hold(t, cfg, slotsIn(otherDir, 4))
	group := filepath.Join(LockDir(cfg), "info.json")
	isFresh := func() bool {
		info, err := os.Stat(group)
		return err == nil && time.Since(info.ModTime()) < time.Minute
	}
	age(t, group, time.Hour)
	age(t, filepath.Join(gone.Dir, "info.json"), time.Hour)
	alive.StartHeartbeat()
	require.Eventually(t, isFresh, 10*time.Second, 5*time.Millisecond)
	assert.False(t, olderTries(t, cfg))

	require.NoError(t, alive.Release())
	age(t, group, time.Hour)
	assert.True(t, olderTries(t, cfg), "the other one has been gone for an hour")
	assert.True(t, gone.Lost())
	require.NoError(t, gone.Release())
	assert.Equal(t, "older", holderCommand(connIn(repoDir), cfg))
}

// The connection fails while a run joins the line. It asks for its place again with
// each try, and passes nobody until it has one.
func TestShareLine_AsksAgainForAPlace(t *testing.T) {
	tests := []struct {
		name     string
		fails    func(cmd string) bool
		failures int
		tries    int // how many it takes to get a place
	}{
		{"fails while it looks at the host", readsState, 1, 1},
		{"fails while it writes its ticket", joinsLine, 1, 1},
		{"fails again the next time", joinsLine, 2, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, _ := freeLocalLock(t, time.Second)
			one, two := hold(t, cfg, slotsIn(repoDir, 2)), hold(t, cfg, slotsIn(otherDir, 2))
			first := lineUp(t, cfg, nil, slotsIn(thirdDir, 2))
			conn, client := scriptedConn(fourthDir)
			conn.Host.Slots = slotsIn(fourthDir, 2).Host.Slots
			failures := 0
			client.before = func(cmd string) {
				client.lost = failures < tt.failures && tt.fails(cmd)
				if client.lost {
					failures++
				}
			}
			ticket := JoinQueue(t.Context(), conn, cfg, "make test")
			ahead, _ := parseTicketName(first.name)
			ticket.after = ahead.epoch // tickets of one second are in any order

			require.NoError(t, two.Release())
			for range tt.tries {
				require.Empty(t, ticket.name)
				assert.Equal(t, WaitInLine, refused(t, cfg, conn, WithTicket(ticket)).Reason)
			}

			state, err := background(connIn(repoDir)).readHostState(cfg, "/", nil, true)
			require.NoError(t, err)
			require.Len(t, state.tickets, 2)
			assert.Equal(t, ticket.name, state.tickets[1].name)
			waits := state.tickets[1].run
			assert.Equal(t, QueuedRun{Command: "make test", Slots: 2, RealDir: fourthDir},
				QueuedRun{Command: waits.Command, Slots: waits.Slots, RealDir: waits.RealDir})

			takeTurn(t, cfg, slotsIn(thirdDir, 2), first)
			require.NoError(t, one.Release())
			assert.Equal(t, WaitInLine, refused(t, cfg, slotsIn("/srv/rr/fifth", 2)).Reason, "it's behind the one that asked again")
			takeTurn(t, cfg, conn, ticket)
			assert.Empty(t, queued(t, cfg))
		})
	}
}

// A ticket without content would pass for an older rr's, which needs the whole
// host, so the runs there would all make way for it. Here the host ends the
// command at its first write to a file, which leaves what others can see then.
func TestShareLine_TicketIsNeverThereHalfWritten(t *testing.T) {
	inEachShell(t, func(t *testing.T, shell string) {
		s := newSharing(t, shell)
		l := hold(t, s.cfg, slotsIn(repoDir, 2))
		conn := startingWith("ulimit -f 0\n", s.asker(otherDir)).conn
		conn.Host.Slots = slotsIn(otherDir, 2).Host.Slots

		assert.Empty(t, JoinQueue(t.Context(), conn, s.cfg, "make test").name)

		assert.Empty(t, queued(t, s.cfg))
		demand, err := l.Demand(t.Context())
		require.NoError(t, err)
		assert.Equal(t, DemandNone, demand)
	})
}

// A run that needs the whole host still has all of it after it let others in, also
// where its config would let it share.
func TestShareLine_ExclusiveRunComesBackExclusive(t *testing.T) {
	defer SetRetryIntervalForTesting(20 * time.Millisecond)()
	cfg, _ := freeLocalLock(t, time.Second)
	l := hold(t, cfg, slotsIn(repoDir, 2), WithExclusive(true))
	sharer := slotsIn(otherDir, 2)
	ticket := lineUp(t, cfg, nil, sharer)

	yielded, err := l.Yield(t.Context(), cfg, WithWaitFunc(func(Wait) {
		turn := takeTurn(t, cfg, sharer, ticket)
		assert.True(t, turn.Shared())
		assert.NoError(t, turn.Release())
	}))

	require.NoError(t, err)
	require.True(t, yielded)
	assert.False(t, l.Shared())
	slot, slots := l.Slot()
	assert.Equal(t, []int{0, 1}, []int{slot, slots})
	assert.Equal(t, WaitHeld, refused(t, cfg, sharer).Reason)
}

// What a run that shares the host gives up between its tasks depends on who
// waits for it.
func TestShareLine_Yield(t *testing.T) {
	defer SetRetryIntervalForTesting(20 * time.Millisecond)()
	tests := []struct {
		name    string
		others  []string // the directories of runs that share the host
		extra   bool     // this run has a second slot
		waits   string   // the directory of the run in line; "" for nobody
		slots   int      // and how many slots its config gives the host
		whole   bool
		yielded bool
	}{
		{name: "nobody waits", others: []string{otherDir}},
		{name: "a run for the whole host", waits: thirdDir, slots: 2, whole: true, yielded: true},
		{name: "a run with one slot", waits: thirdDir, slots: 1, yielded: true},
		{name: "a run for a slot, all taken", others: []string{otherDir}, waits: thirdDir, slots: 2, yielded: true},
		{name: "a run for a slot, this one has both", extra: true, waits: thirdDir, slots: 2, yielded: true},
		{name: "a run for a slot, one is free", waits: thirdDir, slots: 2},
		{name: "a run of its directory", others: []string{otherDir}, waits: repoDir, slots: 2},
		{name: "a run inside its directory", others: []string{otherDir}, waits: repoDir + "/sub", slots: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, _ := freeLocalLock(t, time.Second)
			l := hold(t, cfg, slotsIn(repoDir, 2))
			for _, dir := range tt.others {
				hold(t, cfg, slotsIn(dir, 2))
			}
			if tt.extra {
				_, ok, err := l.AddSlot(t.Context())
				require.NoError(t, err)
				require.True(t, ok)
			}
			var ticket *Ticket
			if tt.waits != "" {
				ticket = lineUp(t, cfg, nil, slotsIn(tt.waits, tt.slots), WithExclusive(tt.whole))
			}
			had := 0
			useTurn := func() {
				had++
				turn := takeTurn(t, cfg, slotsIn(tt.waits, tt.slots), ticket, WithExclusive(tt.whole))
				assert.NoError(t, turn.Release())
			}

			yielded, err := l.Yield(t.Context(), cfg, WithWaitFunc(func(Wait) { useTurn() }))

			require.NoError(t, err)
			assert.Equal(t, tt.yielded, yielded)
			assert.False(t, l.Lost())
			assert.Len(t, onHost(t, cfg)[repoDir], 1)
			assert.Empty(t, resumeTickets(cfg))
			if tt.extra {
				useTurn() // there was room for both, so nobody had to wait
			}
			if tt.yielded {
				assert.Equal(t, 1, had)
			} else {
				assert.Zero(t, had)
			}
		})
	}
}

// A run that let others in comes back to its files as it left them: no run of its
// directory, or of one inside or around it, gets in before it.
func TestShareLine_YieldKeepsItsDirectory(t *testing.T) {
	defer SetRetryIntervalForTesting(20 * time.Millisecond)()
	cfg, _ := freeLocalLock(t, time.Second)
	l := hold(t, cfg, slotsIn(repoDir, 2))
	l.StartHeartbeat()
	require.NoError(t, l.SetJobPGID(4242))
	hold(t, cfg, slotsIn(otherDir, 2))
	ticket := lineUp(t, cfg, nil, slotsIn(thirdDir, 2))

	yielded, err := l.Yield(t.Context(), cfg, WithWaitFunc(func(wait Wait) {
		assert.Equal(t, WaitInLine, wait.Reason)
		if assert.Len(t, wait.Ahead, 1, "the run it lets in is named before that one has the host") {
			assert.Equal(t, "run in "+thirdDir, wait.Ahead[0].Command)
		}
		assert.Equal(t, 2, wait.HostSlots)
		assert.NotContains(t, onHost(t, cfg), repoDir)
		for _, dir := range []string{repoDir, repoDir + "/sub", "/srv/rr"} {
			assert.Equal(t, WaitSameDir, refused(t, cfg, slotsIn(dir, 2)).Reason, dir)
		}
		turn := takeTurn(t, cfg, slotsIn(thirdDir, 2), ticket)
		assert.NoError(t, turn.Release())
	}))

	require.NoError(t, err)
	assert.True(t, yielded)
	assert.True(t, l.heartbeatRunning())
	assert.Empty(t, l.Info.Jobs)
	assert.Equal(t, 0, l.Info.JobPGID)
	assert.Equal(t, WaitSameDir, refused(t, cfg, slotsIn(repoDir, 2)).Reason)
	require.NoError(t, l.Release())
	assert.Equal(t, map[string][]int{otherDir: {1}}, onHost(t, cfg))
}

// For every reason to wait, a wait can end in two ways without the host: the
// user stops rr, or it takes too long.
func TestShareLine_WaitEndsWithoutTheHost(t *testing.T) {
	defer SetRetryIntervalForTesting(20 * time.Millisecond)()
	share := func(dir string, slots int) func(*testing.T, config.LockConfig) {
		return func(t *testing.T, cfg config.LockConfig) { hold(t, cfg, slotsIn(dir, slots)) }
	}
	tests := []struct {
		reason WaitReason
		there  []func(*testing.T, config.LockConfig)
		comes  *host.Connection
		whole  bool
		says   string
		advice string
	}{
		{WaitHeld, []func(*testing.T, config.LockConfig){share(otherDir, 1)}, slotsIn(repoDir, 2), false,
			"the lock on dev: ", "run 'rr unlock dev' if it's stuck"},
		{WaitFull, []func(*testing.T, config.LockConfig){share(otherDir, 2), share(thirdDir, 2)}, slotsIn(repoDir, 2), false,
			"no slot came free on dev, which has all 2 in use: ", "'rr unlock dev --slot N' releases that one. Without --slot it releases all of them"},
		{WaitSameDir, []func(*testing.T, config.LockConfig){share(repoDir, 2)}, slotsIn(repoDir, 2), false,
			"another run on dev is still using " + repoDir, "Runs in the same directory take turns"},
		{WaitSlotsValue, []func(*testing.T, config.LockConfig){share(otherDir, 4)}, slotsIn(repoDir, 2), false,
			"dev never got empty. It's shared at slots: 4 and this run has slots: 2", "Set the same slots for dev in ~/.rr/config.yaml on every machine"},
		{WaitExclusive, []func(*testing.T, config.LockConfig){share(otherDir, 2)}, slotsIn(repoDir, 2), true,
			"dev never got empty. This run needs all of it and others share its 2 slots", "leave out --exclusive"},
		{WaitInLine, []func(*testing.T, config.LockConfig){func(t *testing.T, cfg config.LockConfig) { olderTicket(t, cfg, thirdDir) }}, slotsIn(repoDir, 2), false,
			"it's still not this run's turn on dev, because 'older' by sam@box (pid 7) is ahead in line and needs the host to itself", "Wait for its turn"},
	}
	for _, tt := range tests {
		for _, stopped := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/stopped=%t", tt.reason, stopped), func(t *testing.T) {
				cfg, _ := freeLocalLock(t, 50*time.Millisecond)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if stopped {
					cfg.Timeout = time.Hour
				}
				for _, there := range tt.there {
					there(t, cfg)
				}
				before := onHost(t, cfg)
				var waits []WaitReason
				_, err := Acquire(tt.comes, cfg, "late", WithExclusive(tt.whole), WithContext(ctx), WithWaitFunc(func(wait Wait) {
					waits = append(waits, wait.Reason)
					if stopped {
						cancel()
					}
				}))

				assert.Equal(t, []WaitReason{tt.reason}, waits, "it's told once")
				assert.Equal(t, before, onHost(t, cfg))
				left, globErr := filepath.Glob(filepath.Join(on(cfg).QueueDir(), "*"))
				require.NoError(t, globErr)
				if tt.reason == WaitInLine {
					assert.Len(t, left, 1, "the older rr's")
				} else {
					assert.Empty(t, left)
				}
				if stopped {
					assert.ErrorIs(t, err, context.Canceled)
					assert.True(t, errors.IsCode(err, errors.ErrInterrupted), "got %v", err)
					return
				}
				assert.True(t, errors.IsCode(err, errors.ErrLock), "got %v", err)
				assert.ErrorContains(t, err, "Lock timeout after 50ms: "+tt.says)
				assert.ErrorContains(t, err, tt.advice)
				if tt.reason != WaitHeld && tt.reason != WaitFull {
					assert.NotContains(t, err.Error(), "rr unlock")
				}
			})
		}
	}
}

// Ctrl+C while a run that yielded waits for its turn. It doesn't have the host
// then, and there's nothing of it left.
func TestShareLine_StoppedWhileItYields(t *testing.T) {
	defer SetRetryIntervalForTesting(20 * time.Millisecond)()
	cfg, _ := freeLocalLock(t, time.Second)
	l := hold(t, cfg, slotsIn(repoDir, 2))
	other := hold(t, cfg, slotsIn(otherDir, 2))
	lineUp(t, cfg, nil, slotsIn(thirdDir, 2), WithExclusive(true))

	ctx, cancel := context.WithCancel(t.Context())
	yielded, err := l.Yield(ctx, cfg, WithWaitFunc(func(Wait) { cancel() }))
	assert.True(t, yielded)
	assert.True(t, errors.IsCode(err, errors.ErrInterrupted), "got %v", err)
	assert.Empty(t, resumeTickets(cfg))
	require.NoError(t, l.Release())
	assert.Equal(t, map[string][]int{otherDir: {1}}, onHost(t, cfg))
	assert.False(t, other.Lost())
}

// A run for a whole host that waits on several counts on one of them. On the
// others, new runs may join those that share the host.
func TestShareLine_TicketThatCountsOnAnotherHost(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	holder := hold(t, cfg, slotsIn(otherDir, 4))
	benchmark, later := slotsIn(repoDir, 4), slotsIn(thirdDir, 4)
	ticket := lineUp(t, cfg, nil, benchmark, WithExclusive(true))
	poll := func() WaitReason {
		return refused(t, cfg, benchmark, WithExclusive(true), WithTicket(ticket)).Reason
	}
	assert.Equal(t, WaitInLine, refused(t, cfg, later).Reason)

	ticket.CountOn(false)
	assert.Equal(t, WaitInLine, refused(t, cfg, later).Reason, "the host hasn't heard yet")
	assert.Equal(t, WaitExclusive, poll())
	joined := hold(t, cfg, later)

	ticket.CountOn(true)
	assert.Equal(t, WaitExclusive, poll())
	assert.Equal(t, WaitInLine, refused(t, cfg, slotsIn(fourthDir, 4)).Reason)

	// An empty host is worth having in any case, so there it always counts.
	ticket.CountOn(false)
	assert.Equal(t, WaitExclusive, poll())
	require.NoError(t, joined.Release())
	require.NoError(t, holder.Release())
	assert.Equal(t, WaitInLine, refused(t, cfg, later).Reason)
	takeTurn(t, cfg, benchmark, ticket, WithExclusive(true))

	(*Ticket)(nil).CountOn(false)
}
