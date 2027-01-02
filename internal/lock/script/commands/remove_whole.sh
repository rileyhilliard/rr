# shellcheck disable=SC2154 # build.go sets the variables
# Removes the lock of a run that has the whole host, if info.json still says
# $holder, and its last heartbeat is more than $stale_after seconds ago. Jobs that the
# run left are checked or stopped first. Prints "stopped" if it stopped any.
#
# The check and the removal are one command, but two of those can overlap, and the
# slower one could then delete a lock taken in between. So only the command that
# makes the guard inside this lock directory may remove it. The rename takes the
# directory away in one step, guard and all, so nobody can make a guard in one that's
# half gone.
#
# Uses $lock, $holder, $stale_after, $gone, $removal_wait and the function do_jobs.

info_file="$lock/info.json"
[ -d "$lock" ] || exit "$held"
[ -w "$lock" ] || { echo "$lock is not writable" >&2; exit "$failed"; }
now=$(date +%s)
claim_removal "$lock" "$removal_wait" || { echo "another run is removing it (if none is, use rr unlock)" >&2; exit "$failed"; }
if [ ! -f "$info_file" ] || [ "$(cat "$info_file")" != "$holder" ] || [ $((now - $(mtime "$info_file"))) -le "$stale_after" ]; then
	rm -f "$guard"
	exit "$held"
fi
do_jobs "$lock"
case $? in
("$jobs_running") rm -f "$guard"; exit "$held";;
("$jobs_stopped") echo stopped;;
esac
mv "$lock" "$gone" || { rm -f "$guard"; exit "$failed"; }
rm -rf "$gone" || true
