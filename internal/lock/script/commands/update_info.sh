# shellcheck disable=SC2154 # build.go sets the variables
# Replaces the info.json of a run that still has the host with $info.
#
# The host can run this after rr gave up on it, when another run may have the lock.
# So it looks for itself whether the file still says $holder. When the host can't
# write the new one, the old one stays.
file="$dir/info.json"
[ "$(cat "$file")" = "$holder" ] || exit "$held"
printf '%s\n' "$info" > "$file.new" && mv -f "$file.new" "$file" || { rm -f "$file.new"; exit "$failed"; }
