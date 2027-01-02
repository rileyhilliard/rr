package lock

// Takes the whole host for one run.

import (
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/lock/script"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// A failed mkdir that leaves no lock directory behind means either that the
// holder released the lock in between, which the next mkdir finds free, or
// that the host can't create the directory at all. mkdirAttempts misses in a
// row, mkdirRetryPause apart, are taken for the second.
const (
	mkdirAttempts   = 3
	mkdirRetryPause = 100 * time.Millisecond
)

// takeFreeLock takes the lock for info if nobody holds it, and reports
// whether this run now does. mkdir picks the holder: it fails if the
// directory exists. info.Started dates this attempt.
//
// resuming is set for a run taking the host back after a Yield. Any other
// run also gives the lock straight back when a run of its directory is
// waiting to resume.
//
// Over SSH, the commands this run starts from then on are on record in the lock
// directory (see sshutil.JobDir), for a run that has to take it over later.
func (a *asker) takeFreeLock(cfg config.LockConfig, info *LockInfo, resuming bool) (bool, error) {
	lockDir := LockDir(cfg)
	info.Started = time.Now()
	infoJSON, err := info.Marshal()
	if err != nil {
		return false, errors.WrapWithCode(err, errors.ErrLockFailed,
			"Couldn't serialize lock info",
			"This is unexpected - please report this bug!")
	}

	jobs := jobDir(a.conn.Name, lockDir, sshutil.NewJobKey())
	recorder, records := a.conn.Client.(sshutil.JobRecorder)
	makeJobKey, comingBack := "", ""
	if records {
		makeJobKey = jobs.CreateKey()
	}
	if !resuming {
		comingBack = dirHash(info.Dir)
	}
	taken, err := a.claimLock(cfg, infoJSON, makeJobKey, comingBack)
	if !taken {
		return false, err
	}
	debugf("lock acquired successfully: %s", lockDir)
	if records {
		recorder.RecordJobs(jobs)
	}
	return true, nil
}

// jobDir is where a run's commands on hostName are on record: in path, its
// lock's Dir, for as long as key is there.
func jobDir(hostName, path, key string) sshutil.JobDir {
	return sshutil.JobDir{
		Path: path, Key: key,
		Refused: notHolderError(hostName), Unrecorded: unrecordedError(hostName, path),
	}
}

// claimLock makes the lock and writes its holder in one command (see
// script.Host.Claim), and reports whether this run has the host now. Giving it back
// to a run that's coming back means waiting another turn, like losing the race for
// it.
func (a *asker) claimLock(cfg config.LockConfig, infoJSON []byte, makeJobKey, comingBack string) (bool, error) {
	lockDir := LockDir(cfg)
	infoFile := script.InfoFile(lockDir)
	cmd := on(cfg).Claim(infoJSON, makeJobKey, comingBack)
	for attempt := 1; ; attempt++ {
		answer, err := a.ask(cmd)
		debugf("claiming %s: attempt=%d, exitCode=%d, stderr=%q, err=%v", lockDir, attempt, answer.ExitCode, string(answer.Stderr), err)
		if err != nil {
			if a.noAnswer != nil {
				return false, err
			}
			a.removeIfOurs(cfg, infoJSON)
			return false, lockCommandError(err)
		}
		switch answer.ExitCode {
		case 0:
			return true, nil
		case script.ExitHeld, script.ExitGaveBack:
			return false, nil
		case script.ExitFailed:
			if err := a.retryMkdir(attempt, lockDir, answer.Stderr); err != nil {
				return false, err
			}
		case script.ExitCannotGiveBack: // the removal can have got as far as info.json
			if err := a.removeOwnLock(cfg, infoJSON); err != nil {
				debugf("couldn't clean up %s after giving it back failed: %v", lockDir, err)
			}
			return false, lockFailedError(a.conn.Name, "give the lock back to the run it's reserved for in", lockDir, answer.ExitCode, answer.Stderr)
		default:
			if answer.ExitCode != script.ExitClaimFailed { // killed, for one
				a.removeIfOurs(cfg, infoJSON)
			} else if err := a.removeOwnLock(cfg, infoJSON); err != nil {
				debugf("couldn't clean up %s after a failed claim: %v", lockDir, err)
			}
			return false, lockFailedError(a.conn.Name, "write the lock info file", infoFile, answer.ExitCode, answer.Stderr)
		}
	}
}

// removeIfOurs cleans up after a claim that failed without saying how far it
// got. The directory could be another run's, so info.json has to be this one's.
func (a *asker) removeIfOurs(cfg config.LockConfig, infoJSON []byte) {
	if _, _, err := a.removeLockHeldBy(cfg, infoJSON, 0, script.IgnoreJobs); err != nil {
		debugf("couldn't clean up %s after a failed claim: %v", LockDir(cfg), err)
	}
}

// retryMkdir waits for another try unless the run stopped or used its last one.
func (a *asker) retryMkdir(attempt int, lockDir string, stderr []byte) error {
	if err := a.ctx.Err(); err != nil {
		return InterruptedError(a.conn.Name, err)
	}
	if attempt == mkdirAttempts {
		return lockFailedError(a.conn.Name, "create the lock directory", lockDir, script.ExitFailed, stderr)
	}
	select {
	case <-a.ctx.Done():
		return InterruptedError(a.conn.Name, a.ctx.Err())
	case <-time.After(mkdirRetryPause):
		return nil
	}
}
