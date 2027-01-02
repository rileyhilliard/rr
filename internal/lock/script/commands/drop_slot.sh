# shellcheck disable=SC2154 # build.go sets the variables
# Gives back $slot of $holder's run. One that it doesn't have is given back already.
mutex_lock
is_active || exit "$held"
file="$run/slot.$slot"
[ -e "$file" ] || exit 0
if [ "$(ls "$run" | grep -c '^slot[.]')" -lt 2 ]; then echo "it is the only slot this run has" >&2; exit "$last_slot"; fi
rm -f "$file"
[ ! -e "$file" ] || exit "$failed"
