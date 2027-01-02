# shellcheck disable=SC2154 # build.go sets the variables
# Takes the whole host for one run: makes the lock directory, and writes its holder.
#
# Even if the host runs this after rr gave up, the lock has a holder and can go
# stale. A directory without info.json would block every later run.
#
# Uses $lock, $info, $info_file, $coming_back (empty for a run that is the one coming back), and
# the function make_job_key.

mkdir "$lock" || { [ -d "$lock" ] && exit "$held"; exit "$failed"; }
claim_info
make_job_key || exit "$claim_failed"

# If another run of this directory is waiting to take the host back, this one gives
# the lock up again. It already checked the queue, but a round trip earlier, and the
# holder may have yielded in between. A run that yields writes its ticket before it
# lets go of the lock, so once we hold the lock the ticket is there to see. This has
# to come after the claim, not after the mkdir: until info.json is written the
# directory may be another run's (see claim_info).
[ "$coming_back" ] && is_coming_back || exit 0
rm -rf "$lock" || exit "$cannot_give_back"
exit "$gave_back"
