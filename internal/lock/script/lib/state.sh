# shellcheck disable=SC2154 # build.go sets the variables
# Prints a host's lock. Nothing here holds the mutex, so anything can change or go
# away between two steps. Needs age.sh.
#
# Each line starts with what it's about. What files contain is in hex, and a file's
# name comes last on its line, so nothing in them can look like another line or
# field:
#
#	whole <age> i<hex of info.json>             one run has the host
#	shared <capacity>                           runs share it, one line for each:
#	run <age> r<1 when retired> s<slot,...> d<hex of dir> i<hex of info.json> <name>
#	free                                        the lock was given up meanwhile
#
# An age is in seconds by the host's clock, and -1 when unknown. ParseState reads
# this, and the lines that read_state.sh adds.

to_hex() { od -An -v -tx1 | tr -d ' \t\n'; }

# hex_of FILE BYTES prints at most BYTES of FILE.
hex_of() { head -c "$2" "$1" 2>/dev/null | to_hex; }

# age_since TIME prints how many seconds ago TIME was, -1 when TIME is unknown.
age_since() {
	if [ "$1" -le 0 ]; then echo -1; return; fi
	age=$(($(date +%s) - $1))
	if [ "$age" -lt 0 ]; then echo 0; else echo "$age"; fi
}

# print_run NAME leaves out a run that's gone by the time it was read.
print_run() {
	run="$lock/runs/$1"
	info=$(hex_of "$run/info.json" "$limit"); dir=$(hex_of "$run/dir" "$limit")
	slots=$(ls "$run" 2>/dev/null | sed -n 's/^slot\.\([0-9][0-9]*\)$/\1/p' | tr '\n' ,)
	if [ -e "$run/retired" ]; then retired=1; else retired=; fi
	age=$(age_since "$(last_sign "$run")")
	if [ -d "$run" ]; then printf 'run %s r%s s%s d%s i%s %s\n' "$age" "$retired" "$slots" "$dir" "$info" "$1"; fi
}

# print_lock looks at the kind of lock again at the end.
print_lock() {
	if [ -d "$lock" ] && [ ! -f "$lock/shared" ]; then
		info=$(hex_of "$lock/info.json" "$limit"); age=$(age_since "$(mtime "$lock/info.json")")
		if [ -d "$lock" ] && [ ! -f "$lock/shared" ]; then printf 'whole %s i%s\n' "$age" "$info"; return; fi
	fi
	if [ -e "$lock" ] && [ ! -d "$lock" ]; then echo "$lock is not a directory" >&2; exit "$failed"; fi
	[ -d "$lock" ] || return 0
	printf 'shared %s\n' "$(head -c 20 "$lock/shared" 2>/dev/null | tr -cd 0-9)"
	names=$(ls "$lock/runs" 2>/dev/null) || [ ! -d "$lock/runs" ] || { echo "cannot list $lock/runs" >&2; exit "$failed"; }
	printf '%s\n' "$names" | while IFS= read -r name; do
		if [ "$name" ]; then print_run "$name"; fi
	done
	[ -f "$lock/shared" ] || echo free
}
