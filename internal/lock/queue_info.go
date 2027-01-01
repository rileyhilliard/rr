package lock

// What a ticket says about its run, and a host's queue for people: who is
// waiting, for what, and since when.

import (
	"encoding/json"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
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

// maxTicketBytes bounds how much of a ticket is read, in case something else
// wrote the file.
const maxTicketBytes = 64 * 1024

// ListQueue returns the live runs waiting for conn's lock, next first. It only
// reads: tickets that expired, or whose run on this machine was killed, are left
// out, not removed. A ticket whose content is missing or unreadable (an older rr
// wrote it empty) still gives the pid and time in its name.
//
// It returns an ErrSSH error when the command can't run on the host, and an
// ErrLockFailed error when conn has no client or the lock or the queue can't be
// read. A host nobody has waited on has no queue dir, which is an empty queue.
func ListQueue(conn *host.Connection, cfg config.LockConfig) ([]QueuedRun, error) {
	if err := host.ValidateConnectionForLock(conn); err != nil {
		return nil, err
	}
	a := background(conn)
	state, err := a.readHostState(cfg, anyDir, nil, true)
	if err != nil {
		return nil, err
	}
	if err := a.checkQueue(cfg, state); err != nil {
		return nil, err
	}
	return newUsage(state).Waiting, nil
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
