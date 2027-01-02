# shellcheck disable=SC2154 # build.go sets the variables
# The mutex: one command at a time may change a shared lock.
#
# It's a file rr.mutex.<n> next to rr.lock, hard-linked from a file with the shell's
# pid in it. A guard that was left behind is skipped, and the next number is used.
# Only the holder of the mutex deletes such guards, and only while its own is
# number 1, where everyone has to wait for it.
#
# A command does what it can beforehand, calls mutex_lock, and has the mutex from
# there until it ends. It can prepare files in $scratch, a path next to rr.lock that
# doesn't exist yet. What's there at the end is deleted after the mutex is free
# again, so that's also the way to delete a large directory. A command must not set
# a trap of its own.
#
# Uses $base, $scratch, $mutex_id, $mutex_wait, $mutex_grace, $mutex_tolerance,
# $mutex_busy and $mutex_failed. Everything it sets starts with mutex_.

mutex_guard=; mutex_held=; mutex_me="$$ $mutex_id"; mutex_mine="$base/rr.mutex.new.$mutex_id"

# mutex_running PID prints how many seconds a process has been running, "?" when it's
# there but ps can't say, and nothing when it's gone. A zombie is gone: it has
# nothing left to do, and in a container without an init it stays forever.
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
mutex_mtime() { stat -c %Y "$1" 2>/dev/null || stat -f %m "$1" 2>/dev/null || echo 0; }

# mutex_left_behind GUARD says whether GUARD is left behind: its process is gone or
# younger than it, and it still names the same one when it's read again after that.
# A guard without a pid in it, from a host that lost power, belongs to nobody. One
# from the future was made before the clock was set back, so it isn't a fresh one.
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

# mutex_below_left_behind looks at the guards below this command's own once more,
# after it made that. Without it, a shell that was paused after it found guard 1
# left behind could take number 2 after a holder deleted both, while someone else
# holds the new number 1. It starts at the highest, because that's the order in
# which they stay true: a holder that deletes them puts a live guard at 1 first.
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

# mutex_say_held says on stderr who has the mutex. ReadMutexHolder reads it.
mutex_say_held() {
	mutex_owner=$(cat "$mutex_guard" 2>/dev/null); mutex_owner=${mutex_owner%% *}
	case "$mutex_owner" in (''|*[!0-9]*) mutex_owner=0;; esac
	printf 'rr-mutex-held %s %s\n' "$mutex_owner" "$mutex_guard" >&2
}

# mutex_lock waits for the mutex, and exits with $mutex_busy when that takes longer
# than $mutex_wait seconds, or with $mutex_failed when the host can't make one.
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

# mutex_release frees the mutex and deletes $scratch. When there were left-behind
# guards below its own it deletes them first.
mutex_release() {
	trap '' HUP INT TERM PIPE
	if [ "$mutex_guard" ] && [ "$(cat "$mutex_guard" 2>/dev/null)" = "$mutex_me" ]; then
		if [ "$mutex_held" ] && [ "$mutex_number" -gt 1 ]; then mutex_delete_left_behind; fi
		rm -f "$mutex_guard"
	fi
	rm -f "$mutex_mine"
	rm -rf "$scratch"
}

# mutex_delete_left_behind deletes the guards below this command's own. To keep
# everyone out meanwhile, it puts a link to its own guard in place of number 1, and
# removes that last. Only a holder may do that: below the guard of a command that's
# stopped before it looked again, number 1 can be someone else's, so that command
# takes away no more than its own.
mutex_delete_left_behind() {
	ln "$mutex_guard" "$mutex_mine" 2>/dev/null && mv -f "$mutex_mine" "$base/rr.mutex.1" 2>/dev/null || return
	mutex_below=2
	while [ "$mutex_below" -lt "$mutex_number" ]; do
		rm -f "$base/rr.mutex.$mutex_below"
		mutex_below=$((mutex_below + 1))
	done
	rm -f "$mutex_guard"
	mutex_guard="$base/rr.mutex.1"
}

# From here on the mutex and $scratch are gone when the command ends, however it does.
trap mutex_release EXIT
trap 'exit 130' HUP INT TERM PIPE
