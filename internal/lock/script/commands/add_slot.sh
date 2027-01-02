# shellcheck disable=SC2154 # build.go sets the variables
# Gives $holder's run another slot, and prints which.
mutex_lock
is_active || exit "$held"
free_slot "$(head -c 20 "$lock/shared" | tr -cd 0-9)" || exit "$held"
true > "$run/slot.$slot" || exit "$failed"
echo "$slot"
