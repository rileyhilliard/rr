# shellcheck disable=SC2154 # build.go sets the variables
# One heartbeat of $holder's run in $dir.
#
# It can reach the host after the lock changed hands, so it checks the file again. -c
# never creates it: an empty file would keep the next holder from claiming its new
# lock directory.
#
# On a shared host it touches the lock's own info.json too, which an rr that doesn't
# know shared locks goes by. That's only for as long as this run is there, or a lock
# without live runs would stay fresh.
[ "$(cat "$dir/info.json")" = "$holder" ] && touch -c "$dir/info.json" || exit "$held"
if [ "$shared" ]; then [ ! -e "$dir/retired" ] && touch -c "$lock/info.json"; fi
