# shellcheck disable=SC2154 # build.go sets the variables
# Goes before a script that moves the directory $target out of the way. That only
# runs if no other run works in $target, inside it or around it, and none can begin to
# while it runs, because this keeps the mutex. Else it exits with $in_use.

# Who has the mutex doesn't matter here: the directory stays for a later cleanup.
mutex_say_held() { :; }

# is_unused DIR says whether nobody would miss DIR, which has to be folded (see
# overlaps). A run being taken over counts, since its command may still be going, and
# so does one whose directory can't be read: it could be anywhere. Directories inside
# this run's own are its own business.
is_unused() {
	own=$(fold_case < "$run/dir") || return 1
	case "${own%/}/" in ("${1%/}/"*) return 1;; esac
	names=$(ls "$lock/runs") || return 1
	printf '%s\n' "$names" | ( while IFS= read -r name; do
		[ "$name" = "$key" ] && continue
		other=$(fold_case < "$lock/runs/$name/dir") && ! overlaps "$1" "$other" || exit 1
	done )
}

mutex_lock
is_active && target=$(real_dir "$target") && target=$(printf '%s\n' "$target" | fold_case) && is_unused "$target" || exit "$in_use"
