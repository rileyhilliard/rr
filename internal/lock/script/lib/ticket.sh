# shellcheck disable=SC2154 # build.go sets the variables
# Uses $content, and $new for a path next to the queue that nothing else uses.

# write_ticket NAME writes $content as that ticket. It goes into place in one rename:
# a run that reads half a ticket would take it for an older rr's. Until then it's
# next to the queue, in $new, because an older rr counts every file in there.
write_ticket() {
	mkdir -p "$queue" && printf '%s\n' "$content" > "$new" && mv -f "$new" "$queue/$1" && return
	rm -f "$new"
	return 1
}
