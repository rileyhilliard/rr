package lock

// The command that prints a host's lock and queue, and how its output is read.
//
// Each line starts with what it's about. What files contain is in hex, and a
// file's name comes last on its line, so nothing in them can look like another
// line or field:
//
//	dir <hex>                                   the asking run's directory, resolved
//	whole <age> i<hex of info.json>             one run has the host
//	shared <capacity>                           runs share it, one line for each:
//	run <age> r<1 when retired> s<slot,...> d<hex of dir> i<hex of info.json> <name>
//	free                                        the lock was given up meanwhile
//	ticket i<hex of its content> <name>
//
// An age is in seconds by the host's clock, and -1 when unknown.

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/util"
)

// exitUnknownDir is the exit code of a command that can't resolve a directory.
const exitUnknownDir = 81

// readStateCommand is the command readHostState runs.
func readStateCommand(cfg config.LockConfig, dir string, own *Ticket, readOnly bool) string {
	resolve := realDir(dir)
	if !readOnly {
		resolve = makeIfAmbiguous(dir) + resolve
	}
	cmd := onLock(cfg) + realDirFunction + "\n" + readStateFunctions + fmt.Sprintf(`
resolved=$(%s) || exit %d
printf 'dir %%s\n' "$(printf '%%s' "$resolved" | to_hex)"
q=%q
`, resolve, exitUnknownDir, queueDir(cfg))
	if own != nil && own.name != "" {
		cmd += ticketWriting(cfg, own.content) + fmt.Sprintf("own=%q\n%s\n", own.name, refreshTicket)
	}
	onExpired := `rm -f "$q/$n"`
	if readOnly {
		onExpired = ":"
	}
	return cmd + "print_lock\n" + eachTicket(
		fmt.Sprintf(`printf 'ticket i%%s %%s\n' "$(hex_of "$q/$n" %d)" "$n"`, maxTicketBytes), onExpired)
}

// ticketWriting is shell that defines write_ticket, which writes content as the
// ticket $1 in the queue dir $q. It goes into place in one rename: a run that
// reads half a ticket would take it for an older rr's. Until then it's next to the
// queue, because an older rr counts every file in there.
func ticketWriting(cfg config.LockConfig, content string) string {
	return fmt.Sprintf(`content=%s; new=%q
write_ticket() {
	mkdir -p "$q" && printf '%%s\n' "$content" > "$new" && mv -f "$new" "$q/$1" && return
	rm -f "$new"
	return 1
}
`, util.ShellQuote(content), filepath.Join(filepath.Dir(LockDir(cfg)), "rr.scratch."+rand.Text()))
}

// refreshTicket keeps the ticket $own alive, with $content.
const refreshTicket = `if [ "$(cat "$q/$own" 2>/dev/null)" = "$content" ]; then touch -c "$q/$own"; else
	write_ticket "$own" || touch -c "$q/$own"
fi`

// readStateFunctions are the functions of readStateCommand. hex_of prints at most
// $2 bytes of file $1.
//
// Nothing here holds the mutex, so anything can change or go away between two
// steps. print_run leaves out a run that's gone by the time it was read, and
// print_lock looks at the kind of lock again at the end.
const readStateFunctions = `to_hex() { od -An -v -tx1 | tr -d ' \t\n'; }
hex_of() { head -c "$2" "$1" 2>/dev/null | to_hex; }
age_since() {
	if [ "$1" -le 0 ]; then echo -1; return; fi
	age=$(($(date +%s) - $1))
	if [ "$age" -lt 0 ]; then echo 0; else echo "$age"; fi
}
print_run() {
	run="$lock/runs/$1"
	info=$(hex_of "$run/info.json" "$limit"); dir=$(hex_of "$run/dir" "$limit")
	slots=$(ls "$run" 2>/dev/null | sed -n 's/^slot\.\([0-9][0-9]*\)$/\1/p' | tr '\n' ,)
	if [ -e "$run/retired" ]; then retired=1; else retired=; fi
	age=$(age_since "$(last_sign "$run")")
	if [ -d "$run" ]; then printf 'run %s r%s s%s d%s i%s %s\n' "$age" "$retired" "$slots" "$dir" "$info" "$1"; fi
}
print_lock() {
	if [ -d "$lock" ] && [ ! -f "$lock/shared" ]; then
		info=$(hex_of "$lock/info.json" "$limit"); age=$(age_since "$(mtime "$lock/info.json")")
		if [ -d "$lock" ] && [ ! -f "$lock/shared" ]; then printf 'whole %s i%s\n' "$age" "$info"; return; fi
	fi
	if [ -e "$lock" ] && [ ! -d "$lock" ]; then echo "$lock is not a directory" >&2; exit "$failed"; fi
	[ -d "$lock" ] || return 0
	printf 'shared %s\n' "$(head -c 20 "$lock/shared" 2>/dev/null | tr -cd 0-9)"
	names=$(ls "$lock/runs" 2>/dev/null) || [ ! -d "$lock/runs" ] || { echo "cannot list $lock/runs" >&2; exit "$failed"; }
	printf '%s\n' "$names" | while IFS= read -r name; do
		if [ "$name" ]; then print_run "$name"; fi
	done
	[ -f "$lock/shared" ] || echo free
}`

// parseHostState reads what readStateCommand printed. It skips lines it doesn't
// know: a login shell's startup files can print things too.
func parseHostState(stdout []byte) *hostState {
	state := &hostState{}
	for line := range strings.Lines(string(stdout)) {
		about, rest, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		switch about {
		case "dir":
			state.dir = string(unhex(rest))
		case "whole":
			age, info, _ := strings.Cut(rest, " i")
			state.kind, state.heartbeat, state.holder = lockWhole, parseAge(age), unhex(info)
		case "shared":
			state.kind = lockShared
			state.capacity, _ = strconv.Atoi(rest) // 0, which nobody shares at, when the file is broken
		case "run":
			if run, ok := parseRun(rest); ok {
				state.runs = append(state.runs, run)
			}
		case "free":
			state.kind, state.capacity, state.runs = lockFree, 0, nil
		case "ticket":
			content, name, _ := strings.Cut(strings.TrimPrefix(rest, "i"), " ")
			if place, ok := parseTicketName(name); ok {
				state.tickets = append(state.tickets, ticketState{ticketPlace: place, run: describeTicket(place, string(unhex(content)))})
			}
		default:
			debugf("skipping what the host printed: %q", line)
		}
	}
	slices.SortFunc(state.tickets, func(a, b ticketState) int { return strings.Compare(a.name, b.name) })
	return state
}

// parseRun reads the rest of a line about a run.
func parseRun(text string) (sharedRun, bool) {
	fields := strings.SplitN(text, " ", 6)
	if len(fields) != 6 {
		debugf("skipping a run the host printed: %q", text)
		return sharedRun{}, false
	}
	run := sharedRun{
		key:       fields[5],
		raw:       unhex(strings.TrimPrefix(fields[4], "i")),
		heartbeat: parseAge(fields[0]),
		dir:       strings.TrimSuffix(string(unhex(strings.TrimPrefix(fields[3], "d"))), "\n"),
		retired:   fields[1] == "r1",
	}
	for number := range strings.SplitSeq(strings.TrimPrefix(fields[2], "s"), ",") {
		if slot, err := strconv.Atoi(number); err == nil {
			run.slots = append(run.slots, slot)
		}
	}
	slices.Sort(run.slots)
	if info, err := ParseLockInfo(run.raw); err == nil {
		run.info = info
	}
	return run, true
}

// parseAge reads an age in seconds. It's negative when unknown.
func parseAge(text string) time.Duration {
	seconds, err := strconv.Atoi(text)
	if err != nil {
		return -1
	}
	return time.Duration(seconds) * time.Second
}

// unhex is what text stands for, nil for an empty text: that's how a file that
// can't be read comes back.
func unhex(text string) []byte {
	content, err := hex.DecodeString(text)
	if err != nil || len(content) == 0 {
		return nil
	}
	return content
}
