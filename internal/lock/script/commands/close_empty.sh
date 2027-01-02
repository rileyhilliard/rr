# shellcheck disable=SC2154 # build.go sets the variables
# Removes a shared lock that has no runs in it. Joining and leaving never make one, but
# a removal that was cut short can, and no run would ever give it up.
is_our_lock || exit "$held"
mutex_lock
[ -f "$lock/shared" ] && has_no_runs || exit "$held"
close_lock ''
