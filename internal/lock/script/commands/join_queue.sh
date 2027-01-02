# shellcheck disable=SC2154 # build.go sets the variables
# Writes a ticket at the back of the line, and prints its name.
#
# The host's clock names the ticket, so waiters on different machines sort by one
# clock. Two that arrive in the same second go in any order. An $after that's further
# ahead than $ticket_ttl is from before the clock was set back, and following it would
# put every new run ahead of this one.
#
# Uses $queue, $content, $after (the epoch of a ticket to sort behind, or 0) and
# $name_tail.
now=$(date +%s)
if [ "$after" -ge "$now" ] && [ "$after" -le $((now + ticket_ttl)) ]; then now=$((after + 1)); fi
name="$now-$name_tail"
write_ticket "$name" && printf '%s\n' "$name"
