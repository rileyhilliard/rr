package lock

// Tickets: how runs waiting for a host's lock join the queue, keep their
// place, leave it, and tell whose turn it is.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/util"
)

// ticketTTL is how long a ticket keeps its place without being refreshed. A
// waiting run refreshes its ticket on every poll (retryInterval), so one
// older than this belongs to a run that was killed or lost its connection.
const ticketTTL = 20 * time.Second

// Ticket is a waiting run's place in line for a host's lock: a file in
// rr.queue/, next to rr.lock/, holding the run's QueuedRun as JSON. Its name
// is <epoch>-<pid>-<rand><machine>-<w|r><dirhash>, so names sort by arrival and
// one ls says whose turn it is (see contenders). machine is a hash of the run's
// machine token, left out without one. w waits for a first turn, r takes the
// host back after a Yield.
//
// The queue decides order, never ownership. rr.lock/ still picks the holder,
// so a run that skips the queue (an older rr, or a host where the queue dir
// can't be written) can get in early but can't share the host.
type Ticket struct {
	conn    *host.Connection
	dir     string
	name    string // "" when the host didn't accept the ticket
	content string // the QueuedRun JSON, kept to restore a ticket that's gone
}

// JoinQueue puts this run at the back of the line for conn's lock, with
// command as what it says it's waiting to run. The caller passes the ticket
// to TryAcquire with WithTicket on each attempt, and calls Leave when it
// stops waiting. If the ticket can't be written, the returned ticket holds no
// place and its run competes for the lock without waiting its turn. That goes
// for a host that doesn't answer before ctx ends, too.
//
// WithExclusive and WithSlowFunc work as in Acquire. WithContext is ignored:
// ctx decides when to stop.
func JoinQueue(ctx context.Context, conn *host.Connection, cfg config.LockConfig, command string, opts ...AcquireOption) *Ticket {
	options := &acquireOptions{}
	for _, opt := range opts {
		opt(options)
	}
	a := &asker{conn: conn, ctx: ctx, slow: options.slowFunc}
	return a.joinQueue(cfg, newQueuedRun(command, runDir(conn), false), 0)
}

// joinQueue writes a ticket for run. after is the epoch of a ticket this one
// must sort behind even if both are from the same second, or 0.
func (a *asker) joinQueue(cfg config.LockConfig, run QueuedRun, after int64) *Ticket {
	conn := a.conn
	t := &Ticket{conn: conn, dir: queueDir(cfg)}
	if a.ctx.Err() != nil {
		return t
	}
	content, err := json.Marshal(run)
	if err != nil {
		debugf("couldn't describe this run for the queue on %s, waiting without a place in it: %v", conn.Name, err)
		return t
	}
	t.content = string(content)

	// The host's clock names the ticket, so waiters on different machines
	// sort by one clock. Two that arrive in the same second go in any order.
	// An after that's further ahead than ticketTTL is from before the clock
	// was set back; following it would put every new run ahead of this one.
	cmd := "content=" + util.ShellQuote(t.content) + "\n" + fmt.Sprintf(`q=%q; e=$(date +%%s); a=%d
if [ "$a" -ge "$e" ] && [ "$a" -le $((e + %d)) ]; then e=$((a + 1)); fi
n="$e-%s"
mkdir -p "$q" && { printf '%%s\n' "$content" > "$q/$n" || { rm -f "$q/$n"; false; }; } && printf '%%s\n' "$n"`,
		t.dir, after, int(ticketTTL.Seconds()), ticketNameTail(run))
	answer, err := a.ask(cmd)
	if err != nil || answer.ExitCode != 0 {
		debugf("couldn't join the queue on %s, waiting without a place in it: exitCode=%d, stderr=%q, err=%v",
			conn.Name, answer.ExitCode, string(answer.Stderr), err)
		return t
	}
	t.name = strings.TrimSpace(string(answer.Stdout))
	return t
}

// CountOn says whether the run counts on this ticket's host, or only takes it if
// it gets there first. A run that needs an empty host and waits on several counts
// on one of them: on the others, new runs may go on sharing a host that's
// shared already. A new ticket counts on its host. The host hears of a change
// the next time the ticket is refreshed.
func (t *Ticket) CountOn(on bool) {}

// ticketNameTail is a ticket's name without the epoch, which the host adds.
func ticketNameTail(run QueuedRun) string {
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix) // never fails (see crypto/rand)
	kind := "w"
	if run.Resuming {
		kind = "r"
	}
	return fmt.Sprintf("%d-%s%s-%s%s", run.PID, hex.EncodeToString(suffix), machineHash(), kind, dirHash(run.Dir))
}

// machineHash is how a ticket's name says which machine its run is on, "" when
// this machine has no token.
func machineHash() string {
	token := machineToken()
	if token == "" {
		return ""
	}
	return dirHash(token)
}

// Leave gives up the ticket's place. Idempotent, and safe on a nil ticket. A
// host still gets the command when ctx has ended, but less time to answer it.
func (t *Ticket) Leave(ctx context.Context) {
	if t != nil {
		t.leave(&asker{conn: t.conn, ctx: ctx})
	}
}

// leave gives up the ticket within the caller's wait for the host.
func (t *Ticket) leave(a *asker) {
	if t == nil || t.name == "" {
		return
	}
	// A failure only delays the next run until ticketTTL.
	answer, err := a.ask(fmt.Sprintf("rm -f %q", filepath.Join(t.dir, t.name)))
	if err != nil || answer.ExitCode != 0 {
		debugf("couldn't leave the queue on %s: exitCode=%d, stderr=%q, err=%v",
			t.conn.Name, answer.ExitCode, string(answer.Stderr), err)
	}
	t.name = ""
}

// resuming reports whether the ticket takes a host back after a Yield.
func (t *Ticket) resuming() bool {
	if t == nil {
		return false
	}
	place, _ := parseTicketName(t.name)
	return place.resuming
}

// mustWait reports whether a run should leave the lock alone because another
// could take it first, or because a run of its own directory is coming back
// to the host. It refreshes t on the way. A nil ticket is a run that hasn't
// joined, so everyone in the queue is ahead of it.
func (a *asker) mustWait(cfg config.LockConfig, t *Ticket) bool {
	conn := a.conn
	live, err := a.liveTickets(cfg, t)
	if err != nil {
		debugf("couldn't read the queue on %s: %v", conn.Name, err)
		return false // the lock attempt that follows reports a dead connection
	}

	if !t.resuming() && resumingDirs(live)[dirHash(runDir(conn))] {
		debugf("another run of this directory is coming back to %s", conn.Name)
		return true
	}
	if t != nil && t.name == "" {
		return false // no place in line to wait for
	}
	first := contenders(live)
	if len(first) == 0 || (t != nil && first[0].name >= t.name) {
		return false
	}
	debugf("ticket %s is ahead of us on %s", first[0].name, conn.Name)
	return true
}

// ticketPlace is what a ticket's name says about its run.
type ticketPlace struct {
	name     string
	epoch    int64 // host time it joined, in Unix seconds
	pid      int
	resuming bool
	ended    bool   // its run was on this machine and isn't running any more
	dirHash  string // "" when the name doesn't say, as in tickets from before rr recorded it
}

// ticketOwnerPart is the last part of a ticket's name: kind and directory.
var ticketOwnerPart = regexp.MustCompile(`^[wr][0-9a-f]{8}$`)

// parseTicketName reads a ticket's name. ok is false for a file that isn't a
// ticket at all.
func parseTicketName(name string) (place ticketPlace, ok bool) {
	parts := strings.SplitN(name, "-", 4)
	if len(parts) < 3 {
		return ticketPlace{}, false
	}
	epoch, epochErr := strconv.ParseInt(parts[0], 10, 64)
	pid, pidErr := strconv.Atoi(parts[1])
	if epochErr != nil || pidErr != nil {
		return ticketPlace{}, false
	}
	place = ticketPlace{name: name, epoch: epoch, pid: pid}
	if machine := machineHash(); machine != "" && len(parts[2]) == 2*len(machine) && strings.HasSuffix(parts[2], machine) {
		place.ended = !processAlive(pid)
	}
	if len(parts) == 4 && ticketOwnerPart.MatchString(parts[3]) {
		place.resuming = parts[3][0] == 'r'
		place.dirHash = parts[3][1:]
	}
	return place, true
}

// contenders returns the tickets, in line order, whose runs would take the
// lock if it were free and nobody was ahead of them. The first one is next.
//
// A run waiting for its first turn is held back while another run of its
// directory is resuming, so that run finds its files as it left them. Nobody
// waits for a held-back run, or the queue would stop: the resuming run is
// often behind it.
//
// A ticket without a directory is from an rr that waits for every ticket
// ahead of it, held back or not. Behind a held-back one it can't move, so
// waiting for it would leave all three waiting on each other.
func contenders(live []ticketPlace) []ticketPlace {
	resuming := resumingDirs(live)
	ready := make([]ticketPlace, 0, len(live))
	heldBackAhead := false
	for _, place := range live {
		switch {
		case !place.resuming && resuming[place.dirHash]:
			heldBackAhead = true
		case place.dirHash == "" && heldBackAhead:
		default:
			ready = append(ready, place)
		}
	}
	return ready
}

// resumingDirs returns the hashes of the directories that have a run waiting
// to take the host back.
func resumingDirs(live []ticketPlace) map[string]bool {
	dirs := make(map[string]bool)
	for _, place := range live {
		if place.resuming {
			dirs[place.dirHash] = true
		}
	}
	return dirs
}

// liveTickets refreshes own (if it has a place) and returns the live tickets
// in line order, deleting expired ones, all in one round trip. Tickets of runs
// on this machine that were killed don't have to expire first.
func (a *asker) liveTickets(cfg config.LockConfig, own *Ticket) ([]ticketPlace, error) {
	cmd := fmt.Sprintf("q=%q\n", queueDir(cfg))
	if own != nil && own.name != "" {
		// Our ticket can be gone if another run expired it (this machine
		// slept). It comes back in its old place, with its content.
		cmd += "content=" + util.ShellQuote(own.content) + "\n" + fmt.Sprintf("own=%q\n", own.name) +
			`if [ -s "$q/$own" ]; then touch "$q/$own"; else mkdir -p "$q" && printf '%s\n' "$content" > "$q/$own"; fi` + "\n"
	}
	cmd += eachTicket(`printf '%s\n' "$n"`, `rm -f "$q/$n"`)
	answer, err := a.ask(cmd)
	if err != nil {
		return nil, err
	}

	var live []ticketPlace
	var ended []string
	for _, name := range strings.Split(string(answer.Stdout), "\n") {
		place, ok := parseTicketName(name)
		switch {
		case !ok:
		case place.ended:
			ended = append(ended, `"$q"/`+util.ShellQuote(name))
		default:
			live = append(live, place)
		}
	}
	if len(ended) > 0 {
		answer, err := a.ask(fmt.Sprintf("q=%q; rm -f %s", queueDir(cfg), strings.Join(ended, " ")))
		if err != nil || answer.ExitCode != 0 {
			debugf("couldn't remove the tickets of dead runs on %s: exitCode=%d, stderr=%q, err=%v",
				a.conn.Name, answer.ExitCode, string(answer.Stderr), err)
			if a.noAnswer != nil {
				return nil, a.noAnswer
			}
		}
	}
	sort.Slice(live, func(i, j int) bool { return live[i].name < live[j].name })
	return live, nil
}

// eachTicket is a shell loop over the queue dir $q that runs onLive or
// onExpired for each file, with its name in $n. It has to work in dash, bash
// and zsh, with GNU and BSD tools.
//
// A ticket from the future is one written before the host's clock was set
// back, so it's as dead as an old one: a live one is touched every poll.
func eachTicket(onLive, onExpired string) string {
	return fmt.Sprintf(`now=$(date +%%s)
LC_ALL=C ls "$q" 2>/dev/null | while IFS= read -r n; do
  m=$(stat -c %%Y "$q/$n" 2>/dev/null || stat -f %%m "$q/$n" 2>/dev/null || echo 0)
  case "$m" in (''|*[!0-9]*) m=0;; esac
  age=$((now - m))
  if [ "$age" -gt %[1]d ] || [ "$age" -lt -%[1]d ]; then %[3]s; else %[2]s; fi
done`, int(ticketTTL.Seconds()), onLive, onExpired)
}

// Exit codes of a claim that resumeGuard stepped in on.
const (
	gaveLockBack     = 3
	cantGiveLockBack = 4
)

// resumeGuard is shell that a run in dir runs right after it took the lock:
// if another run of dir is waiting to resume, it removes the lock again and
// exits with gaveLockBack, or with cantGiveLockBack if the removal fails.
//
// mustWait already checked the queue, but a round trip earlier, and the
// holder may have yielded in between. A resuming run writes its ticket before
// it lets go of the lock, so once we hold the lock the ticket is there to
// see. It has to come after the claim, not after the mkdir: until info.json
// is written the dir may be another run's (see claimLock).
func resumeGuard(cfg config.LockConfig, lockDir, dir string) string {
	printIfOurs := fmt.Sprintf(`case "$n" in (*-r%s) printf '%%s\n' "$n";; esac`, dirHash(dir))
	return fmt.Sprintf(`q=%q
coming_back=$(%s)
if [ -z "$coming_back" ]; then exit 0; fi
rm -rf %q || exit %d
exit %d`, queueDir(cfg), eachTicket(printIfOurs, ":"), lockDir, cantGiveLockBack, gaveLockBack)
}

// runDir is the directory runs on conn work in, as the host's config names
// it: the remote dir, or the project dir for a host that runs in place. It's
// empty for a remote host without a dir, whose runs share the login dir.
func runDir(conn *host.Connection) string {
	dir := conn.Host.Dir
	switch {
	case !conn.InPlace():
		dir = config.ExpandRemote(dir)
	case dir == "":
		dir = config.DefaultLocalHostDir()
	}
	if trimmed := strings.TrimRight(dir, "/"); trimmed != "" {
		return trimmed
	}
	return dir
}

// dirHash is how a ticket's name carries dir: the first 8 hex digits of its
// SHA-256. machineHash does the same with the machine token.
func dirHash(dir string) string {
	sum := sha256.Sum256([]byte(dir))
	return hex.EncodeToString(sum[:4])
}

// newQueuedRun describes this process as a run waiting to run command in dir.
func newQueuedRun(command, dir string, resuming bool) QueuedRun {
	hostname, err := os.Hostname()
	if err != nil {
		hostname = "unknown"
	}
	return QueuedRun{
		User:     currentUser(),
		Hostname: hostname,
		Command:  command,
		Dir:      dir,
		PID:      os.Getpid(),
		Since:    time.Now(),
		Resuming: resuming,
	}
}

// queueDir is where waiting runs' tickets live: next to the lock dir.
func queueDir(cfg config.LockConfig) string {
	return filepath.Join(filepath.Dir(LockDir(cfg)), "rr.queue")
}
