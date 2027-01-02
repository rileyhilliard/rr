# shellcheck disable=SC2154 # build.go sets the variables
# Uses $coming_back, and needs queue.sh.

# is_coming_back says whether a run whose directory has the hash $coming_back is in
# line to take back a host that it gave up for others.
is_coming_back() { [ -n "$(each_ticket print_if_coming_back :)" ]; }
print_if_coming_back() {
	case "$1" in (*-r"$coming_back") printf '%s\n' "$1";; esac
}
