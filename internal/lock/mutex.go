package lock

// The host mutex: shell that lets one process at a time change a shared lock.

import (
	"crypto/rand"
	"fmt"
	"path/filepath"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
)

// exitMutexBusy is the exit code of a command that didn't get the host mutex in
// time.
const exitMutexBusy = 79

// Vars so tests can shorten them.
var (
	// mutexWait is how long a command waits for the host mutex.
	mutexWait = 10 * time.Second
	// mutexGrace is how long a guard is safe after its process is gone: the last
	// command of a killed shell can still be running.
	mutexGrace = 3 * time.Second
)

// mutexAgeTolerance is how much younger than its guard a process can look and
// still be the one that made it. ps and stat both round to seconds.
const mutexAgeTolerance = 5 * time.Second

// withMutex is shell that runs script while holding the host's mutex, and exits
// with script's exit code, or with exitMutexBusy and who has the mutex on stderr
// (see mutexHolder), or with exitLockFailed when the host can't make a mutex next
// to rr.lock. It works in dash, bash, zsh and sh, with GNU and BSD tools.
//
// The mutex is a file rr.mutex.<n> next to rr.lock, hard-linked from a file
// with the shell's pid in it. A guard counts as left behind, and the next number
// is used, only when its process is gone or younger than the guard, the guard is
// more than a few seconds old, and it still names the same process when read
// again after that. Only the holder of the mutex deletes left-behind guards, and
// only while its own guard is number 1, where everyone has to wait for it (see
// mutex_release).
//
// script must not set a trap or a variable that starts with mutex_. $base is
// lock.dir. What script moves to $scratch, a path next to rr.lock that doesn't
// exist yet, is deleted after the mutex is free again.
func withMutex(cfg config.LockConfig, script string) string {
	return withMutexAfter(cfg, "", script)
}

// withMutexAfter is withMutex with shell that runs before the wait for the
// mutex. It can prepare files in $scratch, which are deleted however the command
// ends.
func withMutexAfter(cfg config.LockConfig, prepare, script string) string {
	// A login shell can be set to refuse to write over a file (noclobber).
	return fmt.Sprintf(`set +C
base=%[1]q; mutex_id=%[2]s.$$; scratch="$base/rr.scratch.$mutex_id"
mutex_wait=%[3]d; mutex_grace=%[4]d; mutex_tolerance=%[5]d; mutex_busy=%[6]d; mutex_failed=%[7]d
%[8]s
trap mutex_release EXIT
trap 'exit 130' HUP INT TERM PIPE
%[9]s
mutex_lock
%[10]s
exit $?`,
		filepath.Dir(LockDir(cfg)), rand.Text(),
		int(mutexWait.Seconds()), int(mutexGrace.Seconds()), int(mutexAgeTolerance.Seconds()), exitMutexBusy, exitLockFailed,
		mutexFunctions, prepare, script)
}

// mutexFunctions are the shell functions behind withMutex.
//
// mutex_running prints how many seconds process $1 has been running, "?" when
// it's there but ps can't say, and nothing when it's gone. A zombie is gone: it
// has nothing left to do, and in a container without an init it stays forever.
//
// mutex_left_behind says whether guard $1 is left behind. A guard without a pid
// in it, from a host that lost power, belongs to nobody. One from the future was
// made before the clock was set back, so it isn't a fresh one.
//
// mutex_lock looks at the guards below its own once more after making it. Without
// that, a shell that was paused after it found guard 1 left behind could take
// number 2 after a holder deleted both, while someone else holds the new number 1.
// It starts at the highest, because that's the order in which they stay true: a
// holder that deletes them puts a live guard at 1 first.
//
// mutex_say_held says on stderr who has the mutex (see mutexHolder).
//
// mutex_release frees the mutex. When there were left-behind guards below its
// own it deletes them first. To keep everyone out meanwhile, it puts a link to
// its own guard in place of number 1, and removes that last. Only a holder may do
// that: below the guard of a command that's stopped before it looked again, number
// 1 can be someone else's, so that command takes away no more than its own.
var mutexFunctions = `mutex_guard=; mutex_held=; mutex_me="$$ $mutex_id"; mutex_mine="$base/rr.mutex.new.$mutex_id"
mutex_running() {
	case "$1" in (''|*[!0-9]*) return;; esac
	mutex_ps=$(LC_ALL=C ps -o stat= -o etime= -p "$1" 2>/dev/null)
	if [ -z "$mutex_ps" ]; then
		if kill -0 "$1" 2>/dev/null || [ -d "/proc/$1" ]; then echo '?'; fi
		return
	fi
	printf '%s\n' "$mutex_ps" | awk '
		$1 ~ /^Z/ { exit }
		$2 !~ /^([0-9]+-)?([0-9]+:)?[0-9]+:[0-9]+$/ { print "?"; exit }
		{ n = split($2, t, /[-:]/); s = t[n] + 60 * t[n-1]; if (n > 2) s += 3600 * t[n-2]; if (n > 3) s += 86400 * t[n-3]; print s; exit }'
}
mutex_mtime() { ` + mtimeOf("$1") + `; }
mutex_left_behind() {
	[ -r "$1" ] || return 1
	mutex_owner=$(cat "$1" 2>/dev/null)
	mutex_made=$(mutex_mtime "$1")
	[ "$mutex_made" -gt 0 ] || return 1
	mutex_age=$(($(date +%s) - mutex_made))
	[ "$mutex_age" -gt "$mutex_grace" ] || [ "$mutex_age" -lt "-$mutex_grace" ] || return 1
	mutex_ran=$(mutex_running "${mutex_owner%% *}")
	case "$mutex_ran" in
	('') ;;
	('?') return 1;;
	(*) [ $((mutex_ran + mutex_tolerance)) -lt "$mutex_age" ] || return 1;;
	esac
	[ -r "$1" ] && [ "$(cat "$1" 2>/dev/null)" = "$mutex_owner" ]
}
mutex_below_left_behind() {
	mutex_below=$((mutex_number - 1))
	while [ "$mutex_below" -gt 0 ]; do
		mutex_left_behind "$base/rr.mutex.$mutex_below" || return 1
		mutex_below=$((mutex_below - 1))
	done
}
mutex_write_mine() {
	(umask 022; printf '%s\n' "$mutex_me" > "$mutex_mine") && return
	echo "cannot write in $base" >&2; exit "$mutex_failed"
}
mutex_check_links() {
	ln "$mutex_mine" "$mutex_mine.link" || [ ! -e "$mutex_mine" ] || { echo "cannot make hard links in $base" >&2; exit "$mutex_failed"; }
	rm -f "$mutex_mine.link"
}
mutex_say_held() {
	mutex_owner=$(cat "$mutex_guard" 2>/dev/null); mutex_owner=${mutex_owner%% *}
	case "$mutex_owner" in (''|*[!0-9]*) mutex_owner=0;; esac
	printf '` + mutexHeldPrefix + `%s %s\n' "$mutex_owner" "$mutex_guard" >&2
}
mutex_lock() {
	mutex_since=$(date +%s)
	while :; do
		mutex_write_mine
		mutex_number=1
		while mutex_left_behind "$base/rr.mutex.$mutex_number"; do mutex_number=$((mutex_number + 1)); done
		mutex_guard="$base/rr.mutex.$mutex_number"
		if ln "$mutex_mine" "$mutex_guard" 2>/dev/null; then
			rm -f "$mutex_mine"
			if mutex_below_left_behind; then mutex_held=1; return; fi
			rm -f "$mutex_guard"
		elif [ ! -e "$mutex_guard" ]; then
			mutex_check_links
		fi
		mutex_waited=$(($(date +%s) - mutex_since))
		if [ "$mutex_waited" -lt 0 ] || [ "$mutex_waited" -ge "$mutex_wait" ]; then mutex_say_held; exit "$mutex_busy"; fi
		sleep 0.05 2>/dev/null || sleep 1
	done
}
mutex_release() {
	trap '' HUP INT TERM PIPE
	if [ "$mutex_guard" ] && [ "$(cat "$mutex_guard" 2>/dev/null)" = "$mutex_me" ]; then
		if [ "$mutex_held" ] && [ "$mutex_number" -gt 1 ]; then mutex_delete_left_behind; fi
		rm -f "$mutex_guard"
	fi
	rm -f "$mutex_mine"
	rm -rf "$scratch"
}
mutex_delete_left_behind() {
	ln "$mutex_guard" "$mutex_mine" 2>/dev/null && mv -f "$mutex_mine" "$base/rr.mutex.1" 2>/dev/null || return
	mutex_below=2
	while [ "$mutex_below" -lt "$mutex_number" ]; do
		rm -f "$base/rr.mutex.$mutex_below"
		mutex_below=$((mutex_below + 1))
	done
	rm -f "$mutex_guard"
	mutex_guard="$base/rr.mutex.1"
}`
