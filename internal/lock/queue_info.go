package lock

// Reads a host's queue for people: who is waiting, for what, and since when.

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
)

// QueuedRun is a run waiting for a host's lock.
type QueuedRun struct {
	User     string    `json:"user,omitempty"`
	Hostname string    `json:"hostname,omitempty"`
	Command  string    `json:"command,omitempty"`
	Dir      string    `json:"dir,omitempty"` // the directory it works in on the host
	PID      int       `json:"pid"`
	Since    time.Time `json:"since"`              // when it started waiting
	Resuming bool      `json:"resuming,omitempty"` // it gave the host up with Yield and wants it back

	// An older rr's ticket has none of these.
	Slots     int    `json:"slots,omitempty"`     // it shares a host that has this many slots; 0 when it needs the whole host
	RealDir   string `json:"real_dir,omitempty"`  // Dir as the host resolves it
	Elsewhere bool   `json:"elsewhere,omitempty"` // it counts on another host (see Ticket.CountOn)
}

// maxTicketBytes bounds how much of a ticket ListQueue reads, in case
// something else wrote the file.
const maxTicketBytes = 64 * 1024

// ListQueue returns the live runs waiting for conn's lock, oldest first. It
// only reads: tickets that expired, or whose run on this machine was killed, are
// left out, not removed. A ticket whose content is missing or unreadable (an
// older rr wrote it empty) still gives the pid and time in its name.
//
// It returns an ErrSSH error when the command can't run on the host, and an
// ErrLockFailed error when conn has no client or the queue dir can't be read. A
// host nobody has waited on has no queue dir, which is an empty queue.
func ListQueue(conn *host.Connection, cfg config.LockConfig) ([]QueuedRun, error) {
	if err := host.ValidateConnectionForLock(conn); err != nil {
		return nil, err
	}

	// One line per ticket: its name, a tab, its content.
	printTicket := fmt.Sprintf(`printf '%%s\t' "$n"; head -c %d "$q/$n" 2>/dev/null | LC_ALL=C tr -d '\r\n'; echo`, maxTicketBytes)
	cmd := fmt.Sprintf("q=%q\n"+`[ -e "$q" ] || exit 0
ls "$q/" >/dev/null || exit 1
`, queueDir(cfg)) + eachTicket(printTicket, ":")
	answer, err := background(conn).ask(cmd)
	if err != nil {
		return nil, commandError(err, fmt.Sprintf("Couldn't read the queue on %s", conn.Name))
	}
	if answer.ExitCode != 0 {
		return nil, errors.New(errors.ErrLockFailed,
			fmt.Sprintf("Couldn't read the queue on %s: %s", conn.Name, strings.TrimSpace(string(answer.Stderr))),
			fmt.Sprintf("Check that %s on that host is a directory you can read.", queueDir(cfg)))
	}

	var runs []QueuedRun
	for _, line := range strings.Split(string(answer.Stdout), "\n") {
		name, content, _ := strings.Cut(line, "\t")
		if place, ok := parseTicketName(name); ok && !place.ended {
			runs = append(runs, describeTicket(place, content))
		}
	}
	return runs, nil
}

// describeTicket combines a ticket's name and content. The name decides
// whether the run is resuming, as it does for the queue's order.
func describeTicket(place ticketPlace, content string) QueuedRun {
	fromName := QueuedRun{PID: place.pid, Since: time.Unix(place.epoch, 0), Resuming: place.resuming}
	run := fromName
	if err := json.Unmarshal([]byte(content), &run); err != nil {
		if content != "" {
			debugf("ticket %s has unreadable content: %v", place.name, err)
		}
		return fromName
	}
	run.Resuming = place.resuming
	return run
}
