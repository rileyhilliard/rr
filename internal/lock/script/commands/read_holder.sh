# shellcheck disable=SC2154 # build.go sets the variables
# Prints a run's info.json. It fails for a run on a shared host that's being taken
# over: that has lost the host, whatever the file says.
cat "$dir/info.json" && [ ! -e "$dir/retired" ]
