# shellcheck disable=SC2154 # build.go sets the variables
# Checks or stops the jobs of $run, if $check says so (see remove_run.sh), and
# prints "stopped" if it stopped any. It exits with $held when a job is left.
#
# It doesn't hold the mutex: this can take seconds. The removal guard in $run sees to
# it that one command at a time does this.
#
# Uses $removal_wait and the function do_jobs.
is_our_lock || exit "$held"
"$check" || exit "$held"

# claim_removal can't tell a full disk from another removal at first, so it waits, and
# then doesn't say why. This does.
note="$run/write.$$"
echo rr > "$note" && rm -f "$note" || { rm -f "$note"; [ -d "$run" ] || exit "$held"; exit "$failed"; }

must_claim_removal "$run" "$removal_wait"
"$check" || { rm -f "$guard"; exit "$held"; }
do_jobs "$run"
case $? in
("$jobs_running") rm -f "$guard"; exit "$held";;
("$jobs_stopped") echo stopped;;
esac
rm -f "$guard"
