package lock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	rrerrors "github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
)

// holdLock takes the lock for a run called "gate" in conn's directory.
func holdLock(t *testing.T, conn *host.Connection, cfg config.LockConfig) *Lock {
	t.Helper()
	held, err := TryAcquire(conn, cfg, "gate")
	require.NoError(t, err)
	t.Cleanup(func() {
		held.StopHeartbeat()
		_ = held.Release()
	})
	return held
}

// holderCommand returns the command of the run that holds the lock, or "".
func holderCommand(conn *host.Connection, cfg config.LockConfig) string {
	if info := GetLockInfo(conn, cfg); info != nil {
		return info.Command
	}
	return ""
}

// resumeTickets returns the queue's tickets of runs that yielded.
func resumeTickets(cfg config.LockConfig) []string {
	names, _ := filepath.Glob(filepath.Join(queueDir(cfg), "*-r*"))
	return names
}

// useHost takes the lock with ticket, as a waiting run does on its next poll,
// and gives both up again.
func useHost(t *testing.T, conn *host.Connection, cfg config.LockConfig, ticket *Ticket) {
	t.Helper()
	held, err := TryAcquire(conn, cfg, "waiter", WithTicket(ticket))
	if assert.NoError(t, err, "the waiting run gets the host") {
		ticket.Leave(t.Context())
		assert.NoError(t, held.Release())
	}
}

// Yield keeps the lock, and never lets go of it on the way, when no run could
// use the host in the meantime.
func TestYield_KeepsTheLockWhenNobodyElseCouldUseIt(t *testing.T) {
	tests := []struct {
		name  string
		queue map[string]time.Duration // ticket name to age
	}{
		{"empty queue", nil},
		{"only its own directory waits", map[string]time.Duration{"1000000001-7-aaaaaaaa-w644870f4": 0}},
		{"the waiting run is dead", map[string]time.Duration{"1000000001-8-bbbbbbbb-w045ad805": time.Minute}},
		{"an older rr is stuck behind its own directory", map[string]time.Duration{
			"1000000001-7-aaaaaaaa-w644870f4": 0,
			"1000000002-9-cccccccc":           0,
		}},
		{"garbage in the queue", map[string]time.Duration{"notes.txt": 0}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, _ := freeLocalLock(t, time.Second)
			conn, client := scriptedConn(repoDir)
			held := holdLock(t, conn, cfg)
			infoBefore := *held.Info
			for name, age := range tt.queue {
				writeTicket(t, cfg, name, "{}")
				refreshed := time.Now().Add(-age)
				require.NoError(t, os.Chtimes(filepath.Join(queueDir(cfg), name), refreshed, refreshed))
			}
			client.after = func(cmd string) { assert.DirExists(t, LockDir(cfg), "after %s", cmd) }

			yielded, err := held.Yield(context.Background(), cfg)
			require.NoError(t, err)
			assert.False(t, yielded)
			assert.Empty(t, resumeTickets(cfg))
			assert.Equal(t, infoBefore, *held.Info)
			client.after = nil
			require.NoError(t, held.Release())
			assert.False(t, IsLocked(conn, cfg), "it was still this run's lock to release")
		})
	}
}

// Every kind of run from another directory gets the host: one waiting for its
// first turn, one resuming, one from an rr that doesn't say where it runs,
// and one that joined in this very second.
func TestYield_WaitsForRunsFromOtherDirectories(t *testing.T) {
	for name, ticketName := range map[string]string{
		"first turn":  "1000000001-8-bbbbbbbb-w045ad805",
		"resuming":    "1000000001-8-bbbbbbbb-r045ad805",
		"older rr":    "1000000001-8-bbbbbbbb",
		"same second": fmt.Sprintf("%d-99999999-ffffffff-w045ad805", time.Now().Unix()+5),
	} {
		t.Run(name, func(t *testing.T) {
			defer SetRetryIntervalForTesting(20 * time.Millisecond)()
			cfg, _ := freeLocalLock(t, time.Second)
			conn := connIn(repoDir)
			held := holdLock(t, conn, cfg)
			writeTicket(t, cfg, ticketName, "{}")

			waits := 0
			yielded, err := held.Yield(context.Background(), cfg, WithWaitFunc(func(holder *LockInfo) {
				waits++
				assert.Nil(t, holder, "the host is free, and the other run is next")
				assert.False(t, IsLocked(conn, cfg))
				assert.NoError(t, os.Remove(filepath.Join(queueDir(cfg), ticketName)))
			}))
			require.NoError(t, err)
			assert.True(t, yielded)
			assert.Equal(t, 1, waits)
			assert.Equal(t, "gate", holderCommand(conn, cfg))
			assert.Empty(t, queued(t, cfg))
		})
	}
}

// At every moment of a yield, either the run holds the host or its ticket
// says it's coming back. In a gap between the two, another run of its
// directory would take the host. One that waited longer than anyone doesn't.
func TestYield_ItsDirectoryStaysReserved(t *testing.T) {
	defer SetRetryIntervalForTesting(20 * time.Millisecond)()
	cfg, _ := freeLocalLock(t, 10*time.Second)
	conn, client := scriptedConn(repoDir)
	held := holdLock(t, conn, cfg)
	writeTicket(t, cfg, "1000000001-7-aaaaaaaa-w644870f4", "{}")
	sameDir := &Ticket{conn: connIn(repoDir), dir: queueDir(cfg), name: "1000000001-7-aaaaaaaa-w644870f4", content: "{}"}
	other := connIn(otherDir)
	waiter := JoinQueue(t.Context(), other, cfg, "waiter", nil)

	reserved := func(cmd string) {
		assert.True(t, len(resumeTickets(cfg)) == 1 || holderCommand(other, cfg) == "gate",
			"neither held nor queued around: %s", cmd)
	}
	client.before, client.after = reserved, reserved
	yielded, err := held.Yield(context.Background(), cfg, WithWaitFunc(func(*LockInfo) {
		_, err := TryAcquire(connIn(repoDir), cfg, "same directory", WithTicket(sameDir))
		assert.ErrorIs(t, err, ErrLocked, "with a ticket at the front")
		_, err = TryAcquire(connIn(repoDir), cfg, "same directory")
		assert.ErrorIs(t, err, ErrLocked, "just arrived")
		useHost(t, other, cfg, waiter)
	}))
	client.before, client.after = nil, nil

	require.NoError(t, err)
	assert.True(t, yielded)
	assert.Equal(t, "gate", holderCommand(conn, cfg))
	assert.Equal(t, []string{sameDir.name}, queued(t, cfg), "the other run of this directory keeps its place")

	require.NoError(t, held.Release())
	next, err := TryAcquire(connIn(repoDir), cfg, "same directory", WithTicket(sameDir))
	require.NoError(t, err, "its turn comes once the gate is done")
	require.NoError(t, next.Release())
}

// While it waits to come back, the run is listed as one that's resuming.
func TestYield_ListedAsResuming(t *testing.T) {
	defer SetRetryIntervalForTesting(20 * time.Millisecond)()
	cfg, _ := freeLocalLock(t, time.Second)
	conn := connIn(repoDir)
	held := holdLock(t, conn, cfg)
	other := connIn(otherDir)
	waiter := JoinQueue(t.Context(), other, cfg, "waiter", nil)

	var runs []QueuedRun
	_, err := held.Yield(context.Background(), cfg, WithWaitFunc(func(*LockInfo) {
		var listErr error
		runs, listErr = ListQueue(other, cfg)
		assert.NoError(t, listErr)
		useHost(t, other, cfg, waiter)
	}))
	require.NoError(t, err)

	require.Len(t, runs, 2)
	assert.Equal(t, "waiter", runs[0].Command)
	assert.False(t, runs[0].Resuming)
	assert.WithinDuration(t, time.Now(), runs[1].Since, time.Minute)
	runs[1].Since = time.Time{}
	assert.Equal(t, QueuedRun{
		User: currentUser(), Hostname: held.Info.Hostname, Command: "gate",
		Dir: repoDir, PID: os.Getpid(), Resuming: true,
	}, runs[1])
}

// Afterwards the same *Lock is the held lock: what holds it can still update
// it, record a job in it, keep it alive and release it.
func TestYield_SameLockKeepsWorking(t *testing.T) {
	for _, heartbeat := range []bool{true, false} {
		t.Run(fmt.Sprintf("heartbeat=%v", heartbeat), func(t *testing.T) {
			defer SetRetryIntervalForTesting(20 * time.Millisecond)()
			cfg, _ := freeLocalLock(t, time.Second)
			conn := connIn(repoDir)
			held := holdLock(t, conn, cfg)
			if heartbeat {
				held.StartHeartbeat()
			}
			require.NoError(t, held.UpdateCommand("shard 1"))
			require.NoError(t, held.SetJobPGID(4242))
			started := held.Info.Started
			other := connIn(otherDir)
			waiter := JoinQueue(t.Context(), other, cfg, "waiter", nil)

			yielded, err := held.Yield(context.Background(), cfg, WithWaitFunc(func(*LockInfo) {
				useHost(t, other, cfg, waiter)
			}))
			require.NoError(t, err)
			require.True(t, yielded)

			assert.Equal(t, heartbeat, held.heartbeatRunning())
			onHost := GetLockInfo(conn, cfg)
			require.NotNil(t, onHost)
			assert.Equal(t, "shard 1", onHost.Command)
			assert.Equal(t, repoDir, onHost.Dir)
			assert.Zero(t, onHost.JobPGID, "that job is over")
			assert.True(t, onHost.JobStarted.IsZero())
			assert.True(t, onHost.Started.After(started), "held since it came back")

			require.NoError(t, held.UpdateCommand("shard 2"))
			require.NoError(t, held.SetJobPGID(4343))
			onHost = GetLockInfo(conn, cfg)
			require.NotNil(t, onHost)
			assert.Equal(t, "shard 2", onHost.Command)
			assert.Equal(t, 4343, onHost.JobPGID)

			require.NoError(t, held.Release())
			assert.False(t, IsLocked(conn, cfg))
			assert.False(t, held.heartbeatRunning())
		})
	}
}

// The queue can turn unwritable after the run saw who waits. Without a
// ticket nothing would keep its directory reserved, so it keeps the lock.
func TestYield_KeepsTheLockWithoutATicket(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	conn, client := scriptedConn(repoDir)
	held := holdLock(t, conn, cfg)
	writeTicket(t, cfg, "1000000001-8-bbbbbbbb-w045ad805", "{}")
	client.after = func(string) {
		require.NoError(t, os.RemoveAll(queueDir(cfg)))
		require.NoError(t, os.WriteFile(queueDir(cfg), nil, 0o644))
	}

	yielded, err := held.Yield(context.Background(), cfg)
	require.NoError(t, err)
	assert.False(t, yielded)
	assert.Equal(t, "gate", holderCommand(conn, cfg))
}

// A yield that ends early leaves the host to the run that has it now, and
// leaves no ticket to hold up others. Its own Release is then a no-op.
func TestYield_StopsWithoutTheHost(t *testing.T) {
	// The lock wait of this config is far shorter than the other run's turn:
	// it isn't the limit for coming back.
	const lockTimeout = time.Nanosecond

	tests := []struct {
		name     string
		wantCode string
		stop     func(cancel context.CancelFunc)
		limit    time.Duration
	}{
		{"cancelled", rrerrors.ErrInterrupted, func(cancel context.CancelFunc) { cancel() }, time.Hour},
		{"never its turn again", rrerrors.ErrLock, func(context.CancelFunc) {}, 300 * time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer SetRetryIntervalForTesting(20 * time.Millisecond)()
			defer func(limit time.Duration) { resumeWaitLimit = limit }(resumeWaitLimit)
			resumeWaitLimit = tt.limit
			cfg, _ := freeLocalLock(t, lockTimeout)
			conn := connIn(repoDir)
			held := holdLock(t, conn, cfg)
			held.StartHeartbeat()
			other := connIn(otherDir)
			waiter := JoinQueue(t.Context(), other, cfg, "waiter", nil)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			yielded, err := held.Yield(ctx, cfg, WithWaitFunc(func(*LockInfo) {
				next, err := TryAcquire(other, cfg, "waiter", WithTicket(waiter))
				if assert.NoError(t, err) {
					waiter.Leave(t.Context())
					t.Cleanup(func() { _ = next.Release() })
				}
				tt.stop(cancel)
			}))
			require.True(t, rrerrors.IsCode(err, tt.wantCode), "got %v", err)
			assert.True(t, yielded)
			assert.Empty(t, queued(t, cfg))
			assert.False(t, held.heartbeatRunning())

			require.NoError(t, held.UpdateCommand("late"))
			require.NoError(t, held.Release())
			assert.Equal(t, "waiter", holderCommand(conn, cfg))

			_, err = held.Yield(context.Background(), cfg)
			require.True(t, rrerrors.IsCode(err, rrerrors.ErrLockFailed), "there's nothing left to yield: %v", err)
		})
	}
}

// If the lock can't be removed, nobody was let in. The run hears about it,
// its ticket is gone, and a later Release tries again.
func TestYield_FailedReleaseCanBeRetried(t *testing.T) {
	cfg, _ := freeLocalLock(t, time.Second)
	conn, client := scriptedConn(repoDir)
	held := holdLock(t, conn, cfg)
	other := connIn(otherDir)
	waiter := JoinQueue(t.Context(), other, cfg, "waiter", nil)
	client.refuse = removesLock

	yielded, err := held.Yield(context.Background(), cfg)
	require.True(t, rrerrors.IsCode(err, rrerrors.ErrLockFailed), "got %v", err)
	assert.False(t, yielded)
	assert.Equal(t, []string{waiter.name}, queued(t, cfg))
	assert.True(t, IsLocked(conn, cfg))

	client.refuse = nil
	require.NoError(t, held.Release())
	assert.False(t, IsLocked(conn, cfg))
}

// Without a lock, as when locking is off, there's nothing to yield.
func TestYield_NoLock(t *testing.T) {
	var none *Lock
	yielded, err := none.Yield(context.Background(), config.LockConfig{})
	require.NoError(t, err)
	assert.False(t, yielded)
}

// Runs from three directories, two in each, take turns on one host and yield
// between their shards. No two ever have the host at once, a directory's
// second run starts only after its first is done, and they all finish.
func TestYield_ManyRunsShareAHost(t *testing.T) {
	defer SetRetryIntervalForTesting(10 * time.Millisecond)()
	cfg, _ := freeLocalLock(t, time.Minute)
	const shards = 3

	var onHost atomic.Int32
	var mu sync.Mutex
	order := make(map[string][]string) // directory to the run of each shard, in order
	var yields atomic.Int32

	run := func(dir, name string) error {
		held, err := Acquire(connIn(dir), cfg, name)
		if err != nil {
			return err
		}
		for shard := range shards {
			if n := onHost.Add(1); n != 1 {
				return fmt.Errorf("%s: %d runs on the host at once", name, n)
			}
			mu.Lock()
			order[dir] = append(order[dir], name)
			mu.Unlock()
			time.Sleep(2 * time.Millisecond) // a shard takes a moment, so an overlap shows
			onHost.Add(-1)
			if shard == shards-1 {
				break
			}
			yielded, err := held.Yield(context.Background(), cfg)
			if err != nil {
				return err
			}
			if yielded {
				yields.Add(1)
			}
		}
		return held.Release()
	}

	dirs := []string{repoDir, otherDir, thirdDir}
	results := make(chan error)
	for _, dir := range dirs {
		for _, name := range []string{"first", "second"} {
			go func() { results <- run(dir, name) }()
		}
	}
	var failures []error
	for range 2 * len(dirs) {
		select {
		case err := <-results:
			failures = append(failures, err)
		case <-time.After(90 * time.Second):
			t.Fatal("the runs are stuck waiting on each other")
		}
	}
	require.NoError(t, errors.Join(failures...))

	for _, dir := range dirs {
		require.Len(t, order[dir], 2*shards)
		for i, name := range order[dir] {
			assert.Equal(t, order[dir][i/shards*shards], name, "%s: a run's shards aren't mixed with another's: %v", dir, order[dir])
		}
		assert.NotEqual(t, order[dir][0], order[dir][shards])
	}
	assert.Positive(t, yields.Load(), "runs from other directories got the host in between")
	assert.Empty(t, queued(t, cfg))
}

// The run's lock was stolen while its machine slept. Its yield leaves the new
// holder's lock alone and waits in line, also when nobody else is queued, and
// says it gave the host up so the caller checks its files.
func TestYield_AfterItsLockWasStolen(t *testing.T) {
	for _, othersQueued := range []bool{true, false} {
		t.Run(fmt.Sprintf("others queued=%v", othersQueued), func(t *testing.T) {
			defer SetRetryIntervalForTesting(20 * time.Millisecond)()
			cfg, _ := freeLocalLock(t, 10*time.Second)
			conn, third := connIn(repoDir), connIn(thirdDir)
			sleeper := holdLock(t, conn, cfg)
			thief := stealStale(t, connIn(otherDir), cfg, "thief")
			var queuedRun *Ticket
			if othersQueued {
				queuedRun = JoinQueue(t.Context(), third, cfg, "third", nil)
			}

			waits := 0
			yielded, err := sleeper.Yield(context.Background(), cfg, WithWaitFunc(func(holder *LockInfo) {
				waits++
				if assert.NotNil(t, holder) {
					assert.Equal(t, "thief", holder.Command)
				}
				assert.Len(t, resumeTickets(cfg), 1)
				if othersQueued {
					_, err := TryAcquire(third, cfg, "third", WithTicket(queuedRun))
					assert.ErrorIs(t, err, ErrLocked, "the thief is still running")
				}
				assert.NoError(t, thief.Release())
				if othersQueued {
					useHost(t, third, cfg, queuedRun)
				}
			}))
			require.NoError(t, err)
			assert.True(t, yielded)
			assert.Equal(t, 1, waits)
			assert.Equal(t, "gate", holderCommand(conn, cfg))
			assert.Empty(t, queued(t, cfg))
			require.NoError(t, sleeper.Release())
			assert.NoDirExists(t, LockDir(cfg))
		})
	}
}

// With its lock stolen the run has nothing to keep, so trouble with the queue
// doesn't make it carry on next to the thief.
func TestYield_AfterItsLockWasStolenWithoutAQueue(t *testing.T) {
	t.Run("queue can't be written", func(t *testing.T) {
		defer SetRetryIntervalForTesting(20 * time.Millisecond)()
		cfg, _ := freeLocalLock(t, 10*time.Second)
		conn := connIn(repoDir)
		sleeper := holdLock(t, conn, cfg)
		thief := stealStale(t, connIn(otherDir), cfg, "thief")
		require.NoError(t, os.WriteFile(queueDir(cfg), nil, 0o644), "a file where the dir goes")

		yielded, err := sleeper.Yield(context.Background(), cfg, WithWaitFunc(func(*LockInfo) {
			assert.Equal(t, "thief", holderCommand(conn, cfg))
			assert.NoError(t, thief.Release())
		}))
		require.NoError(t, err)
		assert.True(t, yielded)
		assert.Equal(t, "gate", holderCommand(conn, cfg))
	})

	t.Run("connection lost", func(t *testing.T) {
		cfg, _ := freeLocalLock(t, time.Second)
		conn, client := scriptedConn(repoDir)
		sleeper := holdLock(t, conn, cfg)
		stealStale(t, connIn(otherDir), cfg, "thief")
		client.after = func(string) { client.lost = true }

		_, err := sleeper.Yield(context.Background(), cfg)
		require.True(t, rrerrors.IsCode(err, rrerrors.ErrSSH), "got %v", err)
		assert.Equal(t, "thief", holderCommand(connIn(repoDir), cfg))
	})
}

// A waiting run named an hour ahead joined before the host's clock was set
// back. The resume ticket keeps to the clock as it is now: named after the
// other one, every run that arrives in the next hour would go first.
func TestYield_IgnoresTicketsFromBeforeTheClockWasSetBack(t *testing.T) {
	defer SetRetryIntervalForTesting(20 * time.Millisecond)()
	cfg, _ := freeLocalLock(t, time.Second)
	conn, client := scriptedConn(repoDir)
	held := holdLock(t, conn, cfg)
	now := time.Now().Unix()
	writeTicket(t, cfg, fmt.Sprintf("%d-8-bbbbbbbb-w045ad805", now+3600), "{}")
	var resumeTicket string
	client.after = func(string) {
		if names := resumeTickets(cfg); len(names) == 1 {
			resumeTicket = filepath.Base(names[0])
		}
	}

	_, err := held.Yield(context.Background(), cfg)
	client.after = nil
	require.NoError(t, err)
	place, ok := parseTicketName(resumeTicket)
	require.True(t, ok, "resume ticket: %q", resumeTicket)
	assert.InDelta(t, now, place.epoch, 60)
}

// A run let in by a yield can die too. Taking its lock over is reported.
func TestYield_WarnsAboutAStolenLock(t *testing.T) {
	defer SetRetryIntervalForTesting(20 * time.Millisecond)()
	cfg, _ := freeLocalLock(t, time.Second)
	held := holdLock(t, connIn(repoDir), cfg)
	other := connIn(otherDir)
	waiter := JoinQueue(t.Context(), other, cfg, "waiter", nil)

	var warnings []string
	yielded, err := held.Yield(context.Background(), cfg,
		WithWarnFunc(func(msg string) { warnings = append(warnings, msg) }),
		WithWaitFunc(func(*LockInfo) {
			_, err := TryAcquire(other, cfg, "waiter", WithTicket(waiter))
			assert.NoError(t, err)
			waiter.Leave(t.Context())
			makeStale(t, cfg)
		}))
	require.NoError(t, err)
	assert.True(t, yielded)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "stealing stale lock on dev")
}

// The ctx argument decides when a yield stops, whatever WithContext says. The
// error says so in words that fit a run that already did some work.
func TestYield_StopsWithItsContextArgument(t *testing.T) {
	defer SetRetryIntervalForTesting(20 * time.Millisecond)()
	cancelled, cancelNow := context.WithCancel(context.Background())
	cancelNow()

	t.Run("cancelled argument", func(t *testing.T) {
		defer func(limit time.Duration) { resumeWaitLimit = limit }(resumeWaitLimit)
		resumeWaitLimit = time.Second // a yield that ignores the argument ends with ErrLock
		cfg, _ := freeLocalLock(t, time.Second)
		held := holdLock(t, connIn(repoDir), cfg)
		writeTicket(t, cfg, "1000000001-8-bbbbbbbb-w045ad805", "{}")

		_, err := held.Yield(cancelled, cfg, WithContext(context.Background()))
		require.True(t, rrerrors.IsCode(err, rrerrors.ErrInterrupted), "got %v", err)
		require.ErrorIs(t, err, context.Canceled)
		var rrErr *rrerrors.Error
		require.ErrorAs(t, err, &rrErr)
		assert.Equal(t, "Stopped while waiting to get dev back", rrErr.Message)
		assert.Equal(t, "Tasks that finished before this keep their results.", rrErr.Suggestion)
		assert.Contains(t, err.Error(), "rr was stopped")
	})

	t.Run("cancelled option", func(t *testing.T) {
		cfg, _ := freeLocalLock(t, time.Second)
		held := holdLock(t, connIn(repoDir), cfg)
		other := connIn(otherDir)
		waiter := JoinQueue(t.Context(), other, cfg, "waiter", nil)

		yielded, err := held.Yield(context.Background(), cfg, WithContext(cancelled),
			WithWaitFunc(func(*LockInfo) { useHost(t, other, cfg, waiter) }))
		require.NoError(t, err)
		assert.True(t, yielded)
	})
}
