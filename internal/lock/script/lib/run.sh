# shellcheck disable=SC2154 # build.go sets the variables
# What commands about one run on a shared host have in common.
#
# Uses $run (its directory), $key (that one's name) and $holder (what its info.json
# has to say).

# is_holder says whether $run is still $holder's.
is_holder() { [ -d "$run" ] && [ "$(head -c "$limit" "$run/info.json" 2>/dev/null)" = "$holder" ]; }

# is_active adds that nobody is taking it over.
is_active() { [ -f "$run/info.json" ] && [ ! -e "$run/retired" ] && is_holder; }
