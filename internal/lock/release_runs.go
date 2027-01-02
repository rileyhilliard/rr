package lock

// Takes a host away from the runs that have it, for 'rr unlock'. It doesn't ask
// whether they're alive, and doesn't stop their commands.

import (
	"crypto/rand"
	"fmt"
	"slices"
	"strings"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/util"
)

// releaseAttempts is how often ReleaseRuns looks for the run with a slot. A live
// run can change its info.json between the look and the removal, and then it
// isn't taken for the same one.
const releaseAttempts = 3

// SlotNotHeldError is what ReleaseRuns returns for a slot that no run has.
type SlotNotHeldError struct {
	Slot  int
	InUse []int // the slots that runs have, lowest first
}

func (e *SlotNotHeldError) Error() string {
	if len(e.InUse) == 0 {
		return fmt.Sprintf("no run has slot %d, or any other", e.Slot)
	}
	return fmt.Sprintf("no run has slot %d (in use: %s)", e.Slot, strings.Trim(fmt.Sprint(e.InUse), "[]"))
}

// ReleaseRuns removes runs from the lock on conn's host, and returns them, the
// longest-running first: all of them when slot is nil, or else only the one that
// has this slot. A run with the whole host has slot 0. Stale runs count too, and
// so does whatever else is left of a lock, which comes back as a Holding without
// Info. Nothing is returned when there's no lock.
//
// It returns a *SlotNotHeldError when there's a lock and no run has the slot, an
// ErrSSH error when the command can't run, and an ErrLockFailed error when the
// host can't remove the lock.
func ReleaseRuns(conn *host.Connection, cfg config.LockConfig, slot *int) (released []Holding, err error) {
	if err := host.ValidateConnectionForLock(conn); err != nil {
		return nil, err
	}
	a := background(conn)
	if slot == nil {
		return a.releaseLock(cfg, "")
	}
	for range releaseAttempts {
		state, err := a.readHostState(cfg, anyDir, nil, true)
		if err != nil {
			return nil, err
		}
		if state.kind == lockFree {
			return nil, nil
		}
		released, err := a.releaseSlot(cfg, state, *slot)
		if err != nil || len(released) > 0 {
			return released, err
		}
	}
	return nil, errors.New(errors.ErrLockFailed,
		fmt.Sprintf("Couldn't release slot %d on %s: its run kept changing meanwhile", *slot, conn.Name),
		"See who has the slot now with 'rr ps', and try again.")
}

// releaseSlot removes the run that has slot, going by what state says. It
// returns nothing when the lock has changed since.
func (a *asker) releaseSlot(cfg config.LockConfig, state *hostState, slot int) ([]Holding, error) {
	if state.kind == lockWhole {
		if slot != 0 {
			return nil, &SlotNotHeldError{Slot: slot, InUse: []int{0}}
		}
		return a.releaseLock(cfg, fmt.Sprintf(`holder=%s
must_claim_removal "$lock" %d
if [ -e "$lock/shared" ] || [ "$(head -c "$limit" "$lock/info.json" 2>/dev/null)" != "$holder" ]; then let_go "$lock"; exit "$held"; fi`,
			util.ShellQuote(strings.TrimRight(string(state.holder), "\n")), removalWaitSeconds))
	}
	i := slices.IndexFunc(state.runs, func(run sharedRun) bool { return slices.Contains(run.slots, slot) })
	if i < 0 {
		return nil, &SlotNotHeldError{Slot: slot, InUse: state.slotsInUse()}
	}
	run := state.runs[i]
	runDir := occupantDir(cfg, run.key)
	_, removed, err := a.changeShared("release the run in "+runDir, withMutexAfter(cfg, onRun(cfg, runDir, run.raw),
		removeIf(fmt.Sprintf(`is_holder && [ -e "$run/slot.%d" ]`, slot)))) // it can have given the slot to another run
	if !removed {
		return nil, err
	}
	return []Holding{{Info: run.info, Slots: run.slots}}, nil
}

// releaseLock removes the whole lock and returns the runs that were in it. check
// is shell that can keep it from that, with the exit code $held.
//
// One rename takes it away, so a run that's just joining is either in it or
// finds no lock. That's why it can do without the mutex, which a stuck host may
// not give. What it prints is read after the rename, so it's exactly what was
// removed. A lock that can't be deleted is put back: its files would only be in
// the way under another name.
func (a *asker) releaseLock(cfg config.LockConfig, check string) ([]Holding, error) {
	cmd := onLock(cfg) + readStateFunctions + fmt.Sprintf(`
gone="${lock%%/*}/rr.scratch.%s"; guard=
let_go() { [ -z "$guard" ] || rm -f "$1/${guard##*/}"; }
[ -d "$lock" ] || exit "$held"
%s
mv "$lock" "$gone" || { let_go "$lock"; exit "$failed"; }
taken=$lock; lock=$gone
( print_lock )
rm -rf "$gone" && exit
[ -e "$taken" ] || { let_go "$gone"; mv "$gone" "$taken"; }
exit "$failed"`, rand.Text(), check)
	answer, err := a.askWithin(answerLimit+removalExtra, cmd)
	debugf("releasing %s: exitCode=%d, stderr=%q, err=%v", LockDir(cfg), answer.ExitCode, string(answer.Stderr), err)
	if err != nil {
		return nil, lockCommandError(err)
	}
	switch answer.ExitCode {
	case 0:
	case exitLockHeld:
		return nil, nil
	default:
		return nil, sharedError(a.conn.Name, "remove the lock in "+LockDir(cfg), answer)
	}
	if released := parseHostState(answer.Stdout).holdings(); len(released) > 0 {
		return released, nil
	}
	return []Holding{{}}, nil
}
