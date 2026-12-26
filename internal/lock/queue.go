package lock

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
)

// ticketTTL is how long a ticket keeps its place without being refreshed. A
// waiting run refreshes its ticket on every poll (retryInterval), so one
// older than this belongs to a run that was killed or lost its connection.
const ticketTTL = 20 * time.Second

// Ticket is a waiting run's place in line for a host's lock: an empty file
// in rr.queue/, next to rr.lock/, named so that names sort by arrival. Only
// the run with the oldest live ticket tries to take the lock when it frees.
//
// The queue decides order, never ownership. rr.lock/ still picks the holder,
// so a run that skips the queue (an older rr, or a host where the queue dir
// can't be written) can get in early but can't share the host.
type Ticket struct {
	conn *host.Connection
	dir  string
	name string // "" when the host didn't accept the ticket
}

// JoinQueue puts this run at the back of the line for conn's lock. The
// caller passes the ticket to TryAcquire with WithTicket on each attempt,
// and calls Leave when it stops waiting. If the ticket can't be written, the
// returned ticket holds no place and its run competes for the lock without
// waiting its turn.
func JoinQueue(conn *host.Connection, cfg config.LockConfig) *Ticket {
	t := &Ticket{conn: conn, dir: queueDir(cfg)}
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix) // never fails (see crypto/rand)

	// The host's clock names the ticket, so waiters on different machines
	// sort by one clock. Two that arrive in the same second go in any order.
	cmd := fmt.Sprintf(`q=%q; n="$(date +%%s)-%d-%s"; mkdir -p "$q" && touch "$q/$n" && echo "$n"`,
		t.dir, os.Getpid(), hex.EncodeToString(suffix))
	stdout, stderr, exitCode, err := conn.Client.Exec(cmd)
	if err != nil || exitCode != 0 {
		debugf("couldn't join the queue on %s, waiting without a place in it: exitCode=%d, stderr=%q, err=%v",
			conn.Name, exitCode, string(stderr), err)
		return t
	}
	t.name = strings.TrimSpace(string(stdout))
	return t
}

// Leave gives up the ticket's place. Idempotent, and safe on a nil ticket.
func (t *Ticket) Leave() {
	if t == nil || t.name == "" {
		return
	}
	// A failure only delays the next run until ticketTTL.
	_, stderr, exitCode, err := t.conn.Client.Exec(fmt.Sprintf("rm -f %q", filepath.Join(t.dir, t.name)))
	if err != nil || exitCode != 0 {
		debugf("couldn't leave the queue on %s: exitCode=%d, stderr=%q, err=%v",
			t.conn.Name, exitCode, string(stderr), err)
	}
	t.name = ""
}

// mustWait reports whether a run should leave the lock alone because another
// is ahead of it in line. A nil ticket is a run that hasn't joined, so any
// live ticket is ahead of it.
func mustWait(conn *host.Connection, cfg config.LockConfig, t *Ticket) bool {
	own := ""
	if t != nil {
		if t.name == "" {
			return false
		}
		own = t.name
	}

	// One round trip: refresh our ticket, then print the oldest live ticket
	// ahead of it, deleting expired ones on the way. touch also restores our
	// ticket, in its old place, if another run expired it (this machine slept).
	// A ticket from the future is one written before the host's clock was set
	// back, so it's as dead as an old one: a live one is touched every poll.
	cmd := fmt.Sprintf(`q=%q; own=%q; now=$(date +%%s)
if [ -n "$own" ]; then touch "$q/$own"; fi
LC_ALL=C ls "$q" 2>/dev/null | while IFS= read -r n; do
  if [ "$n" = "$own" ]; then break; fi
  m=$(stat -c %%Y "$q/$n" 2>/dev/null || stat -f %%m "$q/$n" 2>/dev/null || echo 0)
  age=$((now - m))
  if [ "$age" -gt %[3]d ] || [ "$age" -lt -%[3]d ]; then rm -f "$q/$n"; else echo "$n"; break; fi
done`, queueDir(cfg), own, int(ticketTTL.Seconds()))
	stdout, _, _, err := conn.Client.Exec(cmd)
	if err != nil {
		debugf("couldn't read the queue on %s: %v", conn.Name, err)
		return false // the lock attempt that follows reports a dead connection
	}
	ahead := strings.TrimSpace(string(stdout))
	if ahead != "" {
		debugf("ticket %s is ahead of us on %s", ahead, conn.Name)
	}
	return ahead != ""
}

// queueDir is where waiting runs' tickets live: next to the lock dir.
func queueDir(cfg config.LockConfig) string {
	return filepath.Join(filepath.Dir(LockDir(cfg)), "rr.queue")
}
