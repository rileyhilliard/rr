package lock

// The shell that the commands on a shared lock are made of. They all run with
// the host's mutex held, unless a function says otherwise.

import (
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/util"
)

// More exit codes of commands on a shared lock. exitLockHeld means that the run
// or the lock isn't what the command was for, so it changed nothing.
const (
	exitSameDir  = 77 // a run in an overlapping directory has the host, or is coming back to it
	exitNoSlot   = 78 // every slot is taken
	exitLastSlot = 80 // a run can't give back its only slot this way
)

// closeWaitSeconds is how long closing the shared lock waits for an older rr
// that is removing it. It's short, since it holds up everyone else.
const closeWaitSeconds = 2

// maxInfoBytes bounds how much of an info.json is read, in case something else
// wrote the file. rr writes one with a single command, and no system takes a
// longer one than this.
const maxInfoBytes = 1024 * 1024

// onLock is shell that defines sharedFunctions for cfg's lock.
func onLock(cfg config.LockConfig) string {
	return fmt.Sprintf("lock=%q; held=%d; failed=%d; busy=%d; limit=%d; guard_ttl=%d\n%s\n",
		LockDir(cfg), exitLockHeld, exitLockFailed, exitMutexBusy, maxInfoBytes, int(removalGuardTTL.Seconds()), sharedFunctions)
}

// onRun is onLock for a command about the run in runDir, as long as it's
// holder's.
func onRun(cfg config.LockConfig, runDir string, holder []byte) string {
	return onLock(cfg) + fmt.Sprintf("run=%q; key=%s; holder=%s\n",
		runDir, util.ShellQuote(path.Base(runDir)), util.ShellQuote(strings.TrimRight(string(holder), "\n")))
}

// silentFor is a shell condition: the run $run gave its last sign of life longer
// ago than staleAfter, or staleAfter isn't set.
func silentFor(staleAfter time.Duration) string {
	return fmt.Sprintf(`[ $(($(date +%%s) - $(last_sign "$run"))) -gt %d ]`, staleSeconds(staleAfter))
}

// sharedFunctions are what the commands on a shared lock have in common.
//
// last_sign prints when run directory $1 gave its last sign of life. One without
// an info.json is broken, and goes by its own age, or it would stay forever.
//
// is_holder says whether $run is still $holder's. is_active adds that nobody is
// taking it over.
//
// overlaps says whether directories $1 and $2 are the same, or one is inside the
// other.
//
// free_slot sets slot to the lowest one below $1 that no run has.
//
// claim_removal, which needs no mutex, creates the guard file that whoever
// removes the directory $1 has to have, as removeLockHeldBy does, and waits for
// another removal for up to $2 seconds. It says on stderr what it waited for: the
// mutex is the only thing a command can wait for without a word. Older versions
// don't know the mutex but they do know this guard.
//
// being_removed prints something while an older rr may be about to take the lock
// away because nobody touched it for long. Such an rr makes its guard first and
// then looks at info.json's time. So a run that touches info.json first and finds
// no guard after that is safe from it.
//
// close_lock takes the lock away, runs and all, if $1 is all that's in runs/. It
// happens in one rename, so a command that's killed leaves the lock as it was or
// gone. An older rr can have replaced the lock until the guard is made, and its
// lock has no file shared.
//
// remove_run takes $run away, and the lock with it if that was the last one.
var sharedFunctions = `mtime() { ` + mtimeOf("$1") + `; }
last_sign() {
	at=$(mtime "$1/info.json")
	if [ "$at" -gt 0 ]; then echo "$at"; else mtime "$1"; fi
}
is_holder() { [ -d "$run" ] && [ "$(head -c "$limit" "$run/info.json" 2>/dev/null)" = "$holder" ]; }
is_active() { [ -f "$run/info.json" ] && [ ! -e "$run/retired" ] && is_holder; }
overlaps() {
	case "${1%/}/" in ("${2%/}/"*) return 0;; esac
	case "${2%/}/" in ("${1%/}/"*) return 0;; esac
	return 1
}
free_slot() {
	taken=$(find "$lock/runs" -name 'slot.*') || { echo "cannot tell which slots in $lock/runs are taken" >&2; exit "$busy"; }
	slot=0
	while [ "$slot" -lt "$1" ]; do
		case "$taken
" in
		(*"/slot.$slot
"*) slot=$((slot + 1));;
		(*) return 0;;
		esac
	done
	return 1
}
has_no_runs() { [ ! -e "$lock/runs" ] || { names=$(ls "$lock/runs" 2>/dev/null) && [ -z "$names" ]; }; }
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
			if [ -e "$guard" ]; then echo "another run is removing $1, as $guard says" >&2; exit "$busy"; fi
			echo "cannot create $guard" >&2
			exit "$failed"
		fi
		sleep 1
	done
}
being_removed() {
	ls "$lock" | while IFS= read -r name; do
		case "$name" in (removing.*) left_over "$lock/$name" || echo "$name";; esac
	done
}
close_lock() {
	claim_removal "$lock" ` + fmt.Sprint(closeWaitSeconds) + `
	if [ ! -f "$lock/shared" ] || [ "$(ls "$lock/runs" 2>/dev/null)" != "$1" ]; then rm -f "$guard"; exit "$held"; fi
	mv "$lock" "$scratch" || { rm -f "$guard"; exit "$failed"; }
}
remove_run() {
	names=$(ls "$lock/runs") || exit "$failed"
	if [ "$names" = "$key" ]; then close_lock "$key"; else mv "$run" "$scratch" || exit "$failed"; fi
}`
