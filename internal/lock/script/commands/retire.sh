# shellcheck disable=SC2154 # build.go sets the variables
# Marks an abandoned run as retired, and prints the mark. From then on the run has
# lost the host for good, even if it comes back to life.
#
# If an earlier takeover didn't get further than its mark, that one is used. An empty
# mark, from a host that lost power, is written again: it would fit a run without one.
# The file comes into place in one rename, so a command that's killed leaves none.
is_our_lock || exit "$held"
mutex_lock
[ -e "$run/retired" ] || is_abandoned || exit "$held"
if [ -z "$(cat "$run/retired" 2>/dev/null)" ]; then
	echo "$mutex_id" > "$scratch" && mv -f "$scratch" "$run/retired" || exit "$failed"
fi
cat "$run/retired"
