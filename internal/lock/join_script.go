package lock

// The command with which a run joins a shared host, or opens one for sharing.

import (
	"encoding/json"
	"fmt"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/util"
)

// groupCommand is what an older rr shows as the command of a shared lock.
const groupCommand = "shared by several rr runs"

// groupInfo is the info.json of a shared lock itself. It's there for an rr that
// doesn't know shared locks, which takes it for one run's. Its pid is 0, which
// that rr never counts as dead, so it waits for as long as some run touches the
// file.
type groupInfo struct {
	LockInfo
	Shared int `json:"shared"` // how many slots there are
}

// newGroupInfo is the info.json of a shared lock that opener's run opens.
func newGroupInfo(opener *LockInfo, slots int) ([]byte, error) {
	return json.Marshal(groupInfo{
		LockInfo: LockInfo{
			User: opener.User, Hostname: opener.Hostname, MachineToken: opener.MachineToken,
			Started: opener.Started, Command: groupCommand,
		},
		Shared: slots,
	})
}

// joining is a run that wants a slot, as joinShared gets it.
type joining struct {
	infoJSON   []byte
	groupJSON  []byte // for a lock that isn't there yet
	dir        string // as the host resolves it
	configDir  string // as its config names it
	slots      int
	resuming   bool
	keyCommand string // "" for none
}

// command is the shell command that joins, and prints the slot it got.
//
// It first writes the whole run directory elsewhere. In the lock it's then there
// completely or not at all. It's the same for the lock itself when there's none:
// it's renamed into place with shared, info.json and its first run in it, so a
// command that's killed leaves no lock that belongs to nobody.
func (j joining) command(cfg config.LockConfig) string {
	keyCommand := j.keyCommand
	if keyCommand == "" {
		keyCommand = "true"
	}
	comingBack := ""
	if !j.resuming {
		isOurs := fmt.Sprintf(`case "$n" in (*-r%s) printf '%%s\n' "$n";; esac`, dirHash(j.configDir))
		comingBack = fmt.Sprintf("q=%q\n[ -z \"$(%s)\" ] || exit %d", queueDir(cfg), eachTicket(isOurs, ":"), exitSameDir)
	}
	prepare := onLock(cfg) + fmt.Sprintf(`key=%s; dir=%s; folded=%s; slots=%d; same_dir=%d; group=%s; info=%s; run="$scratch/run"
%s
mkdir "$scratch" "$run" && printf '%%s\n' "$info" > "$run/info.json" && printf '%%s\n' "$dir" > "$run/dir" && printf '%%s\n' "$folded" > "$run/folded" && ( cd "$run" && {
%s
} ) || { echo "cannot write a run in $base" >&2; exit "$failed"; }`,
		dirKey(j.dir), util.ShellQuote(j.dir), util.ShellQuote(foldName(j.dir)), j.slots, exitSameDir, util.ShellQuote(string(j.groupJSON)),
		util.ShellQuote(string(j.infoJSON)), joinPreparation, keyCommand)
	return withMutexAfter(cfg, prepare, joinFunctions+fmt.Sprintf(`
if [ -f "$lock/shared" ] && has_no_runs; then close_lock ''; fi
is_free=; slot=0
if [ -d "$lock" ]; then check_lock; else is_free=1; fi
%s
[ "$is_free" ] || free_slot "$slots" || exit %d
true > "$run/slot.$slot" || exit "$failed"
if [ "$is_free" ]; then open_lock; else enter_lock; fi
echo "$slot"`, comingBack, exitNoSlot))
}

// joinPreparation runs before the wait for the mutex. A lock that this login
// user can't write in is someone else's, so the host is taken.
//
// It also deletes what killed commands left next to the lock, by age. Every
// command has names of its own there, which end in its shell's pid, and one that
// was paused for long still needs its files. A ticket's temporary file has no pid,
// and a run can do without it. Only the names are read from find: a path could
// have a newline in it.
const joinPreparation = `[ ! -d "$lock" ] || [ -w "$lock" ] || exit "$held"
find "$base/" -maxdepth 1 '(' -name 'rr.scratch.*' -o -name 'rr.mutex.new.*' ')' -mmin +10 -exec basename '{}' ';' 2>/dev/null |
	while IFS= read -r name; do
		case "$name" in (rr.scratch.*|rr.mutex.new.*) ;; (*) continue;; esac
		maker=${name%.link}
		[ "$(mutex_running "${maker##*.}")" ] || rm -rf "$base/$name"
	done`

// joinFunctions are the steps of joining.
//
// check_lock exits unless this run may enter the lock that's there. A run whose
// directory can't be read could be anywhere, so it counts as being in the way.
// An info.json that's missing is written again: an rr that doesn't know shared
// locks goes by it.
//
// is_moved says whether directory $1 has left $scratch. The host can kill an mv
// that has just done its work.
//
// An rr that wants the whole host makes the lock with mkdir and without the
// mutex, so it can get there between our look and open_lock's rename. mv then
// fails, or puts our lock inside the other one, where it's removed again. If the
// other lock was still empty, the rename can replace it. Its maker then finds our
// info.json where it wants to write its own, and leaves the lock to us.
const joinFunctions = `is_moved() { [ -d "$scratch" ] && [ ! -e "$1" ]; }
check_lock() {
	[ -f "$lock/shared" ] && [ "$(cat "$lock/shared")" = "$slots" ] || exit "$held"
	if [ -f "$lock/info.json" ]; then touch -c "$lock/info.json"; else
		printf '%s\n' "$group" > "$scratch/info" && mv -f "$scratch/info" "$lock/info.json" || exit "$failed"
	fi
	[ -z "$(being_removed)" ] || exit "$busy"
	[ ! -e "$lock/runs/$key" ] && [ -z "$(runs_in_the_way)" ] || exit "$same_dir"
}
runs_in_the_way() {
	ls "$lock/runs" | while IFS= read -r name; do
		if other=$(cat "$lock/runs/$name/folded" 2>/dev/null) && ! overlaps "$folded" "$other"; then continue; fi
		echo "$name"
	done
}
enter_lock() {
	mv "$run" "$lock/runs/$key" || is_moved "$run" && return
	if [ -d "$lock/runs" ]; then exit "$failed"; else exit "$busy"; fi
}
open_lock() {
	opened="$scratch/opened"
	mkdir "$opened" "$opened/runs" && echo "$slots" > "$opened/shared" && printf '%s\n' "$group" > "$opened/info.json" &&
		mv "$run" "$opened/runs/$key" || exit "$failed"
	mv "$opened" "$lock" || is_moved "$opened" || { [ -d "$lock" ] && exit "$held"; exit "$failed"; }
	[ -d "$lock/runs/$key" ] && return
	rm -rf "$lock/opened"
	exit "$held"
}`
