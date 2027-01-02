# shellcheck disable=SC2154 # build.go sets the variables
# Removes $run with its slots, if $check says so, and the lock with it if that was
# the last run. $check is is_active, is_abandoned, is_marked or has_slot. With
# $only_ours set, it leaves another login user's lock alone.
[ -z "$only_ours" ] || is_our_lock || exit "$held"
mutex_lock
"$check" || exit "$held"
names=$(ls "$lock/runs") || exit "$failed"
if [ "$names" = "$key" ]; then close_lock "$key"; else mv "$run" "$scratch" || exit "$failed"; fi
