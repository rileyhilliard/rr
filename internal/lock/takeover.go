package lock

// Ends a run on a shared host whose rr is gone. Its slots and its directory are
// free only after its commands are.

import (
	"fmt"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/util"
)

// takeOverShared ends the run in runDir, which is stale or dead, in three steps:
// mark it retired, deal with its jobs outside the mutex, and remove it. With
// staleAfter set, its last heartbeat has to be older than that. jobs and the
// results are those of removeLockHeldBy.
//
// Only stopJobs needs the mark: from then on the run has lost the host for good,
// even if it comes back to life while its jobs are being stopped. If one can't
// be stopped the run stays, with its slots and directory. So does a run that
// ended while one of its jobs goes on (checkJobs), and that one keeps its place.
//
// A run that another one began to take over is finished the same way. One in
// another login user's lock is left alone, unless jobs is ignoreJobs.
//
// It returns an ErrSSH error when a command can't run, and an ErrLockFailed
// error when the host can't change the lock or another run is at it.
func (a *asker) takeOverShared(cfg config.LockConfig, runDir string, holder []byte, staleAfter time.Duration, jobs jobsMode) (removed, stopped bool, err error) {
	what := "take over the run in " + runDir
	aboutRun := onRun(cfg, runDir, holder)
	if jobs != ignoreJobs { // else someone asked for it, and should hear that it can't be done
		aboutRun += lockIsOurs
	}
	isAbandoned := "is_holder && " + silentFor(staleAfter)
	if jobs == stopJobs {
		mark, ok, err := a.changeShared(what, withMutexAfter(cfg, aboutRun, retire(isAbandoned)))
		if !ok {
			return false, false, err
		}
		isAbandoned = fmt.Sprintf(`[ -n %[1]s ] && [ "$(cat "$run/retired" 2>/dev/null)" = %[1]s ]`, util.ShellQuote(mark))
	}
	if jobs != ignoreJobs {
		said, ok, err := a.changeShared(what, aboutRun+"\n"+endJobs(isAbandoned, jobs))
		if !ok {
			return false, false, err
		}
		stopped = said == "stopped"
	}
	_, removed, err = a.changeShared(what, withMutexAfter(cfg, aboutRun, removeIf(isAbandoned)))
	return removed, stopped, err
}

// retire is shell that marks $run as retired if condition holds, or finds the
// mark of an earlier takeover that didn't get further, and prints the mark. Each
// mark is unique: by the time the jobs are dealt with, $run can be a new run of
// the same directory, retired by someone else. So an empty mark, from a host that
// lost power, is written again: it would fit a run without one. The file comes
// into place in one rename, so a command that's killed leaves none.
func retire(condition string) string {
	return fmt.Sprintf(`[ -e "$run/retired" ] || { %s; } || exit "$held"
if [ -z "$(cat "$run/retired" 2>/dev/null)" ]; then
	echo "$mutex_id" > "$scratch" && mv -f "$scratch" "$run/retired" || exit "$failed"
fi
cat "$run/retired"`, condition)
}

// endJobs is shell that checks or stops the jobs of $run, if condition holds. One
// command at a time does that in a run directory. It exits with exitLockHeld when
// a job is left, and with exitLockFailed and the host's reason when it can't write
// there.
func endJobs(condition string, jobs jobsMode) string {
	return fmt.Sprintf(`{ %[1]s; } || exit "$held"
%[4]s
must_claim_removal "$run" %[2]d
{ %[1]s; } || { rm -f "$guard"; exit "$held"; }
d=$run%[3]s
rm -f "$guard"`, condition, removalWaitSeconds, jobs.step(exitLockHeld), tryWriting)
}

// tryWriting is shell that makes sure of writing in $run. claim_removal can't tell
// a full disk from another removal at first, so it waits, and then doesn't say why.
const tryWriting = `note="$run/write.$$"
echo rr > "$note" && rm -f "$note" || { rm -f "$note"; [ -d "$run" ] || exit "$held"; exit "$failed"; }`

// removeIf is shell that removes $run if condition holds.
func removeIf(condition string) string {
	return fmt.Sprintf("{ %s; } || exit \"$held\"\nremove_run", strings.TrimSpace(condition))
}
