# shellcheck disable=SC2154 # build.go sets the variables
# What commands that change a shared lock have in common. They hold the mutex while
# they use these, unless a comment says otherwise. Needs age.sh, guard.sh and mutex.sh.

# has_no_runs says whether nobody is in the shared lock.
has_no_runs() { [ ! -e "$lock/runs" ] || { names=$(ls "$lock/runs" 2>/dev/null) && [ -z "$names" ]; }; }

# free_slot COUNT sets slot to the lowest one below COUNT that no run has.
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

# fold_case is for directories that exist, where the host says how they're spelled,
# and only the case can differ.
fold_case() { LC_ALL=C tr 'A-Z' 'a-z'; }

# overlaps A B says whether the directories are the same, or one is inside the other.
# Both have to be folded the same way. A run's file folded has its directory in
# the form that package lock compares.
overlaps() {
	case "${1%/}/" in ("${2%/}/"*) return 0;; esac
	case "${2%/}/" in ("${1%/}/"*) return 0;; esac
	return 1
}

# close_lock NAMES takes the lock away, runs and all, if NAMES is all that's in runs/.
# It happens in one rename, so a command that's killed leaves the lock as it was or
# gone. An older rr can have replaced the lock until the guard is made, and its lock
# has no file shared.
close_lock() {
	must_claim_removal "$lock" "$close_wait"
	if [ ! -f "$lock/shared" ] || [ "$(ls "$lock/runs" 2>/dev/null)" != "$1" ]; then rm -f "$guard"; exit "$held"; fi
	mv "$lock" "$scratch" || { rm -f "$guard"; exit "$failed"; }
}
