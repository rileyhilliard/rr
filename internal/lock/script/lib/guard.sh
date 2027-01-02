# shellcheck disable=SC2154 # build.go sets the variables
# How a command becomes the only one that may remove a directory. It works without
# the mutex, and every rr that shares the host goes by these files, whatever its
# version. Needs age.sh.

# left_over GUARD says whether GUARD is older than a removal can take. Where stat
# doesn't work none is, and one that was left behind needs rr unlock.
left_over() {
	at=$(mtime "$1")
	[ "$at" -gt 0 ] && [ $(($(date +%s) - at)) -gt "$guard_ttl" ]
}

# claim_removal DIR SECONDS creates the guard file in DIR, sets guard to it, and
# waits for another removal for up to SECONDS. It fails when that one still goes
# on, and exits with $held when DIR is gone, or with $failed when the host can't
# create the guard.
#
# A guard that was left behind stays where it is, and the next run creates one with
# the next number. Deleting it would be a race: of two runs that found it, the
# slower one could delete the guard the other just created.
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
			[ ! -e "$guard" ] || return 1
			echo "cannot create $guard" >&2
			exit "$failed"
		fi
		sleep 1
	done
}

# must_claim_removal DIR SECONDS is claim_removal for a command that can't go on
# without. It says on stderr what it waited for.
must_claim_removal() {
	claim_removal "$1" "$2" || { echo "another run is removing $1, as $guard says" >&2; exit "$busy"; }
}

# is_our_lock says whether this login user can write in the lock. Else it's another
# user's, and only that user's runs can clear it.
is_our_lock() { [ -w "$lock" ]; }
