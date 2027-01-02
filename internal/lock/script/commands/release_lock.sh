# shellcheck disable=SC2154 # build.go sets the variables
# Removes the whole lock for rr unlock, and prints what was in it.
#
# One rename takes it away, so a run that's just joining is either in it or finds no
# lock. That's why it can do without the mutex, which a stuck host may not give. What
# it prints is read after the rename, so it's exactly what was removed. A lock that
# can't be deleted is put back: its files would only be in the way under another name.
#
# Uses $lock and $gone. With $only_holder set, it only removes a lock that
# $holder's run has all of. Then it also uses $removal_wait.

guard=
# let_go DIR deletes this command's guard, which is in DIR now.
let_go() { [ -z "$guard" ] || rm -f "$1/${guard##*/}"; }

[ -d "$lock" ] || exit "$held"
if [ "$only_holder" ]; then
	must_claim_removal "$lock" "$removal_wait"
	if [ -e "$lock/shared" ] || [ "$(head -c "$limit" "$lock/info.json" 2>/dev/null)" != "$holder" ]; then
		let_go "$lock"
		exit "$held"
	fi
fi
mv "$lock" "$gone" || { let_go "$lock"; exit "$failed"; }
taken=$lock; lock=$gone
( print_lock )
rm -rf "$gone" && exit
[ -e "$taken" ] || { let_go "$gone"; mv "$gone" "$taken"; }
exit "$failed"
