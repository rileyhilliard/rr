# shellcheck disable=SC2154 # build.go sets the variables

# claim_info writes $info to the new holder's info file $info_file, but only if there
# isn't one yet. It exits with $held when there is, and with $claim_failed when it
# can't be written.
#
# The lock's mkdir picks the holder on most systems, but some mkdir implementations
# (uutils coreutils, Ubuntu 26's default) can tell two racing runs they both created
# it. set -C makes the shell itself create the file exclusively (O_EXCL), so only one
# creates info.json.
#
# Creating the file and writing it are separate steps because on a full disk the
# first works and the second fails. The content isn't a heredoc: some shells keep
# those in a temp file, which fails on a full /tmp, and zsh exits 0 when writing one
# fails.
claim_info() {
	set -C
	true > "$info_file" || { [ -f "$info_file" ] && exit "$held"; exit "$claim_failed"; }
	set +C
	printf '%s\n' "$info" > "$info_file" || exit "$claim_failed"
}
