# shellcheck disable=SC2154 # build.go sets the variables
# What a run has to be like for a command to touch it, besides is_active. The command
# gets the name of one of these in $check. Needs run.sh.
#
# Uses $stale_after, $mark and $slot.

# is_abandoned says whether $run is $holder's, which gave its last sign of life more
# than $stale_after seconds ago.
is_abandoned() { is_holder && [ $(($(date +%s) - $(last_sign "$run"))) -gt "$stale_after" ]; }

# is_marked says whether retire.sh left $mark in $run. Each mark is unique.
is_marked() { [ -n "$mark" ] && [ "$(cat "$run/retired" 2>/dev/null)" = "$mark" ]; }

# has_slot says whether $holder's run has $slot. It can have given that to another.
has_slot() { is_holder && [ -e "$run/slot.$slot" ]; }
