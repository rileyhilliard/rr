package lock

// Ends a run on a shared host whose rr is gone. Its slots and its directory are
// free only after its commands are.

import (
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/lock/script"
)

// takeOverShared ends the run in runDir, which is stale or dead, in three steps:
// mark it retired, deal with its jobs outside the mutex, and remove it. With
// staleAfter set, its last heartbeat has to be older than that. jobs and the
// results are those of removeLockHeldBy.
//
// Only script.StopJobs needs the mark: from then on the run has lost the host for good,
// even if it comes back to life while its jobs are being stopped. If one can't
// be stopped the run stays, with its slots and directory. So does a run that
// ended while one of its jobs goes on (script.CheckJobs), and that one keeps its place.
//
// A run that another one began to take over is finished the same way. One in
// another login user's lock is left alone, unless jobs is script.IgnoreJobs.
//
// It returns an ErrSSH error when a command can't run, and an ErrLockFailed
// error when the host can't change the lock or another run is at it.
func (a *asker) takeOverShared(cfg config.LockConfig, runDir string, holder []byte, staleAfter time.Duration, jobs script.Jobs) (removed, stopped bool, err error) {
	what := "take over the run in " + runDir
	scripts, run := on(cfg), script.Run{Dir: runDir, Info: holder}
	onlyOurs := jobs != script.IgnoreJobs // else someone asked for it, and should hear that it can't be done
	check := script.IsAbandoned(staleAfter)
	if jobs == script.StopJobs {
		mark, ok, err := a.changeShared(what, scripts.Retire(run, staleAfter))
		if !ok {
			return false, false, err
		}
		check = script.IsMarked(mark)
	}
	if jobs != script.IgnoreJobs {
		said, ok, err := a.changeShared(what, scripts.EndJobs(run, check, jobs))
		if !ok {
			return false, false, err
		}
		stopped = said == "stopped"
	}
	_, removed, err = a.changeShared(what, scripts.RemoveRun(run, check, onlyOurs))
	return removed, stopped, err
}
