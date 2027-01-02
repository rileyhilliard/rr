# shellcheck disable=SC2154 # build.go sets the variables
# Joins a shared host, or opens it for sharing when it's free, and prints the slot.
#
# It first writes the whole run directory elsewhere. In the lock it's then there
# completely or not at all. It's the same for the lock itself when there's none: it's
# renamed into place with shared, info.json and its first run in it, so a command
# that's killed leaves no lock that belongs to nobody.
#
# Uses $key, $dir and $folded (the run's directory), $info, $group (the lock's own
# info.json), $slots, $coming_back (empty for a run that is the one coming back), and
# the function make_job_key.

run="$scratch/run"

# is_moved DIR says whether DIR has left $scratch. The host can kill an mv that has
# just done its work.
is_moved() { [ -d "$scratch" ] && [ ! -e "$1" ]; }

# delete_leftovers deletes what killed commands left next to the lock, by age. Every
# command has names of its own there, which end in its shell's pid, and one that was
# paused for long still needs its files. A ticket's temporary file has no pid, and a
# run can do without it. Only the names are read from find: a path could have a
# newline in it.
delete_leftovers() {
	find "$base/" -maxdepth 1 '(' -name 'rr.scratch.*' -o -name 'rr.mutex.new.*' ')' -mmin +10 -exec basename '{}' ';' 2>/dev/null |
		while IFS= read -r name; do
			case "$name" in (rr.scratch.*|rr.mutex.new.*) ;; (*) continue;; esac
			maker=${name%.link}
			[ "$(mutex_running "${maker##*.}")" ] || rm -rf "${base:?}/$name"
		done
}

# write_run writes this run's directory in $scratch.
write_run() {
	mkdir "$scratch" "$run" && printf '%s\n' "$info" > "$run/info.json" && printf '%s\n' "$dir" > "$run/dir" &&
		printf '%s\n' "$folded" > "$run/folded" && ( cd "$run" && make_job_key )
}

# being_removed prints something while an older rr may be about to take the lock away
# because nobody touched it for long. Such an rr makes its guard first and then looks
# at info.json's time. So a run that touches info.json first and finds no guard
# after that is safe from it.
being_removed() {
	ls "$lock" | while IFS= read -r name; do
		case "$name" in (removing.*) left_over "$lock/$name" || echo "$name";; esac
	done
}

# check_lock exits unless this run may enter the lock that's there. An info.json
# that's missing is written again: an rr that doesn't know shared locks goes by it.
check_lock() {
	[ -f "$lock/shared" ] && [ "$(cat "$lock/shared")" = "$slots" ] || exit "$held"
	if [ -f "$lock/info.json" ]; then touch -c "$lock/info.json"; else
		printf '%s\n' "$group" > "$scratch/info" && mv -f "$scratch/info" "$lock/info.json" || exit "$failed"
	fi
	[ -z "$(being_removed)" ] || exit "$busy"
	[ ! -e "$lock/runs/$key" ] && [ -z "$(runs_in_the_way)" ] || exit "$same_dir"
}

# runs_in_the_way prints the runs whose directories overlap with this one's. A run
# whose directory can't be read could be anywhere, so it counts too.
runs_in_the_way() {
	ls "$lock/runs" | while IFS= read -r name; do
		if other=$(cat "$lock/runs/$name/folded" 2>/dev/null) && ! overlaps "$folded" "$other"; then continue; fi
		echo "$name"
	done
}

enter_lock() {
	mv "$run" "$lock/runs/$key" || is_moved "$run" && return
	if [ -d "$lock/runs" ]; then exit "$failed"; else exit "$busy"; fi
}

# open_lock puts a new lock into place. An rr that wants the whole host makes the lock
# with mkdir and without the mutex, so it can get there between our look and this
# rename. mv then fails, or puts our lock inside the other one, where it's removed
# again. If the other lock was still empty, the rename can replace it. Its maker then
# finds our info.json where it wants to write its own, and leaves the lock to us.
open_lock() {
	opened="$scratch/opened"
	mkdir "$opened" "$opened/runs" && echo "$slots" > "$opened/shared" && printf '%s\n' "$group" > "$opened/info.json" &&
		mv "$run" "$opened/runs/$key" || exit "$failed"
	mv "$opened" "$lock" || is_moved "$opened" || { [ -d "$lock" ] && exit "$held"; exit "$failed"; }
	[ -d "$lock/runs/$key" ] && return
	rm -rf "$lock/opened"
	exit "$held"
}

[ ! -d "$lock" ] || is_our_lock || exit "$held"
delete_leftovers
write_run || { echo "cannot write a run in $base" >&2; exit "$failed"; }

mutex_lock
if [ -f "$lock/shared" ] && has_no_runs; then close_lock ''; fi
is_free=; slot=0
if [ -d "$lock" ]; then check_lock; else is_free=1; fi
if [ "$coming_back" ] && is_coming_back; then exit "$same_dir"; fi
[ "$is_free" ] || free_slot "$slots" || exit "$no_slot"
true > "$run/slot.$slot" || exit "$failed"
if [ "$is_free" ]; then open_lock; else enter_lock; fi
echo "$slot"
