package lock

// Keeps the directories of the other runs on a shared host from being cleaned up.

import (
	"fmt"
	"path/filepath"

	"github.com/rileyhilliard/rr/internal/config"
)

// GuardRemoval makes script, which moves the directory target out of the way,
// safe on a shared host. The result runs script only if no other run works in
// target, inside it or around it, and no run can begin to while script runs. If
// one does, or that can't be told in time, it exits with inUse. It also does for
// a directory that this run works in or that contains it, and when this run has
// lost the host. script and the result are for sh. target is an absolute path in
// shell syntax, quoted, so it can use script's parameters. It's script itself
// when the host isn't shared.
//
// Everyone who wants to join or leave waits while script runs, so it has to be
// quick. Otherwise the result exits as script does, or with a reason on stderr
// when the host can't write in lock.dir.
func (l *Lock) GuardRemoval(target, script string, inUse int) string {
	if l == nil {
		return script
	}
	l.infoMu.Lock()
	defer l.infoMu.Unlock()
	cfg, shared := sharedLockOf(l.Dir)
	if !shared {
		return script
	}
	refuse := fmt.Sprintf("exit %d", inUse)
	holder, err := l.Info.Marshal()
	if err != nil {
		debugf("removing nothing on a shared host: %v", err)
		return refuse
	}
	// The mutex functions exit with $mutex_busy when they don't get it in time.
	return withMutexAfter(cfg, fmt.Sprintf("mutex_busy=%d", inUse), onRun(cfg, l.Dir, holder)+
		guardFunctions+fmt.Sprintf(`
is_active && target=$(real_dir %[1]s) && is_unused "$target" || %[2]s
(
%[3]s
)`, target, refuse, script))
}

// sharedLockOf returns the lock config of the shared lock that has runDir as one
// of its runs. shared is false when runDir is the lock of a whole host: that's
// rr.lock itself, and a run's directory is rr.lock/runs/<key>.
func sharedLockOf(runDir string) (cfg config.LockConfig, shared bool) {
	lockDir := filepath.Dir(filepath.Dir(runDir))
	cfg = config.LockConfig{Dir: filepath.Dir(lockDir)}
	return cfg, runDir == filepath.Join(LockDir(cfg), "runs", filepath.Base(runDir))
}

// guardFunctions are what GuardRemoval needs besides sharedFunctions.
//
// is_unused says whether nobody would miss the directory $1. A run being taken
// over counts, since its command may still be going, and so does one whose
// directory can't be read: it could be anywhere. Directories inside this run's
// own are its own business.
const guardFunctions = realDirFunction + `
is_unused() {
	own=$(cat "$run/dir") || return 1
	case "${own%/}/" in ("${1%/}/"*) return 1;; esac
	names=$(ls "$lock/runs") || return 1
	printf '%s\n' "$names" | ( while IFS= read -r name; do
		[ "$name" = "$key" ] && continue
		other=$(cat "$lock/runs/$name/dir") && ! overlaps "$1" "$other" || exit 1
	done )
}`
