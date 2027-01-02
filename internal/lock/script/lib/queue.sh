# shellcheck disable=SC2154 # build.go sets the variables
# The queue: a directory with a ticket for each waiting run. Needs age.sh.

# each_ticket LIVE EXPIRED calls one of these commands with the name of each ticket.
#
# A ticket from the future is one written before the host's clock was set back, so
# it's as dead as an old one: a live one is touched every poll.
#
# It always succeeds. A file that can't be removed, or that's in the place of the
# queue, says nothing about the rest of the command.
each_ticket() {
	now=$(date +%s)
	LC_ALL=C ls "$queue" 2>/dev/null | while IFS= read -r ticket; do
		made=$(mtime "$queue/$ticket")
		case "$made" in (''|*[!0-9]*) made=0;; esac
		age=$((now - made))
		if [ "$age" -gt "$ticket_ttl" ] || [ "$age" -lt "-$ticket_ttl" ]; then "$2" "$ticket"; else "$1" "$ticket"; fi
	done || true
}
