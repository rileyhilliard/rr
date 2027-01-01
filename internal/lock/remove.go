package lock

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/util"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// A removal that's cut short on the host leaves its guard file behind. One
// takes a few seconds at most, so a guard this old belongs to nobody. A var so
// tests can shorten it.
var removalGuardTTL = time.Minute

// removalWaitSeconds is how long a removal waits for another one to finish. One
// that stops commands first can take several seconds.
const removalWaitSeconds = 10

// removalGuardFunctions are how a command becomes the only one that may remove a
// directory. They need $held, $failed and $guard_ttl (see onLock).
//
// claim_removal creates the guard file in directory $1, sets guard to it, and
// waits for another removal for up to $2 seconds. It fails when that one still
// goes on, and exits with $held when the directory is gone, or with $failed when
// the host can't create the guard.
//
// A guard that was left behind stays where it is, and the next run creates one
// with the next number. Deleting it would be a race: of two runs that found it,
// the slower one could delete the guard the other just created. Where stat
// doesn't work, no guard counts as left behind, and one that is needs rr unlock.
//
// Every rr that shares the host goes by these files, whatever its version.
var removalGuardFunctions = `mtime() { ` + mtimeOf("$1") + `; }
left_over() {
	at=$(mtime "$1")
	[ "$at" -gt 0 ] && [ $(($(date +%s) - at)) -gt "$guard_ttl" ]
}
claim_removal() {
	tries=0
	while :; do
		number=1
		while left_over "$1/removing.$number"; do number=$((number + 1)); done
		guard="$1/removing.$number"
		( set -C; true > "$guard" ) 2>/dev/null && return
		[ -d "$1" ] || exit "$held"
		tries=$((tries + 1))
		if [ "$tries" -gt "$2" ]; then
			[ ! -e "$guard" ] || return 1
			echo "cannot create $guard" >&2
			exit "$failed"
		fi
		sleep 1
	done
}`

// jobsMode is what a removal does about the commands that the lock's run has on
// record on the host (see sshutil.JobDir).
type jobsMode int

const (
	ignoreJobs jobsMode = iota // the run itself lets go of the lock
	checkJobs                  // the lock stays while one runs
	stopJobs                   // they're stopped; the lock stays if that fails
)

// step is shell for removeLockHeldBy that keeps the lock, with the variables
// $d and $guard and the exit code held, while a job is running, and prints
// "stopped" when there were jobs and it stopped them.
func (m jobsMode) step(held int) string {
	var command string
	switch m {
	case ignoreJobs:
		return ""
	case checkJobs:
		command = sshutil.CheckJobs(`"$d"`)
	case stopJobs:
		command = sshutil.StopJobs(`"$d"`)
	}
	return fmt.Sprintf(`
%s
case $? in (%d) rm -f "$guard"; exit %d;; (%d) echo stopped;; esac`, command, sshutil.JobsRunning, held, sshutil.JobsStopped)
}

// removeLockHeldBy removes the lock if holder, the content of its info.json,
// is still what the file says, and reports whether it did. With staleAfter
// set, the last heartbeat also has to be older than that. Otherwise the lock
// changed hands or its holder came back, and it's left alone. jobs says what
// happens to commands its run left on the host. stopped is whether there were
// any that had to be stopped.
//
// The check and the removal are one command on the host, but two of those can
// overlap, and the slower one could then delete a lock taken in between. So
// only the run that creates the guard file inside this lock dir may remove it
// (see removalGuardFunctions). The rename takes the dir away in one step, guard
// and all, so nobody can create a guard in a dir that's half gone.
//
// It returns an ErrSSH error when the command can't run, and an ErrLockFailed
// error when the host can't remove the lock or another run is at it. The lock
// is then as it was. After the rename the lock is free, so files that can't be
// deleted then only show up in the debug log.
func (a *asker) removeLockHeldBy(lockDir string, holder []byte, staleAfter time.Duration, jobs jobsMode) (removed, stopped bool, err error) {
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix) // never fails (see crypto/rand)
	cmd := fmt.Sprintf(`d=%[1]q; holder=%[2]s; f="$d/info.json"; gone="$d.removed-%[3]s"; held=%[6]d; failed=%[7]d; guard_ttl=%[5]d
%[8]s
[ -d "$d" ] || exit %[6]d
[ -w "$d" ] || { echo "$d is not writable" >&2; exit %[7]d; }
now=$(date +%%s)
claim_removal "$d" %[10]d || { echo "another run is removing it (if none is, use rr unlock)" >&2; exit %[7]d; }
if [ ! -f "$f" ] || [ "$(cat "$f")" != "$holder" ] || [ $((now - $(mtime "$f"))) -le %[4]d ]; then rm -f "$guard"; exit %[6]d; fi%[9]s
mv "$d" "$gone" || { rm -f "$guard"; exit %[7]d; }
rm -rf "$gone" || true`,
		lockDir, util.ShellQuote(strings.TrimRight(string(holder), "\n")), hex.EncodeToString(suffix),
		staleSeconds(staleAfter), int(removalGuardTTL.Seconds()), exitLockHeld, exitLockFailed, removalGuardFunctions,
		jobs.step(exitLockHeld), removalWaitSeconds)
	answer, err := a.askWithin(answerLimit+removalExtra, cmd)
	debugf("removing the lock at %s: exitCode=%d, stderr=%q, err=%v", lockDir, answer.ExitCode, string(answer.Stderr), err)
	if err != nil {
		return false, false, commandError(err, fmt.Sprintf("Couldn't remove lock directory at %s", lockDir))
	}
	switch answer.ExitCode {
	case 0:
		return true, strings.TrimSpace(string(answer.Stdout)) == "stopped", nil
	case exitLockHeld:
		return false, false, nil
	}
	return false, false, errors.New(errors.ErrLockFailed,
		fmt.Sprintf("Couldn't remove lock directory at %s", lockDir),
		fmt.Sprintf("Remote error: %s", strings.TrimSpace(string(answer.Stderr))))
}

// staleSeconds is the age in seconds removeLockHeldBy needs a lock to be over.
// Without a threshold that's any age, even a negative one: a host clock that
// was set back must not keep a run from releasing its lock.
func staleSeconds(staleAfter time.Duration) int64 {
	if staleAfter <= 0 {
		return math.MinInt32
	}
	return int64(staleAfter.Seconds())
}

// removeOwnLock removes a lock dir this run just made but couldn't claim, so
// info.json may not say whose it is. A removal that fails can still have
// deleted info.json, and a lock that doesn't say whose it is never
// goes stale. So it puts infoJSON back, unless there's an info.json already.
func (a *asker) removeOwnLock(lockDir, infoFile string, infoJSON []byte) error {
	removeErr := a.forceRemove(lockDir)
	if removeErr == nil {
		return nil
	}
	answer, err := a.ask(claimInfo(infoFile, infoJSON))
	if err != nil || (answer.ExitCode != 0 && answer.ExitCode != exitLockHeld) {
		debugf("couldn't restore %s after a failed removal: exitCode=%d, stderr=%q, err=%v", infoFile, answer.ExitCode, string(answer.Stderr), err)
	}
	return removeErr
}

// forceRemove removes a directory and all its contents.
func (a *asker) forceRemove(dir string) error {
	rmCmd := fmt.Sprintf("rm -rf %q", dir)
	debugf("forceRemove: executing %s", rmCmd)
	answer, err := a.ask(rmCmd)
	debugf("forceRemove: exitCode=%d, stderr=%q, err=%v", answer.ExitCode, string(answer.Stderr), err)
	if err != nil {
		return commandError(err, fmt.Sprintf("Couldn't remove lock directory at %s", dir))
	}
	if answer.ExitCode != 0 {
		return errors.New(errors.ErrLockFailed,
			fmt.Sprintf("Couldn't remove lock directory at %s", dir),
			fmt.Sprintf("Remote error: %s", string(answer.Stderr)))
	}
	return nil
}
