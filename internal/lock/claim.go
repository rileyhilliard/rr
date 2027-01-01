package lock

// Takes the whole host for one run.

import (
	"fmt"
	"path/filepath"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/util"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// The command that takes the lock checks for itself why it failed, because
// the holder can release it before a second command gets to look.
const (
	exitLockHeld    = 73 // another run's lock directory or info file is there
	exitLockFailed  = 74 // the host couldn't create the directory or change a lock
	exitClaimFailed = 75 // this run made the directory but couldn't write its files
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
// waiting to resume (see resumeGuard).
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
	guard := ""
	if records {
		guard = fmt.Sprintf("%s || exit %d\n", jobs.CreateKey(), exitClaimFailed)
	}
	if !resuming {
		guard += resumeGuard(cfg, lockDir, info.Dir)
	}
	taken, err := a.claimLock(lockDir, infoJSON, guard)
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

// claimLock creates the lock directory, writes its holder and runs guard in
// one command. Even if it runs after rr gave up, the lock has a holder and
// can go stale. A directory without info.json would block every later run.
//
// guard can give the lock back to a run coming back to this directory (see
// resumeGuard). Like losing the mkdir race, that means waiting another turn.
func (a *asker) claimLock(lockDir string, infoJSON []byte, guard string) (bool, error) {
	infoFile := filepath.Join(lockDir, "info.json")
	cmd := fmt.Sprintf("mkdir %[1]q || { [ -d %[1]q ] && exit %[2]d; exit %[3]d; }\n", lockDir, exitLockHeld, exitLockFailed)
	cmd += claimInfo(infoFile, infoJSON)
	if guard != "" {
		cmd += "\n" + guard
	}
	for attempt := 1; ; attempt++ {
		answer, err := a.ask(cmd)
		debugf("mkdir %s: attempt=%d, exitCode=%d, stderr=%q, err=%v", lockDir, attempt, answer.ExitCode, string(answer.Stderr), err)
		if err != nil {
			if a.noAnswer != nil {
				return false, err
			}
			a.removeIfOurs(lockDir, infoJSON)
			return false, lockCommandError(err)
		}
		switch answer.ExitCode {
		case 0:
			return true, nil
		case exitLockHeld, gaveLockBack:
			return false, nil
		case exitLockFailed:
			if err := a.retryMkdir(attempt, lockDir, answer.Stderr); err != nil {
				return false, err
			}
		case cantGiveLockBack: // the removal can have got as far as info.json
			if err := a.removeOwnLock(lockDir, infoFile, infoJSON); err != nil {
				debugf("couldn't clean up %s after giving it back failed: %v", lockDir, err)
			}
			return false, lockFailedError(a.conn.Name, "give the lock back to the run it's reserved for in", lockDir, answer.ExitCode, answer.Stderr)
		default:
			if answer.ExitCode != exitClaimFailed { // killed, for one
				a.removeIfOurs(lockDir, infoJSON)
			} else if err := a.removeOwnLock(lockDir, infoFile, infoJSON); err != nil {
				debugf("couldn't clean up %s after a failed claim: %v", lockDir, err)
			}
			return false, lockFailedError(a.conn.Name, "write the lock info file", infoFile, answer.ExitCode, answer.Stderr)
		}
	}
}

// removeIfOurs cleans up after a claim that failed without saying how far it
// got. The directory could be another run's, so info.json has to be this one's.
func (a *asker) removeIfOurs(lockDir string, infoJSON []byte) {
	if _, _, err := a.removeLockHeldBy(lockDir, infoJSON, 0, ignoreJobs); err != nil {
		debugf("couldn't clean up %s after a failed claim: %v", lockDir, err)
	}
}

// retryMkdir waits for another try unless the run stopped or used its last one.
func (a *asker) retryMkdir(attempt int, lockDir string, stderr []byte) error {
	if err := a.ctx.Err(); err != nil {
		return InterruptedError(a.conn.Name, err)
	}
	if attempt == mkdirAttempts {
		return lockFailedError(a.conn.Name, "create the lock directory", lockDir, exitLockFailed, stderr)
	}
	select {
	case <-a.ctx.Done():
		return InterruptedError(a.conn.Name, a.ctx.Err())
	case <-time.After(mkdirRetryPause):
		return nil
	}
}

// claimInfo writes the new holder's info file, but only if there isn't one
// yet. The lock dir's mkdir picks the holder on most systems, but some
// mkdir implementations (uutils coreutils, Ubuntu 26's default) can tell
// two racing runs they both created it. set -C makes the shell itself
// create the file exclusively (O_EXCL), so only one creates info.json.
//
// Creating the file and writing it are separate steps because on a full
// disk the first works and the second fails. The content isn't a heredoc:
// some shells keep those in a temp file, which fails on a full /tmp, and
// zsh exits 0 when writing one fails.
func claimInfo(infoFile string, infoJSON []byte) string {
	return fmt.Sprintf(`f=%[1]q; set -C; true > "$f" || { [ -f "$f" ] && exit %[2]d; exit %[3]d; }; set +C; printf '%%s\n' %[4]s > "$f" || exit %[3]d`,
		infoFile, exitLockHeld, exitClaimFailed, util.ShellQuote(string(infoJSON)))
}
