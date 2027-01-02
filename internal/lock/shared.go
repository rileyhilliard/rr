package lock

// Takes, changes and gives up a share of a host. The commands here change the
// shared lock only while they hold the host's mutex (see mutex.go). A host can
// run one long after rr gave up on it, when someone else has the host, so each
// checks again whose run it's about.

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
)

// share is a run's place on a shared host.
type share struct {
	dir   string // its directory in rr.lock/runs/, where its info.json and jobs are
	slots []int  // the slots it has
}

// joinResult is how an attempt to join a shared host went.
type joinResult int

const (
	joined      joinResult = iota
	joinFull               // no slot is free
	joinSameDir            // a run in an overlapping directory has the host, or is coming back to it
	joinHeld               // one run has the whole host, or it's shared at another value
	joinBusy               // the lock directory couldn't be had in time; worth another try
)

// joinShared gives info's run one slot of a host shared at slots, opening the
// host for sharing when it's free. dir is the run's directory as the host
// resolves it. keyCommand is shell that runs in the new run directory before
// anyone can see it ("" for none). info.Started dates this attempt.
//
// The host checks again what the caller read before: the value, the free slot,
// overlapping directories, and, unless resuming is set, a ticket of a run of
// info.Dir that wants the host back.
//
// It returns an ErrSSH error when the command can't run and an ErrLockFailed
// error when the host can't write the lock. That one wraps a *mutexHeldError when
// it's only that the mutex couldn't be had in time.
func (a *asker) joinShared(cfg config.LockConfig, info *LockInfo, dir string, slots int, resuming bool, keyCommand string) (*share, joinResult, error) {
	info.Started = time.Now()
	infoJSON, err := info.Marshal()
	if err != nil {
		return nil, joinBusy, serializeError(err)
	}
	groupJSON, err := newGroupInfo(info, slots)
	if err != nil {
		return nil, joinBusy, serializeError(err)
	}
	runDir := filepath.Join(LockDir(cfg), "runs", dirKey(dir))
	cmd := joining{
		infoJSON: infoJSON, groupJSON: groupJSON, dir: dir, configDir: info.Dir,
		slots: slots, resuming: resuming, keyCommand: keyCommand,
	}.command(cfg)

	answer, err := a.askWithin(answerLimit+removalExtra, cmd)
	debugf("joining %s: exitCode=%d, stdout=%q, stderr=%q, err=%v", LockDir(cfg), answer.ExitCode, string(answer.Stdout), string(answer.Stderr), err)
	if err != nil {
		a.leaveIfJoined(cfg, runDir, infoJSON)
		return nil, joinBusy, lockCommandError(err)
	}
	refusal, refused := joinRefusals[answer.ExitCode]
	if refused && mutexHolder(answer) == nil {
		return nil, refusal, nil
	}
	if answer.ExitCode == 0 {
		if slot, err := strconv.Atoi(lastLine(answer.Stdout)); err == nil {
			return &share{dir: runDir, slots: []int{slot}}, joined, nil
		}
	}
	if !refused && answer.ExitCode != exitLockFailed { // killed, for one
		a.leaveIfJoined(cfg, runDir, infoJSON)
	}
	return nil, joinBusy, sharedError(a.conn.Name, "share the lock in "+LockDir(cfg), answer)
}

// joinRefusals are the exit codes of a join that didn't get in and changed
// nothing.
var joinRefusals = map[int]joinResult{
	exitNoSlot:    joinFull,
	exitSameDir:   joinSameDir,
	exitLockHeld:  joinHeld,
	exitMutexBusy: joinBusy,
}

// leaveIfJoined cleans up after a join that failed without saying how far it
// got. A host that stopped answering isn't asked: the run there goes stale.
func (a *asker) leaveIfJoined(cfg config.LockConfig, runDir string, infoJSON []byte) {
	if a.noAnswer != nil {
		return
	}
	if _, err := a.leaveShared(cfg, runDir, infoJSON); err != nil {
		debugf("couldn't clean up %s after a failed join: %v", runDir, err)
	}
}

// leaveShared gives up the run in runDir with all its slots, if holder is still
// what its info.json says, and closes the host when it was the last one. Its
// jobs are left alone. left is false when the run isn't holder's any more, or
// another one is taking it over.
//
// It returns an ErrSSH error when the command can't run, and an ErrLockFailed
// error when the host can't change the lock or another run is at it. The run
// then still has its slots.
func (a *asker) leaveShared(cfg config.LockConfig, runDir string, holder []byte) (left bool, err error) {
	_, left, err = a.changeShared("give up the run in "+runDir,
		withMutex(cfg, onRun(cfg, runDir, holder)+removeIf("is_active")))
	return left, err
}

// addSlot gives holder's run in runDir another slot. ok is false when none is
// free or the run has lost the host. Errors are those of leaveShared.
func (a *asker) addSlot(cfg config.LockConfig, runDir string, holder []byte) (slot int, ok bool, err error) {
	const action = "take another slot"
	said, ok, err := a.changeShared(action, withMutex(cfg, onRun(cfg, runDir, holder)+`is_active || exit "$held"
free_slot "$(head -c 20 "$lock/shared" | tr -cd 0-9)" || exit "$held"
true > "$run/slot.$slot" || exit "$failed"
echo "$slot"`))
	if !ok {
		return 0, false, err
	}
	slot, err = strconv.Atoi(said)
	if err != nil {
		return 0, false, sharedError(a.conn.Name, action, host.Answer{Stderr: []byte("the host said " + strconv.Quote(said))})
	}
	return slot, true, nil
}

// dropSlot gives back one of the slots of holder's run in runDir. A slot that it
// doesn't have is given back already. The last one can't be given back this way:
// leaveShared does that.
//
// It returns an ErrLock error when the run has lost the host, an ErrLockFailed
// error for the last slot, and else those of leaveShared.
func (a *asker) dropSlot(cfg config.LockConfig, runDir string, holder []byte, slot int) error {
	_, ok, err := a.changeShared(fmt.Sprintf("give back slot %d", slot), withMutex(cfg, onRun(cfg, runDir, holder)+fmt.Sprintf(`is_active || exit "$held"
slot="$run/slot.%d"
[ -e "$slot" ] || exit 0
if [ "$(ls "$run" | grep -c '^slot[.]')" -lt 2 ]; then echo "it is the only slot this run has" >&2; exit %d; fi
rm -f "$slot" || exit "$failed"`, slot, exitLastSlot)))
	if err == nil && !ok {
		return notHolderError(a.conn.Name)
	}
	return err
}

// closeEmptyShared removes a shared lock without any runs in it, and reports
// whether it did. Joining and leaving never make one, but a removal that was cut
// short can, and no run would ever give it up. Errors are those of leaveShared.
func (a *asker) closeEmptyShared(cfg config.LockConfig) (closed bool, err error) {
	_, closed, err = a.changeShared("remove the empty lock in "+LockDir(cfg), withMutexAfter(cfg, onLock(cfg)+lockIsOurs,
		`[ -f "$lock/shared" ] && has_no_runs || exit "$held"
close_lock ''`))
	return closed, err
}

// changeShared runs cmd, which changes the shared lock as action says, and
// returns the last line it printed. ok is false when it changed nothing because the lock
// or the run isn't what the caller thought.
func (a *asker) changeShared(action, cmd string) (said string, ok bool, err error) {
	answer, err := a.askWithin(answerLimit+removalExtra, cmd)
	debugf("to %s: exitCode=%d, stdout=%q, stderr=%q, err=%v", action, answer.ExitCode, string(answer.Stdout), string(answer.Stderr), err)
	if err != nil {
		return "", false, lockCommandError(err)
	}
	switch answer.ExitCode {
	case 0:
		return lastLine(answer.Stdout), true, nil
	case exitLockHeld:
		return "", false, nil
	}
	return "", false, sharedError(a.conn.Name, action, answer)
}

// sharedError is the error for a change to the shared lock that the host
// couldn't make. It's a *blockedError when trying again can help: another command
// was in the way, or the host killed this one.
func sharedError(hostName, action string, answer host.Answer) error {
	reason := strings.TrimSpace(string(answer.Stderr))
	if answer.ExitCode == exitMutexBusy {
		held := mutexHolder(answer)
		if held == nil && reason == "" {
			held = &mutexHeldError{}
		}
		if held != nil {
			return blocked(hostName, action, held, held.advice(hostName))
		}
		return blocked(hostName, action, &busyError{reason},
			"Try again in a minute. What a killed run left behind doesn't count any more by then.")
	}
	if answer.ExitCode > exitKilled {
		return blocked(hostName, action, &busyError{fmt.Sprintf("the host killed the command (exit %d)", answer.ExitCode)},
			"Try again. If it keeps happening, the host may be out of memory.")
	}
	if reason == "" {
		reason = fmt.Sprintf("the command exited %d", answer.ExitCode)
	}
	return errors.New(errors.ErrLockFailed,
		fmt.Sprintf("Couldn't %s on %s: %s", action, hostName, reason),
		"Check that lock.dir on that host is writable and its disk has space, or set lock.dir to another directory.")
}

func serializeError(cause error) error {
	return errors.WrapWithCode(cause, errors.ErrLockFailed, "Couldn't serialize lock info", "This is unexpected - please report this bug!")
}

// lastLine is the last line a command printed. A login shell's startup files can
// print things before it.
func lastLine(stdout []byte) string {
	text := strings.TrimSpace(string(stdout))
	return text[strings.LastIndexByte(text, '\n')+1:]
}
