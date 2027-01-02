# shellcheck disable=SC2154 # build.go sets the variables
# Prints the lock (see state.sh) and the queue, and where $asked is on this host:
#
#	dir <hex>                                   the asking run's directory, resolved
#	ticket i<hex of its content> <name>
#
# It first refreshes the ticket $own, if there is one. $on_expired is what it does
# with expired tickets: remove_ticket or leave_ticket.
#
# Uses $lock, $queue, $asked, $own, $on_expired and $ticket_limit.

print_ticket() { printf 'ticket i%s %s\n' "$(hex_of "$queue/$1" "$ticket_limit")" "$1"; }
remove_ticket() { rm -f "$queue/$1"; }
leave_ticket() { :; }

resolved=$(real_dir "$asked") || exit "$unknown_dir"
printf 'dir %s\n' "$(printf '%s' "$resolved" | to_hex)"
if [ "$own" ]; then
	if [ "$(cat "$queue/$own" 2>/dev/null)" = "$content" ]; then touch -c "$queue/$own"; else
		write_ticket "$own" || touch -c "$queue/$own"
	fi
fi
print_lock
each_ticket print_ticket "$on_expired"
