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
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock/script"
)

// ticketTTL is how long a ticket keeps its place without being refreshed. A
// waiting run refreshes its ticket on every poll (retryInterval), so one
// older than this belongs to a run that was killed or lost its connection.
const ticketTTL = 20 * time.Second

// Ticket is a waiting run's place in line for a host's lock: a file in
// rr.queue/, next to rr.lock/, holding the run's QueuedRun as JSON. Its name
// is <epoch>-<pid>-<rand><machine>-<w|r><dirhash>, so names sort by arrival and
// one ls tells an older rr whose turn it is. hostState.admit has the rules now.
// machine is a hash of the run's machine token, left out without one. w waits
// for a first turn, r takes the host back after a Yield.
//
// The queue decides order, never ownership. rr.lock/ still picks the holder,
// so a run that skips the queue (an older rr, or a host where the queue dir
// can't be written) can get in early but can't share the host.
type Ticket struct {
	conn    *host.Connection
	host    script.Host // where its queue is
	name    string      // "" without a place in line: see unasked and refused
	run     QueuedRun
	content string // run as JSON. Every refresh makes the host's file say this again
	after   int64  // the epoch of a ticket it has to sort behind, or 0
	unasked bool   // the host hasn't said yet whether it accepts the ticket
}

// JoinQueue puts this run at the back of the line for conn's lock, with
// command as what it says it's waiting to run. The caller passes the ticket
// to TryAcquire with WithTicket on each attempt, and calls Leave when it
// stops waiting.
//
// If the host can't write the ticket, the returned one holds no place and its run
// competes for the lock without waiting its turn. If the host couldn't be asked,
// or a sharing run's directory couldn't be resolved, the run is last in line, and
// TryAcquire asks for a place again.
//
// WithExclusive and WithSlowFunc work as in Acquire, and the caller passes the
// same WithExclusive to TryAcquire. WithContext is ignored: ctx decides when to
// stop.
func JoinQueue(ctx context.Context, conn *host.Connection, cfg config.LockConfig, command string, opts ...AcquireOption) *Ticket {
	options := newAcquireOptions(opts)
	a := &asker{conn: conn, ctx: ctx, slow: options.slowFunc}
	b := newBid(conn, &LockInfo{Command: command, Dir: runDir(conn)}, options)
	if _, err := a.look(cfg, b); err != nil {
		debugf("couldn't look at %s before joining its queue: %v", conn.Name, err)
		if b.shares() { // the ticket has to name the directory, and TryAcquire will say what's wrong
			return &Ticket{conn: conn, host: on(cfg), run: b.queuedRun(false), unasked: true}
		}
	}
	return a.joinQueue(cfg, b.queuedRun(false), 0)
}

// joinQueue writes a ticket for run. after is the epoch of a ticket this one
// must sort behind even if both are from the same second, or 0.
func (a *asker) joinQueue(cfg config.LockConfig, run QueuedRun, after int64) *Ticket {
	t := &Ticket{conn: a.conn, host: on(cfg), run: run, after: after, unasked: true}
	a.askForPlace(cfg, t)
	return t
}

// askForPlace writes t at the back of the line. t stays unasked when the host
// doesn't say whether it did that.
func (a *asker) askForPlace(cfg config.LockConfig, t *Ticket) {
	if a.ctx.Err() != nil {
		return
	}
	content, err := json.Marshal(t.run)
	if err != nil {
		debugf("couldn't describe this run for the queue on %s, waiting without a place in it: %v", a.conn.Name, err)
		t.unasked = false
		return
	}
	t.content = string(content)

	answer, err := a.ask(on(cfg).JoinQueue(t.content, t.after, ticketNameTail(t.run)))
	if err != nil {
		debugf("couldn't ask %s for a place in its queue: %v", a.conn.Name, err)
		return
	}
	t.unasked = false
	if answer.ExitCode != 0 {
		debugf("couldn't join the queue on %s, waiting without a place in it: exitCode=%d, stderr=%q",
			a.conn.Name, answer.ExitCode, string(answer.Stderr))
		return
	}
	t.name = strings.TrimSpace(string(answer.Stdout))
}

// askAgainForPlace is askForPlace for a ticket that's still unasked, and nothing
// for others. dir is what its run claims of its directory, "" when unknown.
func (a *asker) askAgainForPlace(cfg config.LockConfig, t *Ticket, dir string) {
	if t == nil || !t.unasked {
		return
	}
	if dir != "" {
		t.run.RealDir = dir
	}
	a.askForPlace(cfg, t)
}

// CountOn says whether the run counts on this ticket's host, or only takes it if
// it gets there first. A run that needs an empty host and waits on several counts
// on one of them: on the others, new runs may go on sharing a host that's
// shared already. A new ticket counts on its host. The host hears of a change
// the next time the ticket is refreshed, which TryAcquire does. Don't call it
// during one. It does nothing on a nil ticket.
func (t *Ticket) CountOn(on bool) {
	if t == nil || t.run.Elsewhere == !on {
		return
	}
	run := t.run
	run.Elsewhere = !on
	content, err := json.Marshal(run)
	if err != nil {
		debugf("couldn't change the ticket on %s: %v", t.conn.Name, err)
		return
	}
	t.run, t.content = run, string(content)
}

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
	answer, err := a.ask(t.host.DeleteTickets(t.name))
	if err != nil || answer.ExitCode != 0 {
		debugf("couldn't leave the queue on %s: exitCode=%d, stderr=%q, err=%v",
			t.conn.Name, answer.ExitCode, string(answer.Stderr), err)
	}
	t.name = ""
}

// place is the ticket's name, which is its place in line. It's "" without one.
func (t *Ticket) place() string {
	if t == nil {
		return ""
	}
	return t.name
}

// file is the ticket as the host has it, nil without a place in line.
func (t *Ticket) file() *script.Ticket {
	if t.place() == "" {
		return nil
	}
	return &script.Ticket{Name: t.name, Content: t.content}
}

// refused reports whether the run waits without a place because the host didn't
// accept its ticket.
func (t *Ticket) refused() bool {
	return t != nil && t.name == "" && !t.unasked
}

// resuming reports whether the ticket takes a host back after a Yield.
func (t *Ticket) resuming() bool {
	place, _ := parseTicketName(t.place())
	return place.resuming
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
