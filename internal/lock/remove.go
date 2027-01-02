package lock

// Removes the lock of a run that has the whole host.

import (
	"fmt"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/lock/script"
)

// removeLockHeldBy removes the lock if holder, the content of its info.json,
// is still what the file says, and reports whether it did. With staleAfter
// set, the last heartbeat also has to be older than that. Otherwise the lock
// changed hands or its holder came back, and it's left alone. jobs says what
// happens to commands its run left on the host. stopped is whether there were
// any that had to be stopped.
//
// It returns an ErrSSH error when the command can't run, and an ErrLockFailed
// error when the host can't remove the lock or another run is at it. The lock
// is then as it was. After the rename the lock is free, so files that can't be
// deleted then only show up in the debug log.
func (a *asker) removeLockHeldBy(cfg config.LockConfig, holder []byte, staleAfter time.Duration, jobs script.Jobs) (removed, stopped bool, err error) {
	lockDir := LockDir(cfg)
	answer, err := a.askWithin(answerLimit+removalExtra, on(cfg).RemoveWhole(holder, staleAfter, jobs))
	debugf("removing the lock at %s: exitCode=%d, stderr=%q, err=%v", lockDir, answer.ExitCode, string(answer.Stderr), err)
	if err != nil {
		return false, false, commandError(err, fmt.Sprintf("Couldn't remove lock directory at %s", lockDir))
	}
	switch answer.ExitCode {
	case 0:
		return true, strings.TrimSpace(string(answer.Stdout)) == "stopped", nil
	case script.ExitHeld:
		return false, false, nil
	}
	return false, false, errors.New(errors.ErrLockFailed,
		fmt.Sprintf("Couldn't remove lock directory at %s", lockDir),
		fmt.Sprintf("Remote error: %s", strings.TrimSpace(string(answer.Stderr))))
}

// removeOwnLock removes a lock dir this run just made but couldn't claim, so
// info.json may not say whose it is. A removal that fails can still have
// deleted info.json, and a lock that doesn't say whose it is never
// goes stale. So it puts infoJSON back, unless there's an info.json already.
func (a *asker) removeOwnLock(cfg config.LockConfig, infoJSON []byte) error {
	removeErr := a.deleteLock(cfg)
	if removeErr == nil {
		return nil
	}
	answer, err := a.ask(on(cfg).RestoreInfo(infoJSON))
	if err != nil || (answer.ExitCode != 0 && answer.ExitCode != script.ExitHeld) {
		debugf("couldn't restore info.json in %s after a failed removal: exitCode=%d, stderr=%q, err=%v", LockDir(cfg), answer.ExitCode, string(answer.Stderr), err)
	}
	return removeErr
}

// deleteLock deletes the lock directory, whoever has it.
func (a *asker) deleteLock(cfg config.LockConfig) error {
	lockDir := LockDir(cfg)
	answer, err := a.ask(on(cfg).DeleteLock())
	debugf("deleting %s: exitCode=%d, stderr=%q, err=%v", lockDir, answer.ExitCode, string(answer.Stderr), err)
	if err != nil {
		return commandError(err, fmt.Sprintf("Couldn't remove lock directory at %s", lockDir))
	}
	if answer.ExitCode != 0 {
		return errors.New(errors.ErrLockFailed,
			fmt.Sprintf("Couldn't remove lock directory at %s", lockDir),
			fmt.Sprintf("Remote error: %s", string(answer.Stderr)))
	}
	return nil
}
