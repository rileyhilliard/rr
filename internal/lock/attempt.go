package lock

// How a run gets a host: one try at it, and the wait that repeats tries.

import (
	stderrors "errors"
	"path/filepath"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// grant is what a run got of a host.
type grant struct {
	dir      string // where its info.json and jobs are
	slots    []int  // the slots it has; nil when it has all of the host
	capacity int    // how many slots the host has meanwhile; 0 when it has all of it
}

// tryHost tries once to get the host for b. got is nil when it can't have it
// now, and wait then says why. Runs that are gone lose the host on the way.
//
// It returns an ErrSSH error when a command can't run, an ErrLockFailed error
// when the host can't read or write the lock, and an ErrInterrupted error when
// a's context has ended. A run that's gone from a shared host but can't be
// cleared away, on a full disk for example, is such an error too: a run that
// would wait for it would wait forever. A command that the host killed isn't: the
// next try may work.
func (a *asker) tryHost(cfg config.LockConfig, b *bid) (got *grant, wait Wait, err error) {
	got, wait, err = a.tryOnce(cfg, b)
	if held, ok := stderrors.AsType[*mutexHeldError](err); ok {
		return nil, b.waitForMutex(&hostState{}, held), nil
	}
	if busy, ok := stderrors.AsType[*busyError](err); ok {
		debugf("trying %s again: %v", a.conn.Name, err)
		return nil, b.waitForBusy(busy), nil
	}
	return got, wait, err
}

// tryOnce is tryHost, with an error also for what may work the next time: one that
// wraps a *busyError or a *mutexHeldError.
func (a *asker) tryOnce(cfg config.LockConfig, b *bid) (got *grant, wait Wait, err error) {
	if err := a.leaveFailedJoin(cfg); err != nil {
		return nil, Wait{}, err
	}
	state, cleared, err := a.lookAndClear(cfg, b)
	if err != nil {
		return nil, Wait{}, err
	}
	if ok, wait := b.judge(state); !ok {
		wait, err = b.waitDespite(cleared.failureIn(state), state, wait)
		debugf("%s isn't ours to take yet: %s", a.conn.Name, wait.Reason)
		return nil, wait, err
	}
	if b.shares() {
		got, err = a.takeShare(cfg, b)
	} else {
		got, err = a.takeWhole(cfg, b)
	}
	if held, ok := stderrors.AsType[*mutexHeldError](err); ok {
		return nil, b.waitForMutex(state, held), nil
	}
	if got != nil || err != nil {
		return got, Wait{}, err
	}
	wait, err = a.whyLost(cfg, b)
	return nil, wait, err
}

// lookAndClear reads the host for a try of b, without the runs that are gone. The
// state is from after they were cleared away. Errors are those of tryHost.
func (a *asker) lookAndClear(cfg config.LockConfig, b *bid) (*hostState, clearance, error) {
	state, err := a.lookForLock(cfg, b)
	if err != nil {
		return nil, clearance{}, err
	}
	cleared := a.clearAbandoned(cfg, state, b.warn)
	// Where runs share the host, one that was faster to clear a place may have left
	// a slot for this one.
	isOutdated := cleared.cleared || cleared.tried && (b.shares() || state.kind == lockShared)
	if isOutdated && a.noAnswer == nil {
		if state, err = a.lookForLock(cfg, b); err != nil {
			return nil, clearance{}, err
		}
	}
	if a.noAnswer == nil {
		a.askAgainForPlace(cfg, b.ticket, b.dir)
	}
	if a.noAnswer != nil {
		return nil, clearance{}, a.noAnswer
	}
	if err := a.ctx.Err(); err != nil {
		return nil, clearance{}, InterruptedError(a.conn.Name, err)
	}
	return state, cleared, nil
}

// look reads the host for b, refreshes its ticket, and notes its directory. A
// run that needs the whole host can do without knowing that: nobody is beside it.
func (a *asker) look(cfg config.LockConfig, b *bid) (*hostState, error) {
	state, err := a.readHostState(cfg, b.info.Dir, b.ticket, false)
	if errors.IsCode(err, errors.ErrLockFailed) && !b.shares() {
		debugf("reading %s without this run's directory: %v", a.conn.Name, err)
		if state, err = a.readHostState(cfg, anyDir, b.ticket, false); err == nil {
			state.dir = ""
		}
	}
	if err != nil {
		return nil, err
	}
	if state.dir == "" && b.shares() {
		return nil, unknownDirError(a.conn.Name, b.info.Dir)
	}
	b.dir = state.dir
	return state, nil
}

// lookForLock is look for a run that's about to take the lock. If it wants the
// whole host and the lock can't be read, that isn't the end: mkdir still tells
// who has the host, and why it can't be locked.
func (a *asker) lookForLock(cfg config.LockConfig, b *bid) (*hostState, error) {
	state, err := a.look(cfg, b)
	if errors.IsCode(err, errors.ErrLockFailed) && !b.shares() {
		debugf("trying the lock on %s unseen: %v", a.conn.Name, err)
		return &hostState{}, nil
	}
	return state, err
}

// takeWhole takes the free host for b. It returns nil when another run was
// faster.
func (a *asker) takeWhole(cfg config.LockConfig, b *bid) (*grant, error) {
	taken, err := a.takeFreeLock(cfg, b.info, b.ticket.resuming())
	if !taken {
		return nil, err
	}
	return &grant{dir: LockDir(cfg)}, nil
}

// takeShare takes one slot of the host for b, as takeFreeLock takes all of it.
// It returns nil when the host changed since b was judged: that means another turn.
// Errors are those of joinShared.
func (a *asker) takeShare(cfg config.LockConfig, b *bid) (*grant, error) {
	recorder, records := a.conn.Client.(sshutil.JobRecorder)
	key, createKey := sshutil.NewJobKey(), ""
	if records {
		createKey = sshutil.JobDir{Path: ".", Key: key}.CreateKey()
	}
	got, result, err := a.joinShared(cfg, b.info, b.dir, b.slots, b.ticket.resuming(), createKey)
	if err != nil || result != joined {
		return nil, err
	}
	debugf("joined %s with slot %v", a.conn.Name, got.slots)
	if records {
		recorder.RecordJobs(jobDir(a.conn.Name, got.dir, key))
	}
	return &grant{dir: got.dir, slots: got.slots, capacity: b.slots}, nil
}

// whyLost finds out what b waits for after the host changed right before it
// could take it.
func (a *asker) whyLost(cfg config.LockConfig, b *bid) (Wait, error) {
	state, err := a.lookForLock(cfg, b)
	if err != nil {
		return Wait{}, err
	}
	if ok, wait := b.judge(state); !ok {
		return wait, nil
	}
	return b.waitFor(state, WaitHeld), nil // it changed again, or its lock is stuck
}

// waitForHost gets the host for b, waiting its turn for up to limit. It's the
// wait behind both Acquire and Yield.
//
// b.ticket is the caller's place in line, which the caller gives up when this
// returns. Without one, it joins the queue itself after the first try that
// fails, and leaves it before returning.
func (a *asker) waitForHost(cfg config.LockConfig, b *bid, options *acquireOptions, limit time.Duration) (got *grant, err error) {
	start := time.Now()
	waiting := false
	var extended time.Duration // how long options.patience drew the wait out, 0 for not
	var joined *Ticket         // ours to give up, unlike a ticket the caller passed
	defer func() {
		joined.leave(a)
		if err == nil {
			err = a.noAnswer
		}
	}()

	for {
		if err := a.ctx.Err(); err != nil {
			return nil, InterruptedError(a.conn.Name, err)
		}
		got, wait, err := a.tryHost(cfg, b)
		if got != nil || err != nil {
			return got, err
		}
		if !waiting {
			waiting = true
			if b.ticket == nil {
				joined = a.joinQueue(cfg, b.queuedRun(false), 0)
				b.ticket = joined
			}
			if options.waitFunc != nil {
				options.waitFunc(a.nameHolder(cfg, b, wait))
			}
		}
		if a.noAnswer != nil {
			return nil, a.noAnswer
		}
		if err := a.pause(retryInterval); err != nil {
			return nil, err
		}

		elapsed := time.Since(start)
		if elapsed <= limit {
			continue
		}
		if options.patience == nil || !options.patience() {
			debugf("gave up on %s after %s", a.conn.Name, elapsed)
			return nil, timeoutError(a.conn.Name, max(limit, extended), wait)
		}
		extended = elapsed.Truncate(time.Second)
	}
}

// pause waits for d, or returns an ErrInterrupted error once a's context ends.
func (a *asker) pause(d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-a.ctx.Done():
		return InterruptedError(a.conn.Name, a.ctx.Err())
	case <-timer.C:
		return nil
	}
}

// holderInfoGrace is how long a waiter looks for the name of the run that has or
// gets the host. A new holder writes its info file right after its mkdir, and a
// run that this one lets go first takes the host on its next poll.
const holderInfoGrace = 500 * time.Millisecond

// holderInfoPoll is how often it looks meanwhile.
const holderInfoPoll = 50 * time.Millisecond

// nameHolder is wait as it is once somebody is known to have the host, if that's
// within holderInfoGrace.
//
// A host with one slot that's still free then counts as held. Waiting there always
// meant that one run has the host, and nothing about it has to do with slots.
func (a *asker) nameHolder(cfg config.LockConfig, b *bid, wait Wait) Wait {
	if _, unsure := failedJoins.Load(a.joinPlace(cfg)); unsure || wait.mutex != nil {
		return wait
	}
	deadline := time.Now().Add(holderInfoGrace)
	for len(wait.Holders) == 0 && time.Now().Before(deadline) {
		if a.pause(holderInfoPoll) != nil {
			break
		}
		state, err := a.readHostState(cfg, anyDir, nil, true)
		if err != nil {
			debugf("couldn't read who has %s: %v", a.conn.Name, err)
			if a.noAnswer != nil {
				break
			}
			continue
		}
		if ok, now := b.judge(state); !ok {
			wait = now
		}
	}
	if isFree := wait.Slots == 0 && len(wait.Holders) == 0; isFree && b.conn.Host.SlotCount() == 1 {
		return Wait{Reason: WaitHeld, Slots: 1, Wants: wait.Wants}
	}
	return wait
}

// runKey is the name of the run directory dir in rr.lock/runs/.
func runKey(dir string) string { return filepath.Base(dir) }
