package lock

// What a run changes in its info.json while it has the host.

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/util"
)

// UpdateCommand updates the command field in the lock info file.
// This is useful for parallel execution where multiple tasks run under one lock.
func (l *Lock) UpdateCommand(command string) error {
	if l == nil || l.conn == nil || l.conn.Client == nil || l.Info == nil {
		return nil
	}
	l.infoMu.Lock()
	defer l.infoMu.Unlock()
	if l.released {
		return nil // the dir may belong to another run now
	}

	// Update the in-memory info
	l.Info.Command = command
	return l.writeInfo(background(l.conn))
}

// SetJobPGID records the process group of a job running under this lock, and
// the current time as the job's start, so the lock stays held while that job
// runs even if this rr process is killed (see LockInfo.IsDeadLocalHolder).
// Jobs recorded earlier stay on record for as long as they run: the commands of
// a depends group run side by side.
// A local host calls it once the job has started. JobStarted must not be
// earlier than the job's real start: jobGroupAlive takes a leader that
// started more than jobStartTolerance after JobStarted for a reused pid.
// Recording it late only errs toward keeping the lock.
func (l *Lock) SetJobPGID(pgid int) error {
	if l == nil || l.conn == nil || l.conn.Client == nil || l.Info == nil {
		return nil
	}
	l.infoMu.Lock()
	defer l.infoMu.Unlock()
	if l.released {
		return nil // the dir may belong to another run now
	}

	job := LocalJob{PGID: pgid, Started: time.Now()}
	jobs := slices.DeleteFunc(slices.Clone(l.Info.Jobs), func(j LocalJob) bool { return !processGroupAlive(j.PGID) })
	jobs = append(jobs, job)
	l.Info.Jobs = jobs
	l.Info.JobPGID, l.Info.JobStarted = job.PGID, job.Started
	return l.writeInfo(background(l.conn))
}

// writeInfo rewrites the lock's info file from l.Info. The caller holds
// infoMu.
//
// It returns an ErrLock error, and writes nothing, when the lock isn't this
// run's any more: with our name on it, our release would remove another run's
// lock. When the host can't write the file (ErrLockFailed), the old one stays:
// without a readable file Release wouldn't know the lock as ours.
func (l *Lock) writeInfo(a *asker) error {
	current, held, err := l.stillOurs(a)
	if err != nil {
		return err
	}
	if !held {
		return notHolderError(l.conn.Name)
	}
	infoFile := filepath.Join(l.Dir, "info.json")
	infoJSON, err := l.Info.Marshal()
	if err != nil {
		return err
	}

	// The host can run this after rr gave up on it, when another run may have
	// the lock. So it looks once more for itself.
	writeCmd := fmt.Sprintf(`f=%q; [ "$(cat "$f")" = %s ] || exit %d; printf '%%s\n' %s > "$f.new" && mv -f "$f.new" "$f" || { rm -f "$f.new"; exit %d; }`,
		infoFile, util.ShellQuote(strings.TrimRight(string(current), "\n")), exitLockHeld, util.ShellQuote(string(infoJSON)), exitLockFailed)
	answer, err := a.ask(writeCmd)
	if err != nil {
		return lockCommandError(err)
	}
	if answer.ExitCode == exitLockHeld {
		return notHolderError(l.conn.Name)
	}
	if answer.ExitCode != 0 {
		debugf("couldn't update %s on %s: %s", infoFile, l.conn.Name, strings.TrimSpace(string(answer.Stderr)))
		return lockFailedError(l.conn.Name, "update the lock info file", infoFile, answer.ExitCode, answer.Stderr)
	}
	return nil
}
